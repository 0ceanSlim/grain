package server

import (
	"bytes"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/net/websocket"
)

// countConn records each Write it gets, as one syscall would be.
type countConn struct {
	net.Conn
	mu     sync.Mutex
	writes [][]byte
	block  chan struct{} // if set, Write waits on it
	closed bool
}

func (c *countConn) Write(p []byte) (int, error) {
	if c.block != nil {
		<-c.block
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writes = append(c.writes, append([]byte(nil), p...))
	return len(p), nil
}

func (c *countConn) Close() error                     { c.mu.Lock(); c.closed = true; c.mu.Unlock(); return nil }
func (c *countConn) SetWriteDeadline(time.Time) error { return nil }

func (c *countConn) count() int { c.mu.Lock(); defer c.mu.Unlock(); return len(c.writes) }

func TestCorkConnBatchesWrites(t *testing.T) {
	inner := &countConn{}
	c := &corkConn{Conn: inner}

	c.Write([]byte("a"))
	if inner.count() != 1 {
		t.Fatal("an uncorked write was held")
	}

	c.Cork()
	for _, s := range []string{"b", "c", "d"} {
		c.Write([]byte(s))
	}
	if inner.count() != 1 {
		t.Fatalf("corked writes reached the socket: %d writes", inner.count())
	}
	if err := c.Uncork(); err != nil {
		t.Fatal(err)
	}
	if inner.count() != 2 || string(inner.writes[1]) != "bcd" {
		t.Fatalf("uncork wrote %q, want one write of \"bcd\"", inner.writes[1:])
	}
	if err := c.Uncork(); err != nil || inner.count() != 2 {
		t.Fatal("an empty uncork wrote")
	}

	// A large frame doesn't wait for the batch to end.
	c.Cork()
	c.Write(bytes.Repeat([]byte("x"), corkFlushAt))
	if inner.count() != 3 {
		t.Fatal("a corked write past corkFlushAt was held")
	}
	c.Uncork()
}

func TestCorkConnCloseFlushes(t *testing.T) {
	inner := &countConn{}
	c := &corkConn{Conn: inner}
	c.Cork()
	c.Write([]byte("close frame"))
	c.Close()
	if inner.count() != 1 || string(inner.writes[0]) != "close frame" || !inner.closed {
		t.Fatalf("close lost held bytes: writes %q, closed %v", inner.writes, inner.closed)
	}
}

// Close during a write stuck on the peer closes at once, as on a plain
// connection, rather than waiting for the write.
func TestCorkConnCloseDuringWrite(t *testing.T) {
	inner := &countConn{block: make(chan struct{})}
	c := &corkConn{Conn: inner}
	go c.Write([]byte("stuck"))
	time.Sleep(20 * time.Millisecond)

	done := make(chan struct{})
	go func() { c.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Close waited for a stuck write")
	}
	close(inner.block)
}

// Through a real listener and x/net/websocket: frames written while
// corked arrive whole and in order, in fewer TCP writes than frames.
func TestCorkListenerWebsocket(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	const n = 200
	srv := &http.Server{
		ConnContext: withCorkConn,
		Handler: websocket.Handler(func(ws *websocket.Conn) {
			cc := corkFrom(ws.Request().Context())
			if cc == nil {
				t.Error("no corkConn on the upgrade request")
				return
			}
			cc.Cork()
			for i := 0; i < n; i++ {
				websocket.Message.Send(ws, strings.Repeat("e", i+1))
			}
			cc.Uncork()
			var b string
			websocket.Message.Receive(ws, &b) // wait for the client
		}),
	}
	go srv.Serve(corkListener{ln})
	defer srv.Close()

	ws, err := websocket.Dial("ws://"+ln.Addr().String()+"/", "", "http://localhost/")
	if err != nil {
		t.Fatal(err)
	}
	defer ws.Close()
	for i := 0; i < n; i++ {
		var msg string
		if err := websocket.Message.Receive(ws, &msg); err != nil {
			t.Fatalf("frame %d: %v", i, err)
		}
		if msg != strings.Repeat("e", i+1) {
			t.Fatalf("frame %d out of order or damaged: %d bytes", i, len(msg))
		}
	}
	websocket.Message.Send(ws, "done")
}
