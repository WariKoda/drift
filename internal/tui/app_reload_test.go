package tui

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/config"
	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/ftptest"
	"github.com/WariKoda/drift/internal/progress"
	"github.com/WariKoda/drift/internal/tui/diffview"
	tea "github.com/charmbracelet/bubbletea"
)

var cmdType = reflect.TypeOf(tea.Cmd(nil))

// pumpUntil runs cmd and everything that follows from it, batches and
// sequences included, until done reports true.
func pumpUntil(t *testing.T, app App, cmd tea.Cmd, done func(App) bool) App {
	t.Helper()
	queue := []tea.Cmd{cmd}
	deadline := time.Now().Add(10 * time.Second)
	for len(queue) > 0 && !done(app) {
		if time.Now().After(deadline) {
			t.Fatal("commands kept coming")
		}
		next := queue[0]
		queue = queue[1:]
		if next == nil {
			continue
		}
		msg := next()
		if msg == nil {
			continue
		}
		// tea.Sequence returns an unexported slice of commands.
		if value := reflect.ValueOf(msg); value.Kind() == reflect.Slice && value.Type().Elem() == cmdType {
			for i := range value.Len() {
				queue = append(queue, value.Index(i).Interface().(tea.Cmd))
			}
			continue
		}
		model, following := app.Update(msg)
		app = model.(App)
		queue = append(queue, following)
	}
	if !done(app) {
		t.Fatal("commands ran out before the expected state was reached")
	}
	return app
}

// reloadTestApp returns an app showing the diff of one changed file. App is a
// value, so the caller closes the copy it ends up with.
func reloadTestApp(t *testing.T) App {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	project := t.TempDir()
	if err := os.WriteFile(filepath.Join(project, "page.txt"), []byte("local\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	server := ftptest.Start(t, 1<<20)
	server.AddFile("/page.txt", "remote\n")
	host := server.Host(t)

	app, err := New(project, &config.MergedConfig{ProjectRoot: project}, nil, nil, ScreenBrowser, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	app.state.Selection = fs.NewSelectionState()
	app.state.Selection.Marked[project] = struct{}{}

	tracker := progress.NewTracker("Connecting…")
	load := diffview.LoadCmd(app.beginDiffRequest(), app.loadRequest(host, nil, nil), tracker)
	return pumpUntil(t, app, load, func(a App) bool { return a.state.Screen == ScreenDiffView })
}

func reload(t *testing.T, app App) App {
	t.Helper()
	model, cmd := app.Update(diffview.MsgScopeReloadRequested{})
	app = model.(App)
	if app.state.Screen != ScreenBrowser {
		t.Fatalf("screen = %v, want browser while the reload runs", app.state.Screen)
	}
	return pumpUntil(t, app, cmd, func(a App) bool { return a.state.Screen == ScreenDiffView })
}

// Every completed sync rebuilds the comparison. It used to close the
// connection first and log in again.
func TestScopeReloadKeepsTheOpenConnection(t *testing.T) {
	app := reloadTestApp(t)
	t.Cleanup(func() { app.Close() })
	first := app.diffView.Connection()
	if first == nil {
		t.Fatal("diff view has no connection")
	}

	app = reload(t, app)
	if app.diffView.Connection() != first {
		t.Fatal("reload replaced a healthy connection")
	}
	select {
	case <-first.Done():
		t.Fatal("reload closed the connection it kept")
	default:
	}
	if app.globalError != "" {
		t.Fatalf("reload reported %q", app.globalError)
	}
}

// After a connection loss the reload is the way back: it must connect again
// rather than fail on the dead connection.
func TestScopeReloadReplacesALostConnection(t *testing.T) {
	app := reloadTestApp(t)
	t.Cleanup(func() { app.Close() })
	first := app.diffView.Connection()
	if !app.diffView.ConnectionLost(first, errors.New("lost")) {
		t.Fatal("diff view ignored the connection loss")
	}

	app = reload(t, app)
	second := app.diffView.Connection()
	if second == nil || second == first {
		t.Fatal("reload reused the lost connection")
	}
	select {
	case <-first.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("reload left the lost connection open")
	}
}

// Verification belongs to the comparison that asks for it. The baseline
// directory comes from the program start and reaches every comparison.
func TestScopeReloadVerifiesOnlyWhenAsked(t *testing.T) {
	app := reloadTestApp(t)
	t.Cleanup(func() { app.Close() })
	cache := t.TempDir()
	app.SetBaselineDir(cache)
	host := *app.state.SelectedHost
	if request := app.loadRequest(host, nil, nil); request.BaselineDir != cache || request.Options.Verify {
		t.Fatalf("load request = %+v", request)
	}

	model, _ := app.Update(diffview.MsgScopeReloadRequested{Verify: true})
	verifying := model.(App)
	if request := verifying.loadRequest(host, nil, nil); !request.Options.Verify {
		t.Fatal("the requested verification did not reach the comparison")
	}
	// The comparison has finished and the diff view is back; a sync follows.
	verifying.state.Screen = ScreenDiffView
	model, _ = verifying.Update(diffview.MsgScopeReloadRequested{})
	if request := model.(App).loadRequest(host, nil, nil); request.Options.Verify {
		t.Fatal("verification carried over to the next comparison")
	}
}
