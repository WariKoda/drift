package app

import (
	"context"
	"errors"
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
	"github.com/WariKoda/drift/internal/remote"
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

// perfFTP serves the tree over FTP, or over FTPS with a certificate the
// returned trust manager accepts for the session. The server offers MLSD, as
// most servers in use do.
func perfFTP(tb testing.TB, tree perfTree, secure bool) (server *ftptest.Server, local string, trust *tlstrust.Manager) {
	tb.Helper()
	// The test server counts every login against its limit for its whole life.
	if secure {
		tb.Setenv("XDG_CONFIG_HOME", tb.TempDir()) // persistent trust lives in the config dir
		server = ftptest.StartTLS(tb, 1<<20)
	} else {
		server = ftptest.Start(tb, 1<<20)
	}
	server.EnableMLSD()
	tree.each(func(relative, content string) { server.AddFile("/"+relative, content) })
	if secure {
		trust = tlstrust.NewManager()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err := remote.Connect(ctx, server.Host(tb), trust, nil)
		var unknown *tlstrust.VerificationError
		if !errors.As(err, &unknown) {
			tb.Fatalf("connect to an untrusted FTPS server: %v, want a verification error", err)
		}
		trust.TrustSession(unknown.Challenge)
	}
	return server, perfProject(tb, tree), trust
}

// ftpProtocols names the two ways perfFTP serves a tree.
var ftpProtocols = []struct {
	name   string
	secure bool
}{{"ftp", false}, {"ftps", true}}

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
		// The listings say what a Stat of each file would.
		"STAT": 0,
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
			for _, protocol := range ftpProtocols {
				b.Run(fmt.Sprintf("%s/%s/rtt=%s", protocol.name, shape.name, latency), func(b *testing.B) {
					server, local, trust := perfFTP(b, shape.tree, protocol.secure)
					server.SetLatency(latency)
					logins := server.AcceptedSessions()
					b.ResetTimer()
					for b.Loop() {
						if sessions := perfLoad(b, server.Host(b), local, trust); sessions != 0 {
							b.Fatalf("identical trees produced %d sessions", sessions)
						}
					}
					b.ReportMetric(float64(server.AcceptedSessions()-logins)/float64(b.N), "logins/op")
					b.ReportMetric(float64(server.CommandCount("MLSD")+server.CommandCount("RETR"))/float64(b.N), "transfers/op")
				})
			}
		}
	}
}

// countGitCalls puts a wrapper in front of git that records every invocation
// and returns a function reporting how many of them ran subcommand.
func countGitCalls(t *testing.T) func(subcommand string) int {
	t.Helper()
	git, err := exec.LookPath("git")
	if err != nil {
		t.Skip("git is not installed")
	}
	bin := t.TempDir()
	log := filepath.Join(t.TempDir(), "calls")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >>'" + log + "'\nexec '" + git + "' \"$@\"\n"
	if err := os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return func(subcommand string) int {
		data, err := os.ReadFile(log)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		count := 0
		for _, line := range strings.Split(string(data), "\n") {
			if strings.Contains(" "+line+" ", " "+subcommand+" ") {
				count++
			}
		}
		return count
	}
}

// The local walk used to start one Git process per directory. It classifies
// the directories of a level together, so the count follows the depth of the
// tree, not its width.
func TestLoadClassifiesDirectoriesPerLevel(t *testing.T) {
	root := t.TempDir()
	for dir := range 30 {
		for _, relative := range []string{"a.txt", "nested/b.txt", "nested/deep/c.txt"} {
			writeScopeFile(t, filepath.Join(root, fmt.Sprintf("d%02d", dir), relative), "content")
		}
	}
	writeScopeFile(t, filepath.Join(root, ".gitignore"), "d07/\n")
	if output, err := exec.Command("git", "init", "--quiet", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, output)
	}
	gitCalls := countGitCalls(t)

	server := ftptest.Start(t, 1<<20)
	tracker := progress.NewTracker("Connecting…")
	loaded, err := Load(tracker.Context(), LoadRequest{
		Host:        server.Host(t),
		Config:      &config.MergedConfig{ProjectRoot: root},
		Local:       perfSelection(root),
		IdleTimeout: time.Minute,
	}, tracker)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = loaded.Conn.Close()
		_ = loaded.Root.Close()
	})
	// 29 directories with three files each; d07 is ignored, .gitignore is not.
	if loaded.Scope.Pairs != 29*3+1 || loaded.Scope.IgnoredDirsSkipped != 1 {
		t.Fatalf("scope = %+v", loaded.Scope)
	}
	// The selected root, three levels of directories and all files together.
	calls := gitCalls("check-ignore")
	t.Logf("git check-ignore ran %d times", calls)
	if calls > 5 {
		t.Errorf("git check-ignore ran %d times for 90 directories on three levels, budget 5", calls)
	}
}

