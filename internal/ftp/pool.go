package ftp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path"
	"time"

	"github.com/WariKoda/drift/internal/fs"
	"github.com/WariKoda/drift/internal/log"
	"github.com/WariKoda/drift/internal/tlstrust"
)

// A Client is a small pool of FTP connections. A control connection handles
// one command, and one data transfer, at a time, so several things only happen
// at once over several logins. The pool starts with the connection Connect
// made. An operation that finds every connection busy logs in a further one,
// up to maxConnections, and an extra connection that has not been used for
// extraIdleTimeout is closed again. A walk, a comparison and a sync therefore
// share the same connections instead of logging in anew for each.
//
// The pool is the Client that Connect returned; its extra connections are
// Clients too, with parent set. Losing any connection during an operation ends
// the whole session: the outcome of that operation is unknown, whichever
// connection carried it. An extra connection that fails while idle is dropped.

// maxConnections is the size of the pool. Servers commonly limit the logins
// of one account or address, so this stays low.
const maxConnections = 4

// extraIdleTimeout is how long an unused extra connection stays open. It
// bridges the pauses within one piece of work — between a walk and its
// comparison, or a sync and the comparison that follows — without holding a
// login the server may count against its limit while the user reads a diff.
const extraIdleTimeout = 15 * time.Second

// pool returns the Client that owns the pool c belongs to.
func (c *Client) pool() *Client {
	if c.parent != nil {
		return c.parent
	}
	return c
}

// acquire returns a connection of the pool that runs no operation, with its
// operation lock held; the caller ends with endOperation on it. It prefers the
// first connection, so extra ones are used only while work overlaps. With
// every connection busy it starts the login of a further one while the pool
// may grow, and waits for whichever connection becomes free first: one that
// finishes its operation, or the new one. A login that takes long therefore
// never holds up an operation that an existing connection could run.
func (c *Client) acquire() (*Client, error) {
	if c.parent != nil {
		return c, c.beginOperation()
	}
	for {
		c.lifeMu.Lock()
		if c.closed {
			err := c.err
			c.lifeMu.Unlock()
			if err == nil {
				err = net.ErrClosed
			}
			return nil, err
		}
		// Taken before the connections are tried: a release in between
		// closes this channel and the wait below returns at once.
		released := c.poolReleased
		connections := make([]*Client, 0, len(c.children)+1)
		connections = append(connections, c)
		for extra := range c.children {
			connections = append(connections, extra)
		}
		c.lifeMu.Unlock()

		// Never under the pool's lock: a connection takes its own.
		for _, connection := range connections {
			if connection.tryBeginOperation() {
				return connection, nil
			}
		}

		c.lifeMu.Lock()
		// One login per waiting operation, never more than the pool may
		// hold. Decided and reserved under one lock, so that operations
		// arriving together cannot each start one too many.
		if !c.closed && !c.growthRefused && c.connecting <= c.waiting &&
			len(c.children)+c.connecting+1 < maxConnections {
			c.connecting++
			c.dialWG.Add(1) // Close waits for the login
			go c.connectExtra()
		}
		c.waiting++
		c.lifeMu.Unlock()
		select {
		case <-c.done:
		case <-released:
		}
		c.lifeMu.Lock()
		c.waiting--
		c.lifeMu.Unlock()
	}
}

func (c *Client) tryBeginOperation() bool {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	return !c.closed && c.opMu.TryLock()
}

func (c *Client) notifyReleased() {
	c.lifeMu.Lock()
	close(c.poolReleased)
	c.poolReleased = make(chan struct{})
	c.lifeMu.Unlock()
}

