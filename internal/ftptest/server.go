// Package ftptest provides a real in-process FTP server for tests that need
// a remote host without external infrastructure.
package ftptest

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/config"
	"github.com/WariKoda/drift/internal/nettest"
)

// Server is a real FTP server covering the commands drift sends during a
// comparison or sync: the login handshake, optional explicit TLS, SIZE,
// LIST, RETR, STOR, rename and DELE. By default it offers no FEAT, like an old
// server; EnableMLSD and SetModTime add what current servers provide. It serves at most maxSessions logins
// and answers every further connection with 421, emulating a server that limits
// sessions per user.
type Server struct {
	listener    net.Listener
	maxSessions int
	tlsConfig   *tls.Config // non-nil for explicit-TLS FTPS

	mu           sync.Mutex
	files        map[string]string
	accepted     int
	rejected     int
	commands     []string
	dropCommand  func(command, argument string) bool
	closeCommand func(command, argument string) bool
	denyCommand  func(command, argument string) bool
	sendData     func(net.Conn, string) error
	storeData    func(string) string
	requireReuse bool // refuse a data connection that negotiates a new TLS session
	resumedData  int
	freshData    int
	latency      time.Duration // round trip for connections accepted from now on
	modTimes     map[string]time.Time
	facts        bool // MLSD and MLST, as most servers in use offer them
	wg           sync.WaitGroup
}

// Start runs a plain FTP server until the test ends.
func Start(t testing.TB, maxSessions int) *Server {
	t.Helper()
	return start(t, maxSessions, nil)
}

// StartTLS runs an explicit-TLS FTPS server with a fresh self-signed
// certificate for 127.0.0.1, so clients must trust it explicitly. Control and
// data connections are protected once the client sends AUTH TLS and PROT P.
func StartTLS(t testing.TB, maxSessions int) *Server {
	t.Helper()
	return start(t, maxSessions, &tls.Config{Certificates: []tls.Certificate{selfSignedCertificate(t)}})
}

func start(t testing.TB, maxSessions int, tlsConfig *tls.Config) *Server {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	server := &Server{
		listener:    listener,
		maxSessions: maxSessions,
		tlsConfig:   tlsConfig,
		files:       map[string]string{},
	}
	server.wg.Add(1)
	go func() {
		defer server.wg.Done()
		server.acceptLoop()
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		server.wg.Wait()
	})
	return server
}

func selfSignedCertificate(t testing.TB) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	template := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: "ftptest"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create certificate: %v", err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// SetDropCommand installs a filter; returning true drops the control
// connection before the command is answered.
func (s *Server) SetDropCommand(fn func(command, argument string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.dropCommand = fn
}

// SetCloseCommand installs a filter; returning true answers the command with
// 421 and closes the control connection, emulating a server shutting down.
func (s *Server) SetCloseCommand(fn func(command, argument string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeCommand = fn
}

// SetDenyCommand installs a filter; returning true answers the command with a
// 550 permission failure without hiding the path from its parent listing.
func (s *Server) SetDenyCommand(fn func(command, argument string) bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.denyCommand = fn
}

// SetSendData replaces how RETR content is written to the data connection,
// for tests that need slow or stalled transfers.
func (s *Server) SetSendData(fn func(data net.Conn, content string) error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.sendData = fn
}

// SetLatency delays control and data connections accepted from now on by one
// roundTrip per request and answer; see nettest.Delay.
func (s *Server) SetLatency(roundTrip time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.latency = roundTrip
}

func (s *Server) delayed(conn net.Conn) net.Conn {
	s.mu.Lock()
	defer s.mu.Unlock()
	return nettest.Delay(conn, s.latency)
}

// EnableMLSD makes the server offer MLSD, MLST and MDTM to connections that log
// in afterwards. Listings then carry exact sizes and times, which is what
// ProFTPD, Pure-FTPd and FileZilla Server provide. Files without a time of
// their own report a fixed one.
func (s *Server) EnableMLSD() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.facts = true
}

// fact formats the MLSx facts of one entry. It requires mu.
func (s *Server) fact(remotePath string, size int, dir bool) string {
	modTime, timed := s.modTimes[remotePath]
	if !timed {
		modTime = defaultModTime
	}
	stamp := modTime.UTC().Format("20060102150405")
	if dir {
		return "type=dir;modify=" + stamp + ";"
	}
	return fmt.Sprintf("type=file;size=%d;modify=%s;", size, stamp)
}

// isDir reports whether a stored file lies below remotePath. It requires mu.
func (s *Server) isDir(remotePath string) bool {
	if remotePath == "/" || remotePath == "." {
		return true
	}
	prefix := strings.TrimSuffix(remotePath, "/") + "/"
	for name := range s.files {
		if strings.HasPrefix(name, prefix) {
			return true
		}
	}
	return false
}

// defaultModTime is what MDTM reports for a file without a time of its own.
var defaultModTime = time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

// SetModTime gives remotePath a modification time and makes the server offer
// MDTM from then on, to connections that log in afterwards; other files then
// report a fixed time. Without it the server reports no times, like one that
// lacks MDTM.
func (s *Server) SetModTime(remotePath string, modTime time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.modTimes == nil {
		s.modTimes = map[string]time.Time{}
	}
	s.modTimes[path.Clean(remotePath)] = modTime
}

// RequireSessionReuse makes the server refuse a protected data connection
// that does not resume the TLS session of its control connection, as vsftpd
// and ProFTPD do in their default configuration.
func (s *Server) RequireSessionReuse() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.requireReuse = true
}

