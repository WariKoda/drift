// Package sftp provides an SFTP client that wraps SSH connection + SFTP session.
package sftp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	pkgsftp "github.com/pkg/sftp"
	gossh "golang.org/x/crypto/ssh"

	"github.com/WariKoda/drift/internal/config"
	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/ssh"
)

// Client holds an SSH connection and an SFTP session on top of it.
type Client struct {
	sshConn   *gossh.Client
	sftp      *pkgsftp.Client
	authClose io.Closer // optional closer for auth resources (e.g. SSH agent socket)
	Host      config.Host

	transport net.Conn
	stop      chan struct{}
	done      chan struct{}
	stopOnce  sync.Once
	errMu     sync.RWMutex
	err       error
	closeErr  error // written during shutdown, read only after done closes

	// dirs holds the directories an upload over this connection has created
	// or found. Checking one costs a round trip per uploaded file otherwise.
	dirMu sync.Mutex
	dirs  map[string]struct{}
}

// Connect dials SSH and opens an SFTP subsystem session. hostKeys holds the
// keys approved for this process; a host that neither it nor known_hosts lists
// fails with *ssh.UnknownHostKeyError before authentication.
func Connect(ctx context.Context, host config.Host, hostKeys *ssh.SessionHostKeys) (*Client, error) {
	return connect(ctx, host, hostKeys, host.KeepAliveDuration(), config.KeepAliveTimeout)
}

func connect(ctx context.Context, host config.Host, hostKeys *ssh.SessionHostKeys, interval, timeout time.Duration) (*Client, error) {
	methods, authCloser, err := ssh.AuthMethods(ctx, host.Auth)
	connected := false
	defer func() {
		if !connected && authCloser != nil {
			_ = authCloser.Close()
		}
	}()
	if err != nil {
		return nil, fmt.Errorf("auth setup: %w", err)
	}

	port := host.Port
	if port == 0 {
		port = 22
	}

	hkc, hostKeyAlgorithms, err := ssh.HostKeyCallback(host.Hostname, port, hostKeys)
	if err != nil {
		return nil, fmt.Errorf("known_hosts: %w", err)
	}

	cfg := &gossh.ClientConfig{
		User:              host.User,
		Auth:              methods,
		HostKeyCallback:   hkc,
		HostKeyAlgorithms: hostKeyAlgorithms,
		Timeout:           15 * time.Second,
	}

	// Trim brackets so a bracketed IPv6 literal is not wrapped twice.
	addr := net.JoinHostPort(strings.Trim(host.Hostname, "[]"), strconv.Itoa(port))
	// Prefer IPv4: "localhost" often resolves to ::1 first on dual-stack systems,
	// but many containers (e.g. dockware) only bind on 0.0.0.0, not :::.
	dialer := &net.Dialer{Timeout: cfg.Timeout}
	tcpConn, err := dialer.DialContext(ctx, "tcp4", addr)
	if err != nil {
		tcpConn, err = dialer.DialContext(ctx, "tcp", addr)
		if err != nil {
			return nil, fmt.Errorf("connect to %s: %w", addr, err)
		}
	}
	// NewClientConn ignores ctx; closing the TCP conn aborts a stuck handshake.
	stop := closeWhenCanceled(ctx, tcpConn)
	defer stop()
	sshC, chans, reqs, err := gossh.NewClientConn(tcpConn, addr, cfg)
	if err != nil {
		tcpConn.Close()
		return nil, fmt.Errorf("connect to %s: %w", addr, err)
	}
	if err := ctx.Err(); err != nil {
		sshC.Close()
		return nil, fmt.Errorf("connect to %s: %w", addr, err)
	}
	sshConn := gossh.NewClient(sshC, chans, reqs)

	// Without concurrent writes an upload sends one 32 KiB packet per round
	// trip. The library warns that a failed concurrent write can leave a hole
	// in the target; Upload writes a staging file and removes it on any error.
	sftpSession, err := pkgsftp.NewClient(sshConn, pkgsftp.UseConcurrentWrites(true))
	if err != nil {
		sshConn.Close()
		return nil, fmt.Errorf("open SFTP session: %w", err)
	}

	// Join the cancellation watcher before handing ownership to the client.
	// Canceling the connect context after this point must not stop keepalive.
	stop()
	if err := ctx.Err(); err != nil {
		_ = tcpConn.Close()
		_ = sftpSession.Close()
		return nil, fmt.Errorf("open SFTP session: %w", err)
	}

	client := &Client{
		sshConn: sshConn, sftp: sftpSession, authClose: authCloser, Host: host,
		transport: tcpConn, stop: make(chan struct{}), done: make(chan struct{}),
	}
	connected = true
	go client.monitor(interval, timeout)
	return client, nil
}

