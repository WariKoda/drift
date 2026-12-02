package sync

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/ftptest"
	"github.com/WariKoda/drift/internal/progress"
	"github.com/WariKoda/drift/internal/remote"
	"github.com/WariKoda/drift/internal/sshtest"
	"github.com/WariKoda/drift/internal/tlstrust"
)

// observedClient passes every call to a real connection and records how the
// uploads overlap and in which order they start.
type observedClient struct {
	remote.Client
	// started runs at the start of every upload with its number, from 1.
	started func(n int)

	mu     sync.Mutex
	active int
	peak   int
	order  []string
}

func (c *observedClient) Upload(remotePath string, src io.Reader) error {
	c.mu.Lock()
	c.active++
	c.peak = max(c.peak, c.active)
	c.order = append(c.order, remotePath)
	n := len(c.order)
	c.mu.Unlock()
	if c.started != nil {
		c.started(n)
	}
	// Long enough for the other workers to start theirs.
	time.Sleep(2 * time.Millisecond)
	err := c.Client.Upload(remotePath, src)
	c.mu.Lock()
	c.active--
	c.mu.Unlock()
	return err
}

func sftpRun(t *testing.T) (*observedClient, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	remoteDir := t.TempDir()
	return &observedClient{Client: perfConnect(t, sshtest.Start(t, remoteDir))}, remoteDir
}

// Over SFTP the files of a sync share the connection. Each waits several
// round trips, so running them one after the other left the link idle.
func TestRunTransfersSeveralFilesAtOnce(t *testing.T) {
	conn, remoteDir := sftpRun(t)
	root, items := perfUploads(t, remoteDir, 60, 512)
	tracker := progress.NewTracker("Syncing files…")

	result := Run(context.Background(), conn, root, items, tracker)

	if result.Err != nil || len(result.Failures) != 0 {
		t.Fatalf("result = %+v", result)
	}
	want := make([]int, len(items))
	for i := range want {
		want[i] = i
	}
	if !slices.Equal(result.Completed, want) {
		t.Fatalf("completed = %v, want every item in ascending order", result.Completed)
	}
	for _, item := range items {
		local, err := os.ReadFile(item.LocalPath)
		if err != nil {
			t.Fatal(err)
		}
		if remote, err := os.ReadFile(item.RemotePath); err != nil || string(remote) != string(local) {
			t.Fatalf("%s: %v, content differs", item.RemotePath, err)
		}
	}
	if conn.peak < 2 || conn.peak > conn.MaxParallel() {
		t.Fatalf("at most %d uploads ran at once, want several and no more than %d", conn.peak, conn.MaxParallel())
	}
	if p, _ := tracker.Snapshot(); p.Done != len(items) {
		t.Fatalf("progress done = %d, want %d", p.Done, len(items))
	}
}

func TestRunReportsParallelFailuresInItemOrder(t *testing.T) {
	conn, remoteDir := sftpRun(t)
	root, items := perfUploads(t, remoteDir, 40, 64)
	var missing []int
	for i := range items {
		if i%7 == 3 {
			if err := os.Remove(items[i].LocalPath); err != nil {
				t.Fatal(err)
			}
			missing = append(missing, i)
		}
	}

	result := Run(context.Background(), conn, root, items, nil)

	if result.Err != nil || len(result.Completed) != len(items)-len(missing) || !slices.IsSorted(result.Completed) {
		t.Fatalf("completed = %v, error %v", result.Completed, result.Err)
	}
	if len(result.Failures) != len(missing) {
		t.Fatalf("failures = %+v, want %d", result.Failures, len(missing))
	}
	for n, index := range missing {
		if failure := result.Failures[n]; failure.Operation != "upload" || failure.Path != items[index].LocalPath {
			t.Fatalf("failure %d = %+v, want the upload of %s", n, failure, items[index].LocalPath)
		}
		if slices.Contains(result.Completed, index) {
			t.Fatalf("item %d failed and is reported as completed", index)
		}
	}
}

// After a cancellation no further item starts. What was running ends on its
// own, and the result names exactly the files that reached the server.
func TestRunStartsNothingAfterCancellation(t *testing.T) {
	conn, remoteDir := sftpRun(t)
	root, items := perfUploads(t, remoteDir, 120, 64)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const stopAt = 20
	conn.started = func(n int) {
		if n == stopAt {
			cancel()
		}
	}

	result := Run(ctx, conn, root, items, nil)

	if !errors.Is(result.Err, context.Canceled) || len(result.Failures) != 0 {
		t.Fatalf("result = %+v, want a cancellation without failures", result)
	}
	if started := len(conn.order); started < stopAt || started > stopAt+conn.MaxParallel() {
		t.Fatalf("%d uploads started, want %d plus at most the ones already claimed", started, stopAt)
	}
	if len(result.Completed) == 0 || len(result.Completed) > len(conn.order) || !slices.IsSorted(result.Completed) {
		t.Fatalf("completed = %v with %d uploads started", result.Completed, len(conn.order))
	}
	for i, item := range items {
		_, err := os.Stat(item.RemotePath)
		if exists := err == nil; exists != slices.Contains(result.Completed, i) {
			t.Fatalf("item %d: on the server = %v, which the list of completed items contradicts", i, exists)
		}
	}
}

// lostClient is a connection that fails while uploads run on it. Each upload
// reports its start, waits for release and then fails.
type lostClient struct {
	remote.Client
	started func()
	lost    chan struct{} // closed when the connection has failed
	release chan struct{} // closed when the uploads may return
}

func (c *lostClient) Err() error {
	select {
	case <-c.lost:
		return errors.New("connection lost")
	default:
		return c.Client.Err()
	}
}

func (c *lostClient) Upload(string, io.Reader) error {
	c.started()
	<-c.release
	return io.ErrUnexpectedEOF
}

