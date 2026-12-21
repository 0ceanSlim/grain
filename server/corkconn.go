package server

import (
	"context"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// corkConn lets a connection's write loop send many websocket frames in
// one syscall. golang.org/x/net/websocket flushes every frame straight to
// the socket, so a REQ answered with 500 events cost 500 writes, and on a
// busy relay most of the CPU went to them. While corked, Write appends to
// a buffer; Uncork sends the buffer in one write.
//
// Frames still go through x/net/websocket's writer, which holds its own
// lock for each frame, so a pong or close frame written from the read loop
// can't land inside another frame. It only waits for the next Uncork.
type corkConn struct {
	net.Conn

	mu     sync.Mutex
	corked bool
	buf    []byte

	// lastRead is when bytes last arrived, in unix nanoseconds. It sees
	// the pongs golang.org/x/net/websocket answers and discards inside
	// Receive, so the idle sweep can tell a quiet client from a dead one.
	lastRead atomic.Int64
}

// Read reads from the connection and notes when bytes arrived.
func (c *corkConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.lastRead.Store(time.Now().UnixNano())
	}
	return n, err
}

// LastRead returns when bytes last arrived, or the zero time if none have.
func (c *corkConn) LastRead() time.Time {
	if ns := c.lastRead.Load(); ns != 0 {
		return time.Unix(0, ns)
	}
	return time.Time{}
}

// corkFlushAt is the most a corked connection holds before writing
// through: one large event doesn't need company to fill a syscall.
const corkFlushAt = 64 << 10

func (c *corkConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.corked {
		return c.Conn.Write(p)
	}
	c.buf = append(c.buf, p...)
	if len(c.buf) >= corkFlushAt {
		if err := c.flushLocked(); err != nil {
			return 0, err
		}
	}
	return len(p), nil
}

// Cork holds writes until Uncork.
func (c *corkConn) Cork() {
	c.mu.Lock()
	c.corked = true
	c.mu.Unlock()
}

// Uncork writes whatever was held, and lets later writes through.
func (c *corkConn) Uncork() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.corked = false
	return c.flushLocked()
}

func (c *corkConn) flushLocked() error {
	if len(c.buf) == 0 {
		return nil
	}
	_, err := c.Conn.Write(c.buf)
	if cap(c.buf) > 4*corkFlushAt {
		c.buf = nil // don't keep a burst's buffer for the connection's life
	} else {
		c.buf = c.buf[:0]
	}
	return err
}

// corkCloseWait bounds how long Close spends sending held frames (the
// close frame among them) to a peer that may have stopped reading.
const corkCloseWait = time.Second

// Close sends anything still held, then closes the connection. If a write
// is in progress it closes at once instead, as a plain net.Conn would, so
// a write blocked on a stuck peer ends now rather than at its deadline.
func (c *corkConn) Close() error {
	if c.mu.TryLock() {
		c.corked = false
		if len(c.buf) > 0 {
			c.Conn.SetWriteDeadline(time.Now().Add(corkCloseWait))
			c.flushLocked()
		}
		c.mu.Unlock()
	}
	return c.Conn.Close()
}

// ReadFrom keeps net/http's sendfile path for static files. Those
// connections are never corked.
func (c *corkConn) ReadFrom(r io.Reader) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if err := c.flushLocked(); err != nil {
		return 0, err
	}
	if rf, ok := c.Conn.(io.ReaderFrom); ok {
		return rf.ReadFrom(r)
	}
	return io.Copy(c.Conn, r)
}

// CloseWrite keeps net/http's half-close of a TCP connection.
func (c *corkConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return nil
}

// corkListener wraps every accepted connection in a corkConn.
type corkListener struct{ net.Listener }

func (l corkListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &corkConn{Conn: conn}, nil
}

type corkKey struct{}

// withCorkConn is the http.Server ConnContext that lets ClientHandler find
// its connection's corkConn from the upgrade request.
func withCorkConn(ctx context.Context, c net.Conn) context.Context {
	if cc, ok := c.(*corkConn); ok {
		return context.WithValue(ctx, corkKey{}, cc)
	}
	return ctx
}

// corkFrom returns the request's corkConn, or nil when the server wasn't
// started with a corkListener (tests, mostly), in which case every frame
// is written on its own as before.
func corkFrom(ctx context.Context) *corkConn {
	cc, _ := ctx.Value(corkKey{}).(*corkConn)
	return cc
}
