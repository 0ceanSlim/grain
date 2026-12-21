package metrics

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/0ceanslim/grain/server/utils/log"
)

// Bucket is what happened in one minute, hour or day. Counts are for the
// period; Peak* and DB* are levels: the highest seen, and the last
// sample.
type Bucket struct {
	Start       int64            `json:"start"` // unix seconds, UTC
	Accepted    int64            `json:"accepted,omitempty"`
	Duplicates  int64            `json:"duplicates,omitempty"`
	Bytes       int64            `json:"bytes,omitempty"` // of accepted events
	Rejected    map[string]int64 `json:"rejected,omitempty"`
	Refused     map[string]int64 `json:"refused,omitempty"` // connections
	Reqs        int64            `json:"reqs,omitempty"`
	Counts      int64            `json:"counts,omitempty"`
	Negs        int64            `json:"negs,omitempty"`
	Purged      int64            `json:"purged,omitempty"`
	SyncPulled  int64            `json:"sync_pulled,omitempty"`
	SyncPushed  int64            `json:"sync_pushed,omitempty"`
	ConnsOpened int64            `json:"conns_opened,omitempty"`
	PeakConns   int64            `json:"peak_conns,omitempty"`
	PeakHeap    int64            `json:"peak_heap,omitempty"`
	DBBytes     int64            `json:"db_bytes,omitempty"`
	DBEvents    int64            `json:"db_events,omitempty"`
}

// RejectedTotal sums the refused events over every reason.
func (b Bucket) RejectedTotal() int64 {
	var n int64
	for _, v := range b.Rejected {
		n += v
	}
	return n
}

// add folds m, a later period, into b.
func (b *Bucket) add(m Bucket) {
	b.Accepted += m.Accepted
	b.Duplicates += m.Duplicates
	b.Bytes += m.Bytes
	b.Rejected = addMap(b.Rejected, m.Rejected)
	b.Refused = addMap(b.Refused, m.Refused)
	b.Reqs += m.Reqs
	b.Counts += m.Counts
	b.Negs += m.Negs
	b.Purged += m.Purged
	b.SyncPulled += m.SyncPulled
	b.SyncPushed += m.SyncPushed
	b.ConnsOpened += m.ConnsOpened
	b.PeakConns = max(b.PeakConns, m.PeakConns)
	b.PeakHeap = max(b.PeakHeap, m.PeakHeap)
	if m.DBBytes > 0 || m.DBEvents > 0 {
		b.DBBytes, b.DBEvents = m.DBBytes, m.DBEvents
	}
}

func addMap(dst, src map[string]int64) map[string]int64 {
	for k, v := range src {
		if v == 0 {
			continue
		}
		if dst == nil {
			dst = map[string]int64{}
		}
		dst[k] += v
	}
	return dst
}

// clone copies b, maps included.
func (b Bucket) clone() Bucket {
	b.Rejected = addMap(nil, b.Rejected)
	b.Refused = addMap(nil, b.Refused)
	return b
}

const (
	keepMinutes = 60
	keepHours   = 30 * 24
	saveEvery   = 5 * time.Minute
	historyFile = "metrics.json"
)

// history is the rolled-up record. Minutes stay in memory; hours and days
// are saved.
type history struct {
	mu      sync.Mutex
	minutes []Bucket
	hours   []Bucket // closed hours, oldest first
	days    []Bucket // closed days, oldest first
	hour    Bucket   // the hour in progress
	day     Bucket   // the day in progress
	last    Totals   // counters at the last tick
	path    string
}

var h = &history{}

// savedHistory is metrics.json.
type savedHistory struct {
	Version int      `json:"version"`
	Hours   []Bucket `json:"hours"`
	Days    []Bucket `json:"days"`
	Hour    Bucket   `json:"hour"`
	Day     Bucket   `json:"day"`
}

var startOnce sync.Once

// Start loads the saved history from dataDir and rolls the counters up
// once a minute for the rest of the process. Later calls do nothing, so
// each restart of the server instance can call it.
func Start(dataDir string) {
	startOnce.Do(func() {
		h.mu.Lock()
		h.path = filepath.Join(dataDir, historyFile)
		h.load()
		h.last = CurrentTotals()
		h.mu.Unlock()
		go run(context.Background())
	})
}

// run ticks on each minute boundary.
func run(ctx context.Context) {
	lastSave := time.Now()
	for {
		now := time.Now()
		next := now.Truncate(time.Minute).Add(time.Minute)
		select {
		case <-ctx.Done():
			return
		case <-time.After(next.Sub(now)):
		}
		h.tick(next, CurrentTotals(), CurrentGauges())
		if time.Since(lastSave) >= saveEvery {
			lastSave = time.Now()
			Flush()
		}
	}
}