// A marked remote file is looked at once, to tell a file from a directory.
// The comparison reuses that answer; two further requests used to repeat it.
func TestLoadStatsMarkedRemoteFileOnce(t *testing.T) {
	tree := perfTree{dirs: 1, filesPerDir: 3, fileSize: 1024}
	server, local, trust := perfSFTP(t, tree)
	host := server.Host()
	marked := fs.NewSelectionState()
	tree.each(func(relative, _ string) { marked.Marked[host.RootPath+"/"+relative] = struct{}{} })

	tracker := progress.NewTracker("Connecting…")
	loaded, err := Load(tracker.Context(), LoadRequest{
		Host:        host,
		Config:      &config.MergedConfig{ProjectRoot: local},
		Remote:      marked,
		Trust:       trust,
		IdleTimeout: time.Minute,
	}, tracker)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = loaded.Conn.Close()
		_ = loaded.Root.Close()
	})
	if loaded.Scope.Pairs != tree.files() {
		t.Fatalf("scope = %+v", loaded.Scope)
	}
	if stats := server.Requests()["STAT"]; stats > tree.files() {
		t.Errorf("%d STAT requests for %d marked files, budget %d", stats, tree.files(), tree.files())
	}
}

// BenchmarkReload measures the comparison after a sync of a tiny project,
// where logging in is most of the work: once with a new connection, as the
// reload used to run, and once on the connection the diff view hands over.
//
//	go test ./internal/app -run '^$' -bench BenchmarkReload -benchtime=3x
func BenchmarkReload(b *testing.B) {
	const latency = 20 * time.Millisecond
	tree := perfTree{dirs: 1, filesPerDir: 1, fileSize: 1024}
	load := func(b *testing.B, host config.Host, local string, trust *tlstrust.Manager, conn remote.Client) remote.Client {
		tracker := progress.NewTracker("Connecting…")
		loaded, err := Load(tracker.Context(), LoadRequest{
			Host:        host,
			Config:      &config.MergedConfig{ProjectRoot: local},
			Local:       perfSelection(local),
			Conn:        conn,
			Trust:       trust,
			IdleTimeout: time.Minute,
		}, tracker)
		if err != nil {
			b.Fatalf("load: %v", err)
		}
		if err := loaded.Root.Close(); err != nil {
			b.Fatal(err)
		}
		return loaded.Conn
	}
	reload := func(b *testing.B, host config.Host, local string, trust *tlstrust.Manager, keep bool) {
		// The first comparison connects in either mode and is not measured.
		conn := load(b, host, local, trust, nil)
		b.Cleanup(func() { _ = conn.Close() })
		b.ResetTimer()
		for b.Loop() {
			if !keep {
				if err := conn.Close(); err != nil {
					b.Fatal(err)
				}
				conn = nil
			}
			conn = load(b, host, local, trust, conn)
		}
	}
	for _, mode := range []struct {
		name string
		keep bool
	}{{"new connection", false}, {"kept connection", true}} {
		b.Run("sftp/"+mode.name, func(b *testing.B) {
			server, local, trust := perfSFTP(b, tree)
			server.SetLatency(latency)
			reload(b, server.Host(), local, trust, mode.keep)
		})
		for _, protocol := range ftpProtocols {
			b.Run(protocol.name+"/"+mode.name, func(b *testing.B) {
				server, local, trust := perfFTP(b, tree, protocol.secure)
				server.SetLatency(latency)
				reload(b, server.Host(b), local, trust, mode.keep)
			})
		}
	}
}

// BenchmarkLoadIgnoredRemote measures a project whose server holds a large
// ignored directory, such as a cache or installed dependencies: 200
// directories below var/, which .gitignore names.
//
//	go test ./internal/app -run '^$' -bench BenchmarkLoadIgnoredRemote -benchtime=1x
func BenchmarkLoadIgnoredRemote(b *testing.B) {
	tree := perfTree{dirs: 2, filesPerDir: 10, fileSize: 1024}
	ignored := perfTree{dirs: 200, filesPerDir: 2, fileSize: 64}
	for _, latency := range []time.Duration{0, 20 * time.Millisecond} {
		b.Run(fmt.Sprintf("sftp/rtt=%s", latency), func(b *testing.B) {
			b.Setenv("HOME", b.TempDir())
			remote := b.TempDir()
			tree.writeTo(b, remote, time.Now().Add(-2*time.Hour))
			ignored.writeTo(b, filepath.Join(remote, "var"), time.Now().Add(-2*time.Hour))
			local := perfProject(b, tree)
			if err := os.WriteFile(filepath.Join(local, ".gitignore"), []byte("var/\n.gitignore\n"), 0o644); err != nil {
				b.Fatal(err)
			}
			server := sshtest.Start(b, remote)
			server.SetLatency(latency)
			trust := tlstrust.NewManager()
			trust.HostKeys().Trust(server.Challenge())
			b.ResetTimer()
			for b.Loop() {
				if sessions := perfLoad(b, server.Host(), local, trust); sessions != 0 {
					b.Fatalf("identical trees produced %d sessions", sessions)
				}
			}
			b.ReportMetric(float64(server.Requests()["OPENDIR"])/float64(b.N), "listings/op")
		})
	}
}

