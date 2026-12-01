package diffview

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/ftptest"
	"github.com/WariKoda/drift/internal/remote"
	tea "github.com/charmbracelet/bubbletea"
)

func releaseTestModel(t *testing.T) (Model, remote.Client) {
	t.Helper()
	server := ftptest.Start(t, 1)
	conn := connectDiffTestHost(t, server.Host(t))
	root, err := fs.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	return New(nil, server.Host(t), conn, root, 80, 24), conn
}

func isClosed(conn remote.Client) bool {
	select {
	case <-conn.Done():
		return true
	default:
		return false
	}
}

// A reload after a sync replaces the model. Its connection is healthy and
// idle, so the next comparison takes it over instead of logging in again.
func TestReleaseKeepsAHealthyIdleConnectionOpen(t *testing.T) {
	model, conn := releaseTestModel(t)

	kept, cmd := model.Release()
	if kept != conn {
		t.Fatalf("Release returned %v, want the model's connection", kept)
	}
	if model.Connection() != nil || model.root != nil || !model.closed {
		t.Fatal("Release left the model attached to its resources")
	}
	cmd()
	if isClosed(conn) {
		t.Fatal("Release closed the connection it handed over")
	}
	if _, err := kept.ReadDir("/"); err != nil {
		t.Fatalf("handed-over connection is unusable: %v", err)
	}
	if again, _ := model.Release(); again != nil {
		t.Fatal("a released model handed out a connection again")
	}
}

// A running command may block on the connection until it is closed. Such a
// connection is not handed over.
func TestReleaseClosesAConnectionACommandStillUses(t *testing.T) {
	model, conn := releaseTestModel(t)
	started, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(release) })
	defer unblock()
	running := model.trackCommand(func() tea.Msg {
		close(started)
		<-release
		return nil
	})
	go func() { running(); close(finished) }()
	<-started

	kept, cmd := model.Release()
	if kept != nil {
		t.Fatal("Release handed over a connection that a command still uses")
	}
	done := make(chan struct{})
	go func() { cmd(); close(done) }()
	select {
	case <-conn.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("Release did not close the busy connection")
	}
	unblock()
	<-finished
	<-done
}

func TestReleaseClosesAFailedOrBusyConnection(t *testing.T) {
	for name, prepare := range map[string]func(*Model, remote.Client){
		"connection lost":   func(m *Model, conn remote.Client) { m.ConnectionLost(conn, errors.New("lost")) },
		"operation running": func(m *Model, _ remote.Client) { m.beginActivity("Uploading file…", 0) },
	} {
		t.Run(name, func(t *testing.T) {
			model, conn := releaseTestModel(t)
			prepare(&model, conn)

			kept, cmd := model.Release()
			if kept != nil {
				t.Fatal("Release handed over the connection")
			}
			cmd()
			if !isClosed(conn) {
				t.Fatal("Release left the connection open without handing it over")
			}
		})
	}
}
