package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/log"
	"github.com/WariKoda/drift/internal/remote"
)

// ErrIdleTimeout distinguishes a stalled comparison from user cancellation.
var ErrIdleTimeout = errors.New("diff comparison inactivity timeout")

const defaultIdleTimeout = 60 * time.Second

// loadActivity serializes timeout, cancellation and successful ownership transfer.
// Close runs outside the lock, independently for each connection.
type loadActivity struct {
	mu         sync.Mutex
	ctx        context.Context
	cancel     context.CancelCauseFunc
	timer      *time.Timer
	stopCancel func() bool
	timeout    time.Duration
	last       time.Time
	finished   bool
	owned      map[io.Closer]struct{}
}

func newLoadActivity(parent context.Context, timeout time.Duration) *loadActivity {
	ctx, cancel := context.WithCancelCause(parent)
	a := &loadActivity{ctx: ctx, cancel: cancel, timeout: timeout, last: time.Now(), owned: make(map[io.Closer]struct{})}
	a.mu.Lock()
	a.timer = time.AfterFunc(timeout, a.expire)
	a.stopCancel = context.AfterFunc(ctx, func() { a.finish(false) })
	a.mu.Unlock()
	return a
}

func (a *loadActivity) touch() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.finished && a.ctx.Err() == nil {
		a.last = time.Now()
	}
}

func (a *loadActivity) checkpoint() error {
	if err := context.Cause(a.ctx); err != nil {
		return err
	}
	a.touch()
	return nil
}

func (a *loadActivity) expire() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.finished || a.ctx.Err() != nil {
		return
	}
	if remaining := a.timeout - time.Since(a.last); remaining > 0 {
		a.timer.Reset(remaining)
		return
	}
	a.cancel(fmt.Errorf("%w: no progress for %s", ErrIdleTimeout, a.timeout))
}

func (a *loadActivity) own(c io.Closer) {
	a.mu.Lock()
	rejected := a.finished || a.ctx.Err() != nil
	if !rejected {
		a.owned[c] = struct{}{}
	}
	a.mu.Unlock()
	if rejected {
		go closeLoadResource(c)
	}
}

func closeLoadResource(c io.Closer) {
	if err := c.Close(); err != nil {
		log.Error("close diff load connection failed", "err", err)
	}
}

// finish(true) releases resources only if neither cancellation nor timeout won.
func (a *loadActivity) finish(success bool) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	err := context.Cause(a.ctx)
	if a.finished {
		return err
	}
	a.finished = true
	a.timer.Stop()
	if a.stopCancel != nil {
		a.stopCancel()
	}
	if !success || err != nil {
		for c := range a.owned {
			go closeLoadResource(c)
		}
	}
	a.owned = nil
	return err
}

type loadClient struct {
	remote.Client
	activity *loadActivity
}

func (c *loadClient) Stat(path string) (os.FileInfo, error) {
	if err := context.Cause(c.activity.ctx); err != nil {
		return nil, err
	}
	info, err := c.Client.Stat(path)
	c.activity.touch()
	return info, err
}

func (c *loadClient) Open(path string) (io.ReadCloser, error) {
	if err := context.Cause(c.activity.ctx); err != nil {
		return nil, err
	}
	r, err := c.Client.Open(path)
	if err != nil {
		return nil, err
	}
	c.activity.touch()
	return &loadReader{ReadCloser: r, activity: c.activity}, nil
}

// firstRead is the largest read an SFTP client sends as a single request.
const firstRead = 32 * 1024

// ReadFile reads through the tracked reader so a long transfer keeps reporting
// progress. Over SFTP every Read waits one round trip, and io.ReadAll starts
// with a 512-byte buffer: one full-packet read returns most source files
// whole, and larger ones continue with the reader's pipelined WriteTo.
func (c *loadClient) ReadFile(path string) ([]byte, error) {
	r, err := c.Open(path)
	if err != nil {
		return nil, err
	}
	data, readErr := readAllTracked(r)
	return data, errors.Join(readErr, r.Close())
}

func readAllTracked(r io.Reader) ([]byte, error) {
	first := make([]byte, firstRead)
	n, err := io.ReadFull(r, first)
	if err == io.EOF || err == io.ErrUnexpectedEOF {
		// Copy, so a small file does not keep the whole packet buffer alive.
		return append([]byte(nil), first[:n]...), nil
	}
	if err != nil {
		return first[:n], err
	}
	rest := bytes.NewBuffer(first)
	_, err = io.Copy(rest, r)
	return rest.Bytes(), err
}