// BenchmarkLoadRemembered measures the comparison of an unchanged project
// that an earlier comparison has already found equal: the common case of
// every refresh and of the reload after a sync.
//
//	go test ./internal/app -run '^$' -bench BenchmarkLoadRemembered -benchtime=1x
func BenchmarkLoadRemembered(b *testing.B) {
	tree := perfTree{dirs: 40, filesPerDir: 10, fileSize: 8 * 1024}
	// remembered compares once without measuring, so that every pair is
	// known, and then measures the comparisons that follow.
	remembered := func(b *testing.B, host config.Host, local string, trust *tlstrust.Manager, reset func()) {
		cache := b.TempDir()
		load := func() LoadResult {
			tracker := progress.NewTracker("Connecting…")
			loaded, err := Load(tracker.Context(), LoadRequest{
				Host:        host,
				Config:      &config.MergedConfig{ProjectRoot: local},
				Local:       perfSelection(local),
				Trust:       trust,
				IdleTimeout: time.Minute,
				BaselineDir: cache,
			}, tracker)
			if err != nil {
				b.Fatalf("load: %v", err)
			}
			_ = loaded.Conn.Close()
			_ = loaded.Root.Close()
			return loaded
		}
		load()
		reset()
		b.ResetTimer()
		for b.Loop() {
			if loaded := load(); len(loaded.Sessions) != 0 || loaded.Scope.Remembered != tree.files() {
				b.Fatalf("%d sessions, %d remembered", len(loaded.Sessions), loaded.Scope.Remembered)
			}
		}
	}
	for _, latency := range []time.Duration{0, 20 * time.Millisecond} {
		b.Run(fmt.Sprintf("sftp/small=400x8KiB/rtt=%s", latency), func(b *testing.B) {
			server, local, trust := perfSFTP(b, tree)
			server.SetLatency(latency)
			remembered(b, server.Host(), local, trust, server.ResetRequests)
			b.ReportMetric(float64(sumRequests(server.Requests()))/float64(b.N), "requests/op")
		})
		for _, protocol := range ftpProtocols {
			b.Run(fmt.Sprintf("%s/small=400x8KiB/rtt=%s", protocol.name, latency), func(b *testing.B) {
				server, local, trust := perfFTP(b, tree, protocol.secure)
				server.SetLatency(latency)
				var logins, listings, downloads int
				remembered(b, server.Host(b), local, trust, func() {
					logins, listings, downloads = server.AcceptedSessions(), server.CommandCount("MLSD"), server.CommandCount("RETR")
				})
				b.ReportMetric(float64(server.AcceptedSessions()-logins)/float64(b.N), "logins/op")
				b.ReportMetric(float64(server.CommandCount("MLSD")-listings)/float64(b.N), "listings/op")
				b.ReportMetric(float64(server.CommandCount("RETR")-downloads)/float64(b.N), "downloads/op")
			})
		}
	}
}

// BenchmarkLoadLocalOnly measures the comparison before a first deployment:
// every file exists locally and none on the server.
//
//	go test ./internal/app -run '^$' -bench BenchmarkLoadLocalOnly -benchtime=1x
func BenchmarkLoadLocalOnly(b *testing.B) {
	const latency = 20 * time.Millisecond
	tree := perfTree{dirs: 20, filesPerDir: 10, fileSize: 1024}
	nothing := perfTree{}
	compare := func(b *testing.B, host config.Host, local string, trust *tlstrust.Manager) {
		for b.Loop() {
			if sessions := perfLoad(b, host, local, trust); sessions != tree.files() {
				b.Fatalf("%d sessions, want %d local-only files", sessions, tree.files())
			}
		}
	}
	b.Run("sftp", func(b *testing.B) {
		server, _, trust := perfSFTP(b, nothing)
		server.SetLatency(latency)
		compare(b, server.Host(), perfProject(b, tree), trust)
		b.ReportMetric(float64(sumRequests(server.Requests()))/float64(b.N), "requests/op")
	})
	for _, protocol := range ftpProtocols {
		b.Run(protocol.name, func(b *testing.B) {
			server, _, trust := perfFTP(b, nothing, protocol.secure)
			server.SetLatency(latency)
			compare(b, server.Host(b), perfProject(b, tree), trust)
			commands := 0
			for _, command := range []string{"MLST", "SIZE", "MLSD", "LIST"} {
				commands += server.CommandCount(command)
			}
			b.ReportMetric(float64(commands)/float64(b.N), "probes/op")
		})
	}
}
