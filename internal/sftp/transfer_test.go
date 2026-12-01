package sftp

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/WariKoda/drift/internal/ssh"
	"github.com/WariKoda/drift/internal/sshtest"
)

// pattern returns size bytes that differ from block to block, so a transfer
// that drops, repeats or reorders a packet cannot produce the same content.
func pattern(size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i ^ i>>8 ^ i>>16)
	}
	return data
}

// connectTestServer returns a client as Connect configures it, which the
// in-memory pipe clients of the other tests are not.
func connectTestServer(t *testing.T) (*Client, *sshtest.Server, string) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	remoteDir := t.TempDir()
	server := sshtest.Start(t, remoteDir)
	hostKeys := ssh.NewSessionHostKeys()
	hostKeys.Trust(server.Challenge())
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := Connect(ctx, server.Host(), hostKeys)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return client, server, remoteDir
}

// ReadFile reads one full packet first and continues with a pipelined
// transfer. The sizes sit on both sides of that switch.
func TestReadFileReturnsWholeContentAroundThePacketSize(t *testing.T) {
	client, remoteDir := newProtocolClient(t)
	for _, size := range []int{0, 1, firstRead - 1, firstRead, firstRead + 1, 100_000, 2<<20 + 5} {
		want := pattern(size)
		if err := os.WriteFile(filepath.Join(remoteDir, "file"), want, 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := client.ReadFile("file")
		if err != nil {
			t.Fatalf("%d bytes: %v", size, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%d bytes: read %d bytes with different content", size, len(got))
		}
	}
}

// A file that fits into one packet costs the read that returns it and the read
// that reports its end. io.ReadAll needed ten requests for 10 KiB.
func TestReadFileOfSmallFileSendsTwoReads(t *testing.T) {
	client, server, remoteDir := connectTestServer(t)
	target := filepath.Join(remoteDir, "small.txt")
	want := pattern(10 * 1024)
	if err := os.WriteFile(target, want, 0o600); err != nil {
		t.Fatal(err)
	}
	server.ResetRequests()

	got, err := client.ReadFile(target)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("read %d bytes, %v", len(got), err)
	}
	requests := server.Requests()
	if requests["READ"] > 2 || requests["OPEN"] != 1 || requests["CLOSE"] != 1 {
		t.Fatalf("requests = %v, want one OPEN, at most two READ and one CLOSE", requests)
	}
}

// Connect enables concurrent writes, which send the packets of a large upload
// without waiting for each answer. The file has to arrive complete and in order.
func TestUploadOfLargeFileArrivesIntact(t *testing.T) {
	client, _, remoteDir := connectTestServer(t)
	target := filepath.Join(remoteDir, "nested", "large.bin")
	want := pattern(3<<20 + 13)

	// *os.File is what sync.Run hands to Upload; bytes.Reader reports its
	// length differently, and pkg/sftp sizes its concurrency from either.
	source := filepath.Join(t.TempDir(), "source.bin")
	if err := os.WriteFile(source, want, 0o600); err != nil {
		t.Fatal(err)
	}
	file, err := os.Open(source)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	for name, src := range map[string]io.Reader{"file": file, "memory": bytes.NewReader(want)} {
		if err := client.Upload(target, src); err != nil {
			t.Fatalf("upload from %s: %v", name, err)
		}
		got, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("upload from %s: remote file has %d bytes with different content, want %d", name, len(got), len(want))
		}
	}
	assertNoStagingFiles(t, filepath.Dir(target))
}

// brokenReader fails after several packets, when concurrent writes are in
// flight and may already have written behind the failure.
type brokenReader struct{ remaining int }

func (r *brokenReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, errors.New("source read failed")
	}
	n := min(len(p), r.remaining)
	r.remaining -= n
	return n, nil
}

// Size makes pkg/sftp choose its concurrent write path.
func (r *brokenReader) Size() int64 { return 8 << 20 }

func TestConcurrentUploadFailurePreservesTarget(t *testing.T) {
	client, _, remoteDir := connectTestServer(t)
	target := filepath.Join(remoteDir, "target.bin")
	if err := os.WriteFile(target, []byte("old content"), 0o644); err != nil {
		t.Fatal(err)
	}

	if err := client.Upload(target, &brokenReader{remaining: 1 << 20}); err == nil {
		t.Fatal("upload succeeded although its source failed")
	}
	assertFileContent(t, target, "old content")
	assertNoStagingFiles(t, remoteDir)
}

// An upload checks its directory once per connection. If the directory is
// removed afterwards, the server refuses the staging file and the upload
// creates the directory again.
func TestUploadRecreatesDirectoryRemovedAfterFirstUpload(t *testing.T) {
	client, server, remoteDir := connectTestServer(t)
	dir := filepath.Join(remoteDir, "nested", "deep")
	first := filepath.Join(dir, "first.txt")
	if err := client.Upload(first, bytes.NewReader([]byte("first"))); err != nil {
		t.Fatal(err)
	}

	server.ResetRequests()
	if err := client.Upload(first, bytes.NewReader([]byte("again"))); err != nil {
		t.Fatal(err)
	}
	if requests := server.Requests(); requests["STAT"] != 0 || requests["MKDIR"] != 0 {
		t.Fatalf("second upload into a known directory sent %v", requests)
	}

	if err := os.RemoveAll(filepath.Join(remoteDir, "nested")); err != nil {
		t.Fatal(err)
	}
	second := filepath.Join(dir, "second.txt")
	if err := client.Upload(second, bytes.NewReader([]byte("second"))); err != nil {
		t.Fatalf("upload after the directory was removed: %v", err)
	}
	assertFileContent(t, second, "second")
	assertNoStagingFiles(t, dir)
}
