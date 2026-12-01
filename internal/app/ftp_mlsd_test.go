package app

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/config"
	"github.com/WariKoda/drift/internal/ftptest"
	"github.com/WariKoda/drift/internal/progress"
)

// With MLSD the listings of the walk carry what MLST reports for a single
// path. The comparison then asks the server about a file only when the
// listings cannot answer, and with the baseline an unchanged file costs no
// request of its own.
func TestLoadOverFTPWithMLSDTakesMetadataFromTheListings(t *testing.T) {
	local := t.TempDir()
	writeScopeFile(t, filepath.Join(local, "src", "same.txt"), "same\n")
	writeScopeFile(t, filepath.Join(local, "src", "changed.txt"), "local version\n")
	writeScopeFile(t, filepath.Join(local, "src", "local-only.txt"), "local\n")
	server := ftptest.Start(t, 1<<20)
	server.EnableMLSD()
	server.AddFile("/src/same.txt", "same\n")
	server.AddFile("/src/changed.txt", "remote\n")
	server.AddFile("/src/remote-only.txt", "remote\n")
	changedAt := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	server.SetModTime("/src/changed.txt", changedAt)
	cache := t.TempDir()
	counts := func() map[string]int {
		got := map[string]int{}
		for _, command := range []string{"MLSD", "LIST", "MLST", "SIZE", "MDTM", "RETR"} {
			got[command] = server.CommandCount(command)
		}
		return got
	}
	load := func() (LoadResult, map[string]int) {
		before := counts()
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
		sent := counts()
		for command := range sent {
			sent[command] -= before[command]
		}
		return loaded, sent
	}

	first, sent := load()
	sessions := sessionsByName(t, local, first.Sessions)
	if len(sessions) != 3 {
		t.Fatalf("sessions = %v, want the changed, the local-only and the remote-only file", sessions)
	}
	changed := sessions["src/changed.txt"].Result
	if changed.SizeRemote != int64(len("remote\n")) || !changed.ModRemote.Equal(changedAt) {
		t.Errorf("changed.txt: %d bytes, %s; want size and time from the listing", changed.SizeRemote, changed.ModRemote)
	}
	if !sessions["src/local-only.txt"].Result.LocalOnly || !sessions["src/remote-only.txt"].Result.RemoteOnly {
		t.Errorf("one-sided files: %+v, %+v", sessions["src/local-only.txt"].Result, sessions["src/remote-only.txt"].Result)
	}
	// The walk lists the root and src. An FTP listing may hide files, so the
	// missing local-only file is still confirmed with the server: MLST and
	// SIZE refuse it. That, with the walk's listing of src that does not
	// name it, settles it without a further listing. No other file is
	// asked about, and the three files on the server are read.
	if sent["MLSD"] != 2 || sent["LIST"] != 0 || sent["MLST"] != 1 || sent["SIZE"] != 1 || sent["MDTM"] != 0 || sent["RETR"] != 3 {
		t.Errorf("first comparison sent %v", sent)
	}

	second, sent := load()
	if len(second.Sessions) != 3 || second.Scope.Remembered != 1 {
		t.Fatalf("second comparison: %d sessions, %d remembered", len(second.Sessions), second.Scope.Remembered)
	}
	// same.txt is not read again.
	if sent["RETR"] != 2 || sent["MLST"] != 1 {
		t.Errorf("second comparison sent %v", sent)
	}
}
