package app

import (
	"net"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/config"
	"github.com/WariKoda/drift/internal/ftptest"
	"github.com/WariKoda/drift/internal/progress"
)

// A remote file that arrives shorter than the server says it is must not show
// up as a difference: a sync would then act on a file that never was like that.
func TestLoadReportsARemoteFileCutShortAsAnError(t *testing.T) {
	small := strings.Repeat("same line\n", 50)
	large := strings.Repeat("0123456789abcdef", 3<<16) // 3 MiB, compared by hash
	local := t.TempDir()
	writeScopeFile(t, filepath.Join(local, "small.txt"), small)
	writeScopeFile(t, filepath.Join(local, "large.bin"), large)
	writeScopeFile(t, filepath.Join(local, "gone-locally.txt"), "")
	server := ftptest.Start(t, 1<<20)
	server.AddFile("/small.txt", small)
	server.AddFile("/large.bin", large)
	server.AddFile("/remote-only.txt", small)
	server.SetSendData(func(data net.Conn, sent string) error {
		_, err := data.Write([]byte(sent[:len(sent)/2]))
		return err
	})

	tracker := progress.NewTracker("Connecting…")
	loaded, err := Load(tracker.Context(), LoadRequest{
		Host: server.Host(t), Config: &config.MergedConfig{ProjectRoot: local}, Local: perfSelection(local),
		IdleTimeout: time.Minute, BaselineDir: t.TempDir(),
	}, tracker)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	t.Cleanup(func() {
		_ = loaded.Conn.Close()
		_ = loaded.Root.Close()
	})

	failed := map[string]bool{}
	for _, session := range loaded.Sessions {
		name := filepath.Base(session.RemotePath)
		if session.Err == nil {
			if name != "gone-locally.txt" {
				t.Errorf("%s: reported as %+v, want an error", name, session.Result)
			}
			continue
		}
		if !strings.Contains(session.Err.Error(), "the server reports") {
			t.Errorf("%s: %v", name, session.Err)
		}
		failed[name] = true
	}
	for _, name := range []string{"small.txt", "large.bin", "remote-only.txt"} {
		if !failed[name] {
			t.Errorf("%s: a shortened read went unnoticed", name)
		}
	}
	// Nothing that failed is remembered as equal.
	if loaded.Scope.Remembered != 0 {
		t.Errorf("scope = %+v", loaded.Scope)
	}
}
