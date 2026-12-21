package server

import (
	"context"
	"math"
	"runtime"
	"runtime/debug"
	"testing"
	"time"
)

// Registering never evicts anyone: memory is guarded by the send queue's
// byte cap and the heap gate on new connections instead.
func TestRegisterConnectionKeepsEveryone(t *testing.T) {
	orig := connManager.connections
	t.Cleanup(func() {
		connManager.mu.Lock()
		connManager.connections = orig
		connManager.mu.Unlock()
	})
	connManager.mu.Lock()
	connManager.connections = make(map[*Client]time.Time)
	connManager.mu.Unlock()

	var cs []*Client
	for i := 0; i < 5; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		c := &Client{id: "c", ctx: ctx, cancel: cancel, out: newOutQueue(clientOutgoingBuffer)}
		connManager.RegisterConnection(c)
		cs = append(cs, c)
	}
	if n := connManager.GetConnectionCount(); n != 5 {
		t.Fatalf("%d tracked, want 5", n)
	}
	for _, c := range cs {
		if c.ctx.Err() != nil {
			t.Fatal("a registered client was closed")
		}
	}
	connManager.RemoveConnection(cs[0])
	if n := connManager.GetConnectionCount(); n != 4 {
		t.Fatalf("%d tracked after a remove, want 4", n)
	}
}

func resetMemGate() {
	memGateCheckedAt.Store(0)
	memGateGCAt.Store(0)
	memGateFull.Store(false)
}

// The gate stays open without heap_size_mb, shuts when the live heap is
// past 90% of it, and reopens once the limit is back.
func TestHeapGate(t *testing.T) {
	orig := debug.SetMemoryLimit(-1)
	t.Cleanup(func() { debug.SetMemoryLimit(orig); resetMemGate() })

	debug.SetMemoryLimit(math.MaxInt64)
	resetMemGate()
	if heapNearLimit() {
		t.Fatal("gate shut with no heap limit")
	}

	keep := make([]byte, 8<<20) // 8 MB the collector must keep
	debug.SetMemoryLimit(4 << 20)
	// The gate reads the live heap as of the last collection; near the
	// limit the collector runs constantly, so let one run.
	runtime.GC()
	resetMemGate()
	if !heapNearLimit() {
		t.Fatal("gate open with the live heap past a 4 MB limit")
	}
	runtime.KeepAlive(keep)

	debug.SetMemoryLimit(math.MaxInt64)
	resetMemGate()
	if heapNearLimit() {
		t.Fatal("gate still shut after the limit was lifted")
	}
}
