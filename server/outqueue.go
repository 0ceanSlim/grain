package server

import (
	"context"
	"sync"
)

// outQueue is a client's outbound message queue. It holds at most limit
// messages, like a buffered channel, but its storage grows only as
// messages arrive and goes back to nothing once drained. A buffered
// channel allocates its whole buffer up front: at 1024 slots that was
// 24 KB per connection, idle or not (#117).
//
// It also holds at most maxBytes of messages, so a slow reader costs a
// bounded amount whatever the event sizes: 1024 large events could
// otherwise hold hundreds of MB for one connection. A single message
// bigger than maxBytes still goes through when the queue is empty.
//
// One goroutine pops (writeLoop); any number push.
type outQueue struct {
	mu    sync.Mutex
	q     [][]byte
	head  int
	limit int

	bytes    int // queued bytes
	maxBytes int

	ready chan struct{} // a message may be waiting
	space chan struct{} // a slot may have opened
}

// outQueueKeep is the largest array a drained queue keeps.
const outQueueKeep = 64

func newOutQueue(limit int) *outQueue {
	return &outQueue{
		limit:    limit,
		maxBytes: clientOutgoingBytes,
		ready:    make(chan struct{}, 1),
		space:    make(chan struct{}, 1),
	}
}

func notify(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

// len returns how many messages are queued.
func (o *outQueue) len() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.q) - o.head
}

// enqueue appends b if there's room, and reports whether it did and
// whether room is left after it. The caller holds o.mu.
func (o *outQueue) enqueue(b []byte) (ok, more bool) {
	n := len(o.q) - o.head
	if n >= o.limit || (n > 0 && o.bytes+len(b) > o.maxBytes) {
		return false, false
	}
	if o.head > 0 && len(o.q) == cap(o.q) {
		// Reuse the slots already sent rather than grow.
		copy(o.q, o.q[o.head:])
		clear(o.q[n:])
		o.q, o.head = o.q[:n], 0
	}
	o.q = append(o.q, b)
	o.bytes += len(b)
	return true, n+1 < o.limit && o.bytes < o.maxBytes
}

// tryPush queues b, or reports false when the queue is full.
func (o *outQueue) tryPush(b []byte) bool {
	o.mu.Lock()
	ok, _ := o.enqueue(b)
	o.mu.Unlock()
	if ok {
		notify(o.ready)
	}
	return ok
}

// push queues b, waiting for room. It returns ctx's error if ctx ends
// first.
func (o *outQueue) push(ctx context.Context, b []byte) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		o.mu.Lock()
		ok, more := o.enqueue(b)
		o.mu.Unlock()
		if ok {
			notify(o.ready)
			if more {
				// Pass the wakeup on to any other waiting pusher.
				notify(o.space)
			}
			return nil
		}
		select {
		case <-o.space:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// tryPop takes the oldest message, if there is one.
func (o *outQueue) tryPop() ([]byte, bool) {
	o.mu.Lock()
	if o.head == len(o.q) {
		o.mu.Unlock()
		return nil, false
	}
	b := o.q[o.head]
	o.q[o.head] = nil
	o.head++
	o.bytes -= len(b)
	if o.head == len(o.q) {
		// Drained. Keep a small array for the next message, but let a
		// burst's big one go.
		if cap(o.q) > outQueueKeep {
			o.q = nil
		} else {
			o.q = o.q[:0]
		}
		o.head = 0
	}
	o.mu.Unlock()
	notify(o.space)
	return b, true
}

// pop takes the oldest message, waiting for one. It reports false once
// ctx ends.
func (o *outQueue) pop(ctx context.Context) ([]byte, bool) {
	for {
		if b, ok := o.tryPop(); ok {
			return b, true
		}
		select {
		case <-o.ready:
		case <-ctx.Done():
			return nil, false
		}
	}
}