// closeWhenCanceled closes c when ctx is canceled and returns a stop function
// that must be called once the caller no longer wants that side effect.
func closeWhenCanceled(ctx context.Context, c io.Closer) func() {
	done := make(chan struct{})
	finished := make(chan struct{})
	go func() {
		defer close(finished)
		select {
		case <-ctx.Done():
			_ = c.Close()
		case <-done:
		}
	}()
	var once sync.Once
	return func() {
		once.Do(func() { close(done) })
		<-finished
	}
}

// Close stops all monitoring and closes the transport, SFTP and auth resources.
// Concurrent calls wait for the same cleanup, including any in-flight probe.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.terminate(nil)
	<-c.done
	return c.closeErr
}

// Stat returns file info for a remote path.
func (c *Client) Stat(remotePath string) (os.FileInfo, error) {
	return c.sftp.Stat(remotePath)
}

// ReadDir reads one remote directory level.
// Directories are returned before files; both groups sorted alphabetically.
func (c *Client) ReadDir(remotePath string) ([]*fs.FileEntry, error) {
	infos, err := c.sftp.ReadDir(remotePath)
	if err != nil {
		return nil, err
	}

	var dirs, files []*fs.FileEntry
	for _, info := range infos {
		if err := fs.CheckEntryName(info.Name()); err != nil {
			return nil, fmt.Errorf("list %s: %w", remotePath, err)
		}
		kind := fs.EntryFile
		switch {
		case info.IsDir():
			kind = fs.EntryDir
		case info.Mode()&os.ModeSymlink != 0:
			kind = fs.EntrySymlink
		}
		entry := &fs.FileEntry{
			Name:    info.Name(),
			Path:    path.Join(remotePath, info.Name()),
			Kind:    kind,
			Size:    info.Size(),
			ModTime: info.ModTime(),
			Mode:    info.Mode(),
		}
		if kind == fs.EntryDir {
			dirs = append(dirs, entry)
		} else {
			files = append(files, entry)
		}
	}

	sort.Slice(dirs, func(i, j int) bool { return dirs[i].Name < dirs[j].Name })
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return append(dirs, files...), nil
}

// Open opens a remote file for streaming reads.
func (c *Client) Open(remotePath string) (io.ReadCloser, error) {
	f, err := c.sftp.Open(remotePath)
	if err != nil {
		return nil, err
	}
	return f, nil
}

// firstRead is the largest read pkg/sftp sends as a single request.
const firstRead = 32 * 1024

// ReadFile reads the full content of a remote file.
//
// Every request waits one round trip for its answer. io.ReadAll starts with a
// 512-byte buffer and grows it step by step, which costs ten requests for a
// 10 KiB file. One request for a full packet returns most source files whole;
// larger files continue with WriteTo, which pipelines its requests.
func (c *Client) ReadFile(remotePath string) ([]byte, error) {
	f, err := c.sftp.Open(remotePath)
	if err != nil {
		return nil, err
	}
	data, readErr := readAll(f)
	closeErr := f.Close()
	return data, errors.Join(readErr, closeErr)
}

