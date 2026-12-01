package app

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/config"
	"github.com/WariKoda/drift/internal/diff"
	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/ftptest"
	"github.com/WariKoda/drift/internal/progress"
	"github.com/WariKoda/drift/internal/sshtest"
	syncpolicy "github.com/WariKoda/drift/internal/sync"
	"github.com/WariKoda/drift/internal/tlstrust"
)

// scanProject creates a local Git repository and a remote directory served
// over SFTP from the given files, keyed by slash-separated relative path.
func scanProject(t *testing.T, local, remote map[string]string) (string, string, *sshtest.Server, *tlstrust.Manager) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	localDir, remoteDir := t.TempDir(), t.TempDir()
	for relative, content := range local {
		writeScopeFile(t, filepath.Join(localDir, filepath.FromSlash(relative)), content)
	}
	for relative, content := range remote {
		writeScopeFile(t, filepath.Join(remoteDir, filepath.FromSlash(relative)), content)
	}
	if output, err := exec.Command("git", "init", "--quiet", localDir).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	server := sshtest.Start(t, remoteDir)
	trust := tlstrust.NewManager()
	trust.HostKeys().Trust(server.Challenge())
	return localDir, remoteDir, server, trust
}

func scanLoad(t *testing.T, host config.Host, local string, trust *tlstrust.Manager, includeIgnored bool) LoadResult {
	t.Helper()
	tracker := progress.NewTracker("Connecting…")
	loaded, err := Load(tracker.Context(), LoadRequest{
		Host:        host,
		Config:      &config.MergedConfig{ProjectRoot: local},
		Local:       perfSelection(local),
		Options:     syncpolicy.ScopeOptions{IncludeIgnored: includeIgnored},
		Trust:       trust,
		IdleTimeout: time.Minute,
	}, tracker)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	t.Cleanup(func() {
		_ = loaded.Conn.Close()
		_ = loaded.Root.Close()
	})
	return loaded
}

func sessionsByName(t *testing.T, local string, sessions []diff.Session) map[string]diff.Session {
	t.Helper()
	byName := map[string]diff.Session{}
	for _, session := range sessions {
		if session.Err != nil {
			t.Fatalf("session %s: %v", session.LocalPath, session.Err)
		}
		relative, err := filepath.Rel(local, session.LocalPath)
		if err != nil {
			t.Fatal(err)
		}
		byName[filepath.ToSlash(relative)] = session
	}
	return byName
}

// An ignored directory on the server used to be listed in full, only to have
// every file in it dropped afterwards. Server-side caches and dependency
// directories made that most of a scan.
func TestLoadDoesNotListIgnoredRemoteDirectories(t *testing.T) {
	local, _, server, trust := scanProject(t,
		map[string]string{".gitignore": "cache/\n.gitignore\n", "src/a.txt": "same"},
		map[string]string{
			"src/a.txt":            "same",
			"cache/one/x.txt":      "x",
			"cache/two/deep/y.txt": "y",
			"node_modules/p/z.txt": "z",
		})

	filtered := scanLoad(t, server.Host(), local, trust, false)
	if len(filtered.Sessions) != 0 {
		t.Fatalf("sessions = %+v, want none", filtered.Sessions)
	}
	// Skipped: cache as ignored, the local .git and the remote node_modules as
	// hard exclusions, and the ignored file .gitignore.
	if filtered.Scope.IgnoredDirsSkipped != 1 || filtered.Scope.HardExcludedSkipped != 2 || filtered.Scope.IgnoredFilesSkipped != 1 {
		t.Fatalf("scope = %+v", filtered.Scope)
	}
	// The root and src. Nothing below cache or node_modules.
	if listings := server.Requests()["OPENDIR"]; listings != 2 {
		t.Fatalf("server listed %d directories, want 2", listings)
	}

	server.ResetRequests()
	included := scanLoad(t, server.Host(), local, trust, true)
	sessions := sessionsByName(t, local, included.Sessions)
	for _, name := range []string{"cache/one/x.txt", "cache/two/deep/y.txt"} {
		if session, ok := sessions[name]; !ok || !session.Result.RemoteOnly {
			t.Errorf("%s: session %+v, want a remote-only file once ignored paths are included", name, session.Result)
		}
	}
	if _, ok := sessions["node_modules/p/z.txt"]; ok {
		t.Error("including ignored paths reached a hard-excluded directory")
	}
	// The root, src, cache, cache/one, cache/two and cache/two/deep.
	if listings := server.Requests()["OPENDIR"]; listings != 6 {
		t.Fatalf("server listed %d directories with ignored paths included, want 6", listings)
	}
}

