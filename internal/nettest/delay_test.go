package nettest

import (
	"io"
	"net"
	"testing"
	"time"
)

func delayedPair(t *testing.T, roundTrip time.Duration) (client, server net.Conn) {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	accepted := make(chan net.Conn, 1)
	go func() {
		conn, err := listener.Accept()
		if err == nil {
			accepted <- conn
		}
	}()
	client, err = net.Dial("tcp", listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	select {
	case raw := <-accepted:
		server = Delay(raw, roundTrip)
	case <-time.After(5 * time.Second):
		t.Fatal("accept timed out")
	}
	t.Cleanup(func() {
		_ = client.Close()
		_ = server.Close()
	})
	return client, server
}

// echo answers every byte with itself, like a server handling one request each.
func echo(server net.Conn) {
	buffer := make([]byte, 1)
	for {
		if _, err := io.ReadFull(server, buffer); err != nil {
			return
		}
		if _, err := server.Write(buffer); err != nil {
			return
		}
	}
}

func TestDelayAddsOneRoundTripPerExchange(t *testing.T) {
	const roundTrip = 60 * time.Millisecond
	client, server := delayedPair(t, roundTrip)
	go echo(server)

	start := time.Now()
	if _, err := client.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadFull(client, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(start); elapsed < roundTrip {
		t.Fatalf("exchange took %s, want at least %s", elapsed, roundTrip)
	}
}

// Twenty requests sent back to back must overlap their round trips. A wrapper
// that slept per write would need twenty round trips here.
func TestDelayKeepsPipelinedRequestsOverlapping(t *testing.T) {
	const roundTrip = 60 * time.Millisecond
	const requests = 20
	client, server := delayedPair(t, roundTrip)
	go echo(server)

	start := time.Now()
	for i := range requests {
		if _, err := client.Write([]byte{byte(i)}); err != nil {
			t.Fatal(err)
		}
	}
	answers := make([]byte, requests)
	if _, err := io.ReadFull(client, answers); err != nil {
		t.Fatal(err)
	}
	elapsed := time.Since(start)
	for i, answer := range answers {
		if answer != byte(i) {
			t.Fatalf("answer %d = %d", i, answer)
		}
	}
	if elapsed < roundTrip || elapsed > 5*roundTrip {
		t.Fatalf("%d pipelined exchanges took %s, want about one round trip of %s", requests, elapsed, roundTrip)
	}
}

func TestDelayCloseDeliversWrittenData(t *testing.T) {
	client, server := delayedPair(t, 40*time.Millisecond)
	if _, err := server.Write([]byte("payload")); err != nil {
		t.Fatal(err)
	}
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(client)
	if err != nil || string(data) != "payload" {
		t.Fatalf("read %q, %v", data, err)
	}
}

func TestDelayWithoutLatencyReturnsTheConnection(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	if Delay(server, 0) != server {
		t.Fatal("zero latency wrapped the connection")
	}
}