// A lost connection interrupts every transfer that runs on it, and the diff
// view cancels the sync before they return. Each of them must appear as a
// failure with an unknown outcome, in item order, and nothing further starts.
func TestRunReportsEveryTransferALostConnectionInterrupted(t *testing.T) {
	real, remoteDir := sftpRun(t)
	conn := &lostClient{Client: real.Client, lost: make(chan struct{}), release: make(chan struct{})}
	root, items := perfUploads(t, remoteDir, 40, 64)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inFlight := conn.MaxParallel()
	var started sync.WaitGroup
	started.Add(inFlight)
	conn.started = started.Done
	go func() {
		started.Wait()
		close(conn.lost)
		cancel()
		close(conn.release)
	}()

	result := Run(ctx, conn, root, items, nil)

	if len(result.Completed) != 0 || len(result.Failures) != inFlight || !errors.Is(result.Err, context.Canceled) {
		t.Fatalf("result = %d completed, %d failures, error %v; want %d failures after a cancellation", len(result.Completed), len(result.Failures), result.Err, inFlight)
	}
	for i, failure := range result.Failures {
		if failure.Path != items[i].LocalPath || !strings.Contains(failure.Err.Error(), "outcome unknown") {
			t.Fatalf("failure %d = %+v, want item %d with an unknown outcome", i, failure, i)
		}
	}
}

// oneAtATime is a connection that reports room for a single transfer.
type oneAtATime struct{ *observedClient }

func (oneAtATime) MaxParallel() int { return 1 }

// A connection that handles one transfer at a time gets its items in order,
// one after the other, exactly as before transfers ran in parallel.
func TestRunKeepsItemOrderOnAConnectionForOneTransfer(t *testing.T) {
	observed, remoteDir := sftpRun(t)
	root, items := perfUploads(t, remoteDir, 25, 64)

	result := Run(context.Background(), oneAtATime{observed}, root, items, nil)

	if result.Err != nil || len(result.Completed) != len(items) {
		t.Fatalf("result = %+v", result)
	}
	if observed.peak != 1 {
		t.Fatalf("%d uploads overlapped on a connection for one transfer", observed.peak)
	}
	for i, item := range items {
		if observed.order[i] != item.RemotePath {
			t.Fatalf("upload %d was %s, want %s", i, observed.order[i], item.RemotePath)
		}
	}
}

// An FTP client spreads its transfers over a small pool of connections.
func TestRunTransfersOverTheFTPPool(t *testing.T) {
	server := ftptest.Start(t, 16)
	conn := &observedClient{Client: connect(t, server.Host(t))}
	root, items := perfUploads(t, "/site", 40, 64)

	result := Run(context.Background(), conn, root, items, nil)

	if result.Err != nil || len(result.Failures) != 0 || len(result.Completed) != len(items) {
		t.Fatalf("result = %+v", result)
	}
	if conn.peak < 2 || conn.peak > conn.MaxParallel() {
		t.Fatalf("at most %d uploads ran at once, want several and no more than %d", conn.peak, conn.MaxParallel())
	}
	for _, item := range items {
		if content, ok := server.File(filepath.ToSlash(item.RemotePath)); !ok || len(content) != 64 {
			t.Fatalf("%s on the server = %d bytes, %v", item.RemotePath, len(content), ok)
		}
	}
	if logins := server.AcceptedSessions(); logins < 2 || logins > conn.MaxParallel() {
		t.Fatalf("server saw %d logins, want several and no more than %d", logins, conn.MaxParallel())
	}
}

// untrustedAt wraps a real connection and returns a TLS certificate
// verification failure on the failAt-th upload, leaving the control connection
// error nil (as happens when a data channel presents an unexpected certificate).
type untrustedAt struct {
	*observedClient
	failAt int
}

func (u *untrustedAt) MaxParallel() int { return 1 }

func (u *untrustedAt) Upload(remotePath string, src io.Reader) error {
	u.mu.Lock()
	n := len(u.order) + 1
	u.mu.Unlock()
	if n == u.failAt {
		u.mu.Lock()
		u.order = append(u.order, remotePath)
		u.mu.Unlock()
		return &tlstrust.VerificationError{
			Challenge: tlstrust.Challenge{
				Endpoint: tlstrust.Endpoint{Protocol: "ftps", Hostname: "127.0.0.1", Port: 21},
				Problems: []tlstrust.Problem{tlstrust.ProblemCertificateChange},
			},
		}
	}
	return u.observedClient.Upload(remotePath, src)
}

// After a certificate verification error no further item may start, even when
// the control connection itself has not reported a terminal loss.
func TestRunStartsNothingAfterCertificateFailure(t *testing.T) {
	observed, remoteDir := sftpRun(t)
	conn := &untrustedAt{observedClient: observed, failAt: 2}
	root, items := perfUploads(t, remoteDir, 6, 64)

	result := Run(context.Background(), conn, root, items, nil)

	if result.Err != nil {
		t.Fatalf("result.Err = %v, want nil (failure is per-item)", result.Err)
	}
	if !slices.Equal(result.Completed, []int{0}) {
		t.Fatalf("completed = %v, want [0]", result.Completed)
	}
	if len(result.Failures) != 1 || result.Failures[0].Path != items[1].LocalPath {
		t.Fatalf("failures = %+v, want only item 1", result.Failures)
	}
	var verificationErr *tlstrust.VerificationError
	if !errors.As(result.Failures[0].Err, &verificationErr) {
		t.Fatalf("failure error = %v, want *tlstrust.VerificationError", result.Failures[0].Err)
	}
	if len(observed.order) != 2 {
		t.Fatalf("%d uploads started, want 2 (no item may start after certificate failure)", len(observed.order))
	}
}