// The listings of the walk already say which files exist and how large and
// how old they are. The comparison used to ask again for every file.
func TestLoadTakesRemoteMetadataFromTheWalk(t *testing.T) {
	local, remoteDir, server, trust := scanProject(t,
		map[string]string{
			"same.txt":         "same",
			"changed.txt":      "local version\n",
			"local-only.txt":   "local",
			"new/dir/only.txt": "local",
		},
		map[string]string{
			"same.txt":        "same",
			"changed.txt":     "remote\n",
			"remote-only.txt": "remote",
		})
	changedAt := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(remoteDir, "changed.txt"), changedAt, changedAt); err != nil {
		t.Fatal(err)
	}

	loaded := scanLoad(t, server.Host(), local, trust, false)
	sessions := sessionsByName(t, local, loaded.Sessions)
	if len(sessions) != 4 {
		t.Fatalf("sessions = %v, want the four files that differ", sessions)
	}
	changed := sessions["changed.txt"].Result
	if changed.LocalOnly || changed.RemoteOnly || changed.SizeRemote != int64(len("remote\n")) || !changed.ModRemote.Equal(changedAt) {
		t.Errorf("changed.txt: %+v, want size and time of the remote file", changed)
	}
	for _, name := range []string{"local-only.txt", "new/dir/only.txt"} {
		if result := sessions[name].Result; result == nil || !result.LocalOnly {
			t.Errorf("%s: %+v, want a local-only file", name, result)
		}
	}
	if result := sessions["remote-only.txt"].Result; result == nil || !result.RemoteOnly {
		t.Errorf("remote-only.txt: %+v, want a remote-only file", result)
	}
	if requests := server.Requests(); requests["STAT"] != 0 {
		t.Errorf("comparison sent %d STAT requests; the walk had listed every directory: %v", requests["STAT"], requests)
	}
}

// An FTP listing without MLSD gives times to the minute and may hide files.
// The comparison keeps asking such a server about every file.
func TestLoadStillAsksAnFTPServerWithoutMLSD(t *testing.T) {
	local := t.TempDir()
	writeScopeFile(t, filepath.Join(local, "page.txt"), "local\n")
	writeScopeFile(t, filepath.Join(local, ".htaccess"), "local\n")
	server := ftptest.Start(t, 1<<20)
	server.AddFile("/page.txt", "remote\n")
	server.AddFile("/.htaccess", "remote\n")

	loaded := scanLoad(t, server.Host(t), local, nil, false)
	if len(loaded.Sessions) != 2 {
		t.Fatalf("sessions = %+v, want both changed files", loaded.Sessions)
	}
	if asked := server.CommandCount("SIZE"); asked < 2 {
		t.Fatalf("server received %d SIZE commands, want one per compared file", asked)
	}
}

func TestRemoteScanHint(t *testing.T) {
	known := listedFile{&fs.FileEntry{Name: "a.txt", Size: 3}}
	scan := &remoteScan{
		known: map[string]os.FileInfo{"/site/a.txt": known},
		listed: map[string]map[string]struct{}{
			"/site":     {"a.txt": {}, "link": {}, "src": {}, "cache": {}},
			"/site/src": {"b.txt": {}},
		},
	}
	for _, tc := range []struct {
		path        string
		wantInfo    bool
		wantMissing bool
	}{
		{"/site/a.txt", true, false},             // listed as a regular file
		{"/site/link", false, false},             // named, but not a regular file: ask the server
		{"/site/gone.txt", false, true},          // its directory was listed without it
		{"/site/src/gone.txt", false, true},      // the same one level down
		{"/site/new/deep/gone.txt", false, true}, // /site names no "new"
		{"/site/cache/x.txt", false, false},      // cache exists but was not listed
		{"/elsewhere/x.txt", false, false},       // nothing above it was listed
	} {
		info, missing := scan.hint(tc.path)
		if (info != nil) != tc.wantInfo || missing != tc.wantMissing {
			t.Errorf("hint(%s) = %v, %v; want info %v, missing %v", tc.path, info, missing, tc.wantInfo, tc.wantMissing)
		}
	}
}
