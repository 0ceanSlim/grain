package server

import (
	"context"
	"fmt"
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

// The idle sweep closes a connection idle past its timeout, once, and
// leaves an active one alone.
func TestCloseIfIdle(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c := &Client{id: "idle", ctx: ctx, cancel: cancel, out: newOutQueue(1),
		idleTimeout: time.Minute, lastActivity: time.Now()}
	c.closeIfIdle(time.Now())
	if c.idleClosing.Load() {
		t.Fatal("closed an active connection")
	}
	c.closeIfIdle(time.Now().Add(2 * time.Minute))
	if !c.idleClosing.Load() {
		t.Fatal("left an idle connection open")
	}
}
