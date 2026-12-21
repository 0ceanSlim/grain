package server

import (
	"math"
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sync/atomic"
	"time"
)

// memGateFraction is how much of heap_size_mb the live heap may hold
// before new connections are refused. Existing clients are kept.
const memGateFraction = 0.9

// memGateCheckEvery bounds how often the heap is read: a burst of
// upgrades shares one reading.
const memGateCheckEvery = 100 * time.Millisecond

// memGateGCEvery bounds how often the gate forces a collection to
// confirm a high reading.
const memGateGCEvery = 2 * time.Second

var (
	memGateCheckedAt atomic.Int64 // unix nanos of the last reading
	memGateFull      atomic.Bool
	memGateGCAt      atomic.Int64 // unix nanos of the last forced collection
)

var liveHeapSample = []metrics.Sample{{Name: "/gc/heap/live:bytes"}}

// heapNearLimit reports whether the live heap, what the last GC kept, is
// past memGateFraction of the heap limit. Without heap_size_mb there's no
// limit and it never trips. Live heap rather than heap in use: in use
// includes garbage and sits near the limit on a healthy relay between
// collections. Reading it doesn't stop the program, unlike
// runtime.ReadMemStats.
func heapNearLimit() bool {
	now := time.Now().UnixNano()
	last := memGateCheckedAt.Load()
	if now-last < int64(memGateCheckEvery) || !memGateCheckedAt.CompareAndSwap(last, now) {
		return memGateFull.Load()
	}
	limit := debug.SetMemoryLimit(-1)
	if limit <= 0 || limit == math.MaxInt64 {
		memGateFull.Store(false)
		return false
	}
	full := liveHeap() >= memGateFraction*float64(limit)
	// The live heap is as of the last collection. On a relay gone quiet
	// after a burst, no collection may have run since, and the reading
	// would refuse connections indefinitely. Confirm with a fresh one.
	gcAt := memGateGCAt.Load()
	if full && now-gcAt >= int64(memGateGCEvery) && memGateGCAt.CompareAndSwap(gcAt, now) {
		runtime.GC()
		full = liveHeap() >= memGateFraction*float64(limit)
	}
	memGateFull.Store(full)
	return full
}

// liveHeap reads the bytes the last collection kept.
func liveHeap() float64 {
	s := make([]metrics.Sample, 1)
	copy(s, liveHeapSample)
	metrics.Read(s)
	if s[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return float64(s[0].Value.Uint64())
}

var heapObjectsSample = []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}

// heapInUse is the Go heap in use, garbage included: what runtime.MemStats
// calls HeapAlloc, read without stopping the program.
func heapInUse() int64 {
	s := make([]metrics.Sample, 1)
	copy(s, heapObjectsSample)
	metrics.Read(s)
	if s[0].Value.Kind() != metrics.KindUint64 {
		return 0
	}
	return int64(s[0].Value.Uint64())
}

// heapLimit is the heap_size_mb limit in bytes, or 0 when none is set.
func heapLimit() int64 {
	if l := debug.SetMemoryLimit(-1); l > 0 && l != math.MaxInt64 {
		return l
	}
	return 0
}
