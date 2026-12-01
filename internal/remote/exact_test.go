package remote

import (
	"bytes"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
)

// bulkReader delivers its content through WriteTo, as an SFTP file does.
type bulkReader struct {
	io.ReadCloser
	content string
	bulk    int
}

func (b *bulkReader) WriteTo(w io.Writer) (int64, error) {
	b.bulk++
	n, err := io.WriteString(w, b.content)
	return int64(n), err
}

func TestExactAcceptsOnlyTheAnnouncedSize(t *testing.T) {
	const content = "0123456789"
	for name, tc := range map[string]struct {
		size    int64
		wantErr bool
	}{
		"announced size":       {10, false},
		"stream ends early":    {12, true},
		"stream goes on":       {7, true},
		"empty file announced": {0, true},
	} {
		// A network stream returns fewer bytes than asked for.
		stream := io.NopCloser(iotest.HalfReader(strings.NewReader(content)))
		data, err := io.ReadAll(Exact(stream, "/site/file", tc.size))
		if (err != nil) != tc.wantErr || (err != nil && !errors.Is(err, ErrSizeMismatch)) {
			t.Errorf("%s: read %q, error %v", name, data, err)
		}
		if !tc.wantErr && string(data) != content {
			t.Errorf("%s: read %q", name, data)
		}
	}
	if data, err := io.ReadAll(Exact(io.NopCloser(strings.NewReader("")), "/site/empty", 0)); err != nil || len(data) != 0 {
		t.Errorf("empty file: read %q, %v", data, err)
	}
}

// A stream longer than announced fails at the first byte too many, so a server
// cannot keep a download writing.
func TestExactStopsAStreamThatGoesOn(t *testing.T) {
	endless := io.NopCloser(iotest.OneByteReader(strings.NewReader(strings.Repeat("x", 1000))))
	exact := Exact(endless, "/site/file", 3)
	data, err := io.ReadAll(exact)
	if !errors.Is(err, ErrSizeMismatch) || len(data) > 4 {
		t.Fatalf("read %d bytes, error %v; want a stop right after the announced size", len(data), err)
	}
}

// Stopping early is the caller's choice and not a mismatch.
func TestExactAllowsACallerToStopEarly(t *testing.T) {
	exact := Exact(io.NopCloser(strings.NewReader("0123456789")), "/site/file", 10)
	if _, err := io.ReadFull(exact, make([]byte, 4)); err != nil {
		t.Fatal(err)
	}
	if err := exact.Close(); err != nil {
		t.Fatalf("close after a partial read: %v", err)
	}
}

// io.Copy must still reach the bulk transfer of an SFTP file, and that path
// is checked as well.
func TestExactKeepsAndChecksTheBulkTransfer(t *testing.T) {
	for _, size := range []int64{5, 9} {
		source := &bulkReader{ReadCloser: io.NopCloser(strings.NewReader("")), content: "01234"}
		var got bytes.Buffer
		_, err := io.Copy(&got, Exact(source, "/site/file", size))
		if source.bulk != 1 {
			t.Fatalf("size %d: bulk transfer used %d times", size, source.bulk)
		}
		if wantErr := size != 5; errors.Is(err, ErrSizeMismatch) != wantErr {
			t.Fatalf("size %d: error %v", size, err)
		}
	}
}
