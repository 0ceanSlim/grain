package config

import (
	"runtime"
	"runtime/debug"
	"runtime/metrics"
	"sync"
	"sync/atomic"
	"time"

	cfgType "github.com/0ceanslim/grain/config/types"
	"github.com/0ceanslim/grain/server/utils/log"
)

func SetResourceLimit(cfg *cfgType.ResourceLimits) {
	// Set CPU cores
	runtime.GOMAXPROCS(cfg.CPUCores)
	log.Config().Info("CPU cores limit set", "cores", cfg.CPUCores)

	// Set maximum heap size
	startLimitOnce.Do(func() { startLimit = debug.SetMemoryLimit(-1) })
	if cfg.HeapSizeMB > 0 {
		heapSize := int64(uint64(cfg.HeapSizeMB) * 1024 * 1024)
		debug.SetMemoryLimit(heapSize)
		heapLimitSet.Store(true)
		log.Config().Info("Heap size limit set", "size_mb", cfg.HeapSizeMB)
	} else if heapLimitSet.Swap(false) {
		// Unset on Apply: go back to the limit the process started with
		// (GOMEMLIMIT, or none).
		debug.SetMemoryLimit(startLimit)
	}

	// memory_mb: warn, at most once a minute, while the Go heap is past it.
	// One watcher per process: an Apply calls this again, and each call
	// used to start another loop that never stopped.
	memoryWarnMB.Store(int64(cfg.MemoryMB))
	if cfg.MemoryMB > 0 {
		memoryWatchOnce.Do(func() { go watchMemory() })
		log.Config().Info("Memory usage warning enabled", "limit_mb", cfg.MemoryMB)
	}
}

var (
	heapLimitSet    atomic.Bool // heap_size_mb set the Go memory limit
	startLimit      int64       // the limit before heap_size_mb, from GOMEMLIMIT or none
	startLimitOnce  sync.Once
	memoryWarnMB    atomic.Int64
	memoryWatchOnce sync.Once
)

var heapSample = []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}

// watchMemory checks the heap every 10 seconds. It reads runtime/metrics,
// which doesn't stop the program the way runtime.ReadMemStats does, and
// no longer forces debug.FreeOSMemory, a full collection, every second.
func watchMemory() {
	var lastWarn time.Time
	for range time.Tick(10 * time.Second) {
		limit := memoryWarnMB.Load()
		if limit <= 0 {
			continue
		}
		s := make([]metrics.Sample, 1)
		copy(s, heapSample)
		metrics.Read(s)
		if s[0].Value.Kind() != metrics.KindUint64 {
			continue
		}
		used := int64(s[0].Value.Uint64() >> 20)
		if used > limit && time.Since(lastWarn) >= time.Minute {
			lastWarn = time.Now()
			log.Config().Warn("Memory usage exceeded limit", "used_mb", used, "limit_mb", limit)
		}
	}
}
