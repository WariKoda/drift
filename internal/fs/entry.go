// Package fs defines the shared FileEntry type used for both local and remote
// files, confines local file access to the project root and classifies project
// paths for browser visibility and sync scope.
package fs

import (
	"fmt"
	"io/fs"
	"strings"
	"time"
)

// CheckEntryName rejects a directory-listing name that is not one path
// component. A remote host supplies these names, and they are joined onto the
// listed directory: "..", or a name with a slash, would make the result point
// outside that directory, so a comparison of one folder could reach the rest
// of the project.
func CheckEntryName(name string) error {
	if name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00") {
		return fmt.Errorf("listing contains the entry name %q, which is not a single path component", name)
	}
	return nil
}

// EntryKind classifies a filesystem entry.
type EntryKind int

const (
	EntryFile EntryKind = iota
	EntryDir
	EntrySymlink
)

// FileEntry represents a single file or directory, local or remote.
type FileEntry struct {
	Name     string
	Path     string // absolute path (local or remote)
	Kind     EntryKind
	Size     int64
	ModTime  time.Time
	Mode     fs.FileMode
	Class    PathClass // browser visibility and sync-scope classification
	Unmapped bool      // remote entry cannot be translated into the local project

	// Tree metadata (used by the browser TUI)
	Depth    int
	Expanded bool // directories only
	Children []*FileEntry
	Parent   *FileEntry
}

// Listing is one directory of a remote walk.
type Listing struct {
	Dir     string
	Entries []*FileEntry
	// Exact reports that size and modification time of every entry are what
	// a Stat of it would return, so the entry can stand in for that Stat.
	// An FTP LIST without MLSD gives times to the minute in server time.
	Exact bool
	// Complete reports that Entries names everything in Dir, so a name that
	// is absent proves a missing file. FTP servers may hide dot files.
	Complete bool
}

// SelectionState tracks which entries are marked by the user.
type SelectionState struct {
	Marked map[string]struct{} // keyed by FileEntry.Path
}

// NewSelectionState returns an empty SelectionState.
func NewSelectionState() *SelectionState {
	return &SelectionState{Marked: make(map[string]struct{})}
}

// Toggle marks an entry if unmarked, or unmarks it if already marked.
func (s *SelectionState) Toggle(path string) {
	if _, ok := s.Marked[path]; ok {
		delete(s.Marked, path)
	} else {
		s.Marked[path] = struct{}{}
	}
}

// IsMarked returns true if the path is currently marked.
func (s *SelectionState) IsMarked(path string) bool {
	_, ok := s.Marked[path]
	return ok
}

// Clear removes all marks.
func (s *SelectionState) Clear() {
	s.Marked = make(map[string]struct{})
}

// Count returns the number of marked entries.
func (s *SelectionState) Count() int {
	return len(s.Marked)
}

// Clone returns an independent snapshot of the current marks.
func (s *SelectionState) Clone() *SelectionState {
	clone := NewSelectionState()
	if s == nil {
		return clone
	}
	for path := range s.Marked {
		clone.Marked[path] = struct{}{}
	}
	return clone
}
