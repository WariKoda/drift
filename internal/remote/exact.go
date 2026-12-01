package remote

import (
	"errors"
	"fmt"
	"io"
)

// ErrSizeMismatch reports that a remote file did not arrive with the size the
// server names for it.
var ErrSizeMismatch = errors.New("remote file size mismatch")

// Exact returns src as a stream that fails at its end unless it delivered
// exactly size bytes of remotePath.
//
// An FTP data connection has no marker for the end of a file: the file ends
// where the connection ends. TLS does not change that in practice, because
// Go's client reports a clean end when the TCP stream stops at a record
// boundary without the closing alert. Whoever can cut the connection on the
// way can therefore shorten a file while the server reports a complete
// transfer. The size comes over the control connection, which TLS protects
// in full, so comparing the two closes the gap. It also catches a file that
// changed between the Stat and the read.
//
// The check runs when the stream ends, not on Close: a caller may stop
// reading early. The returned stream keeps the WriteTo of src, which pkg/sftp
// uses to transfer a file with many requests in flight.
func Exact(src io.ReadCloser, remotePath string, size int64) io.ReadCloser {
	return &exactReader{ReadCloser: src, path: remotePath, want: size}
}

type exactReader struct {
	io.ReadCloser
	path string
	want int64
	got  int64
}

func (r *exactReader) mismatch() error {
	return fmt.Errorf("%w: %s arrived with %d bytes, the server reports %d; the connection was cut or the file changed",
		ErrSizeMismatch, r.path, r.got, r.want)
}

func (r *exactReader) Read(p []byte) (int, error) {
	n, err := r.ReadCloser.Read(p)
	r.got += int64(n)
	// More than announced fails at once, not after the rest has arrived.
	if r.got > r.want || (err == io.EOF && r.got != r.want) {
		return n, r.mismatch()
	}
	return n, err
}

func (r *exactReader) WriteTo(w io.Writer) (int64, error) {
	source, ok := r.ReadCloser.(io.WriterTo)
	if !ok {
		// Hide WriteTo from io.Copy, which would call this method again.
		return io.Copy(w, struct{ io.Reader }{r})
	}
	n, err := source.WriteTo(w)
	r.got += n
	if err == nil && r.got != r.want {
		err = r.mismatch()
	}
	return n, err
}
