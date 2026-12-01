// Package remote defines the protocol-agnostic interface for remote file
// operations and provides a factory that returns the right implementation
// (SFTP or FTP) based on host.Protocol.
package remote

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/WariKoda/drift/internal/config"
	"github.com/WariKoda/drift/internal/fs"
	driftftp "github.com/WariKoda/drift/internal/ftp"
	"github.com/WariKoda/drift/internal/sftp"
	"github.com/WariKoda/drift/internal/tlstrust"
)

// Client abstracts all remote file operations needed by drift.
// Both *sftp.Client and *ftp.Client satisfy this interface.
//
// No method takes a local path: the local side of a transfer belongs to
// fs.Root, which confines it to the project. A download is Open plus
// fs.Root.WriteAtomic, an upload is fs.Root.Open plus Upload.
type Client interface {
	Stat(path string) (os.FileInfo, error)
	ReadDir(path string) ([]*fs.FileEntry, error)
	Open(path string) (io.ReadCloser, error)
	ReadFile(path string) ([]byte, error)
	Upload(remotePath string, src io.Reader) error
	// Walk lists root and the directories below it level by level, with the
	// parallelism the protocol allows. After each level it calls visit with
	// the listings, in the order the directories were given; visit returns
	// the directories to list next, taken from the entries it received.
	// Directories that are never synced are not listed even when visit names
	// them, and symlinks are not followed. A directory that cannot be listed
	// ends the walk with an error.
	//
	// activity may be nil. It is called for every listing, must be safe for
	// concurrent use and may return an error to stop the walk. visit runs on
	// one goroutine.
	Walk(root string, visit func(level []fs.Listing) (next []string, err error), activity func() error) error
	DeleteFile(path string) error
	// MaxParallel reports how many transfers and deletes this connection
	// runs at once without one waiting for the other. It is 1 for a
	// connection that handles one operation at a time.
	MaxParallel() int
	// Done closes when the connection is closed or its keep-alive monitor fails.
	Done() <-chan struct{}
	// Err returns the terminal monitor error; normal Close leaves it nil.
	Err() error
	Close() error
}

// Connect dials the host using the protocol specified in host.Protocol.
// An empty or "sftp" protocol uses SSH/SFTP; "ftp" uses plain FTP; "ftps" uses FTP over explicit TLS.
//
// trust supplies the FTPS exceptions and the SSH host keys approved for this
// process. required pins an FTPS retry to the certificate the user just saw;
// SFTP needs no such pin, because an approved host key is itself the only key
// the next connection accepts.
func Connect(ctx context.Context, host config.Host, trust *tlstrust.Manager, required *tlstrust.Challenge) (Client, error) {
	switch host.Protocol {
	case "ftp":
		return connected(driftftp.Connect(ctx, host, tlstrust.NewPolicy(nil)))
	case "ftps":
		endpoint, err := tlstrust.NormalizeEndpoint(host.Protocol, host.Hostname, host.Port)
		if err != nil {
			return nil, err
		}
		if required != nil && required.Endpoint != endpoint {
			return nil, fmt.Errorf("FTPS retry certificate belongs to %s, not %s", required.Endpoint.Address(), endpoint.Address())
		}
		if required != nil && trust == nil {
			return nil, errors.New("FTPS retry certificate requires a trust manager")
		}
		policy := tlstrust.NewPolicy(nil)
		if trust != nil {
			if required == nil {
				policy, err = trust.Policy()
			} else {
				policy, err = trust.PolicyForRetry(*required)
			}
			if err != nil {
				return nil, fmt.Errorf("load trusted FTPS certificates: %w", err)
			}
		}
		return connected(driftftp.Connect(ctx, host, policy))
	default:
		return connected(sftp.Connect(ctx, host, trust.HostKeys()))
	}
}

// connected converts a protocol client into a Client. On error it returns a
// nil interface: a nil *Client stored in a Client would compare non-nil.
func connected[C Client](client C, err error) (Client, error) {
	if err != nil {
		return nil, err
	}
	return client, nil
}
