package ftp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/ftptest"
	"github.com/WariKoda/drift/internal/tlstrust"
)

// connectTrustedFTPS starts an FTPS server whose certificate the returned
// connection trusts for the session.
func connectTrustedFTPS(t *testing.T, maxSessions int) (*Client, *ftptest.Server) {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir()) // persistent trust lives in the config dir
	// The untrusted attempt below counts against the server's limit too.
	server := ftptest.StartTLS(t, maxSessions+1)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_, err := Connect(ctx, server.Host(t), tlstrust.NewPolicy(nil))
	var unknown *tlstrust.VerificationError
	if !errors.As(err, &unknown) {
		t.Fatalf("connect to an untrusted server: %v, want a verification error", err)
	}
	manager := tlstrust.NewManager()
	manager.TrustSession(unknown.Challenge)
	policy, err := manager.Policy()
	if err != nil {
		t.Fatal(err)
	}
	client, err := Connect(ctx, server.Host(t), policy)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, server
}

// vsftpd and ProFTPD refuse, in their default configuration, a data
// connection that does not resume the TLS session of its control connection.
// drift negotiated a new session for every listing and transfer and could not
// work with such a server at all.
func TestFTPSDataConnectionsResumeTheControlSession(t *testing.T) {
	client, server := connectTrustedFTPS(t, 1)
	server.RequireSessionReuse()
	server.AddFile("/site/listed.txt", "listed")

	if entries, err := client.ReadDir("/site"); err != nil || len(entries) != 1 {
		t.Fatalf("listing: %d entries, %v", len(entries), err)
	}
	for i := range 3 {
		target := fmt.Sprintf("/site/file%d.txt", i)
		if err := client.Upload(target, strings.NewReader("content")); err != nil {
			t.Fatalf("upload %d: %v", i, err)
		}
		if data, err := client.ReadFile(target); err != nil || string(data) != "content" {
			t.Fatalf("download %d: %q, %v", i, data, err)
		}
	}
	// One listing, three uploads and three downloads.
	if resumed, fresh := server.DataSessions(); resumed != 7 || fresh != 0 {
		t.Fatalf("data connections: %d resumed, %d with a new session; want 7 and none", resumed, fresh)
	}
}

// Every connection of a walk has a session of its own and resumes that one.
func TestFTPSWalkConnectionsResumeTheirOwnSessions(t *testing.T) {
	client, server := connectTrustedFTPS(t, 16)
	server.RequireSessionReuse()
	for branch := range 8 {
		server.AddFile(fmt.Sprintf("/site/b%d/file.txt", branch), "content")
	}

	found := 0
	if err := walkFiles(client, "/site", func(string) error { found++; return nil }); err != nil {
		t.Fatal(err)
	}
	if found != 8 || server.AcceptedSessions() < 3 {
		t.Fatalf("found %d files over %d logins, want 8 over several", found, server.AcceptedSessions())
	}
	if resumed, fresh := server.DataSessions(); resumed != 9 || fresh != 0 {
		t.Fatalf("data connections: %d resumed, %d with a new session; want 9 and none", resumed, fresh)
	}
}
