package diff

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/sergi/go-diff/diffmatchpatch"

	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/imagefile"
)

const maxTextSize = 2 * 1024 * 1024

// RemoteClient is the subset of remote operations needed for diffing.
type RemoteClient interface {
	Stat(path string) (os.FileInfo, error)
	Open(path string) (io.ReadCloser, error)
	ReadFile(path string) ([]byte, error)
}

// Compare produces a DiffResult for a local/remote file pair. Local reads go
// through root, so a local path that only looks like a project path — because a
// symlinked component points elsewhere — fails instead of pulling in a file
// from outside the project.
func Compare(root *fs.Root, localPath, remotePath string, client RemoteClient) (*DiffResult, error) {
	return CompareWithActivity(root, localPath, remotePath, client, nil, false)
}

// CompareWithActivity reports local read progress, including bytes hashed from
// large files. Remote activity is observed by the supplied client's reader.
// activity may be nil; otherwise it must be safe for concurrent comparisons.
// When verify is true, both sides are read even if size and modification time match.
func CompareWithActivity(root *fs.Root, localPath, remotePath string, client RemoteClient, activity func() error, verify bool) (*DiffResult, error) {
	result := &DiffResult{
		LocalPath:  localPath,
		RemotePath: remotePath,
	}

	localInfo, localErr := root.Stat(localPath)
	if localErr == nil {
		result.SizeLocal = localInfo.Size()
		result.ModLocal = localInfo.ModTime()
	}

	remoteInfo, remoteErr := client.Stat(remotePath)
	if remoteErr == nil {
		result.SizeRemote = remoteInfo.Size()
		result.ModRemote = remoteInfo.ModTime()
	}

	localMissing := errors.Is(localErr, os.ErrNotExist)
	remoteMissing := errors.Is(remoteErr, os.ErrNotExist)
	localExists := localErr == nil
	remoteExists := remoteErr == nil

	if localErr != nil && !localMissing {
		return result, localErr
	}
	if remoteErr != nil && !remoteMissing {
		return result, remoteErr
	}

	if localMissing && remoteMissing {
		return result, nil
	}
	if localMissing {
		result.RemoteOnly = true
		if result.SizeRemote <= maxTextSize {
			data, err := client.ReadFile(remotePath)
			if err == nil {
				err = checkRemoteSize(remotePath, int64(len(data)), result.SizeRemote)
			}
			if err != nil {
				return result, err
			}
			if result.RemoteImage = probeImage(data); result.RemoteImage != nil || isBinary(data) {
				result.Binary = true
			} else {
				for i, line := range splitLines(string(data)) {
					result.Lines = append(result.Lines, DiffLine{
						Text: line, Kind: LineAdded, RemoteNum: i + 1,
					})
				}
			}
		} else {
			result.Binary = true
		}
		return result, nil
	}
	if remoteMissing {
		result.LocalOnly = true
		if result.SizeLocal <= maxTextSize {
			data, err := readLocal(root, localPath, activity)
			if err != nil {
				return result, err
			}
			if result.LocalImage = probeImage(data); result.LocalImage != nil || isBinary(data) {
				result.Binary = true
			} else {
				for i, line := range splitLines(string(data)) {
					result.Lines = append(result.Lines, DiffLine{
						Text: line, Kind: LineRemoved, LocalNum: i + 1,
					})
				}
			}
		} else {
			result.Binary = true
		}
		return result, nil
	}

	if !localExists || !remoteExists {
		return result, nil
	}

	if !verify && result.SizeLocal == result.SizeRemote && !result.ModLocal.IsZero() && result.ModLocal.Equal(result.ModRemote) {
		return result, nil
	}

	if result.SizeLocal > maxTextSize || result.SizeRemote > maxTextSize {
		result.Binary = true
		if result.SizeLocal != result.SizeRemote {
			result.ContentDiff = true
			return result, nil
		}

		equal, err := contentEqual(root, localPath, remotePath, client, activity, result.SizeRemote)
		if err != nil {
			return result, err
		}
		result.ContentRead = true
		result.ContentDiff = !equal
		return result, nil
	}

	localData, err := readLocal(root, localPath, activity)
	if err != nil {
		return result, err
	}
	remoteData, err := client.ReadFile(remotePath)
	if err == nil {
		err = checkRemoteSize(remotePath, int64(len(remoteData)), result.SizeRemote)
	}
	if err != nil {
		return result, err
	}
	result.ContentRead = true

	result.LocalImage, result.RemoteImage = probeImage(localData), probeImage(remoteData)
	if result.LocalImage != nil || result.RemoteImage != nil || isBinary(localData) || isBinary(remoteData) {
		result.Binary = true
		result.ContentDiff = !bytes.Equal(localData, remoteData)
		return result, nil
	}

	// Equal content with different modification times is the common case after
	// a deployment. It needs no line diff, whose result would report no change.
	if bytes.Equal(localData, remoteData) {
		return result, nil
	}
	result.Lines = lineDiff(string(localData), string(remoteData))
	return result, nil
}

