// Package arrivals records when the relay received events that were already
// old on arrival, so retention can age them from receipt instead of from
// their created_at (event_purge.retention_clock: received).
//
// Only late arrivals are recorded. An event received within the late-arrival
// threshold of its created_at is aged from created_at, which is at most that
// much early, so the ledger holds the late arrivals of one keep window rather
// than every event. It persists as an append-only file of
// "<event id> <unix seconds>" lines: Flush appends what was recorded since
// the last flush, and Prune rewrites the file without expired entries.
package arrivals

import (
	"bufio"
	"encoding/hex"
	"errors"
	"io/fs"
	"os"
	"strconv"
	"strings"
	"sync"
)

// entry is one arrival. Ids are kept as bytes, not hex: a user sync can
// record a million of them in a day.
type entry struct {
	id [32]byte
	t  int64
}

// Ledger maps event ids to the unix time they arrived. Safe for concurrent
// use.
type Ledger struct {
	path string

	mu      sync.Mutex
	at      map[[32]byte]int64
	pending []entry // recorded since the last write

	fileMu sync.Mutex // serializes Flush's append against Prune's rewrite
}

// Open loads the ledger at path. A missing file is an empty ledger;
// malformed lines are skipped.
func Open(path string) (*Ledger, error) {
	l := &Ledger{path: path, at: make(map[[32]byte]int64)}
	f, err := os.Open(path)
	if errors.Is(err, fs.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if id, t, ok := parseLine(sc.Text()); ok {
			l.at[id] = t
		}
	}
	return l, sc.Err()
}

// Record notes that id arrived at t. The first arrival wins. An id that
// isn't 64 hex characters is ignored.
func (l *Ledger) Record(id string, t int64) {
	k, ok := parseID(id)
	if !ok {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.at[k]; ok {
		return
	}
	l.at[k] = t
	l.pending = append(l.pending, entry{k, t})
}

// ArrivedAt returns when id arrived, if its arrival was recorded.
func (l *Ledger) ArrivedAt(id string) (int64, bool) {
	k, ok := parseID(id)
	if !ok {
		return 0, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	t, ok := l.at[k]
	return t, ok
}

// Len returns the number of recorded arrivals.
func (l *Ledger) Len() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.at)
}

// Flush appends the arrivals recorded since the last write. On failure they
// stay queued for the next attempt.
func (l *Ledger) Flush() error {
	l.fileMu.Lock()
	defer l.fileMu.Unlock()

	l.mu.Lock()
	add := l.pending
	l.pending = nil
	l.mu.Unlock()
	if len(add) == 0 {
		return nil
	}

	err := writeEntries(l.path, os.O_APPEND, add)
	if err != nil {
		l.mu.Lock()
		l.pending = append(add, l.pending...)
		l.mu.Unlock()
	}
	return err
}

// Prune forgets arrivals at or before cutoff, which no longer keep anything
// from being purged, and rewrites the file with what remains. It returns how
// many it forgot.
func (l *Ledger) Prune(cutoff int64) (int, error) {
	l.fileMu.Lock()
	defer l.fileMu.Unlock()

	l.mu.Lock()
	n := 0
	for id, t := range l.at {
		if t <= cutoff {
			delete(l.at, id)
			n++
		}
	}
	if n == 0 {
		l.mu.Unlock()
		return 0, nil
	}
	// The rewrite carries every live entry, so it also covers what was
	// pending; restore that on failure so a later Flush still writes it.
	taken := l.pending
	l.pending = nil
	keep := make([]entry, 0, len(l.at))
	for id, t := range l.at {
		keep = append(keep, entry{id, t})
	}
	l.mu.Unlock()

	if err := rewrite(l.path, keep); err != nil {
		l.mu.Lock()
		l.pending = append(taken, l.pending...)
		l.mu.Unlock()
		return n, err
	}
	return n, nil
}

func parseID(s string) (id [32]byte, ok bool) {
	if len(s) != 64 {
		return id, false
	}
	_, err := hex.Decode(id[:], []byte(s))
	return id, err == nil
}

func parseLine(s string) ([32]byte, int64, bool) {
	hexID, ts, ok := strings.Cut(strings.TrimSpace(s), " ")
	if !ok {
		return [32]byte{}, 0, false
	}
	id, ok := parseID(hexID)
	if !ok {
		return id, 0, false
	}
	t, err := strconv.ParseInt(ts, 10, 64)
	return id, t, err == nil
}

// writeEntries writes one line per entry to path, opened with mode.
func writeEntries(path string, mode int, entries []entry) error {
	f, err := os.OpenFile(path, mode|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	w := bufio.NewWriter(f)
	var line []byte
	for _, e := range entries {
		line = hex.AppendEncode(line[:0], e.id[:])
		line = append(line, ' ')
		line = strconv.AppendInt(line, e.t, 10)
		line = append(line, '\n')
		if _, err := w.Write(line); err != nil {
			f.Close()
			return err
		}
	}
	if err := w.Flush(); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}

func rewrite(path string, entries []entry) error {
	tmp := path + ".tmp"
	if err := writeEntries(tmp, os.O_TRUNC, entries); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
