package server

import (
	"sync"
	"time"

	"github.com/0ceanslim/grain/config"
)

// ConnectionManager tracks open connections.
//
// It used to evict the oldest connection whenever MemStats.Alloc/Sys
// passed a threshold. That ratio is heap use after GC and sits at 80-95%
// on any healthy Go program, so it evicted constantly and was disabled
// (#66). Memory is now guarded by a byte cap on each client's send queue
// and by refusing new connections when the live heap nears heap_size_mb
// (memgate.go); existing clients are never evicted.
type ConnectionManager struct {
	connections map[*Client]time.Time
	mu          sync.Mutex
}

// Global connection manager instance
var connManager = &ConnectionManager{
	connections: make(map[*Client]time.Time),
}

// RegisterConnection adds a connection to the manager.
func (cm *ConnectionManager) RegisterConnection(client *Client) {
	idleSweepOnce.Do(func() { go cm.sweepIdle() })

	cm.mu.Lock()
	cm.connections[client] = time.Now()
	cm.mu.Unlock()
}

// sweepInterval is how often the idle sweep runs for an idle timeout:
// a quarter of it, between 1 and 30 seconds. A quiet client is pinged
// about this often, so a live one answers several times before its
// timeout, and a dead one closes at most this long after its timeout.
// With the 120 s default that's every 30 s, which also keeps proxies
// (nginx closes a connection silent for 60 s by default) from cutting
// quiet subscribers.
func sweepInterval(idleTimeout time.Duration) time.Duration {
	if idleTimeout <= 0 {
		return 30 * time.Second
	}
	return min(max(idleTimeout/4, time.Second), 30*time.Second)
}

var idleSweepOnce sync.Once

// sweepIdle pings quiet connections and closes dead ones, forever. One
// sweep for every connection replaces a goroutine and a ticker each
// (#117). The interval follows the current idle_timeout, so a reload
// takes effect at the next sweep.
func (cm *ConnectionManager) sweepIdle() {
	var batch []*Client
	for {
		every := sweepInterval(currentIdleTimeout())
		now := <-time.After(every)
		cm.mu.Lock()
		batch = batch[:0]
		for c := range cm.connections {
			batch = append(batch, c)
		}
		cm.mu.Unlock()
		for _, c := range batch {
			c.checkIdle(now, every/2)
		}
		clear(batch)
	}
}

// currentIdleTimeout is idle_timeout from the live config.
func currentIdleTimeout() time.Duration {
	if cfg := config.GetConfig(); cfg != nil {
		return time.Duration(cfg.Server.IdleTimeout) * time.Second
	}
	return 0
}

// RemoveConnection removes a connection from tracking
func (cm *ConnectionManager) RemoveConnection(client *Client) {
	cm.mu.Lock()
	defer cm.mu.Unlock()

	delete(cm.connections, client)
}

// GetConnectionCount returns the current number of connections
func (cm *ConnectionManager) GetConnectionCount() int {
	cm.mu.Lock()
	defer cm.mu.Unlock()
	return len(cm.connections)
}
