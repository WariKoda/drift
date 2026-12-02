package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/config"
	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/ftptest"
	"github.com/WariKoda/drift/internal/progress"
	"github.com/WariKoda/drift/internal/sshtest"
	syncpolicy "github.com/WariKoda/drift/internal/sync"
	"github.com/WariKoda/drift/internal/tlstrust"
)

// baselineProject is a project of three files that are equal on both sides
// but, as after any deployment, differ in their modification times.
type baselineProject struct {
	local, remote, cache string
	server               *sshtest.Server
	trust                *tlstrust.Manager
}

func newBaselineProject(t *testing.T) baselineProject {
	t.Helper()
	files := map[string]string{"a.txt": "alpha\n", "src/b.txt": "bravo\n", "src/deep/c.txt": "charlie\n"}
	local, remote, server, trust := scanProject(t, files, files)
	old := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for relative := range files {
		if err := os.Chtimes(filepath.Join(remote, filepath.FromSlash(relative)), old, old); err != nil {
			t.Fatal(err)
		}
	}
	return baselineProject{local: local, remote: remote, cache: t.TempDir(), server: server, trust: trust}
}

// load compares the whole project and returns the result together with the
// number of remote files the comparison opened.
func (p baselineProject) load(t *testing.T, cache string, verify bool) (LoadResult, int) {
	t.Helper()
	p.server.ResetRequests()
	tracker := progress.NewTracker("Connecting…")
	loaded, err := Load(tracker.Context(), LoadRequest{
		Host:        p.server.Host(),
		Config:      &config.MergedConfig{ProjectRoot: p.local},
		Local:       perfSelection(p.local),
		Options:     syncpolicy.ScopeOptions{Verify: verify},
		Trust:       p.trust,
		IdleTimeout: time.Minute,
		BaselineDir: cache,
	}, tracker)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if err := loaded.Conn.Close(); err != nil {
		t.Fatal(err)
	}
	if err := loaded.Root.Close(); err != nil {
		t.Fatal(err)
	}
	return loaded, p.server.Requests()["OPEN"]
}

// Equal files with different modification times are what a deployed project
// looks like. Every comparison used to download all of them.
func TestLoadReadsUnchangedPairsOnlyOnce(t *testing.T) {
	p := newBaselineProject(t)

	first, opened := p.load(t, p.cache, false)
	if len(first.Sessions) != 0 || opened != 3 || first.Scope.Remembered != 0 {
		t.Fatalf("first comparison: %d sessions, %d files opened, scope %+v; want all three read", len(first.Sessions), opened, first.Scope)
	}
	second, opened := p.load(t, p.cache, false)
	if len(second.Sessions) != 0 || opened != 0 || second.Scope.Remembered != 3 || second.Scope.Pairs != 3 {
		t.Fatalf("second comparison: %d sessions, %d files opened, scope %+v; want none read", len(second.Sessions), opened, second.Scope)
	}

	// Without a cache directory nothing is remembered.
	if _, opened := p.load(t, "", false); opened != 3 {
		t.Fatalf("comparison without a baseline opened %d files, want 3", opened)
	}
	// Another cache directory knows nothing about this project.
	if _, opened := p.load(t, t.TempDir(), false); opened != 3 {
		t.Fatalf("comparison with an empty baseline opened %d files, want 3", opened)
	}
}

func TestLoadReadsAPairAgainWhenEitherSideChanged(t *testing.T) {
	later := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
	for name, change := range map[string]func(t *testing.T, p baselineProject){
		"remote content, new time": func(t *testing.T, p baselineProject) {
			path := filepath.Join(p.remote, "src", "b.txt")
			writeScopeFile(t, path, "BRAVO\n")
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
		},
		"remote size": func(t *testing.T, p baselineProject) {
			writeScopeFile(t, filepath.Join(p.remote, "src", "b.txt"), "bravo and more\n")
		},
		"local content, new time": func(t *testing.T, p baselineProject) {
			path := filepath.Join(p.local, "src", "b.txt")
			writeScopeFile(t, path, "BRAVO\n")
			if err := os.Chtimes(path, later, later); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			p := newBaselineProject(t)
			p.load(t, p.cache, false)
			change(t, p)

			loaded, opened := p.load(t, p.cache, false)
			if len(loaded.Sessions) != 1 || filepath.Base(loaded.Sessions[0].LocalPath) != "b.txt" {
				t.Fatalf("sessions = %+v, want the changed file", loaded.Sessions)
			}
			if opened != 1 || loaded.Scope.Remembered != 2 {
				t.Fatalf("%d files opened, %d remembered; want only the changed file read", opened, loaded.Scope.Remembered)
			}
			// A pair that differs is not remembered as equal.
			if again, opened := p.load(t, p.cache, false); len(again.Sessions) != 1 || opened != 1 {
				t.Fatalf("next comparison: %d sessions, %d files opened", len(again.Sessions), opened)
			}
		})
	}
}