func readAll(f *pkgsftp.File) ([]byte, error) {
	first := make([]byte, firstRead)
	n, err := io.ReadFull(f, first)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		// Copy, so a small file does not keep the whole packet buffer alive.
		return append([]byte(nil), first[:n]...), nil
	}
	if err != nil {
		return first[:n], err
	}
	rest := bytes.NewBuffer(first)
	_, err = f.WriteTo(rest)
	return rest.Bytes(), err
}

// Upload atomically writes everything src yields to a remote path, creating
// parent directories as needed. The existing target is replaced only after the
// staged file has been written and closed successfully, and keeps its
// permission bits. A target that is not a regular file is refused.
func (c *Client) Upload(remotePath string, src io.Reader) error {
	dir := path.Dir(remotePath)
	known := c.knownDir(dir)
	if !known {
		if err := c.ensureDir(dir); err != nil {
			return err
		}
		c.setKnownDir(dir, true)
	}

	var mode os.FileMode
	preserveMode := false
	if info, statErr := c.sftp.Lstat(remotePath); statErr == nil {
		if !info.Mode().IsRegular() {
			return fmt.Errorf("remote target %s is not a regular file", remotePath)
		}
		mode = info.Mode().Perm()
		preserveMode = true
	} else if !os.IsNotExist(statErr) {
		return fmt.Errorf("stat remote %s: %w", remotePath, statErr)
	}

	stageBase, err := fs.StagingName(path.Base(remotePath))
	if err != nil {
		return err
	}
	stagePath := path.Join(path.Dir(remotePath), stageBase)
	dst, err := c.sftp.OpenFile(stagePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil && known && errors.Is(err, os.ErrNotExist) {
		// Someone removed the directory after this connection saw it. The
		// server refused to create the staging file, so nothing was written.
		c.setKnownDir(dir, false)
		if err := c.ensureDir(dir); err != nil {
			return err
		}
		c.setKnownDir(dir, true)
		dst, err = c.sftp.OpenFile(stagePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	}
	if err != nil {
		return fmt.Errorf("create staged remote file for %s: %w", remotePath, err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = c.sftp.Remove(stagePath)
		}
	}()

	_, copyErr := io.Copy(dst, src)
	var chmodErr error
	if copyErr == nil && preserveMode {
		chmodErr = dst.Chmod(mode)
	}
	closeErr := dst.Close()

	var transferErr error
	if copyErr != nil {
		transferErr = errors.Join(transferErr, fmt.Errorf("upload staged remote file for %s: %w", remotePath, copyErr))
	}
	if chmodErr != nil {
		transferErr = errors.Join(transferErr, fmt.Errorf("preserve remote mode for %s: %w", remotePath, chmodErr))
	}
	if closeErr != nil {
		transferErr = errors.Join(transferErr, fmt.Errorf("close staged remote file for %s: %w", remotePath, closeErr))
	}
	if transferErr != nil {
		return transferErr
	}

	if posixErr := c.sftp.PosixRename(stagePath, remotePath); posixErr != nil {
		if renameErr := c.sftp.Rename(stagePath, remotePath); renameErr != nil {
			return fmt.Errorf(
				"replace remote %s (posix rename: %v): %w",
				remotePath, posixErr, renameErr,
			)
		}
	}
	committed = true
	return nil
}

func (c *Client) knownDir(dir string) bool {
	c.dirMu.Lock()
	defer c.dirMu.Unlock()
	_, ok := c.dirs[dir]
	return ok
}

func (c *Client) setKnownDir(dir string, known bool) {
	c.dirMu.Lock()
	defer c.dirMu.Unlock()
	if !known {
		delete(c.dirs, dir)
		return
	}
	if c.dirs == nil {
		c.dirs = map[string]struct{}{}
	}
	c.dirs[dir] = struct{}{}
}

// ensureDir creates remotePath and all missing parent directories.
// It is more resilient than sftp.MkdirAll: it walks each path component
// individually and uses Stat to skip components that already exist, working
// around SFTP servers that return "not a directory" instead of "not found"
// for missing path segments.
func (c *Client) ensureDir(remotePath string) error {
	if err := c.sftp.MkdirAll(remotePath); err == nil {
		return nil
	}
	parts := strings.Split(remotePath, "/")
	current := ""
	for _, part := range parts {
		if part == "" {
			if current == "" {
				current = "/"
			}
			continue
		}
		if current == "/" {
			current = "/" + part
		} else {
			current = current + "/" + part
		}
		info, err := c.sftp.Stat(current)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("ensureDir: %s exists but is not a directory", current)
			}
			continue
		}
		if mkErr := c.sftp.Mkdir(current); mkErr != nil {
			// re-stat: might have been created concurrently
			if info2, statErr := c.sftp.Stat(current); statErr == nil && info2.IsDir() {
				continue
			}
			return fmt.Errorf("mkdir %s: %w", current, mkErr)
		}
	}
	return nil
}

