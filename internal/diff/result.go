// Package diff compares local and remote files, produces structured diff results
// and prepares them for display: hunks, folds, word and syntax highlights and
// rendered rows.
package diff

import (
	"strconv"
	"time"

	"github.com/WariKoda/drift/internal/imagefile"
)

// LineKind classifies a line in a unified diff.
type LineKind int

const (
	LineEqual   LineKind = iota
	LineAdded            // present on remote, absent on local
	LineRemoved          // present on local, absent on remote
)

// DiffLine holds one line of a unified diff sequence.
type DiffLine struct {
	Text      string
	Kind      LineKind
	LocalNum  int // 0 = this side has no number
	RemoteNum int
}

// DiffResult is the comparison output for a single file pair.
type DiffResult struct {
	LocalPath  string
	RemotePath string
	Lines      []DiffLine

	LocalOnly  bool // file exists only locally (not on remote)
	RemoteOnly bool // file exists only on remote

	Binary bool
	// LocalImage and RemoteImage describe raster images read for the
	// comparison. Files above the text size limit are not read, so they stay nil.
	LocalImage  *imagefile.Info
	RemoteImage *imagefile.Info
	ContentDiff bool // content differs but has no renderable line diff
	// ContentRead reports whether both sides were read to verify equality or
	// compute the diff. Fast-path metadata matches leave this false.
	ContentRead bool
	SizeLocal   int64
	SizeRemote  int64
	ModLocal    time.Time
	ModRemote   time.Time

	// Cached statistics over Lines. Lines is never mutated after Compare
	// builds it, so these are computed once (lazily) and reused. Scanning the
	// line slice on every frame/query was a measurable cost for large files.
	statsReady    bool
	differs       bool
	added         int
	removed       int
	maxLineNumber int
	longestChange int
}

// ensureStats computes and caches the statistics over Lines in a single pass.
//
// Safe without locking: a DiffResult is owned by exactly one goroutine while
// being compared, and Bubble Tea runs Update and View sequentially, so there is
// never concurrent access to the same result.
func (r *DiffResult) ensureStats() {
	if r.statsReady {
		return
	}
	r.statsReady = true
	if r.LocalOnly || r.RemoteOnly || r.ContentDiff {
		r.differs = true
	}
	for _, l := range r.Lines {
		r.maxLineNumber = max(r.maxLineNumber, l.LocalNum, l.RemoteNum)
		switch l.Kind {
		case LineAdded:
			r.added++
			r.differs = true
		case LineRemoved:
			r.removed++
			r.differs = true
		}
		if l.Kind != LineEqual {
			r.longestChange = max(r.longestChange, len(l.Text))
		}
	}
}

// HasDiff returns true if the files differ in any way.
func (r *DiffResult) HasDiff() bool {
	r.ensureStats()
	return r.differs
}

// Counts returns the number of added and removed lines.
func (r *DiffResult) Counts() (added, removed int) {
	r.ensureStats()
	return r.added, r.removed
}

// LongestChange returns the byte length of the longest added or removed line.
func (r *DiffResult) LongestChange() int {
	r.ensureStats()
	return r.longestChange
}

// LineNumberWidth remains stable across viewport and fold changes.
func (r *DiffResult) LineNumberWidth() int {
	r.ensureStats()
	return max(4, len(strconv.Itoa(r.maxLineNumber)))
}

// Session pairs a browser selection entry with its loaded DiffResult.
type Session struct {
	LocalPath  string
	RemotePath string
	Result     *DiffResult
	Loaded     bool
	Err        error
}
