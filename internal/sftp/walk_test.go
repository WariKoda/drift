package sftp

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/WariKoda/drift/internal/fs"
)

func writeRemote(t *testing.T, root, relative, content string) {
	t.Helper()
	path := filepath.Join(root, filepath.FromSlash(relative))
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// The walk hands every level to its caller, which decides where to go on. A
// directory the caller leaves out costs no request at all.
func TestWalkListsOnlyTheDirectoriesItsCallerNames(t *testing.T) {
	client, server, remoteDir := connectTestServer(t)
	writeRemote(t, remoteDir, "src/a.txt", "12345")
	writeRemote(t, remoteDir, "src/deep/b.txt", "b")
	writeRemote(t, remoteDir, "cache/one/c.txt", "c")
	writeRemote(t, remoteDir, "cache/two/d.txt", "d")
	writeRemote(t, remoteDir, ".git/config", "git")
	server.ResetRequests()

	var listed []string
	sizes := map[string]int64{}
	err := client.Walk(remoteDir, func(level []fs.Listing) ([]string, error) {
		var next []string
		for _, listing := range level {
			if !listing.Exact || !listing.Complete {
				t.Errorf("listing of %s: Exact = %v, Complete = %v; SFTP provides both", listing.Dir, listing.Exact, listing.Complete)
			}
			listed = append(listed, strings.TrimPrefix(listing.Dir, remoteDir))
			for _, entry := range listing.Entries {
				switch entry.Kind {
				case fs.EntryDir:
					// Hard exclusions hold even when the caller names them.
					if entry.Name != "cache" {
						next = append(next, entry.Path)
					}
				case fs.EntryFile:
					if entry.ModTime.IsZero() {
						t.Errorf("%s has no modification time", entry.Path)
					}
					sizes[entry.Name] = entry.Size
				}
			}
		}
		return next, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(listed)
	if got, want := strings.Join(listed, " "), " /src /src/deep"; got != want {
		t.Fatalf("listed %q, want %q", got, want)
	}
	if sizes["a.txt"] != 5 || sizes["b.txt"] != 1 {
		t.Fatalf("sizes = %v", sizes)
	}
	if requests := server.Requests(); requests["OPENDIR"] != 3 || requests["STAT"] != 0 {
		t.Fatalf("requests = %v, want three listings and no STAT", requests)
	}
}

// A symlink to a directory is not followed below the root, and not as the
// root either: the local walker treats both the same way.
func TestWalkDoesNotFollowASymlinkedRoot(t *testing.T) {
	client, _, remoteDir := connectTestServer(t)
	writeRemote(t, remoteDir, "real/file.txt", "content")
	link := filepath.Join(remoteDir, "link")
	if err := os.Symlink(filepath.Join(remoteDir, "real"), link); err != nil {
		t.Fatal(err)
	}

	err := client.Walk(link, func([]fs.Listing) ([]string, error) {
		t.Fatal("walk listed a symlinked root")
		return nil, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
}

func TestWalkReportsAMissingRootAndAnUnreadableDirectory(t *testing.T) {
	client, _, remoteDir := connectTestServer(t)
	err := walkFiles(client, filepath.Join(remoteDir, "missing"), func(string) error { return nil })
	if !os.IsNotExist(unwrapAll(err)) {
		t.Fatalf("missing root: %v, want a not-exist error", err)
	}

	writeRemote(t, remoteDir, "open/a.txt", "a")
	locked := filepath.Join(remoteDir, "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o700) })
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("directory permissions do not prevent reads for this user")
	}
	if err := walkFiles(client, remoteDir, func(string) error { return nil }); err == nil {
		t.Fatal("walk skipped a directory it could not list")
	}
}

// unwrapAll returns the innermost error of a chain of single wraps.
func unwrapAll(err error) error {
	for {
		inner, ok := err.(interface{ Unwrap() error })
		if !ok || inner.Unwrap() == nil {
			return err
		}
		err = inner.Unwrap()
	}
}
