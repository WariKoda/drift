package app

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/config"
	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/ftptest"
	"github.com/WariKoda/drift/internal/progress"
	"github.com/WariKoda/drift/internal/sshtest"
	"github.com/WariKoda/drift/internal/tlstrust"
)

// perfTree describes a project that is identical on both sides: dirs
// directories below the root, each holding filesPerDir text files of fileSize
// bytes.
type perfTree struct {
	dirs        int
	filesPerDir int
	fileSize    int
}

func (tree perfTree) files() int { return tree.dirs * tree.filesPerDir }

// each calls fn with the slash-separated relative path and content of every file.
func (tree perfTree) each(fn func(relative, content string)) {
	line := strings.Repeat("x", 63) + "\n"
	for dir := range tree.dirs {
		for file := range tree.filesPerDir {
			relative := fmt.Sprintf("d%03d/f%03d.txt", dir, file)
			header := relative + "\n"
			body := strings.Repeat(line, max(0, tree.fileSize-len(header))/len(line)+1)
			fn(relative, (header + body)[:max(tree.fileSize, len(header))])
		}
	}
}

// writeTo creates the tree below root. Every file gets modTime, so the two
// sides of a comparison can be given different times on purpose: equal content
// with different times is what a project looks like after a deployment.
func (tree perfTree) writeTo(tb testing.TB, root string, modTime time.Time) {
	tb.Helper()
	tree.each(func(relative, content string) {
		path := filepath.Join(root, filepath.FromSlash(relative))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			tb.Fatal(err)
		}
		if err := os.Chtimes(path, modTime, modTime); err != nil {
			tb.Fatal(err)
		}
	})
}

// perfProject creates the local side as a Git repository, which is how the
// classifier meets most projects.
func perfProject(tb testing.TB, tree perfTree) string {
	tb.Helper()
	root := tb.TempDir()
	tree.writeTo(tb, root, time.Now().Add(-time.Hour))
	cmd := exec.Command("git", "init", "--quiet", root)
	if output, err := cmd.CombinedOutput(); err != nil {
		tb.Fatalf("git init: %v: %s", err, output)
	}
	return root
}

func perfSelection(root string) *fs.SelectionState {
	selection := fs.NewSelectionState()
	selection.Marked[root] = struct{}{}
	return selection
}

// perfLoad compares the whole project and returns the sessions that differ.
// It connects itself, so the cost of a load after a sync is included.
func perfLoad(tb testing.TB, host config.Host, local string, trust *tlstrust.Manager) int {
	tb.Helper()
	tracker := progress.NewTracker("Connecting…")
	loaded, err := Load(tracker.Context(), LoadRequest{
		Host:        host,
		Config:      &config.MergedConfig{ProjectRoot: local},
		Local:       perfSelection(local),
		Trust:       trust,
		IdleTimeout: time.Minute,
	}, tracker)
	if err != nil {
		tb.Fatalf("load: %v", err)
	}
	sessions := len(loaded.Sessions)
	if err := loaded.Conn.Close(); err != nil {
		tb.Fatalf("close connection: %v", err)
	}
	if err := loaded.Root.Close(); err != nil {
		tb.Fatalf("close root: %v", err)
	}
	return sessions
}

func perfSFTP(tb testing.TB, tree perfTree) (server *sshtest.Server, local string, trust *tlstrust.Manager) {
	tb.Helper()
	tb.Setenv("HOME", tb.TempDir())
	remote := tb.TempDir()
	tree.writeTo(tb, remote, time.Now().Add(-2*time.Hour))
	server = sshtest.Start(tb, remote)
	trust = tlstrust.NewManager()
	trust.HostKeys().Trust(server.Challenge())
	return server, perfProject(tb, tree), trust
}

func perfFTP(tb testing.TB, tree perfTree) (server *ftptest.Server, local string) {
	tb.Helper()
	// The test server counts every login against its limit for its whole life.
	server = ftptest.Start(tb, 1<<20)
	tree.each(func(relative, content string) { server.AddFile("/"+relative, content) })
	return server, perfProject(tb, tree)
}

func sumRequests(counts map[string]int) int {
	total := 0
	for _, count := range counts {
		total += count
	}
	return total
}

// TestLoadSFTPRequestBudget pins how many SFTP requests a comparison of an
// unchanged project sends. On a slow link every request that waits for its
// answer costs one round trip, so these counts are the load time. The limits
// are today's cost; lower them with every improvement.
func TestLoadSFTPRequestBudget(t *testing.T) {
	tree := perfTree{dirs: 5, filesPerDir: 4, fileSize: 10 * 1024}
	server, local, trust := perfSFTP(t, tree)

	if sessions := perfLoad(t, server.Host(), local, trust); sessions != 0 {
		t.Fatalf("identical trees produced %d sessions", sessions)
	}
	got := server.Requests()
	t.Logf("requests for %d files in %d directories: %v", tree.files(), tree.dirs+1, got)

	files, listed := tree.files(), tree.dirs+1 // the root is listed too
	for name, limit := range map[string]int{
		"OPENDIR": listed,
		"READDIR": 2 * listed,
		// One per file from diff.Compare; the listings already carried the data.
		"STAT": files,
		"OPEN": files,
		// The read that returns the file and the read that reports its end.
		"READ": 2 * files,
	} {
		if got[name] > limit {
			t.Errorf("%s: %d requests, budget %d", name, got[name], limit)
		}
	}
}

// BenchmarkLoad measures a full comparison of an unchanged project, the work
// drift repeats after every sync: many small files, where round trips decide,
// and one large file, where throughput does. Latency is one round trip per
// request and answer. Run it with -benchtime=1x; the slow cases take many
// seconds each.
//
//	go test ./internal/app -run '^$' -bench BenchmarkLoad -benchtime=1x
func BenchmarkLoad(b *testing.B) {
	for _, shape := range []struct {
		name string
		tree perfTree
	}{
		{"small=400x8KiB", perfTree{dirs: 40, filesPerDir: 10, fileSize: 8 * 1024}},
		{"large=1x16MiB", perfTree{dirs: 1, filesPerDir: 1, fileSize: 16 << 20}},
	} {
		for _, latency := range []time.Duration{0, 20 * time.Millisecond} {
			b.Run(fmt.Sprintf("sftp/%s/rtt=%s", shape.name, latency), func(b *testing.B) {
				server, local, trust := perfSFTP(b, shape.tree)
				server.SetLatency(latency)
				b.ResetTimer()
				for b.Loop() {
					if sessions := perfLoad(b, server.Host(), local, trust); sessions != 0 {
						b.Fatalf("identical trees produced %d sessions", sessions)
					}
				}
				b.ReportMetric(float64(sumRequests(server.Requests()))/float64(b.N), "requests/op")
			})
			b.Run(fmt.Sprintf("ftp/%s/rtt=%s", shape.name, latency), func(b *testing.B) {
				server, local := perfFTP(b, shape.tree)
				server.SetLatency(latency)
				b.ResetTimer()
				for b.Loop() {
					if sessions := perfLoad(b, server.Host(b), local, nil); sessions != 0 {
						b.Fatalf("identical trees produced %d sessions", sessions)
					}
				}
				b.ReportMetric(float64(server.AcceptedSessions())/float64(b.N), "logins/op")
				b.ReportMetric(float64(server.CommandCount("LIST")+server.CommandCount("RETR"))/float64(b.N), "transfers/op")
			})
		}
	}
}