// tick closes the minute ending at now: the counters' change since the
// last tick becomes a minute bucket, added to the current hour and day.
func (h *history) tick(now time.Time, t Totals, g Gauges) {
	now = now.UTC()
	h.mu.Lock()
	defer h.mu.Unlock()

	d := t.sub(h.last)
	h.last = t
	m := Bucket{
		Start:       now.Add(-time.Minute).Truncate(time.Minute).Unix(),
		Accepted:    d.Accepted,
		Duplicates:  d.Duplicates,
		Bytes:       d.Bytes,
		Reqs:        d.Reqs,
		Counts:      d.Counts,
		Negs:        d.Negs,
		Purged:      d.Purged,
		SyncPulled:  d.SyncPulled,
		SyncPushed:  d.SyncPushed,
		ConnsOpened: d.ConnsOpened,
		PeakConns:   max(peakConns.Swap(g.Conns), g.Conns),
		PeakHeap:    g.HeapBytes,
		DBBytes:     g.DBUsedBytes,
		DBEvents:    g.DBEvents,
	}
	for i, r := range Reasons {
		if d.Rejected[i] != 0 {
			m.Rejected = addMap(m.Rejected, map[string]int64{r: d.Rejected[i]})
		}
	}
	for i, r := range RefuseReasons {
		if d.Refused[i] != 0 {
			m.Refused = addMap(m.Refused, map[string]int64{r: d.Refused[i]})
		}
	}

	h.minutes = append(h.minutes, m)
	if len(h.minutes) > keepMinutes {
		h.minutes = append(h.minutes[:0], h.minutes[len(h.minutes)-keepMinutes:]...)
	}

	start := time.Unix(m.Start, 0).UTC()
	if hs := start.Truncate(time.Hour).Unix(); h.hour.Start != hs {
		if h.hour.Start != 0 {
			h.hours = append(h.hours, h.hour)
			if len(h.hours) > keepHours {
				h.hours = append(h.hours[:0], h.hours[len(h.hours)-keepHours:]...)
			}
		}
		h.hour = Bucket{Start: hs}
	}
	h.hour.add(m)

	ds := time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC).Unix()
	if h.day.Start != ds {
		if h.day.Start != 0 {
			h.days = append(h.days, h.day)
		}
		h.day = Bucket{Start: ds}
	}
	h.day.add(m)
}

// sub is t minus the earlier o.
func (t Totals) sub(o Totals) Totals {
	d := Totals{
		Accepted:    t.Accepted - o.Accepted,
		Duplicates:  t.Duplicates - o.Duplicates,
		Bytes:       t.Bytes - o.Bytes,
		Reqs:        t.Reqs - o.Reqs,
		Counts:      t.Counts - o.Counts,
		Negs:        t.Negs - o.Negs,
		Purged:      t.Purged - o.Purged,
		SyncPulled:  t.SyncPulled - o.SyncPulled,
		SyncPushed:  t.SyncPushed - o.SyncPushed,
		ConnsOpened: t.ConnsOpened - o.ConnsOpened,
	}
	for i := range d.Rejected {
		d.Rejected[i] = t.Rejected[i] - o.Rejected[i]
	}
	for i := range d.Refused {
		d.Refused[i] = t.Refused[i] - o.Refused[i]
	}
	return d
}

// Minutes returns the last hour, one bucket a minute, oldest first.
func Minutes() []Bucket {
	h.mu.Lock()
	defer h.mu.Unlock()
	return cloneAll(h.minutes, nil)
}

// Hours returns the last 30 days by the hour, oldest first, the hour in
// progress last.
func Hours() []Bucket {
	h.mu.Lock()
	defer h.mu.Unlock()
	return cloneAll(h.hours, &h.hour)
}

// Days returns every day recorded, oldest first, today last.
func Days() []Bucket {
	h.mu.Lock()
	defer h.mu.Unlock()
	return cloneAll(h.days, &h.day)
}

func cloneAll(bs []Bucket, cur *Bucket) []Bucket {
	out := make([]Bucket, 0, len(bs)+1)
	for _, b := range bs {
		out = append(out, b.clone())
	}
	if cur != nil && cur.Start != 0 {
		out = append(out, cur.clone())
	}
	return out
}

// Sum adds up the hour buckets that start at or after since, the hour in
// progress included.
func Sum(since time.Time) Bucket {
	var s Bucket
	for _, b := range Hours() {
		if b.Start >= since.Unix() {
			s.add(b)
		}
	}
	return s
}

// load reads metrics.json, if there is one. The caller holds h.mu.
func (h *history) load() {
	b, err := os.ReadFile(h.path)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Startup().Warn("Metrics history not loaded", "file", h.path, "error", err)
		}
		return
	}
	var s savedHistory
	if err := json.Unmarshal(b, &s); err != nil {
		log.Startup().Warn("Metrics history unreadable, starting fresh", "file", h.path, "error", err)
		return
	}
	h.hours, h.days, h.hour, h.day = s.Hours, s.Days, s.Hour, s.Day
	if len(h.hours) > keepHours {
		h.hours = h.hours[len(h.hours)-keepHours:]
	}
}

// Flush writes the hour and day history to metrics.json now. The server
// calls it on shutdown; it also runs every few minutes.
func Flush() {
	h.mu.Lock()
	if h.path == "" {
		h.mu.Unlock()
		return
	}
	s := savedHistory{Version: 1, Hours: cloneAll(h.hours, nil), Days: cloneAll(h.days, nil),
		Hour: h.hour.clone(), Day: h.day.clone()}
	path := h.path
	h.mu.Unlock()

	b, err := json.Marshal(s)
	if err != nil {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		log.Startup().Warn("Metrics history not saved", "file", path, "error", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		log.Startup().Warn("Metrics history not saved", "file", path, "error", err)
	}
}
