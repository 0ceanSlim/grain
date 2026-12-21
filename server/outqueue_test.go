package server

import (
	"context"
	"fmt"
	"net"
	"sync"
	"testing"
	"time"
)

// The queue keeps order, refuses past its limit, and holds no array once
// a burst drains.
func TestOutQueue_OrderLimitAndRelease(t *testing.T) {
	o := newOutQueue(100)
	for i := 0; i < 100; i++ {
		if !o.tryPush([]byte(fmt.Sprint(i))) {
			t.Fatalf("push %d refused under the limit", i)
		}
	}
	if o.tryPush([]byte("x")) {
		t.Fatal("push past the limit accepted")
	}
	for i := 0; i < 100; i++ {
		b, ok := o.tryPop()
		if !ok || string(b) != fmt.Sprint(i) {
			t.Fatalf("pop %d: got %q, %v", i, b, ok)
		}
	}
	if _, ok := o.tryPop(); ok {
		t.Fatal("pop from an empty queue")
	}
	if o.q != nil {
		t.Errorf("drained queue kept a %d-slot array", cap(o.q))
	}

	// A trickle reuses one small array.
	o.tryPush([]byte("a"))
	o.tryPop()
	before := cap(o.q)
	for i := 0; i < 1000; i++ {
		o.tryPush([]byte("a"))
		o.tryPop()
	}
	if cap(o.q) != before || before == 0 {
		t.Errorf("trickle array went from %d to %d slots", before, cap(o.q))
	}
}

// A queue that never quite drains stays bounded: sent slots are reused.
func TestOutQueue_NeverEmptyStaysBounded(t *testing.T) {
	o := newOutQueue(8)
	o.tryPush([]byte("first"))
	for i := 0; i < 10000; i++ {
		o.tryPush([]byte("x"))
		o.tryPop()
	}
	if cap(o.q) > 16 {
		t.Errorf("array grew to %d slots for 8 messages", cap(o.q))
	}
}

// Many blocked pushers all get through as one consumer drains, in any
// interleaving, with nothing lost or repeated.
func TestOutQueue_ConcurrentPushers(t *testing.T) {
	o := newOutQueue(4)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	const pushers, each = 8, 500
	var wg sync.WaitGroup
	for p := 0; p < pushers; p++ {
		wg.Add(1)
		go func(p int) {
			defer wg.Done()
			for i := 0; i < each; i++ {
				if err := o.push(ctx, []byte(fmt.Sprintf("%d/%d", p, i))); err != nil {
					t.Error(err)
					return
				}
			}
		}(p)
	}
	seen := make(map[string]bool)
	timeout := time.After(10 * time.Second)
	for len(seen) < pushers*each {
		select {
		case <-timeout:
			t.Fatalf("stalled after %d messages", len(seen))
		default:
		}
		popCtx, popCancel := context.WithTimeout(ctx, 5*time.Second)
		b, ok := o.pop(popCtx)
		popCancel()
		if !ok {
			t.Fatalf("pop timed out after %d messages", len(seen))
		}
		if seen[string(b)] {
			t.Fatalf("%s delivered twice", b)
		}
		seen[string(b)] = true
	}
	wg.Wait()
}

// The idle sweep pings a quiet connection, leaves a recent one alone,
// and closes one silent past its timeout, once.
func TestCheckIdle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	now := time.Now()
	c := &Client{id: "idle", ctx: ctx, cancel: cancel, out: newOutQueue(4),
		idleTimeout: time.Minute, lastActivity: now}

	c.checkIdle(now.Add(5*time.Second), 15*time.Second)
	if c.out.len() != 0 || c.idleClosing.Load() {
		t.Fatal("pinged or closed a client heard from 5 s ago")
	}
	c.checkIdle(now.Add(20*time.Second), 15*time.Second)
	if msg, ok := c.out.tryPop(); !ok || msg != nil {
		t.Fatalf("quiet client not pinged: %q %v", msg, ok)
	}
	if c.idleClosing.Load() {
		t.Fatal("closed a client inside its timeout")
	}
	c.checkIdle(now.Add(2*time.Minute), 15*time.Second)
	if !c.idleClosing.Load() {
		t.Fatal("left a dead connection open")
	}
}

// Bytes read on the connection, a pong say, count as the client being
// there even when no message arrived.
func TestLastSeenCountsReads(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	cc := &corkConn{Conn: a}
	old := time.Now().Add(-time.Hour)
	c := &Client{cork: cc, lastActivity: old}
	if !c.lastSeen().Equal(old) {
		t.Fatalf("lastSeen = %v before any read", c.lastSeen())
	}
	go b.Write([]byte{0x8a, 0x00}) // a pong
	if _, err := cc.Read(make([]byte, 2)); err != nil {
		t.Fatal(err)
	}
	if time.Since(c.lastSeen()) > time.Second {
		t.Fatalf("lastSeen = %v after a read", c.lastSeen())
	}
}

func TestSweepInterval(t *testing.T) {
	for in, want := range map[time.Duration]time.Duration{
		0:                30 * time.Second,
		2 * time.Second:  time.Second,
		20 * time.Second: 5 * time.Second,
		2 * time.Minute:  30 * time.Second,
		time.Hour:        30 * time.Second,
	} {
		if got := sweepInterval(in); got != want {
			t.Errorf("sweepInterval(%v) = %v, want %v", in, got, want)
		}
	}
}

// A queue holds at most maxBytes, whatever the message count, but a lone
// message bigger than that still goes through.
func TestOutQueue_ByteCap(t *testing.T) {
	o := newOutQueue(1024)
	o.maxBytes = 100
	msg := make([]byte, 40)
	if !o.tryPush(msg) || !o.tryPush(msg) {
		t.Fatal("first two 40-byte messages should fit in 100 bytes")
	}
	if o.tryPush(msg) {
		t.Fatal("a third would pass 100 bytes")
	}
	o.tryPop()
	if !o.tryPush(msg) {
		t.Fatal("a pop should make room")
	}
	o.tryPop()
	o.tryPop()
	if o.bytes != 0 {
		t.Fatalf("drained queue counts %d bytes", o.bytes)
	}
	if !o.tryPush(make([]byte, 500)) {
		t.Fatal("an empty queue takes one oversize message")
	}
	if o.tryPush(make([]byte, 1)) {
		t.Fatal("nothing fits behind an oversize message")
	}

	// A blocking push waits for room rather than failing.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- o.push(ctx, make([]byte, 10)) }()
	select {
	case <-done:
		t.Fatal("push returned while the queue was full")
	case <-time.After(50 * time.Millisecond):
	}
	o.tryPop()
	if err := <-done; err != nil {
		t.Fatalf("push after a pop: %v", err)
	}
}
