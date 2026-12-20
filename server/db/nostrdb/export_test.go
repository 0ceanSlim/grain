package nostrdb

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	nostr "github.com/0ceanslim/grain/server/types"
)

// An export holds every stored event, as nostrdb stores it, and a filter
// narrows it. A deleted event isn't exported, and a note bigger than the
// chunk buffer still is.
func TestExport(t *testing.T) {
	db := openTempDB(t)
	priv, pub := newTestKey(t)
	ctx := context.Background()
	now := time.Now().Unix()

	var events []nostr.Event
	for i := 0; i < 300; i++ {
		kind := 1
		if i%3 == 0 {
			kind = 7
		}
		events = append(events, signEvent(t, priv, pub, kind, strings.Repeat("x", i*50), nil, now-int64(i)))
	}
	big := signEvent(t, priv, pub, 1, strings.Repeat("y", exportChunk+1000), nil, now-1000)
	events = append(events, big)
	for _, e := range events {
		if err := db.StoreEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
		waitForIngest(t, db, e.ID, true)
	}
	gone := events[10]
	idBytes, _ := hex.DecodeString(gone.ID)
	var id [32]byte
	copy(id[:], idBytes)
	if err := db.DeleteNoteByID(id); err != nil {
		t.Fatal(err)
	}
	waitForIngest(t, db, gone.ID, false)

	read := func(f *nostr.Filter) map[string]nostr.Event {
		t.Helper()
		var buf bytes.Buffer
		chunks := 0
		n, err := db.Export(&buf, f, func(int) { chunks++ })
		if err != nil {
			t.Fatal(err)
		}
		if chunks == 0 {
			t.Error("progress never called")
		}
		got := map[string]nostr.Event{}
		sc := bufio.NewScanner(&buf)
		sc.Buffer(nil, 4<<20)
		for sc.Scan() {
			var e nostr.Event
			if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
				t.Fatalf("line isn't an event: %v", err)
			}
			got[e.ID] = e
		}
		if err := sc.Err(); err != nil {
			t.Fatal(err)
		}
		if n != len(got) {
			t.Errorf("Export reported %d events, wrote %d", n, len(got))
		}
		return got
	}

	all := read(nil)
	if len(all) != len(events)-1 {
		t.Fatalf("exported %d events, want %d", len(all), len(events)-1)
	}
	if _, ok := all[gone.ID]; ok {
		t.Error("deleted event exported")
	}
	for _, e := range append(events[:5], big) {
		if got := all[e.ID]; got.Sig != e.Sig || got.Content != e.Content || got.CreatedAt != e.CreatedAt {
			t.Errorf("event %s changed in export", e.ID)
		}
	}

	since := time.Unix(now-30, 0)
	reactions := read(&nostr.Filter{Kinds: []int{7}, Since: &since})
	for _, e := range reactions {
		if e.Kind != 7 || e.CreatedAt < now-30 {
			t.Errorf("filter let through kind %d at %d", e.Kind, e.CreatedAt)
		}
	}
	if len(reactions) != 11 { // i = 0, 3, ..., 30
		t.Errorf("filtered export has %d events, want 11", len(reactions))
	}

	empty := openTempDB(t)
	var buf bytes.Buffer
	if n, err := empty.Export(&buf, nil, nil); n != 0 || err != nil || buf.Len() != 0 {
		t.Errorf("empty database: %d events, %d bytes, err %v", n, buf.Len(), err)
	}
}