type loadReader struct {
	io.ReadCloser
	activity *loadActivity
}

func (r *loadReader) Read(p []byte) (int, error) {
	if err := context.Cause(r.activity.ctx); err != nil {
		return 0, err
	}
	n, err := r.ReadCloser.Read(p)
	if n > 0 {
		r.activity.touch()
	}
	return n, err
}

// WriteTo keeps the bulk transfer of the wrapped reader. pkg/sftp sends many
// read requests at once there; through Read alone, io.Copy would fetch one
// 32 KiB packet per round trip. Readers without WriteTo are copied as before.
func (r *loadReader) WriteTo(w io.Writer) (int64, error) {
	if err := context.Cause(r.activity.ctx); err != nil {
		return 0, err
	}
	source, ok := r.ReadCloser.(io.WriterTo)
	if !ok {
		// Hide WriteTo from io.Copy, which would call this method again.
		return io.Copy(w, struct{ io.Reader }{r})
	}
	return source.WriteTo(&loadWriter{Writer: w, activity: r.activity})
}

// loadWriter reports every delivered chunk and stops a transfer whose
// comparison was canceled or timed out.
type loadWriter struct {
	io.Writer
	activity *loadActivity
}

func (w *loadWriter) Write(p []byte) (int, error) {
	if err := context.Cause(w.activity.ctx); err != nil {
		return 0, err
	}
	n, err := w.Writer.Write(p)
	if n > 0 {
		w.activity.touch()
	}
	return n, err
}

// Walk counts every listing as progress, so a tree of empty directories does
// not look like a stalled comparison.
func (c *loadClient) Walk(root string, visit func([]fs.Listing) ([]string, error), _ func() error) error {
	if err := context.Cause(c.activity.ctx); err != nil {
		return err
	}
	return c.Client.Walk(root, visit, c.activity.checkpoint)
}

func (a *loadActivity) walkLocal(root string, fn func(string) error) error {
	return a.walkLocalScope(root, nil, true, nil, fn)
}

// walkLocalScope calls fn for every regular file below root. It walks level by
// level and classifies all directories of a level together: one Git process
// per level instead of one per directory. A directory is classified before it
// is read, so an excluded one is never opened. Symlinks are not followed, and
// the order of the calls carries no meaning.
func (a *loadActivity) walkLocalScope(root string, classifier *fs.Classifier, includeIgnored bool, skippedDir func(string, fs.PathClass), fn func(string) error) error {
	if cause := context.Cause(a.ctx); cause != nil {
		return cause
	}
	a.touch()
	info, err := os.Lstat(root)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		if !info.Mode().IsRegular() {
			return nil
		}
		return fn(root)
	}
	for level := []string{root}; len(level) > 0; {
		var subdirs []string
		for _, dir := range level {
			if cause := context.Cause(a.ctx); cause != nil {
				return cause
			}
			a.touch()
			entries, err := os.ReadDir(dir)
			if err != nil {
				return err
			}
			for _, entry := range entries {
				path := filepath.Join(dir, entry.Name())
				if entry.IsDir() {
					subdirs = append(subdirs, path)
					continue
				}
				if cause := context.Cause(a.ctx); cause != nil {
					return cause
				}
				a.touch()
				info, err := entry.Info()
				if err != nil {
					return err
				}
				if !info.Mode().IsRegular() {
					continue
				}
				if err := fn(path); err != nil {
					return err
				}
			}
		}
		classes := make([]fs.PathClass, len(subdirs))
		if classifier != nil && len(subdirs) > 0 {
			candidates := make([]fs.ClassifyCandidate, len(subdirs))
			for i, dir := range subdirs {
				candidates[i] = fs.ClassifyCandidate{Path: dir, IsDir: true}
			}
			if classes, err = classifier.ClassifyBatch(a.ctx, candidates); err != nil {
				return err
			}
		}
		level = level[:0]
		for i, dir := range subdirs {
			class := classes[i]
			if class.HardExcluded || fs.ShouldSkipDir(filepath.Base(dir)) || (class.Ignored && !includeIgnored) {
				if skippedDir != nil {
					skippedDir(dir, class)
				}
				continue
			}
			level = append(level, dir)
		}
	}
	return nil
}
