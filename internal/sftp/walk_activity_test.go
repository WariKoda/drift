package sftp

import (
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func TestWalkActivityIncludesEmptyDirectoriesAndCanStop(t *testing.T) {
	server := newLocalSSHServer(t, false)
	for _, dir := range []string{"a/b", "c"} {
		if err := os.MkdirAll(filepath.Join(server.root, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	client := connectLocal(t, server, 0, time.Second)
	// Listings of one level run at once, so activity is called concurrently.
	var visits atomic.Int32
	files := 0
	if err := walkFilesWithActivity(client, server.root, func(string) error { files++; return nil }, func() error { visits.Add(1); return nil }); err != nil {
		t.Fatal(err)
	}
	// The check of the root and one listing each for it and the three
	// directories below it.
	if files != 0 || visits.Load() != 5 {
		t.Fatalf("reported activity %d times, %d files; want 5 and none", visits.Load(), files)
	}
	stopped := errors.New("stop walk")
	if err := walkFilesWithActivity(client, server.root, func(string) error { t.Fatal("file callback after stop"); return nil }, func() error { return stopped }); !errors.Is(err, stopped) {
		t.Fatalf("walk: %v", err)
	}
}
