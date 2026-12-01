package ftp

import (
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/ftptest"
)

func extraConnections(c *Client) int {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	return len(c.children)
}

// blockDownloads makes every download wait until release is called, and
// reports each one that has started.
func blockDownloads(server *ftptest.Server) (started chan struct{}, release func()) {
	started = make(chan struct{}, 64)
	gate := make(chan struct{})
	server.SetSendData(func(data net.Conn, content string) error {
		started <- struct{}{}
		<-gate
		_, err := data.Write([]byte(content))
		return err
	})
	return started, sync.OnceFunc(func() { close(gate) })
}

// One connection handles one transfer at a time. Transfers that overlap are
// spread over further logins, and never over more than the pool may hold.
func TestPoolSpreadsOverlappingTransfersOverItsConnections(t *testing.T) {
	client, server := connectTestServer(t, 16)
	for i := range 10 {
		server.AddFile(fmt.Sprintf("/site/file%d.txt", i), "content")
	}
	started, release := blockDownloads(server)
	defer release()

	results := make(chan error, 10)
	for i := range 10 {
		go func() {
			data, err := client.ReadFile(fmt.Sprintf("/site/file%d.txt", i))
			if err == nil && string(data) != "content" {
				err = fmt.Errorf("read %q", data)
			}
			results <- err
		}()
	}
	// Every connection of the pool carries a download that cannot finish yet.
	for range maxConnections {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatalf("fewer than %d downloads ran at once", maxConnections)
		}
	}
	select {
	case <-started:
		t.Fatalf("more than %d downloads ran at once", maxConnections)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	for range 10 {
		if err := <-results; err != nil {
			t.Fatal(err)
		}
	}
	if logins := server.AcceptedSessions(); logins != maxConnections {
		t.Fatalf("server saw %d logins, want %d", logins, maxConnections)
	}
}

// Work that does not overlap needs no further login.
func TestPoolStaysAtOneConnectionForSequentialWork(t *testing.T) {
	client, server := connectTestServer(t, 16)
	for i := range 5 {
		target := fmt.Sprintf("/site/file%d.txt", i)
		if err := client.Upload(target, strings.NewReader("content")); err != nil {
			t.Fatal(err)
		}
		if _, err := client.ReadFile(target); err != nil {
			t.Fatal(err)
		}
		if _, err := client.Stat(target); err != nil {
			t.Fatal(err)
		}
	}
	if server.AcceptedSessions() != 1 || extraConnections(client) != 0 {
		t.Fatalf("sequential work used %d logins", server.AcceptedSessions())
	}
}

// An extra connection is closed when it has not been used for a while, so the
// pool does not hold logins the server may count against its limit. The first
// connection stays, and the pool grows again when work overlaps.
func TestPoolClosesExtraConnectionsThatAreIdle(t *testing.T) {
	client, server := connectTestServer(t, 16)
	client.idleAfter = 60 * time.Millisecond // set before the pool grows
	server.AddFile("/site/a.txt", "a")
	server.AddFile("/site/b.txt", "b")
	overlap := func() {
		started, release := blockDownloads(server)
		results := make(chan error, 2)
		for _, name := range []string{"/site/a.txt", "/site/b.txt"} {
			go func() { _, err := client.ReadFile(name); results <- err }()
		}
		for range 2 {
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("two downloads did not overlap")
			}
		}
		release()
		for range 2 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
	}

	overlap()
	if extraConnections(client) != 1 {
		t.Fatalf("pool holds %d extra connections after two overlapping downloads, want 1", extraConnections(client))
	}
	deadline := time.Now().Add(3 * time.Second)
	for extraConnections(client) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("idle extra connection stayed open")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if client.Err() != nil {
		t.Fatalf("closing an idle connection ended the session: %v", client.Err())
	}
	select {
	case <-client.Done():
		t.Fatal("the first connection was closed as idle")
	default:
	}

	logins := server.AcceptedSessions()
	overlap()
	if server.AcceptedSessions() != logins+1 {
		t.Fatalf("pool did not grow again: %d logins, had %d", server.AcceptedSessions(), logins)
	}
}

// A server that admits one login per account still works: everything runs
// over that connection, and after the refusal nobody asks again.
func TestPoolAcceptsARefusedLogin(t *testing.T) {
	client, server := connectTestServer(t, 1)
	for i := range 8 {
		server.AddFile(fmt.Sprintf("/site/file%d.txt", i), "content")
	}
	readAll := func() {
		results := make(chan error, 8)
		for i := range 8 {
			go func() { _, err := client.ReadFile(fmt.Sprintf("/site/file%d.txt", i)); results <- err }()
		}
		for range 8 {
			if err := <-results; err != nil {
				t.Fatal(err)
			}
		}
	}

	readAll()
	refused := server.RejectedSessions()
	if refused < 1 || refused > maxConnections-1 {
		t.Fatalf("server refused %d logins, want between 1 and %d", refused, maxConnections-1)
	}
	readAll()
	if server.RejectedSessions() != refused {
		t.Fatalf("pool asked again after a refusal: %d refused logins, had %d", server.RejectedSessions(), refused)
	}
	if client.Err() != nil {
		t.Fatalf("a refused login ended the session: %v", client.Err())
	}
}

// The outcome of an operation that lost its connection is unknown, whichever
// connection of the pool carried it. The session ends, as it does when the
// first connection fails, so that nothing goes on as if it had worked.
func TestPoolEndsWhenAnExtraConnectionFailsDuringAnOperation(t *testing.T) {
	client, server := connectTestServer(t, 16)
	server.AddFile("/site/held.txt", "held")
	server.AddFile("/site/dropped.txt", "dropped")
	started, release := blockDownloads(server)
	defer release()
	server.SetDropCommand(func(command, argument string) bool {
		return command == "SIZE" && argument == "/site/dropped.txt"
	})

	held := make(chan error, 1)
	go func() { _, err := client.ReadFile("/site/held.txt"); held <- err }()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("first download did not start")
	}
	// The first connection is busy, so this runs on an extra one, which the
	// server cuts off.
	if _, err := client.Stat("/site/dropped.txt"); err == nil {
		t.Fatal("Stat on a dropped connection succeeded")
	}
	select {
	case <-client.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("losing an extra connection during an operation left the session open")
	}
	if client.Err() == nil {
		t.Fatal("session ended without an error")
	}
	release()
	if err := <-held; err == nil {
		t.Fatal("download on the ended session succeeded")
	}
}

func TestClosingThePoolClosesItsExtraConnections(t *testing.T) {
	client, server := connectTestServer(t, 16)
	server.AddFile("/site/a.txt", "a")
	server.AddFile("/site/b.txt", "b")
	started, release := blockDownloads(server)
	results := make(chan error, 2)
	for _, name := range []string{"/site/a.txt", "/site/b.txt"} {
		go func() { _, err := client.ReadFile(name); results <- err }()
	}
	for range 2 {
		<-started
	}
	client.lifeMu.Lock()
	var extras []*Client
	for extra := range client.children {
		extras = append(extras, extra)
	}
	client.lifeMu.Unlock()
	if len(extras) != 1 {
		t.Fatalf("pool holds %d extra connections, want 1", len(extras))
	}

	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-extras[0].Done():
	case <-time.After(3 * time.Second):
		t.Fatal("closing the pool left its extra connection open")
	}
	release()
	for range 2 {
		if err := <-results; err == nil {
			t.Fatal("download on a closed pool succeeded")
		}
	}
	if client.Err() != nil {
		t.Fatalf("a normal close reported %v", client.Err())
	}
}