// DataSessions counts the protected data connections that resumed a TLS
// session and those that negotiated a new one.
func (s *Server) DataSessions() (resumed, fresh int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resumedData, s.freshData
}

// SetStoreData replaces what an upload stores, for tests of a server that
// keeps less than it was sent and still reports a complete transfer.
func (s *Server) SetStoreData(fn func(received string) string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.storeData = fn
}

// AddFile stores content at remotePath.
func (s *Server) AddFile(remotePath, content string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.files[path.Clean(remotePath)] = content
}

// File returns the content stored at remotePath.
func (s *Server) File(remotePath string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	content, ok := s.files[path.Clean(remotePath)]
	return content, ok
}

// Host returns a password-authenticated FTP host for this server.
func (s *Server) Host(t testing.TB) config.Host {
	t.Helper()
	hostname, portString, err := net.SplitHostPort(s.listener.Addr().String())
	if err != nil {
		t.Fatalf("split server address: %v", err)
	}
	port, err := strconv.Atoi(portString)
	if err != nil {
		t.Fatalf("parse server port: %v", err)
	}
	return config.Host{
		Name:     "test",
		Hostname: hostname,
		Port:     port,
		User:     "drift",
		Auth:     config.Auth{Password: "secret"},
		Protocol: s.protocol(),
	}
}

func (s *Server) protocol() string {
	if s.tlsConfig != nil {
		return "ftps"
	}
	return "ftp"
}

// AcceptedSessions counts logins admitted within the session limit.
func (s *Server) AcceptedSessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.accepted
}

// RejectedSessions counts logins refused because of the session limit.
func (s *Server) RejectedSessions() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.rejected
}

// CommandCount counts how often command was received on any connection.
func (s *Server) CommandCount(command string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	count := 0
	for _, got := range s.commands {
		if got == command {
			count++
		}
	}
	return count
}

func (s *Server) acceptLoop() {
	for {
		conn, err := s.listener.Accept()
		if err != nil {
			return
		}
		conn = s.delayed(conn)
		allowed := s.reserveSession()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer conn.Close()
			if !allowed {
				_, _ = io.WriteString(conn, "421 too many sessions\r\n")
				return
			}
			s.serve(conn)
		}()
	}
}

func (s *Server) reserveSession() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.accepted >= s.maxSessions {
		s.rejected++
		return false
	}
	s.accepted++
	return true
}