// The rule has a known gap: a change that keeps both size and modification
// time. A remote file has whole-second times, and a deployment that resets
// times produces this on purpose. Verification reads every pair and finds it.
func TestVerificationFindsWhatSizeAndTimeHide(t *testing.T) {
	p := newBaselineProject(t)
	p.load(t, p.cache, false)

	path := filepath.Join(p.remote, "a.txt")
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	writeScopeFile(t, path, "ALPHA\n")
	if err := os.Chtimes(path, info.ModTime(), info.ModTime()); err != nil {
		t.Fatal(err)
	}

	trusting, opened := p.load(t, p.cache, false)
	if len(trusting.Sessions) != 0 || opened != 0 {
		t.Fatalf("comparison by size and time: %d sessions, %d files opened", len(trusting.Sessions), opened)
	}
	verified, opened := p.load(t, p.cache, true)
	if len(verified.Sessions) != 1 || opened != 3 || verified.Scope.Remembered != 0 {
		t.Fatalf("verification: %d sessions, %d files opened, scope %+v; want every file read and the change found", len(verified.Sessions), opened, verified.Scope)
	}
	// Verification also corrects what is remembered.
	if after, _ := p.load(t, p.cache, false); len(after.Sessions) != 1 || after.Scope.Remembered != 2 {
		t.Fatalf("after verification: %d sessions, %d remembered", len(after.Sessions), after.Scope.Remembered)
	}
}

// A pair whose local and remote modification times match hits the diff engine's
// metadata fast path without reading content. Verification (R) must still read
// both sides to find hidden content changes, and fast-path pairs that were never
// read must not be written into the baseline cache.
func TestVerificationReadsPairsWithMatchingModTimeAndFastPathSkipsBaseline(t *testing.T) {
	files := map[string]string{"a.txt": "alpha\n", "src/b.txt": "bravo\n"}
	local, remote, server, trust := scanProject(t, files, files)
	sameTime := time.Date(2026, 2, 3, 4, 5, 6, 0, time.UTC)
	// Hide a same-size content difference behind identical timestamps on a.txt.
	writeScopeFile(t, filepath.Join(remote, "a.txt"), "ALPHA\n")
	for _, dir := range []string{local, remote} {
		for relative := range files {
			if err := os.Chtimes(filepath.Join(dir, filepath.FromSlash(relative)), sameTime, sameTime); err != nil {
				t.Fatal(err)
			}
		}
	}
	p := baselineProject{local: local, remote: remote, cache: t.TempDir(), server: server, trust: trust}

	// Regular comparison uses the fast path without opening files and records
	// nothing in the baseline because neither file was read.
	fast, opened := p.load(t, p.cache, false)
	if len(fast.Sessions) != 0 || opened != 0 {
		t.Fatalf("fast path: %d sessions, %d files opened; want 0 and 0", len(fast.Sessions), opened)
	}
	if base := openBaseline(p.cache, p.local, p.server.Host()); len(base.entries) != 0 {
		t.Fatalf("baseline recorded %d unread fast-path entries: %v", len(base.entries), base.entries)
	}

	// Verify reads every file even with identical mtimes — with or without cache.
	verifiedNoCache, opened := p.load(t, "", true)
	if len(verifiedNoCache.Sessions) != 1 || opened != 2 {
		t.Fatalf("verify without cache: %d sessions, %d files opened; want 1 and 2", len(verifiedNoCache.Sessions), opened)
	}
	verified, opened := p.load(t, p.cache, true)
	if len(verified.Sessions) != 1 || opened != 2 || verified.Scope.Remembered != 0 {
		t.Fatalf("verify with cache: %d sessions, %d files opened, scope %+v; want 1, 2, 0", len(verified.Sessions), opened, verified.Scope)
	}
	// b.txt was read and found equal, so it is now recorded; a.txt differed.
	if base := openBaseline(p.cache, p.local, p.server.Host()); len(base.entries) != 1 {
		t.Fatalf("after verification baseline holds %d entries, want only b.txt: %v", len(base.entries), base.entries)
	}
}

