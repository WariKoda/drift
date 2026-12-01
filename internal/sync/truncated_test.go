package sync

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/ftptest"
	"github.com/WariKoda/drift/internal/remote"
	"github.com/WariKoda/drift/internal/tlstrust"
)

// An FTP data connection carries no marker for the end of a file, and Go's
// TLS client reports a clean end when the stream stops without the closing
// alert. These tests play the server side of a transfer that was cut on the
// way: half the content, and still the answer that the transfer is complete.

// connectFTP connects to a fresh FTP server, or to an FTPS server whose
// certificate is trusted for the session.
func connectFTP(t *testing.T, secure bool) (*ftptest.Server, remote.Client) {
	t.Helper()
	if !secure {
		server := ftptest.Start(t, 1)
		return server, connect(t, server.Host(t))
	}
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // persistent trust lives in the config dir
	// The untrusted attempt counts against the server's limit too.
	server := ftptest.StartTLS(t, 2)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	trust := tlstrust.NewManager()
	_, err := remote.Connect(ctx, server.Host(t), trust, nil)
	var unknown *tlstrust.VerificationError
	if !errors.As(err, &unknown) {
		t.Fatalf("connect to an untrusted FTPS server: %v, want a verification error", err)
	}
	trust.TrustSession(unknown.Challenge)
	conn, err := remote.Connect(ctx, server.Host(t), trust, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return server, conn
}

func TestRunRejectsADownloadCutShort(t *testing.T) {
	for _, secure := range []bool{false, true} {
		t.Run(map[bool]string{false: "ftp", true: "ftps"}[secure], func(t *testing.T) {
			server, conn := connectFTP(t, secure)
			content := strings.Repeat("remote content\n", 100)
			server.AddFile("/file.txt", content)
			server.SetSendData(func(data net.Conn, sent string) error {
				_, err := data.Write([]byte(sent[:len(sent)/2]))
				return err
			})
			dir, root := openRoot(t)
			local := filepath.Join(dir, "file.txt")
			if err := os.WriteFile(local, []byte("local copy"), 0o600); err != nil {
				t.Fatal(err)
			}

			result := Run(context.Background(), conn, root, []Item{{LocalPath: local, RemotePath: "/file.txt", Decision: DecisionDownload}}, nil)

			if len(result.Completed) != 0 || len(result.Failures) != 1 || !errors.Is(result.Failures[0].Err, remote.ErrSizeMismatch) {
				t.Fatalf("result = %+v, want the download refused for its size", result)
			}
			if result.Err != nil {
				t.Fatalf("run error = %v; the connection itself is healthy", result.Err)
			}
			if data, err := os.ReadFile(local); err != nil || string(data) != "local copy" {
				t.Fatalf("local file = %q, %v; a shortened download replaced it", data, err)
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 1 {
				t.Fatalf("project directory holds %d entries, %v; want only the untouched file", len(entries), err)
			}
		})
	}
}

func TestRunRejectsAnUploadTheServerStoredShort(t *testing.T) {
	for _, secure := range []bool{false, true} {
		t.Run(map[bool]string{false: "ftp", true: "ftps"}[secure], func(t *testing.T) {
			server, conn := connectFTP(t, secure)
			server.AddFile("/site/file.txt", "deployed version")
			server.SetStoreData(func(received string) string { return received[:len(received)/2] })
			dir, root := openRoot(t)
			local := filepath.Join(dir, "file.txt")
			if err := os.WriteFile(local, []byte(strings.Repeat("new version\n", 100)), 0o600); err != nil {
				t.Fatal(err)
			}

			result := Run(context.Background(), conn, root, []Item{{LocalPath: local, RemotePath: "/site/file.txt", Decision: DecisionUpload}}, nil)

			if len(result.Completed) != 0 || len(result.Failures) != 1 || !strings.Contains(result.Failures[0].Err.Error(), "stored 600 of 1200 bytes") {
				t.Fatalf("result = %+v, want the upload refused for its size", result)
			}
			if content, _ := server.File("/site/file.txt"); content != "deployed version" {
				t.Fatalf("target = %q; a shortened upload replaced it", content)
			}
			// The staged file was removed and never renamed into place.
			if server.CommandCount("RNFR") != 0 || server.CommandCount("DELE") != 1 {
				t.Fatalf("server saw %d renames and %d deletes, want none and one", server.CommandCount("RNFR"), server.CommandCount("DELE"))
			}
		})
	}
}