// checkRemoteSize fails when a remote file did not arrive with the size the
// server reported for it.
//
// An FTP data connection has no marker for the end of a file, and Go's TLS
// client reports a clean end when the stream stops without the closing alert.
// A transfer cut short on the way would otherwise show up as a difference
// between the two files, and a later sync would act on it. The size comes
// over the control connection, which TLS protects in full.
func checkRemoteSize(remotePath string, got, want int64) error {
	if got == want {
		return nil
	}
	return fmt.Errorf("remote file %s arrived with %d bytes, the server reports %d: the connection was cut or the file changed; compare again",
		remotePath, got, want)
}

// contentEqual compares local and remote content with constant memory. It is
// used when a line diff would be too expensive to build. remoteSize is what
// the server reported for the remote file.
func contentEqual(root *fs.Root, localPath, remotePath string, client RemoteClient, activity func() error, remoteSize int64) (bool, error) {
	localFile, err := root.Open(localPath)
	if err != nil {
		return false, err
	}
	localSum, localSize, err := digestAndClose(&activityReader{ReadCloser: localFile, activity: activity})
	if err != nil {
		return false, fmt.Errorf("hash local file %s: %w", localPath, err)
	}

	remoteFile, err := client.Open(remotePath)
	if err != nil {
		return false, err
	}
	remoteSum, received, err := digestAndClose(remoteFile)
	if err != nil {
		return false, fmt.Errorf("hash remote file %s: %w", remotePath, err)
	}
	if err := checkRemoteSize(remotePath, received, remoteSize); err != nil {
		return false, err
	}

	return localSize == received && localSum == remoteSum, nil
}

type activityReader struct {
	io.ReadCloser
	activity func() error
}

func (r *activityReader) Read(p []byte) (int, error) {
	if r.activity != nil {
		if err := r.activity(); err != nil {
			return 0, err
		}
	}
	n, err := r.ReadCloser.Read(p)
	if n > 0 && r.activity != nil {
		if activityErr := r.activity(); activityErr != nil {
			return n, activityErr
		}
	}
	return n, err
}

func readLocal(root *fs.Root, path string, activity func() error) ([]byte, error) {
	file, err := root.Open(path)
	if err != nil {
		return nil, err
	}
	r := &activityReader{ReadCloser: file, activity: activity}
	data, readErr := io.ReadAll(r)
	return data, errors.Join(readErr, r.Close())
}

func digestAndClose(r io.ReadCloser) ([sha256.Size]byte, int64, error) {
	h := sha256.New()
	size, readErr := io.Copy(h, r)
	closeErr := r.Close()

	var sum [sha256.Size]byte
	copy(sum[:], h.Sum(nil))
	if err := errors.Join(readErr, closeErr); err != nil {
		return sum, size, fmt.Errorf("read and close remote content: %w", err)
	}
	return sum, size, nil
}

// lineDiff computes a unified line diff between local and remote text.
// Removals and additions are emitted as separate rows (never paired into a
// single modified row).
func lineDiff(local, remote string) []DiffLine {
	dmp := diffmatchpatch.New()
	a, b, lines := dmp.DiffLinesToChars(local, remote)
	diffs := dmp.DiffMain(a, b, false)
	diffs = dmp.DiffCharsToLines(diffs, lines)

	result := make([]DiffLine, 0, strings.Count(local, "\n")+strings.Count(remote, "\n")+1)
	localNum := 1
	remoteNum := 1

	for _, d := range diffs {
		switch d.Type {
		case diffmatchpatch.DiffEqual:
			for _, t := range splitLines(d.Text) {
				result = append(result, DiffLine{
					Text: t, Kind: LineEqual,
					LocalNum: localNum, RemoteNum: remoteNum,
				})
				localNum++
				remoteNum++
			}
		case diffmatchpatch.DiffDelete:
			for _, t := range splitLines(d.Text) {
				result = append(result, DiffLine{
					Text: t, Kind: LineRemoved, LocalNum: localNum,
				})
				localNum++
			}
		case diffmatchpatch.DiffInsert:
			for _, t := range splitLines(d.Text) {
				result = append(result, DiffLine{
					Text: t, Kind: LineAdded, RemoteNum: remoteNum,
				})
				remoteNum++
			}
		}
	}
	return result
}

// splitLines splits text into lines, discarding a trailing empty line.
// CRLF and bare CR are normalised first: a leftover '\r' printed in the TUI
// sends the cursor back to column 0 and punches holes in the layout.
func splitLines(s string) []string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	if len(lines) > 0 && lines[len(lines)-1] == "" {
		lines = lines[:len(lines)-1]
	}
	return lines
}

// probeImage returns the header of a raster image, or nil for other content.
func probeImage(data []byte) *imagefile.Info {
	info, ok := imagefile.Probe(data)
	if !ok {
		return nil
	}
	return &info
}

func isBinary(data []byte) bool {
	n := len(data)
	if n > 512 {
		n = 512
	}
	for _, b := range data[:n] {
		if b == 0 {
			return true
		}
	}
	return false
}
