package sync

import (
	"context"
	"errors"
	"fmt"
	"net/textproto"
	"strings"
	"sync"

	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/log"
	"github.com/WariKoda/drift/internal/progress"
	"github.com/WariKoda/drift/internal/remote"
	"github.com/WariKoda/drift/internal/tlstrust"
)

// Item is one planned operation on a local/remote file pair.
type Item struct {
	LocalPath  string
	RemotePath string
	Decision   Decision
}

// Failure describes one failed operation.
type Failure struct {
	Operation string
	Path      string
	Reason    string
	Err       error
}

// Result reports what a run confirmed. Completed holds indexes into the items
// passed to Run, in ascending order, and Failures follows the order of the
// items; an item that a stop kept from starting is neither.
type Result struct {
	Completed []int
	Failures  []Failure
	// Err is context.Canceled after cancellation or the terminal connection
	// failure that stopped the run; nil when every item was attempted.
	Err error
}

// Run executes items over conn and root, as many at once as the connection
// allows and otherwise in order. It starts no further item once ctx is
// canceled, the connection has failed or an item failed on a certificate;
// items already running end on their own. Nothing is retried: a write that
// failed on a dead connection may have reached the server, so its failure
// says so. prog counts every attempted or skipped item and may be nil.
func Run(ctx context.Context, conn remote.Client, root *fs.Root, items []Item, prog *progress.Tracker) Result {
	type outcome struct {
		completed bool
		failure   *Failure
	}
	outcomes := make([]outcome, len(items))

	var mu sync.Mutex
	next := 0
	untrusted := false // an item failed on a certificate
	// claim hands out the next item. The check sits right before the item
	// runs, so with one worker nothing starts after a stop.
	claim := func() (int, bool) {
		mu.Lock()
		defer mu.Unlock()
		if untrusted || next >= len(items) || ctx.Err() != nil || connectionError(conn) != nil {
			return 0, false
		}
		next++
		return next - 1, true
	}

	work := func() {
		for {
			i, ok := claim()
			if !ok {
				return
			}
			item := items[i]
			op, failurePath, err := runItem(conn, root, item)
			if op == "" {
				prog.Inc()
				continue
			}
			err = OperationError(conn, err)
			// Canceling closes the connection under a running item, so its
			// failure then says nothing about the item. A connection that
			// failed on its own is different: whoever watches it cancels the
			// run as soon as the loss shows, often before the items on it
			// return, and their outcome is unknown either way. Close leaves
			// Err nil, a loss sets it.
			if ctx.Err() != nil && (err == nil || conn.Err() == nil) {
				if err == nil {
					outcomes[i].completed = true
					prog.Inc()
				}
				return
			}
			if err == nil {
				log.Debug("sync file ok", "op", op, "local", item.LocalPath, "remote", item.RemotePath)
				outcomes[i].completed = true
				prog.Inc()
				continue
			}
			log.Error("sync file", "op", op, "local", item.LocalPath, "remote", item.RemotePath, "err", err)
			reason := strings.Join(strings.Fields(err.Error()), " ")
			var protocolErr *textproto.Error
			if conn.Err() == nil && errors.As(err, &protocolErr) {
				reason = protocolErr.Error()
			}
			outcomes[i].failure = &Failure{Operation: op, Path: failurePath, Reason: reason, Err: err}
			var verificationErr *tlstrust.VerificationError
			if errors.As(err, &verificationErr) {
				mu.Lock()
				untrusted = true
				mu.Unlock()
			}
			prog.Inc()
		}
	}

	workers := min(max(conn.MaxParallel(), 1), len(items))
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			work()
		}()
	}
	wg.Wait()

	var result Result
	for i, outcome := range outcomes {
		if outcome.completed {
			result.Completed = append(result.Completed, i)
		}
		if outcome.failure != nil {
			result.Failures = append(result.Failures, *outcome.failure)
		}
	}
	if ctx.Err() != nil {
		result.Err = context.Canceled
	} else {
		result.Err = connectionError(conn)
	}
	return result
}

// runItem executes one item. It returns an empty operation for an item with
// nothing to do.
func runItem(conn remote.Client, root *fs.Root, item Item) (op, failurePath string, err error) {
	switch item.Decision {
	case DecisionUpload:
		return "upload", item.LocalPath, uploadFile(conn, root, item.LocalPath, item.RemotePath)
	case DecisionDownload:
		return "download", item.RemotePath, downloadFile(conn, root, item.RemotePath, item.LocalPath)
	case DecisionDeleteLocal:
		return "delete local", item.LocalPath, root.Remove(item.LocalPath)
	case DecisionDeleteRemote:
		return "delete remote", item.RemotePath, conn.DeleteFile(item.RemotePath)
	default:
		return "", "", nil
	}
}

// OperationError keeps the operation error and the terminal cause. A failed
// write may have reached the server, so retrying requires a fresh comparison.
func OperationError(conn remote.Client, err error) error {
	if err != nil && conn.Err() != nil {
		return fmt.Errorf("outcome unknown; compare again before syncing: %w", errors.Join(err, conn.Err()))
	}
	return err
}

// connectionError reports a terminal monitor failure or a closed connection.
func connectionError(conn remote.Client) error {
	if err := conn.Err(); err != nil {
		return err
	}
	select {
	case <-conn.Done():
		return errors.New("connection is closed")
	default:
		return nil
	}
}

// uploadFile streams the local file at localPath to remotePath. The local file
// is opened inside the project root, so a symlinked path component pointing out
// of the project fails the upload instead of shipping a file from outside it.
func uploadFile(conn remote.Client, root *fs.Root, localPath, remotePath string) error {
	src, err := root.Open(localPath)
	if err != nil {
		return fmt.Errorf("open local %s: %w", localPath, err)
	}
	uploadErr := conn.Upload(remotePath, src)
	closeErr := src.Close()
	if err := errors.Join(uploadErr, closeErr); err != nil {
		return fmt.Errorf("upload %s to %s: %w", localPath, remotePath, err)
	}
	return nil
}

// downloadFile writes the remote file at remotePath to localPath inside the
// project root. WriteAtomic closes the remote stream, so a transfer that only
// fails on close never reaches the target file. Neither does one that ends
// before the size the server reports: over FTP nothing else proves that the
// stream ended where the file ends.
func downloadFile(conn remote.Client, root *fs.Root, remotePath, localPath string) error {
	info, err := conn.Stat(remotePath)
	if err != nil {
		return fmt.Errorf("stat remote %s: %w", remotePath, err)
	}
	src, err := conn.Open(remotePath)
	if err != nil {
		return fmt.Errorf("open remote %s: %w", remotePath, err)
	}
	if err := root.WriteAtomic(localPath, remote.Exact(src, remotePath, info.Size())); err != nil {
		return fmt.Errorf("download %s to %s: %w", remotePath, localPath, err)
	}
	return nil
}
