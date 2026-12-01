// Package sshtest provides a real in-process SSH server with an SFTP subsystem
// for tests that need a remote host without external infrastructure.
package sshtest

import (
	"crypto/ed25519"
	"crypto/rand"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	pkgsftp "github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"github.com/WariKoda/drift/internal/config"
	"github.com/WariKoda/drift/internal/nettest"
	"github.com/WariKoda/drift/internal/ssh"
)

// Server accepts any number of SSH connections with password authentication
// and serves the local directory root over SFTP. Its host key is new for every
// server, so no known_hosts file lists it.
type Server struct {
	listener  net.Listener
	root      string
	hostKey   gossh.PublicKey
	authTries atomic.Int32
	latency   atomic.Int64 // round trip in nanoseconds for new connections

	mu       sync.Mutex
	conns    map[net.Conn]struct{}
	requests map[string]int
	wg       sync.WaitGroup
}

// Start runs the server until the test ends.
func Start(t testing.TB, root string) *Server {
	t.Helper()
	_, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate host key: %v", err)
	}
	signer, err := gossh.NewSignerFromKey(private)
	if err != nil {
		t.Fatalf("host key signer: %v", err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &Server{listener: listener, root: root, hostKey: signer.PublicKey(), conns: map[net.Conn]struct{}{}, requests: map[string]int{}}
	cfg := &gossh.ServerConfig{
		PasswordCallback: func(gossh.ConnMetadata, []byte) (*gossh.Permissions, error) {
			server.authTries.Add(1)
			return nil, nil
		},
	}
	cfg.AddHostKey(signer)
	server.wg.Add(1)
	go func() {
		defer server.wg.Done()
		server.acceptLoop(cfg)
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		server.mu.Lock()
		for conn := range server.conns {
			_ = conn.Close()
		}
		server.mu.Unlock()
		server.wg.Wait()
	})
	return server
}

// Host returns a password-authenticated SFTP host for this server. Keep-alive
// probes are off.
func (s *Server) Host() config.Host {
	zero := 0
	return config.Host{
		Name:              "ssh",
		Hostname:          "127.0.0.1",
		Port:              s.listener.Addr().(*net.TCPAddr).Port,
		User:              "test",
		RootPath:          s.root,
		Auth:              config.Auth{Type: "password", Password: "secret"},
		KeepAliveInterval: &zero,
	}
}

// Challenge returns what a trust prompt for this server shows.
func (s *Server) Challenge() ssh.HostKeyChallenge {
	return ssh.HostKeyChallenge{Address: knownhosts.Normalize(s.listener.Addr().String()), Key: s.hostKey}
}

// AuthAttempts counts the passwords the server has received.
func (s *Server) AuthAttempts() int {
	return int(s.authTries.Load())
}

// SetLatency delays connections accepted from now on by one roundTrip per
// request and answer; see nettest.Delay.
func (s *Server) SetLatency(roundTrip time.Duration) {
	s.latency.Store(int64(roundTrip))
}

// Requests returns how many SFTP requests of each type the server has received
// on all connections, keyed by the protocol name without its prefix: "OPEN",
// "READ", "STAT", "READDIR" and so on.
func (s *Server) Requests() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	counts := make(map[string]int, len(s.requests))
	for name, count := range s.requests {
		counts[name] = count
	}
	return counts
}

// ResetRequests clears the request counters, for a test that measures one
// operation on a connection it has already set up.
func (s *Server) ResetRequests() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requests = map[string]int{}
}

func (s *Server) countRequest(packetType byte) {
	name, ok := requestNames[packetType]
	if !ok {
		name = "OTHER"
	}
	s.mu.Lock()
	s.requests[name]++
	s.mu.Unlock()
}

func (s *Server) acceptLoop(cfg *gossh.ServerConfig) {
	for {
		socket, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conns[socket] = struct{}{}
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			// Cleanup closes the raw socket; closing the delayed view also ends
			// its goroutines.
			delayed := nettest.Delay(socket, time.Duration(s.latency.Load()))
			defer func() {
				_ = delayed.Close()
				s.mu.Lock()
				delete(s.conns, socket)
				s.mu.Unlock()
			}()
			s.serve(delayed, cfg)
		}()
	}
}

func (s *Server) serve(socket net.Conn, cfg *gossh.ServerConfig) {
	conn, channels, requests, err := gossh.NewServerConn(socket, cfg)
	if err != nil {
		return // the client rejected the host key, or the test ended
	}
	defer conn.Close()
	go gossh.DiscardRequests(requests)
	for channel := range channels {
		if channel.ChannelType() != "session" {
			_ = channel.Reject(gossh.UnknownChannelType, "session required")
			continue
		}
		stream, sessionRequests, err := channel.Accept()
		if err != nil {
			continue
		}
		for request := range sessionRequests {
			var subsystem struct{ Name string }
			ok := request.Type == "subsystem" && gossh.Unmarshal(request.Payload, &subsystem) == nil && subsystem.Name == "sftp"
			if err := request.Reply(ok, nil); err != nil {
				break
			}
			if !ok {
				continue
			}
			counted := &requestCounter{ReadWriteCloser: stream, count: s.countRequest}
			server, err := pkgsftp.NewServer(counted, pkgsftp.WithServerWorkingDirectory(s.root))
			if err == nil {
				_ = server.Serve()
				_ = server.Close()
			}
			break
		}
		_ = stream.Close()
	}
}

// requestNames maps SFTP version 3 request types to their protocol names.
var requestNames = map[byte]string{
	1: "INIT", 3: "OPEN", 4: "CLOSE", 5: "READ", 6: "WRITE", 7: "LSTAT", 8: "FSTAT",
	9: "SETSTAT", 10: "FSETSTAT", 11: "OPENDIR", 12: "READDIR", 13: "REMOVE",
	14: "MKDIR", 15: "RMDIR", 16: "REALPATH", 17: "STAT", 18: "RENAME",
	19: "READLINK", 20: "SYMLINK", 200: "EXTENDED",
}

// requestCounter reports the type of every SFTP packet the server reads. A
// packet is a four-byte length, one type byte and length-1 further bytes; reads
// may split or join packets anywhere.
type requestCounter struct {
	io.ReadWriteCloser
	count func(packetType byte)

	header    [4]byte
	headerLen int
	skip      uint32 // bytes left in the current packet, type byte included
	typeNext  bool
}

func (c *requestCounter) Read(p []byte) (int, error) {
	n, err := c.ReadWriteCloser.Read(p)
	for _, b := range p[:n] {
		switch {
		case c.skip == 0:
			c.header[c.headerLen] = b
			c.headerLen++
			if c.headerLen == len(c.header) {
				c.headerLen = 0
				c.skip = uint32(c.header[0])<<24 | uint32(c.header[1])<<16 | uint32(c.header[2])<<8 | uint32(c.header[3])
				c.typeNext = c.skip > 0
			}
		case c.typeNext:
			c.count(b)
			c.typeNext = false
			c.skip--
		default:
			c.skip--
		}
	}
	return n, err
}
