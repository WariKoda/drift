package ftp

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"github.com/WariKoda/drift/internal/fs"
)

// Every directory is listed exactly once, however many connections share the
// work, and the walk logs in a connection only when a level needs one.
func TestWalkListsEveryDirectoryOnce(t *testing.T) {
	for _, sessions := range []int{1, 2, 16} {
		t.Run(fmt.Sprintf("%d sessions", sessions), func(t *testing.T) {
			client, server := connectTestServer(t, sessions)
			want := 0
			for branch := range 12 {
				for leaf := range 5 {
					server.AddFile(fmt.Sprintf("/site/b%02d/l%d/file.txt", branch, leaf), "content")
					want++
				}
			}

			var files []string
			if err := walkFiles(client, "/site", func(p string) error {
				files = append(files, p)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			sort.Strings(files)
			if len(files) != want || files[0] != "/site/b00/l0/file.txt" {
				t.Fatalf("walk found %d files, want %d; first %v", len(files), want, files[:min(1, len(files))])
			}
			// The root, twelve branches and five leaves in each.
			if lists := server.CommandCount("LIST"); lists != 1+12+60 {
				t.Fatalf("server answered %d listings, want %d", lists, 1+12+60)
			}
			if logins := server.AcceptedSessions(); logins != min(sessions, maxConnections) {
				t.Fatalf("walk used %d connections, want %d", logins, min(sessions, maxConnections))
			}
		})
	}
}

// One directory needs one connection. The walk used to log in three more
// before it listed anything.
func TestWalkOfASingleDirectoryUsesOneConnection(t *testing.T) {
	client, server := connectTestServer(t, 16)
	server.AddFile("/site/a.txt", "a")
	server.AddFile("/site/b.txt", "b")

	found := 0
	if err := walkFiles(client, "/site", func(string) error { found++; return nil }); err != nil {
		t.Fatal(err)
	}
	if found != 2 || server.AcceptedSessions() != 1 {
		t.Fatalf("found %d files over %d connections, want 2 over 1", found, server.AcceptedSessions())
	}
}

func TestWalkLeavesOutWhatItsCallerDoesNotName(t *testing.T) {
	client, server := connectTestServer(t, 16)
	server.AddFile("/site/src/a.txt", "a")
	server.AddFile("/site/cache/deep/b.txt", "b")
	server.AddFile("/site/node_modules/pkg/c.txt", "c")

	var listed []string
	err := client.Walk("/site", func(level []fs.Listing) ([]string, error) {
		var next []string
		for _, listing := range level {
			// The test server has no MLSD, so its times are not those of a
			// Stat, and an FTP listing never proves that a file is missing.
			if listing.Exact || listing.Complete {
				t.Errorf("listing of %s: Exact = %v, Complete = %v", listing.Dir, listing.Exact, listing.Complete)
			}
			listed = append(listed, listing.Dir)
			for _, entry := range listing.Entries {
				// Hard exclusions hold even when the caller names them.
				if entry.Kind == fs.EntryDir && entry.Name != "cache" {
					next = append(next, entry.Path)
				}
			}
		}
		return next, nil
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	sort.Strings(listed)
	if got, want := strings.Join(listed, " "), "/site /site/src"; got != want {
		t.Fatalf("listed %q, want %q", got, want)
	}
}

func TestWalkStopsAtAListingTheServerRefuses(t *testing.T) {
	client, server := connectTestServer(t, 16)
	server.AddFile("/site/a/file.txt", "a")
	server.AddFile("/site/b/file.txt", "b")
	server.SetDenyCommand(func(command, argument string) bool { return command == "LIST" && argument == "/site/b" })

	if err := walkFiles(client, "/site", func(string) error { return nil }); err == nil {
		t.Fatal("walk skipped a directory the server refused to list")
	}
}

// With MLSD a listing carries what MLST reports for a single path, so its
// entries can stand in for a Stat.
func TestWalkListingsAreExactWithMLSD(t *testing.T) {
	s := startKeepAliveServer(t, keepAliveServerOptions{})
	c := s.connect(t, 0, testProbeTimeout)

	listings := 0
	err := c.Walk("/", func(level []fs.Listing) ([]string, error) {
		for _, listing := range level {
			listings++
			if !listing.Exact || listing.Complete {
				t.Errorf("listing of %s: Exact = %v, Complete = %v", listing.Dir, listing.Exact, listing.Complete)
			}
		}
		return nil, nil
	}, nil)
	if err != nil || listings != 1 {
		t.Fatalf("walk: %d listings, %v", listings, err)
	}
}
