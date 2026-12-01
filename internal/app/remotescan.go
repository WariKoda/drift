package app

import (
	"context"
	"fmt"
	"os"
	"path"
	"time"

	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/pathmap"
	"github.com/WariKoda/drift/internal/remote"
)

// remoteScan walks remote directories for a comparison and remembers what
// their listings said, so the comparison does not ask the server again for
// every file.
type remoteScan struct {
	ctx            context.Context
	conn           remote.Client
	mapper         *pathmap.Mapper
	classifier     *fs.Classifier
	includeIgnored bool
	// skipped reports a directory that was left out, by its local path.
	skipped func(localPath string, class fs.PathClass)

	// known maps a remote file to what a Stat of it would return.
	known map[string]os.FileInfo
	// listed maps a directory whose listing was complete to the names in it.
	listed map[string]map[string]struct{}
}

// walk calls file for every regular file below remoteRoot. A directory whose
// local counterpart is hard-excluded or ignored is not listed at all: Git
// cannot re-include anything below an ignored directory, so every file in it
// would be dropped by the classification anyway.
func (s *remoteScan) walk(remoteRoot string, file func(remotePath string) error) error {
	return s.conn.Walk(remoteRoot, func(level []fs.Listing) ([]string, error) {
		var dirs []string
		for _, listing := range level {
			var names map[string]struct{}
			if listing.Complete {
				names = make(map[string]struct{}, len(listing.Entries))
				s.listed[listing.Dir] = names
			}
			for _, entry := range listing.Entries {
				if names != nil {
					names[entry.Name] = struct{}{}
				}
				switch {
				case entry.Kind == fs.EntryDir:
					dirs = append(dirs, entry.Path)
				case entry.Kind == fs.EntryFile && entry.Mode.IsRegular():
					if listing.Exact {
						s.known[entry.Path] = listedFile{entry}
					}
					if err := file(entry.Path); err != nil {
						return nil, err
					}
				}
			}
		}
		return s.descend(dirs)
	}, nil)
}

// descend returns the directories of one level that the walk lists next. All
// of them are classified together, by their local paths, in one Git process.
func (s *remoteScan) descend(dirs []string) ([]string, error) {
	candidates := make([]fs.ClassifyCandidate, 0, len(dirs))
	index := make([]int, 0, len(dirs))
	for i, dir := range dirs {
		localPath, err := s.mapper.RemoteToLocal(dir)
		if err != nil {
			// Outside every mapping, but a mapped directory may lie below.
			continue
		}
		candidates = append(candidates, fs.ClassifyCandidate{Path: localPath, IsDir: true})
		index = append(index, i)
	}
	classes, err := s.classifier.ClassifyBatch(s.ctx, candidates)
	if err != nil {
		return nil, err
	}
	for j, class := range classes {
		if class.HardExcluded || (class.Ignored && !s.includeIgnored) {
			s.skipped(candidates[j].Path, class)
			dirs[index[j]] = ""
		}
	}
	next := dirs[:0]
	for _, dir := range dirs {
		if dir != "" {
			next = append(next, dir)
		}
	}
	return next, nil
}

// hint returns what the walk knows about remotePath: the result of a Stat, or
// that the file is missing. Both are zero when the server has to be asked.
//
// A file is missing when the nearest listed directory above it does not name
// the next path component. A directory that is named but was not listed, for
// instance because it was excluded, proves nothing about what it holds.
func (s *remoteScan) hint(remotePath string) (info os.FileInfo, missing bool) {
	if info, ok := s.known[remotePath]; ok {
		return info, false
	}
	for child := remotePath; ; {
		dir := path.Dir(child)
		if dir == child {
			return nil, false
		}
		if names, ok := s.listed[dir]; ok {
			_, present := names[path.Base(child)]
			return nil, !present
		}
		child = dir
	}
}

// listedFile presents a listing entry as the result of a Stat.
type listedFile struct{ entry *fs.FileEntry }

func (f listedFile) Name() string       { return f.entry.Name }
func (f listedFile) Size() int64        { return f.entry.Size }
func (f listedFile) Mode() os.FileMode  { return f.entry.Mode }
func (f listedFile) ModTime() time.Time { return f.entry.ModTime }
func (f listedFile) IsDir() bool        { return false }
func (f listedFile) Sys() any           { return nil }

// knownRemote answers the Stat of one path from what is already known about
// it: the listing of the walk, or a Stat the comparison made itself.
type knownRemote struct {
	remote.Client
	path    string
	info    os.FileInfo
	missing bool
	err     error
}

func (k knownRemote) Stat(remotePath string) (os.FileInfo, error) {
	if remotePath != k.path {
		return k.Client.Stat(remotePath)
	}
	if k.missing {
		return nil, fmt.Errorf("remote path %s: %w", remotePath, os.ErrNotExist)
	}
	return k.info, k.err
}
