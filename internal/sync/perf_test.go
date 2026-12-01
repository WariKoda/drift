package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/ftptest"
	"github.com/WariKoda/drift/internal/remote"
	"github.com/WariKoda/drift/internal/sshtest"
	"github.com/WariKoda/drift/internal/tlstrust"
)

// perfUploads writes count files of size bytes into a fresh project and plans
// their upload into remoteDir, spread over directories of ten files.
func perfUploads(tb testing.TB, remoteDir string, count, size int) (*fs.Root, []Item) {
	tb.Helper()
	local := tb.TempDir()
	content := bytes.Repeat([]byte("x"), size)
	items := make([]Item, count)
	for i := range items {
		relative := filepath.Join(fmt.Sprintf("d%03d", i/10), fmt.Sprintf("f%03d.bin", i))
		path := filepath.Join(local, relative)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			tb.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o644); err != nil {
			tb.Fatal(err)
		}
		items[i] = Item{LocalPath: path, RemotePath: filepath.ToSlash(filepath.Join(remoteDir, relative)), Decision: DecisionUpload}
	}
	root, err := fs.OpenRoot(local)
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = root.Close() })
	return root, items
}

func perfConnect(tb testing.TB, server *sshtest.Server) remote.Client {
	tb.Helper()
	trust := tlstrust.NewManager()
	trust.HostKeys().Trust(server.Challenge())
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	conn, err := remote.Connect(ctx, server.Host(), trust, nil)
	if err != nil {
		tb.Fatalf("connect: %v", err)
	}
	tb.Cleanup(func() { _ = conn.Close() })
	return conn
}

// perfConnectFTP connects to a fresh FTP server, or to an FTPS server whose
// certificate is trusted for the session. The latency is set before the
// connection, so that it also slows down the control connection.
func perfConnectFTP(tb testing.TB, secure bool, latency time.Duration) (*ftptest.Server, remote.Client) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var server *ftptest.Server
	var trust *tlstrust.Manager
	if secure {
		tb.Setenv("XDG_CONFIG_HOME", tb.TempDir()) // persistent trust lives in the config dir
		server = ftptest.StartTLS(tb, 8)
		server.SetLatency(latency)
		trust = tlstrust.NewManager()
		_, err := remote.Connect(ctx, server.Host(tb), trust, nil)
		var unknown *tlstrust.VerificationError
		if !errors.As(err, &unknown) {
			tb.Fatalf("connect to an untrusted FTPS server: %v, want a verification error", err)
		}
		trust.TrustSession(unknown.Challenge)
	} else {
		server = ftptest.Start(tb, 8)
		server.SetLatency(latency)
	}
	conn, err := remote.Connect(ctx, server.Host(tb), trust, nil)
	if err != nil {
		tb.Fatalf("connect: %v", err)
	}
	tb.Cleanup(func() { _ = conn.Close() })
	return server, conn
}

// TestRunSFTPUploadRequestBudget pins the SFTP requests one small upload into
// an existing directory costs. Each waits for its answer, so this is the number
// of round trips per file. The limit is today's cost; lower it with every
// improvement.
func TestRunSFTPUploadRequestBudget(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	remoteDir := t.TempDir()
	server := sshtest.Start(t, remoteDir)
	conn := perfConnect(t, server)
	root, items := perfUploads(t, remoteDir, 20, 1024)
	// The first upload creates the directories; measure the ones that follow.
	if result := Run(context.Background(), conn, root, items[:10], nil); len(result.Completed) != 10 {
		t.Fatalf("warm-up uploads: %+v", result)
	}
	server.ResetRequests()

	measured := items[1:10] // same files again: targets and directory exist
	if result := Run(context.Background(), conn, root, measured, nil); len(result.Completed) != len(measured) {
		t.Fatalf("uploads: %+v", result)
	}
	got := server.Requests()
	t.Logf("requests for %d uploads: %v", len(measured), got)
	total := 0
	for _, count := range got {
		total += count
	}
	// Target LSTAT, OPEN, WRITE, FSETSTAT, CLOSE and the rename. The directory
	// is known from the uploads before.
	if limit := 6 * len(measured); total > limit {
		t.Errorf("%d requests, budget %d", total, limit)
	}
}

// BenchmarkRunUploads measures sync.Run: many small files, where round trips
// decide, and one large file, where throughput does. Run it with -benchtime=1x.
//
//	go test ./internal/sync -run '^$' -bench BenchmarkRunUploads -benchtime=1x
func BenchmarkRunUploads(b *testing.B) {
	for _, shape := range []struct {
		name        string
		count, size int
	}{
		{"small=200x1KiB", 200, 1024},
		{"large=1x16MiB", 1, 16 << 20},
	} {
		for _, latency := range []time.Duration{0, 20 * time.Millisecond} {
			b.Run(fmt.Sprintf("sftp/%s/rtt=%s", shape.name, latency), func(b *testing.B) {
				b.Setenv("HOME", b.TempDir())
				remoteDir := b.TempDir()
				server := sshtest.Start(b, remoteDir)
				server.SetLatency(latency)
				conn := perfConnect(b, server)
				root, items := perfUploads(b, remoteDir, shape.count, shape.size)
				b.SetBytes(int64(shape.count * shape.size))
				b.ResetTimer()
				for b.Loop() {
					if result := Run(context.Background(), conn, root, items, nil); len(result.Completed) != len(items) {
						b.Fatalf("uploads: %+v", result)
					}
				}
			})
			for _, secure := range []bool{false, true} {
				protocol := map[bool]string{false: "ftp", true: "ftps"}[secure]
				b.Run(fmt.Sprintf("%s/%s/rtt=%s", protocol, shape.name, latency), func(b *testing.B) {
					server, conn := perfConnectFTP(b, secure, latency)
					// A typical document root sits several directories deep.
					root, items := perfUploads(b, "/var/www/site/releases/current", shape.count, shape.size)
					b.SetBytes(int64(shape.count * shape.size))
					b.ResetTimer()
					for b.Loop() {
						if result := Run(context.Background(), conn, root, items, nil); len(result.Completed) != len(items) {
							b.Fatalf("uploads: %+v", result)
						}
					}
					b.ReportMetric(float64(server.CommandCount("MKD"))/float64(b.N), "MKD/op")
				})
			}
		}
	}
}
