package app

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/config"
	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/ftptest"
	"github.com/WariKoda/drift/internal/log"
	"github.com/WariKoda/drift/internal/progress"
	"github.com/WariKoda/drift/internal/remote"
)

// TestLoadDiffItemsUsesSingleFTPSession covers a server that permits only one
// session per user: connecting and browsing succeed, so the diff has to run on
// the connection that is already open instead of failing every file with a
// worker connect error.
func TestLoadDiffItemsUsesSingleFTPSession(t *testing.T) {
	localDir := t.TempDir()
	server := ftptest.Start(t, 1)
	items := make([]diffLoadItem, 6)
	for i := range items {
		localPath := filepath.Join(localDir, fmt.Sprintf("file%d.txt", i))
		if err := os.WriteFile(localPath, []byte("local\n"), 0o644); err != nil {
			t.Fatalf("write local file: %v", err)
		}
		remotePath := fmt.Sprintf("/file%d.txt", i)
		server.AddFile(remotePath, "remote\n")
		items[i] = diffLoadItem{LocalPath: localPath, RemotePath: remotePath, Compare: true}
	}

	host := server.Host(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	conn, err := remote.Connect(ctx, host, nil, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer conn.Close()

	root, err := fs.OpenRoot(localDir)
	if err != nil {
		t.Fatalf("open project root: %v", err)
	}
	defer root.Close()

	sessions, err := loadDiffItems(context.Background(), root, host, conn, items, progress.NewTracker("Connecting…"), nil, false)
	if err != nil {
		t.Fatalf("load diff items: %v", err)
	}

	if len(sessions) != len(items) {
		t.Fatalf("sessions = %d, want %d", len(sessions), len(items))
	}
	for _, session := range sessions {
		if session.Err != nil {
			t.Fatalf("session %s: %v", session.RemotePath, session.Err)
		}
		if session.Result == nil || !session.Result.HasDiff() {
			t.Fatalf("session %s did not report the content difference", session.RemotePath)
		}
	}
	// The comparison still tries for a further connection. Workers that
	// start together may each try once; after a refusal nobody tries again.
	if rejected := server.RejectedSessions(); rejected < 1 || rejected > maxFTPDiffLoadWorkers-1 {
		t.Fatalf("rejected sessions = %d, want between 1 and %d", rejected, maxFTPDiffLoadWorkers-1)
	}
}

func TestLoadLogsScanErrorSessions(t *testing.T) {
	logPath := filepath.Join(t.TempDir(), "drift.log")
	logFile, err := log.Init(log.Options{Path: logPath})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := logFile.Close(); err != nil {
			t.Errorf("close log: %v", err)
		}
	})

	localDir := t.TempDir()
	localPath := filepath.Join(localDir, "missing local.txt")
	remotePath := "/denied remote.txt"
	server := ftptest.Start(t, 1)
	server.AddFile(remotePath, "payload")
	server.SetDenyCommand(func(_, argument string) bool { return argument == remotePath })
	host := server.Host(t)
	host.Auth.Password = "scan-log-password-must-stay-private"
	conn := connectTestHost(t, host)
	localSelection := fs.NewSelectionState()
	localSelection.Marked[localPath] = struct{}{}
	remoteSelection := fs.NewSelectionState()
	remoteSelection.Marked[remotePath] = struct{}{}
	tracker := progress.NewTracker("Scanning…")
	loaded, err := Load(tracker.Context(), LoadRequest{
		Host: host, Config: &config.MergedConfig{ProjectRoot: localDir},
		Local: localSelection, Remote: remoteSelection, Conn: conn,
	}, tracker)
	if err != nil {
		t.Fatalf("load scan failures: %v", err)
	}
	defer loaded.Root.Close()
	if len(loaded.Sessions) != 2 {
		t.Fatalf("sessions = %+v, want local and remote scan errors", loaded.Sessions)
	}
	for _, session := range loaded.Sessions {
		if session.Err == nil || !session.Loaded || session.Result != nil {
			t.Fatalf("scan error was not preserved as a loaded error session: %+v", session)
		}
		if session.RemotePath == "" && !errors.Is(session.Err, os.ErrNotExist) {
			t.Fatalf("local missing classification lost: %v", session.Err)
		}
		if session.RemotePath != "" && errors.Is(session.Err, os.ErrNotExist) {
			t.Fatalf("remote permission failure classified as missing: %v", session.Err)
		}
	}

	data, err := os.ReadFile(logPath)
	if err != nil {
		t.Fatal(err)
	}
	output := string(data)
	if got := strings.Count(output, `msg="diff scan failed"`); got != len(loaded.Sessions) {
		t.Fatalf("scan log entries = %d, want %d:\n%s", got, len(loaded.Sessions), output)
	}
	for _, session := range loaded.Sessions {
		for _, field := range []string{
			"local=" + strconv.Quote(session.LocalPath),
			"remote=" + strconv.Quote(session.RemotePath),
			"err=" + strconv.Quote(session.Err.Error()),
		} {
			if !strings.Contains(output, field) {
				t.Errorf("scan log lacks %s:\n%s", field, output)
			}
		}
	}
	if strings.Contains(output, host.Auth.Password) {
		t.Fatal("scan log includes host credentials")
	}
}

func TestEmptyComparisonKeepsTerminalFailure(t *testing.T) {
	server := ftptest.Start(t, 1)
	server.SetDropCommand(func(command, _ string) bool { return command == "NOOP" })
	host := server.Host(t)
	interval := 1
	host.KeepAliveInterval = &interval
	conn := connectTestHost(t, host)
	terminal := waitTestFailure(t, conn)
	root, err := fs.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if _, err := loadDiffItems(context.Background(), root, host, conn, nil, progress.NewTracker("Connecting…"), nil, false); !errors.Is(err, terminal) {
		t.Fatalf("empty comparison lost terminal failure: %v", err)
	}
}
