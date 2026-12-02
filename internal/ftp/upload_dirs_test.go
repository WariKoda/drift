package ftp

import (
	"context"
	"errors"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/ftptest"
	"github.com/WariKoda/drift/internal/tlstrust"
)

// connectTestServer starts a server that admits maxSessions logins and
// connects to it.
func connectTestServer(t *testing.T, maxSessions int) (*Client, *ftptest.Server) {
	t.Helper()
	server := ftptest.Start(t, maxSessions)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	client, err := Connect(ctx, server.Host(t), tlstrust.NewPolicy(nil))
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, server
}

// Every upload used to send one MKD per path component. A connection now
// creates each directory once and reuses what an upload has proven to exist.
func TestUploadCreatesEachDirectoryOnce(t *testing.T) {
	client, server := connectTestServer(t, 1)
	for _, target := range []string{"/site/app/src/a.txt", "/site/app/src/b.txt", "/site/app/src/c.txt"} {
		if err := client.Upload(target, strings.NewReader("content")); err != nil {
			t.Fatalf("upload %s: %v", target, err)
		}
	}
	if got := server.CommandCount("MKD"); got != 3 {
		t.Fatalf("three uploads into /site/app/src sent %d MKD commands, want 3", got)
	}

	// A sibling directory shares the ancestors and needs one more.
	if err := client.Upload("/site/app/docs/d.txt", strings.NewReader("content")); err != nil {
		t.Fatal(err)
	}
	if got := server.CommandCount("MKD"); got != 4 {
		t.Fatalf("upload into a sibling directory raised MKD to %d, want 4", got)
	}
	for _, target := range []string{"/site/app/src/a.txt", "/site/app/src/c.txt", "/site/app/docs/d.txt"} {
		if content, ok := server.File(target); !ok || content != "content" {
			t.Fatalf("%s = %q, %v", target, content, ok)
		}
	}
}

// A directory can disappear after the connection saw it. The server then
// refuses the staged upload before it takes any content, and the upload
// creates the directories again instead of failing.
func TestUploadRecreatesDirectoryAfterRefusal(t *testing.T) {
	client, server := connectTestServer(t, 1)
	if err := client.Upload("/site/app/a.txt", strings.NewReader("first")); err != nil {
		t.Fatal(err)
	}
	created := server.CommandCount("MKD")

	var refusals atomic.Int32
	server.SetDenyCommand(func(command, _ string) bool {
		return command == "STOR" && refusals.Add(1) == 1
	})
	if err := client.Upload("/site/app/b.txt", strings.NewReader("second")); err != nil {
		t.Fatalf("upload after the directory disappeared: %v", err)
	}
	if content, ok := server.File("/site/app/b.txt"); !ok || content != "second" {
		t.Fatalf("uploaded file = %q, %v", content, ok)
	}
	if got := server.CommandCount("MKD"); got != 2*created {
		t.Fatalf("MKD commands = %d, want the %d directories created again", got, created)
	}
}

// A refusal for a directory the connection never confirmed stays a failure:
// the directories were just created, so trying again would change nothing.
func TestUploadRefusalWithoutKnownDirectoryFails(t *testing.T) {
	client, server := connectTestServer(t, 1)
	server.SetDenyCommand(func(command, _ string) bool { return command == "STOR" })

	if err := client.Upload("/site/app/a.txt", strings.NewReader("content")); err == nil {
		t.Fatal("upload succeeded although the server refused it")
	}
	if got := server.CommandCount("STOR"); got != 1 {
		t.Fatalf("server received %d STOR commands, want 1", got)
	}
}

// 421 means the server is closing the connection, not refusing a missing
// directory: upload must not retry MKD/STOR and must preserve the 421 error.
func TestUploadDoesNotRetryAfter421(t *testing.T) {
	client, server := connectTestServer(t, 1)
	if err := client.Upload("/site/app/a.txt", strings.NewReader("first")); err != nil {
		t.Fatal(err)
	}
	created := server.CommandCount("MKD")
	storesBefore := server.CommandCount("STOR")

	server.SetCloseCommand(func(command, _ string) bool { return command == "STOR" })
	err := client.Upload("/site/app/b.txt", strings.NewReader("second"))
	if err == nil {
		t.Fatal("upload succeeded although the server replied 421")
	}
	var reply *textproto.Error
	if !errors.As(err, &reply) || reply.Code != 421 {
		t.Fatalf("upload error = %v, want FTP 421", err)
	}
	if got := server.CommandCount("MKD"); got != created {
		t.Fatalf("MKD commands = %d, want no retry after 421 (was %d)", got, created)
	}
	if got := server.CommandCount("STOR"); got != storesBefore+1 {
		t.Fatalf("STOR commands = %d, want %d (no retry after 421)", got, storesBefore+1)
	}
	if client.Err() == nil {
		t.Fatal("client did not record connection loss after 421")
	}
}
