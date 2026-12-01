// Package nettest simulates network latency for the in-process test servers.
package nettest

import (
	"io"
	"net"
	"sync"
	"time"
)

// Delay returns conn with every byte held back for half of roundTrip in each
// direction, so a request and its answer take one roundTrip. A zero or negative
// roundTrip returns conn unchanged.
//
// Each chunk is released at its own arrival time plus the delay. Requests a
// client sends back to back therefore arrive back to back, as they do on a real
// link; sleeping once per write would add the delays up and hide every gain
// from pipelining. Connection setup is not delayed.
//
// Close delivers everything written before it and then closes conn. The
// returned connection ignores deadlines. A deadline on conn would apply to
// the moment a delayed byte is finally sent, not to the Write that queued it:
// crypto/tls sets a write deadline in the past right after its closing alert,
// which would cut off everything still waiting.
func Delay(conn net.Conn, roundTrip time.Duration) net.Conn {
	if roundTrip <= 0 {
		return conn
	}
	d := &delayConn{Conn: conn, oneWay: roundTrip / 2}
	d.in.changed = sync.NewCond(&d.in.mu)
	d.out.changed = sync.NewCond(&d.out.mu)
	d.outDone = make(chan struct{})
	go d.receive()
	go d.send()
	return d
}

type chunk struct {
	data    []byte
	release time.Time
	err     error // terminal read error; data is empty
}

type queue struct {
	mu      sync.Mutex
	changed *sync.Cond
	chunks  []chunk
	closed  bool
}

func (q *queue) push(c chunk) {
	q.mu.Lock()
	q.chunks = append(q.chunks, c)
	q.mu.Unlock()
	q.changed.Broadcast()
}

// pop waits for the next chunk and for its release time. It reports false once
// the queue is closed and empty.
func (q *queue) pop() (chunk, bool) {
	q.mu.Lock()
	for len(q.chunks) == 0 && !q.closed {
		q.changed.Wait()
	}
	if len(q.chunks) == 0 {
		q.mu.Unlock()
		return chunk{}, false
	}
	next := q.chunks[0]
	q.chunks = q.chunks[1:]
	q.mu.Unlock()
	if wait := time.Until(next.release); wait > 0 {
		time.Sleep(wait)
	}
	return next, true
}

func (q *queue) close() {
	q.mu.Lock()
	q.closed = true
	q.mu.Unlock()
	q.changed.Broadcast()
}

type delayConn struct {
	net.Conn
	oneWay time.Duration

	in      queue
	readMu  sync.Mutex
	pending []byte // released bytes a Read has not consumed yet
	readErr error

	out      queue
	outDone  chan struct{}
	writeMu  sync.Mutex
	writeErr error
	closing  sync.Once
	closeErr error
}

// receive stamps incoming data on arrival, independently of when the server
// gets around to reading it.
func (d *delayConn) receive() {
	for {
		buffer := make([]byte, 32*1024)
		n, err := d.Conn.Read(buffer)
		arrived := time.Now().Add(d.oneWay)
		if n > 0 {
			d.in.push(chunk{data: buffer[:n], release: arrived})
		}
		if err != nil {
			d.in.push(chunk{err: err, release: arrived})
			return
		}
	}
}

func (d *delayConn) Read(p []byte) (int, error) {
	d.readMu.Lock()
	defer d.readMu.Unlock()
	for len(d.pending) == 0 {
		if d.readErr != nil {
			return 0, d.readErr
		}
		next, ok := d.in.pop()
		if !ok {
			return 0, io.EOF
		}
		if next.err != nil {
			d.readErr = next.err
			continue
		}
		d.pending = next.data
	}
	n := copy(p, d.pending)
	d.pending = d.pending[n:]
	return n, nil
}

func (d *delayConn) Write(p []byte) (int, error) {
	d.writeMu.Lock()
	err := d.writeErr
	d.writeMu.Unlock()
	if err != nil {
		return 0, err
	}
	d.out.push(chunk{data: append([]byte(nil), p...), release: time.Now().Add(d.oneWay)})
	return len(p), nil
}

func (d *delayConn) send() {
	defer close(d.outDone)
	for {
		next, ok := d.out.pop()
		if !ok {
			return
		}
		if _, err := d.Conn.Write(next.data); err != nil {
			d.writeMu.Lock()
			if d.writeErr == nil {
				d.writeErr = err
			}
			d.writeMu.Unlock()
		}
	}
}

func (d *delayConn) SetDeadline(time.Time) error      { return nil }
func (d *delayConn) SetReadDeadline(time.Time) error  { return nil }
func (d *delayConn) SetWriteDeadline(time.Time) error { return nil }

func (d *delayConn) Close() error {
	d.closing.Do(func() {
		d.out.close()
		<-d.outDone
		d.closeErr = d.Conn.Close()
	})
	return d.closeErr
}
