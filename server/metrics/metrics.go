// Package metrics counts what the relay does and keeps a bounded history
// of it (#12).
//
// Counters live for the life of the process, so they survive Apply, which
// restarts the server instance but not the process. Once a minute the
// change since the last minute becomes a minute bucket and is added to the
// current hour and day. The last 60 minutes are kept in memory only. Hours
// are kept for 30 days and days forever, in metrics.json in the data
// directory: a fixed 200 KB or so for the hours, plus about 120 KB a year
// for the days, so the history can run for years without needing care.
package metrics

import (
	"strings"
	"sync/atomic"
)

// Reasons are the labels a refused event is counted under, taken from
// the prefix of its OK message (NIP-01). The set is fixed so the history
// can't grow with free-text messages.
var Reasons = []string{
	"invalid",
	"auth-required",
	"restricted",
	"blocked",
	"rate-limited",
	"pow",
	"error",
	"other",
}

// RefuseReasons are why a connection was turned away before it was
// served: the per-IP connection rate, a blocked IP, max_connections, or
// the heap near heap_size_mb.
var RefuseReasons = []string{"rate_limit", "blocked", "max_conn", "memory"}

// ConnRefused counts a connection turned away for reason (one of
// RefuseReasons; others are ignored).
func ConnRefused(reason string) {
	for i, r := range RefuseReasons {
		if r == reason {
			c.refused[i].Add(1)
			return
		}
	}
}

// reasonIndex maps an OK message to its slot in Reasons.
func reasonIndex(msg string) int {
	prefix, _, found := strings.Cut(msg, ":")
	if found {
		for i, r := range Reasons {
			if r == prefix {
				return i
			}
		}
	}
	return len(Reasons) - 1 // other
}

// counters are monotonic totals since the process started.
type counters struct {
	accepted, duplicates, bytes atomic.Int64
	reqs, counts, negs          atomic.Int64
	purged                      atomic.Int64
	syncPulled, syncPushed      atomic.Int64
	connsOpened                 atomic.Int64
	rejected                    [8]atomic.Int64 // len(Reasons)
	refused                     [4]atomic.Int64 // len(RefuseReasons)
}

var (
	c counters
	// peakConns is the most connections seen since the last minute tick.
	peakConns atomic.Int64
)

// EventAccepted counts a client event that was stored, size bytes long.
func EventAccepted(size int) {
	c.accepted.Add(1)
	c.bytes.Add(int64(size))
}

// EventDuplicate counts a client event the relay already had.
func EventDuplicate() { c.duplicates.Add(1) }

// EventRejected counts a refused client event under the reason its OK
// message starts with.
func EventRejected(okMessage string) { c.rejected[reasonIndex(okMessage)].Add(1) }

// Req counts a REQ subscription.
func Req() { c.reqs.Add(1) }

// Count counts a COUNT request.
func Count() { c.counts.Add(1) }

// NegOpen counts a NIP-77 sync session a client opened.
func NegOpen() { c.negs.Add(1) }

// Purged counts events the purger deleted.
func Purged(n int) {
	if n > 0 {
		c.purged.Add(int64(n))
	}
}

// SyncPulled counts an event user sync fetched and stored.
func SyncPulled() { c.syncPulled.Add(1) }

// SyncPushed counts an event user sync sent to a user's relay.
func SyncPushed() { c.syncPushed.Add(1) }

// ConnOpened counts a new connection; current is how many are open now.
func ConnOpened(current int64) {
	c.connsOpened.Add(1)
	for {
		p := peakConns.Load()
		if current <= p || peakConns.CompareAndSwap(p, current) {
			return
		}
	}
}

// Totals are the counters since the process started.
type Totals struct {
	Accepted    int64
	Duplicates  int64
	Bytes       int64
	Rejected    [8]int64 // by Reasons
	Refused     [4]int64 // by RefuseReasons
	Reqs        int64
	Counts      int64
	Negs        int64
	Purged      int64
	SyncPulled  int64
	SyncPushed  int64
	ConnsOpened int64
}

// CurrentTotals reads every counter.
func CurrentTotals() Totals {
	t := Totals{
		Accepted:    c.accepted.Load(),
		Duplicates:  c.duplicates.Load(),
		Bytes:       c.bytes.Load(),
		Reqs:        c.reqs.Load(),
		Counts:      c.counts.Load(),
		Negs:        c.negs.Load(),
		Purged:      c.purged.Load(),
		SyncPulled:  c.syncPulled.Load(),
		SyncPushed:  c.syncPushed.Load(),
		ConnsOpened: c.connsOpened.Load(),
	}
	for i := range t.Rejected {
		t.Rejected[i] = c.rejected[i].Load()
	}
	for i := range t.Refused {
		t.Refused[i] = c.refused[i].Load()
	}
	return t
}

// RejectedTotal sums the refusals over every reason.
func (t Totals) RejectedTotal() int64 {
	var n int64
	for _, v := range t.Rejected {
		n += v
	}
	return n
}

// Gauges are the relay's current levels, sampled when needed.
type Gauges struct {
	Conns          int64
	HeapBytes      int64
	HeapLimitBytes int64 // 0 when heap_size_mb is unset
	DBUsedBytes    int64
	DBMapBytes     int64
	DBEvents       int64
	MessagesSent   int64
	WriteErrors    int64
	UptimeSeconds  int64
}

var gaugeHook atomic.Pointer[func() Gauges]

// SetGauges sets how the current levels are read. The server wires it at
// startup.
func SetGauges(fn func() Gauges) { gaugeHook.Store(&fn) }

// CurrentGauges reads the current levels, or zeros before SetGauges.
func CurrentGauges() Gauges {
	if fn := gaugeHook.Load(); fn != nil {
		return (*fn)()
	}
	return Gauges{}
}
