package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"
)

// bulkSource stands in for an SFTP file: Read fetches one packet per call,
// WriteTo delivers the content in chunks the way a pipelined transfer does.
type bulkSource struct {
	chunks       []string
	betweenChunk func()
	reads        int
	bulk         int
}

func (s *bulkSource) Read([]byte) (int, error) {
	s.reads++
	return 0, errors.New("read used instead of the bulk transfer")
}

func (s *bulkSource) Close() error { return nil }

func (s *bulkSource) WriteTo(w io.Writer) (int64, error) {
	s.bulk++
	var written int64
	for _, chunk := range s.chunks {
		n, err := io.WriteString(w, chunk)
		written += int64(n)
		if err != nil {
			return written, err
		}
		if s.betweenChunk != nil {
			s.betweenChunk()
		}
	}
	return written, nil
}

func testActivity(t *testing.T) (*loadActivity, context.CancelFunc) {
	t.Helper()
	parent, cancel := context.WithCancel(context.Background())
	activity := newLoadActivity(parent, time.Minute)
	t.Cleanup(func() {
		cancel()
		activity.finish(false)
	})
	return activity, cancel
}

// io.Copy hashes large files from this reader. Without WriteTo it would fetch
// one 32 KiB packet per round trip.
func TestLoadReaderKeepsTheBulkTransferOfItsSource(t *testing.T) {
	activity, _ := testActivity(t)
	source := &bulkSource{chunks: []string{"one ", "two ", "three"}}
	activity.mu.Lock()
	activity.last = time.Time{}
	activity.mu.Unlock()

	var got bytes.Buffer
	if _, err := io.Copy(&got, &loadReader{ReadCloser: source, activity: activity}); err != nil {
		t.Fatal(err)
	}
	if got.String() != "one two three" || source.bulk != 1 || source.reads != 0 {
		t.Fatalf("content %q, %d bulk transfers, %d reads", got.String(), source.bulk, source.reads)
	}
	activity.mu.Lock()
	reported := !activity.last.IsZero()
	activity.mu.Unlock()
	if !reported {
		t.Fatal("bulk transfer reported no progress; a long one would hit the idle timeout")
	}
}

func TestLoadReaderBulkTransferStopsWhenTheLoadIsCanceled(t *testing.T) {
	activity, cancel := testActivity(t)
	source := &bulkSource{chunks: []string{"first", "second"}, betweenChunk: cancel}

	var got bytes.Buffer
	_, err := io.Copy(&got, &loadReader{ReadCloser: source, activity: activity})
	if !errors.Is(err, context.Canceled) || got.String() != "first" {
		t.Fatalf("copied %q, error %v; want only the first chunk and context.Canceled", got.String(), err)
	}
}

// FTP data streams have no WriteTo; the reader must copy them through Read
// without calling itself.
func TestLoadReaderCopiesPlainStreams(t *testing.T) {
	activity, _ := testActivity(t)
	want := strings.Repeat("stream ", 20_000)
	reader := &loadReader{ReadCloser: io.NopCloser(iotest.HalfReader(strings.NewReader(want))), activity: activity}

	var got bytes.Buffer
	if _, err := io.Copy(&got, reader); err != nil {
		t.Fatal(err)
	}
	if got.String() != want {
		t.Fatalf("copied %d bytes, want %d", got.Len(), len(want))
	}
}

func TestReadAllTrackedReturnsWholeContentAroundThePacketSize(t *testing.T) {
	activity, _ := testActivity(t)
	for _, size := range []int{0, 1, firstRead - 1, firstRead, firstRead + 1, 3 * firstRead} {
		want := bytes.Repeat([]byte("0123456789"), size/10+1)[:size]
		// A network stream returns fewer bytes than asked for.
		stream := io.NopCloser(iotest.HalfReader(bytes.NewReader(want)))
		got, err := readAllTracked(&loadReader{ReadCloser: stream, activity: activity})
		if err != nil {
			t.Fatalf("%d bytes: %v", size, err)
		}
		if !bytes.Equal(got, want) {
			t.Fatalf("%d bytes: read %d bytes with different content", size, len(got))
		}
	}
}
