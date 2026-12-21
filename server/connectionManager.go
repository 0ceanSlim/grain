package server

import (
	"sync"
	"time"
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
	idleSweepOnce.Do(func() { go cm.sweepIdle(idleSweepInterval) })

	cm.mu.Lock()
	cm.connections[client] = time.Now()
	cm.mu.Unlock()
}

// idleSweepInterval is how often idle connections are looked for, so a
// connection closes at most this long after its idle timeout passes.
const idleSweepInterval = 30 * time.Second

var idleSweepOnce sync.Once

// sweepIdle closes connections idle past their timeout, forever. One
// sweep for every connection replaces a goroutine and a ticker each
// (#117).
func (cm *ConnectionManager) sweepIdle(every time.Duration) {
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	var batch []*Client
	for now := range ticker.C {
		cm.mu.Lock()
		batch = batch[:0]
		for c := range cm.connections {
			batch = append(batch, c)
		}
		cm.mu.Unlock()
		for _, c := range batch {
			c.closeIfIdle(now)
		}
		clear(batch)
	}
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