func TestBaselineFileIsPrivateAndSurvivesDamage(t *testing.T) {
	p := newBaselineProject(t)
	p.load(t, p.cache, false)

	files, err := filepath.Glob(filepath.Join(p.cache, "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("baseline files = %v, %v; want one", files, err)
	}
	info, err := os.Stat(files[0])
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("baseline file mode = %v, %v; it names every compared path", info.Mode().Perm(), err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(p.cache, "*.tmp-*"))
	if len(leftovers) != 0 {
		t.Fatalf("staging files left behind: %v", leftovers)
	}

	if err := os.WriteFile(files[0], []byte("{ not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if loaded, opened := p.load(t, p.cache, false); len(loaded.Sessions) != 0 || opened != 3 {
		t.Fatalf("comparison with a damaged baseline: %d sessions, %d files opened; want a full comparison", len(loaded.Sessions), opened)
	}
	if _, opened := p.load(t, p.cache, false); opened != 0 {
		t.Fatalf("the damaged baseline was not replaced: %d files opened", opened)
	}
}

// Entries a comparison did not look at stay, so that comparing one folder does
// not forget the rest. An entry whose local file is gone would stay for good.
func TestBaselineDropsEntriesOfDeletedFiles(t *testing.T) {
	p := newBaselineProject(t)
	p.load(t, p.cache, false)
	if err := os.Remove(filepath.Join(p.local, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(p.remote, "a.txt")); err != nil {
		t.Fatal(err)
	}
	// Change one file so that the baseline is written again.
	later := time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(p.remote, "src", "b.txt"), later, later); err != nil {
		t.Fatal(err)
	}
	p.load(t, p.cache, false)

	base := openBaseline(p.cache, p.local, p.server.Host())
	if len(base.entries) != 2 {
		t.Fatalf("baseline holds %d entries, want the two files that still exist: %v", len(base.entries), base.entries)
	}
}

func TestObservationNeedsEvidenceFromBothSides(t *testing.T) {
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	file := func(size int64, modTime time.Time) os.FileInfo {
		return listedFile{&fs.FileEntry{Name: "f", Size: size, ModTime: modTime, Mode: 0o644}}
	}
	dir := listedFile{&fs.FileEntry{Name: "d", Size: 4, ModTime: at, Mode: os.ModeDir | 0o755}}
	for name, tc := range map[string]struct {
		local, remote os.FileInfo
		want          bool
	}{
		"both regular with times": {file(4, at), file(4, at.Add(time.Hour)), true},
		"sizes differ":            {file(4, at), file(5, at), false},
		"remote without a time":   {file(4, at), file(4, time.Time{}), false},
		"local missing":           {nil, file(4, at), false},
		"remote missing":          {file(4, at), nil, false},
		"local is a directory":    {dir, file(4, at), false},
	} {
		if _, ok := observation("/p/f", tc.local, tc.remote); ok != tc.want {
			t.Errorf("%s: observation ok = %v, want %v", name, ok, tc.want)
		}
	}
}

// Over FTP the comparison learns size and time from one request per file and
// then needs no data connection for an unchanged file.
func TestLoadOverFTPSkipsTheDownloadOfUnchangedFiles(t *testing.T) {
	local := t.TempDir()
	writeScopeFile(t, filepath.Join(local, "page.txt"), "same\n")
	writeScopeFile(t, filepath.Join(local, "other.txt"), "same too\n")
	server := ftptest.Start(t, 1<<20)
	server.AddFile("/page.txt", "same\n")
	server.AddFile("/other.txt", "same too\n")
	server.SetModTime("/page.txt", time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	cache := t.TempDir()
	load := func() (LoadResult, int) {
		before := server.CommandCount("RETR")
		tracker := progress.NewTracker("Connecting…")
		loaded, err := Load(tracker.Context(), LoadRequest{
			Host: server.Host(t), Config: &config.MergedConfig{ProjectRoot: local}, Local: perfSelection(local),
			IdleTimeout: time.Minute, BaselineDir: cache,
		}, tracker)
		if err != nil {
			t.Fatalf("load: %v", err)
		}
		_ = loaded.Conn.Close()
		_ = loaded.Root.Close()
		return loaded, server.CommandCount("RETR") - before
	}

	if first, downloads := load(); len(first.Sessions) != 0 || downloads != 2 {
		t.Fatalf("first comparison: %d sessions, %d downloads", len(first.Sessions), downloads)
	}
	if second, downloads := load(); len(second.Sessions) != 0 || downloads != 0 || second.Scope.Remembered != 2 {
		t.Fatalf("second comparison: %d sessions, %d downloads, scope %+v", len(second.Sessions), downloads, second.Scope)
	}

	server.AddFile("/page.txt", "SAME\n")
	server.SetModTime("/page.txt", time.Date(2026, 6, 7, 8, 9, 10, 0, time.UTC))
	if third, downloads := load(); len(third.Sessions) != 1 || downloads != 1 {
		t.Fatalf("after a remote change: %d sessions, %d downloads", len(third.Sessions), downloads)
	}
}
