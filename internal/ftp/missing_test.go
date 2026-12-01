package ftp

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// The server's refusal of a path does not say whether the path is missing or
// forbidden; a listing of its directory without the name does. A walk has
// just made that listing for every directory it visited, so a file that
// exists only locally needs no further one.
func TestStatSettlesAMissingFileFromARecentListing(t *testing.T) {
	client, server := connectTestServer(t, 1)
	server.AddFile("/site/src/present.txt", "content")
	if _, err := client.ReadDir("/site"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.ReadDir("/site/src"); err != nil {
		t.Fatal(err)
	}
	listings := server.CommandCount("LIST")

	for _, missing := range []string{
		"/site/src/missing.txt",       // its directory was listed without it
		"/site/new/deep/missing.txt",  // /site names no "new"
		"/site/src/.missing-dot-file", // the same proof the fresh listing gave
	} {
		if _, err := client.Stat(missing); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("Stat(%s) = %v, want a missing file", missing, err)
		}
	}
	if got := server.CommandCount("LIST"); got != listings {
		t.Fatalf("Stat of missing files sent %d further listings", got-listings)
	}

	// A file that exists is found as before.
	if info, err := client.Stat("/site/src/present.txt"); err != nil || info.Size() != 7 {
		t.Fatalf("Stat of an existing file: %v, %v", info, err)
	}
}

// A listing that names the path proves nothing about why the server refused
// it, and neither does a directory nobody listed. Both go the long way.
func TestStatDoesNotGuessFromAListingThatNamesThePath(t *testing.T) {
	client, server := connectTestServer(t, 1)
	server.AddFile("/site/src/forbidden.txt", "content")
	server.AddFile("/site/other/unlisted.txt", "content")
	if _, err := client.ReadDir("/site/src"); err != nil {
		t.Fatal(err)
	}
	server.SetDenyCommand(func(command, argument string) bool {
		return command == "SIZE" && strings.HasSuffix(argument, ".txt")
	})

	// Named in the listing: the refusal is a permission problem.
	if _, err := client.Stat("/site/src/forbidden.txt"); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("forbidden file = %v, want an error that is not a missing file", err)
	}
	// /site/other was never listed, so nothing is known about its content.
	listings := server.CommandCount("LIST")
	if _, err := client.Stat("/site/other/unlisted.txt"); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file in an unlisted directory = %v, want an error that is not a missing file", err)
	}
	if server.CommandCount("LIST") == listings {
		t.Fatal("a path below an unlisted directory was settled without asking the server")
	}
}

func TestRecentlyAbsentForgetsOldListings(t *testing.T) {
	client, server := connectTestServer(t, 1)
	server.AddFile("/site/a.txt", "a")
	if _, err := client.ReadDir("/site"); err != nil {
		t.Fatal(err)
	}
	if !client.recentlyAbsent("/site/missing.txt") || client.recentlyAbsent("/site/a.txt") {
		t.Fatal("a fresh listing was not used")
	}
	client.listMu.Lock()
	old := client.listings["/site"]
	old.at = old.at.Add(-2 * listingTrust)
	client.listings["/site"] = old
	client.listMu.Unlock()
	if client.recentlyAbsent("/site/missing.txt") {
		t.Fatal("an old listing still counted as proof")
	}
}