func (s *Server) serve(conn net.Conn) {
	reader := bufio.NewReader(conn)
	writer := bufio.NewWriter(conn)
	reply := func(format string, args ...any) error {
		if _, err := fmt.Fprintf(writer, format+"\r\n", args...); err != nil {
			return err
		}
		return writer.Flush()
	}

	if err := reply("220 drift diff worker test server"); err != nil {
		return
	}

	var dataListener net.Listener
	protected := false // PROT P: data connections use TLS
	renameFrom := ""
	// secureData runs after the 150 reply: clients start the data-channel
	// handshake only once the server has accepted the transfer.
	secureData := func(data net.Conn) (net.Conn, error) {
		if !protected {
			return data, nil
		}
		secured := tls.Server(data, s.tlsConfig)
		if err := secured.Handshake(); err != nil {
			return data, err // the caller still closes the raw connection
		}
		resumed := secured.ConnectionState().DidResume
		s.mu.Lock()
		if resumed {
			s.resumedData++
		} else {
			s.freshData++
		}
		refuse := s.requireReuse && !resumed
		s.mu.Unlock()
		if refuse {
			_ = reply("522 SSL connection failed: session reuse required")
			return data, errors.New("data connection did not resume the TLS session")
		}
		return secured, nil
	}
	defer func() {
		if dataListener != nil {
			_ = dataListener.Close()
		}
	}()

	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		command, argument, _ := strings.Cut(strings.TrimSpace(line), " ")
		command = strings.ToUpper(command)
		s.mu.Lock()
		s.commands = append(s.commands, command)
		drop := s.dropCommand
		closeCmd := s.closeCommand
		deny := s.denyCommand
		s.mu.Unlock()
		if drop != nil && drop(command, argument) {
			return
		}
		if closeCmd != nil && closeCmd(command, path.Clean(argument)) {
			_ = reply("421 service closing control connection")
			return
		}
		if deny != nil && deny(command, path.Clean(argument)) {
			if err := reply("550 permission denied"); err != nil {
				return
			}
			continue
		}
		switch command {
		case "AUTH":
			if s.tlsConfig == nil || strings.ToUpper(argument) != "TLS" {
				err = reply("502 TLS not available")
				break
			}
			if err = reply("234 continue with TLS"); err != nil {
				break
			}
			secured := tls.Server(conn, s.tlsConfig)
			if err = secured.Handshake(); err != nil {
				break
			}
			conn = secured
			reader = bufio.NewReader(conn)
			writer = bufio.NewWriter(conn)
		case "PBSZ":
			err = reply("200 PBSZ=0")
		case "PROT":
			protected = strings.ToUpper(argument) == "P"
			err = reply("200 protection level set")
		case "MKD":
			err = reply("257 created")
		case "RNFR":
			if _, ok := s.File(argument); !ok {
				err = reply("550 file not found")
				break
			}
			renameFrom = path.Clean(argument)
			err = reply("350 ready for RNTO")
		case "RNTO":
			s.mu.Lock()
			content, ok := s.files[renameFrom]
			if ok {
				delete(s.files, renameFrom)
				s.files[path.Clean(argument)] = content
			}
			s.mu.Unlock()
			renameFrom = ""
			if ok {
				err = reply("250 renamed")
			} else {
				err = reply("503 RNFR first")
			}
		case "STOR":
			if dataListener == nil {
				err = reply("425 use EPSV first")
				break
			}
			var data net.Conn
			if data, err = dataListener.Accept(); err != nil {
				break
			}
			data = s.delayed(data)
			if err = reply("150 opening data connection"); err == nil {
				data, err = secureData(data)
			}
			if err == nil {
				var received strings.Builder
				_, err = io.Copy(&received, data)
				if err == nil {
					content := received.String()
					s.mu.Lock()
					store := s.storeData
					s.mu.Unlock()
					if store != nil {
						content = store(content)
					}
					s.AddFile(argument, content)
				}
			}
			closeErr := data.Close()
			if err == nil {
				err = closeErr
			}
			if err == nil {
				err = reply("226 transfer complete")
			}
			_ = dataListener.Close()
			dataListener = nil
		case "USER":
			err = reply("331 password required")
		case "PASS":
			err = reply("230 logged in")
		case "FEAT":
			s.mu.Lock()
			timed, facts := s.modTimes != nil, s.facts
			s.mu.Unlock()
			switch {
			case facts:
				err = reply("211-Features:\r\n MDTM\r\n MLST type*;size*;modify*;\r\n211 End")
			case timed:
				err = reply("211-Features:\r\n MDTM\r\n211 End")
			default:
				err = reply("500 features unavailable")
			}
		case "MLST":
			target := path.Clean(argument)
			s.mu.Lock()
			content, isFile := s.files[target]
			known := s.facts && (isFile || s.isDir(target))
			facts := s.fact(target, len(content), !isFile)
			enabled := s.facts
			s.mu.Unlock()
			switch {
			case !enabled:
				err = reply("502 command not implemented")
			case !known:
				err = reply("550 path not found")
			default:
				err = reply("250-File details\r\n %s %s\r\n250 End", facts, target)
			}
		case "MDTM":
			s.mu.Lock()
			_, exists := s.files[path.Clean(argument)]
			modTime, timed := s.modTimes[path.Clean(argument)]
			offered := s.modTimes != nil || s.facts
			s.mu.Unlock()
			if !offered {
				err = reply("502 command not implemented")
				break
			}
			if !exists {
				err = reply("550 file not found")
				break
			}
			if !timed {
				modTime = defaultModTime
			}
			err = reply("213 %s", modTime.UTC().Format("20060102150405"))
		case "TYPE":
			err = reply("200 transfer type set")
		case "NOOP":
			err = reply("200 alive")
		case "DELE":
			s.mu.Lock()
			_, exists := s.files[argument]
			delete(s.files, argument)
			s.mu.Unlock()
			if exists {
				err = reply("250 deleted")
			} else {
				err = reply("550 file not found")
			}
		case "SIZE":
			content, ok := s.File(argument)
			if !ok {
				err = reply("550 file not found")
				break
			}
			err = reply("213 %d", len(content))
		case "EPSV":
			if dataListener != nil {
				_ = dataListener.Close()
			}
			dataListener, err = net.Listen("tcp", "127.0.0.1:0")
			if err == nil {
				err = reply("229 Entering Extended Passive Mode (|||%d|)",
					dataListener.Addr().(*net.TCPAddr).Port)
			}
		case "LIST", "RETR", "MLSD":
			s.mu.Lock()
			facts := s.facts
			s.mu.Unlock()
			if command == "MLSD" && !facts {
				err = reply("502 command not implemented")
				break
			}
			content, ok := s.File(argument)
			if command != "RETR" {
				dir := path.Clean(argument)
				prefix := strings.TrimSuffix(dir, "/") + "/"
				entries := make(map[string]string)
				ok = dir == "/" || dir == "."
				s.mu.Lock()
				for name, data := range s.files {
					if !strings.HasPrefix(name, prefix) {
						continue
					}
					ok = true
					base, _, isDir := strings.Cut(strings.TrimPrefix(name, prefix), "/")
					switch {
					case command == "MLSD":
						entries[base] = s.fact(prefix+base, len(data), isDir) + " " + base + "\r\n"
					case isDir:
						entries[base] = fmt.Sprintf("drwxr-xr-x 1 drift drift 0 Jan 01 2025 %s\r\n", base)
					default:
						entries[base] = fmt.Sprintf("-rw-r--r-- 1 drift drift %d Jan 01 2025 %s\r\n", len(data), base)
					}
				}
				s.mu.Unlock()
				names := make([]string, 0, len(entries))
				for name := range entries {
					names = append(names, name)
				}
				sort.Strings(names)
				var listing strings.Builder
				for _, name := range names {
					listing.WriteString(entries[name])
				}
				content = listing.String()
			}
			if !ok {
				err = reply("550 path not found")
				break
			}
			if dataListener == nil {
				err = reply("425 use EPSV first")
				break
			}
			var data net.Conn
			data, err = dataListener.Accept()
			if err != nil {
				break
			}
			data = s.delayed(data)
			if err = reply("150 opening data connection"); err == nil {
				data, err = secureData(data)
			}
			if err == nil {
				s.mu.Lock()
				send := s.sendData
				s.mu.Unlock()
				if send != nil && command == "RETR" {
					err = send(data, content)
				} else {
					_, err = io.WriteString(data, content)
				}
			}
			closeErr := data.Close()
			if err == nil {
				err = closeErr
			}
			if err == nil {
				err = reply("226 transfer complete")
			}
			_ = dataListener.Close()
			dataListener = nil
		case "QUIT":
			_ = reply("221 goodbye")
			return
		default:
			err = reply("502 command not implemented")
		}
		if err != nil {
			return
		}
	}
}