// DeleteFile removes a file on the remote host.
func (c *Client) DeleteFile(remotePath string) error {
	return c.sftp.Remove(remotePath)
}

// maxParallel is how many files a sync transfers at once. Every transfer is
// a handful of requests that each wait a round trip, and the requests of
// different files share the connection.
const maxParallel = 16

// MaxParallel reports how many transfers the connection runs at once.
func (c *Client) MaxParallel() int { return maxParallel }

// maxWalkRequests is how many directories of a level are listed at once. The
// requests share the connection, so each one only adds a round trip in flight.
const maxWalkRequests = 16

// Walk lists remoteRoot and the directories below it level by level; see
// remote.Client. A root that is not a directory, such as a symlink to one,
// is not listed, matching the local walker.
func (c *Client) Walk(remoteRoot string, visit func([]fs.Listing) ([]string, error), activity func() error) error {
	info, err := c.sftp.Lstat(remoteRoot)
	if err != nil {
		return fmt.Errorf("walk %s: %w", remoteRoot, err)
	}
	if activity != nil {
		if err := activity(); err != nil {
			return err
		}
	}
	if !info.IsDir() {
		return nil
	}
	for level := []string{remoteRoot}; len(level) > 0; {
		listings, err := c.listLevel(level, activity)
		if err != nil {
			return err
		}
		next, err := visit(listings)
		if err != nil {
			return err
		}
		level = level[:0]
		for _, dir := range next {
			if !fs.ShouldSkipDir(path.Base(dir)) {
				level = append(level, dir)
			}
		}
	}
	return nil
}

// listLevel lists every directory in dirs and keeps their order. A listing
// error on any directory is returned rather than skipped: swallowing it would
// silently drop that subtree, so its files would never be compared or synced.
func (c *Client) listLevel(dirs []string, activity func() error) ([]fs.Listing, error) {
	listings := make([]fs.Listing, len(dirs))
	var mu sync.Mutex
	var firstErr error
	failed := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return firstErr != nil
	}
	jobs := make(chan int)
	var wg sync.WaitGroup
	for range min(maxWalkRequests, len(dirs)) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				if failed() {
					continue
				}
				entries, err := c.ReadDir(dirs[i])
				if err != nil {
					err = fmt.Errorf("walk %s: %w", dirs[i], err)
				} else if activity != nil {
					err = activity()
				}
				if err != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = err
					}
					mu.Unlock()
					continue
				}
				// SFTP names every entry and reports the attributes of Stat.
				listings[i] = fs.Listing{Dir: dirs[i], Entries: entries, Exact: true, Complete: true}
			}
		}()
	}
	for i := range dirs {
		jobs <- i
	}
	close(jobs)
	wg.Wait()
	return listings, firstErr
}
