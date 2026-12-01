package app

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"sync"

	"github.com/WariKoda/drift/internal/config"
	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/log"
)

// baseline remembers which file pairs a comparison found equal, and the size
// and modification time both sides had then. A later comparison takes a pair
// whose two sides still show those values as equal without reading it again.
//
// Local and remote modification times never match on their own: an upload
// stamps the remote file with the time of the upload. Without the baseline
// every pair of equal size is downloaded on every comparison.
//
// The rule is the quick check of rsync, applied to each side separately. It
// misses a change that keeps both the size and the modification time of a
// file, which a remote file with whole-second times can do within a second,
// and which a deployment that resets times does on purpose. A comparison that
// asks for verification ignores what is remembered and reads every pair.
//
// The file is a cache. Losing it costs one full comparison, and nothing in it
// ever decides what a sync transfers. A nil baseline remembers nothing.
type baseline struct {
	path string
	// verify makes unchanged answer no for every pair, so all are read again.
	verify bool

	mu      sync.Mutex
	entries map[string]baselineEntry // keyed by remote path
	touched map[string]struct{}      // remote paths this comparison looked at
	changed bool
	hits    int
}

// baselineEntry is one pair that was equal. Times are in nanoseconds since
// the Unix epoch, as each side reported them.
type baselineEntry struct {
	Local      string `json:"local"`
	Size       int64  `json:"size"`
	LocalTime  int64  `json:"local_time"`
	RemoteTime int64  `json:"remote_time"`
}

type baselineFile struct {
	Version int                      `json:"version"`
	Entries map[string]baselineEntry `json:"entries"`
}

const baselineVersion = 1

// openBaseline loads what earlier comparisons of this project with this host
// remembered. dir is empty when nothing is to be remembered. A missing or
// unreadable file starts an empty baseline.
func openBaseline(dir, projectRoot string, host config.Host) *baseline {
	if dir == "" {
		return nil
	}
	protocol := host.Protocol
	if protocol == "" {
		protocol = "sftp"
	}
	// A renamed host keeps its baseline; another server or account gets its own.
	identity := sha256.Sum256([]byte(filepath.Clean(projectRoot) + "\x00" + protocol + "\x00" +
		host.Hostname + "\x00" + strconv.Itoa(host.Port) + "\x00" + host.User))
	b := &baseline{
		path:    filepath.Join(dir, hex.EncodeToString(identity[:16])+".json"),
		entries: map[string]baselineEntry{},
		touched: map[string]struct{}{},
	}
	data, err := os.ReadFile(b.path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			log.Error("read comparison baseline", "path", b.path, "err", err)
		}
		return b
	}
	var stored baselineFile
	if err := json.Unmarshal(data, &stored); err != nil {
		log.Error("parse comparison baseline", "path", b.path, "err", err)
		return b
	}
	if stored.Version == baselineVersion && stored.Entries != nil {
		b.entries = stored.Entries
	}
	return b
}

// observation returns the entry that describes the pair as it is now. It
// reports false when either side cannot serve as evidence: something other
// than a regular file, different sizes, or a side without a modification
// time, as on an FTP server without MDTM.
func observation(localPath string, local, remote os.FileInfo) (baselineEntry, bool) {
	if local == nil || remote == nil || !local.Mode().IsRegular() || remote.IsDir() ||
		local.Size() != remote.Size() || local.ModTime().IsZero() || remote.ModTime().IsZero() {
		return baselineEntry{}, false
	}
	return baselineEntry{
		Local:      localPath,
		Size:       local.Size(),
		LocalTime:  local.ModTime().UnixNano(),
		RemoteTime: remote.ModTime().UnixNano(),
	}, true
}

// unchanged reports whether both sides still show what they showed when the
// pair was last found equal.
func (b *baseline) unchanged(localPath, remotePath string, local, remote os.FileInfo) bool {
	if b == nil {
		return false
	}
	now, ok := observation(localPath, local, remote)
	if !ok {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.touched[remotePath] = struct{}{}
	if b.verify || b.entries[remotePath] != now {
		return false
	}
	b.hits++
	return true
}

// record stores the result of a comparison that read the pair. local and
// remote are what the two sides showed before their content was read, so a
// change during the comparison leaves an entry that no longer matches.
func (b *baseline) record(equal bool, localPath, remotePath string, local, remote os.FileInfo) {
	if b == nil {
		return
	}
	now, ok := observation(localPath, local, remote)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.touched[remotePath] = struct{}{}
	previous, had := b.entries[remotePath]
	switch {
	case equal && ok:
		if !had || previous != now {
			b.entries[remotePath] = now
			b.changed = true
		}
	case had:
		delete(b.entries, remotePath)
		b.changed = true
	}
}

// remembered is the number of pairs this comparison took as equal.
func (b *baseline) remembered() int {
	if b == nil {
		return 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.hits
}

// save writes the baseline if this comparison changed it. Entries the
// comparison did not look at stay, unless their local file is gone: otherwise
// every deleted file would leave an entry behind for good.
func (b *baseline) save(root *fs.Root) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.changed {
		return
	}
	for remotePath, entry := range b.entries {
		if _, seen := b.touched[remotePath]; seen {
			continue
		}
		if _, err := root.Stat(entry.Local); err != nil {
			delete(b.entries, remotePath)
		}
	}
	if err := b.write(); err != nil {
		log.Error("write comparison baseline", "path", b.path, "err", err)
		return
	}
	b.changed = false
}

func (b *baseline) write() error {
	data, err := json.Marshal(baselineFile{Version: baselineVersion, Entries: b.entries})
	if err != nil {
		return err
	}
	// The file names every compared path of the project.
	if err := os.MkdirAll(filepath.Dir(b.path), 0o700); err != nil {
		return err
	}
	stage, err := os.CreateTemp(filepath.Dir(b.path), filepath.Base(b.path)+".tmp-*")
	if err != nil {
		return err
	}
	_, writeErr := stage.Write(data)
	closeErr := stage.Close()
	if err := errors.Join(writeErr, closeErr); err != nil {
		_ = os.Remove(stage.Name())
		return err
	}
	if err := os.Rename(stage.Name(), b.path); err != nil {
		_ = os.Remove(stage.Name())
		return fmt.Errorf("replace %s: %w", b.path, err)
	}
	return nil
}