// connectExtra logs in a further connection and adds it to the pool, where
// the operations that wait find it. When the server refuses the login the
// pool stays at the size it has: repeated refused logins can get an address
// blocked. A certificate that does not verify ends the session, because the
// server then presented something else than the first connection accepted.
func (c *Client) connectExtra() {
	defer c.dialWG.Done()
	ctx, cancel := context.WithTimeout(c.lifeCtx, 30*time.Second)
	extra, err := Connect(ctx, c.Host, c.policy)
	cancel()

	var verificationErr *tlstrust.VerificationError
	c.lifeMu.Lock()
	c.connecting--
	closed := c.closed
	switch {
	case err == nil && !closed:
		extra.parent = c
		extra.idleAfter = c.idleAfter
		c.children[extra] = struct{}{}
	case err != nil && !closed && !errors.As(err, &verificationErr):
		c.growthRefused = true
		log.Debug("FTP server refused a further connection", "host", c.Host.Name, "connections", len(c.children)+1, "err", err)
	}
	c.lifeMu.Unlock()

	switch {
	case err == nil && closed:
		_ = extra.Close()
	case err == nil:
		// It closes again if nothing picks it up.
		extra.closeWhenIdle()
	case errors.As(err, &verificationErr):
		c.terminate(fmt.Errorf("connect a further FTP connection: %w", err))
	}
	// Wake the waiting operations: a connection joined, or none will.
	c.notifyReleased()
}

// dropExtra forgets an extra connection that has ended.
func (c *Client) dropExtra(extra *Client) {
	c.lifeMu.Lock()
	delete(c.children, extra)
	c.lifeMu.Unlock()
}

// closeWhenIdle arms the timer that closes an extra connection once it has
// gone unused for extraIdleTimeout.
func (c *Client) closeWhenIdle() {
	c.lifeMu.Lock()
	defer c.lifeMu.Unlock()
	if c.closed {
		return
	}
	if c.idleTimer == nil {
		c.idleTimer = time.AfterFunc(c.idleAfter, c.closeIfIdle)
		return
	}
	c.idleTimer.Reset(c.idleAfter)
}

func (c *Client) closeIfIdle() {
	// Busy: the end of that operation arms the timer again.
	if !c.tryBeginOperation() {
		return
	}
	idle := time.Since(c.lastActivity)
	if idle >= c.idleAfter {
		// The operation lock keeps the pool from handing the connection
		// out while it closes.
		c.terminate(nil)
	}
	c.releaseOperation()
	if idle < c.idleAfter {
		c.closeWhenIdle()
	}
}

// recentListing is what a directory listing named, and when.
type recentListing struct {
	names map[string]struct{}
	at    time.Time
}

// listingTrust is how long a listing counts as recent. A comparison of a
// large project asks about its last file minutes after the walk listed that
// file's directory. A listing is only consulted after the server has refused
// a path, never to claim that a file exists.
const listingTrust = 10 * time.Minute

// maxRecentListings bounds the memory of a long session.
const maxRecentListings = 8192

func (c *Client) rememberListing(dir string, entries []*fs.FileEntry) {
	names := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		names[entry.Name] = struct{}{}
	}
	c.listMu.Lock()
	defer c.listMu.Unlock()
	if c.listings == nil || len(c.listings) >= maxRecentListings {
		c.listings = map[string]recentListing{}
	}
	c.listings[path.Clean(dir)] = recentListing{names: names, at: time.Now()}
}

// recentlyAbsent reports whether a recent listing proves that remotePath does
// not exist: the nearest listed directory above it does not name the next
// path component. A directory that is named but was not listed itself proves
// nothing about what it holds.
func (c *Client) recentlyAbsent(remotePath string) bool {
	c.listMu.Lock()
	defer c.listMu.Unlock()
	now := time.Now()
	for current := path.Clean(remotePath); ; {
		parent := path.Dir(current)
		if current == "." || path.Base(current) == ".." || parent == current {
			return false
		}
		if listing, ok := c.listings[parent]; ok && now.Sub(listing.at) < listingTrust {
			_, named := listing.names[path.Base(current)]
			return !named
		}
		current = parent
	}
}
