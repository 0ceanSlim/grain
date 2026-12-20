package nostrdb

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	nostr "github.com/0ceanslim/grain/server/types"
)

// storeAll stores events and fails the test on the first error.
func storeAll(t *testing.T, db *NDB, evts ...nostr.Event) {
	t.Helper()
	for _, evt := range evts {
		if err := db.StoreEvent(context.Background(), evt); err != nil {
			t.Fatalf("store %s: %v", evt.ID, err)
		}
	}
}

// NIP-01: since <= created_at <= until, whichever index the query uses.
func TestQuery_UntilIsInclusive(t *testing.T) {
	db := openTempDB(t)
	priv, pub := newTestKey(t)
	ts := time.Now().Unix() - 100

	evt := signEvent(t, priv, pub, 5000, "at until", [][]string{{"t", "inclusive"}}, ts)
	storeAll(t, db, evt)

	at := time.Unix(ts, 0)
	limit := 10
	for name, f := range map[string]nostr.Filter{
		"authors+kinds": {Authors: []string{pub}, Kinds: []int{5000}},
		"kinds":         {Kinds: []int{5000}},
		"authors":       {Authors: []string{pub}},
		"ids":           {IDs: []string{evt.ID}},
		"tags":          {Tags: map[string][]string{"t": {"inclusive"}}},
		"no index":      {},
	} {
		f.Until, f.Since, f.Limit = &at, &at, &limit
		got, err := db.Query([]nostr.Filter{f}, limit)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(got) != 1 || got[0].ID != evt.ID {
			t.Errorf("%s: an event at exactly since = until wasn't returned (got %d)", name, len(got))
		}
	}
}

// NIP-01: limit 0 asks for no stored events.
func TestQuery_LimitZero(t *testing.T) {
	db := openTempDB(t)
	priv, pub := newTestKey(t)
	storeAll(t, db, signEvent(t, priv, pub, 1, "stored", nil, time.Now().Unix()))

	zero := 0
	got, err := db.Query([]nostr.Filter{{Authors: []string{pub}, Limit: &zero}}, 100)
	if err != nil {
		t.Fatalf("query: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("limit 0 returned %d stored events", len(got))
	}
}

// COUNT is exact: however many events share a second, and for several
// filters that match some of the same events.
func TestCount_Exact(t *testing.T) {
	db := openTempDB(t)
	priv, pub := newTestKey(t)
	base := time.Now().Unix() - 1000

	// 7 seconds of 3 events, then 25 events in one second.
	want := 0
	for sec := int64(0); sec < 7; sec++ {
		for i := 0; i < 3; i++ {
			storeAll(t, db, signEvent(t, priv, pub, 1, "count", [][]string{{"n", string(rune('a' + i))}}, base+sec))
			want++
		}
	}
	for i := 0; i < 25; i++ {
		storeAll(t, db, signEvent(t, priv, pub, 7, strings.Repeat("x", i+1), nil, base+100))
		want++
	}

	since := time.Unix(base+3, 0)
	for name, tc := range map[string]struct {
		filters []nostr.Filter
		want    int
	}{
		"author":               {[]nostr.Filter{{Authors: []string{pub}}}, want},
		"kind in one second":   {[]nostr.Filter{{Kinds: []int{7}}}, 25},
		"since":                {[]nostr.Filter{{Authors: []string{pub}, Since: &since}}, 4*3 + 25},
		"tag":                  {[]nostr.Filter{{Tags: map[string][]string{"n": {"a"}}}}, 7},
		"union, no overlap":    {[]nostr.Filter{{Kinds: []int{1}}, {Kinds: []int{7}}}, want},
		"union with overlap":   {[]nostr.Filter{{Authors: []string{pub}}, {Kinds: []int{7}}, {Tags: map[string][]string{"n": {"b"}}}}, want},
		"limit ignored":        {[]nostr.Filter{{Authors: []string{pub}, Limit: intPtr(5)}}, want},
		"nothing":              {[]nostr.Filter{{Kinds: []int{4242}}}, 0},
		"everything + nothing": {[]nostr.Filter{{}, {Kinds: []int{4242}}}, want},
	} {
		got, approx, err := db.CountFiltered(tc.filters)
		if err != nil {
			t.Fatalf("%s: count: %v", name, err)
		}
		if got != tc.want || approx {
			t.Errorf("%s: count = %d (approximate %v), want exactly %d", name, got, approx, tc.want)
		}
	}
}

func intPtr(n int) *int { return &n }

// A deleted event can't be published again, and neither can a version of
// a deleted address older than its deletion.
func TestTombstones(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	priv, pub := newTestKey(t)
	now := time.Now().Unix()

	note := signEvent(t, priv, pub, 1, "delete me", nil, now-10)
	storeAll(t, db, note)
	if err := db.ProcessDeletion(ctx, signEvent(t, priv, pub, 5, "", [][]string{{"e", note.ID}}, now-5)); err != nil {
		t.Fatalf("delete by id: %v", err)
	}
	if err := db.StoreEvent(ctx, note); err == nil || !strings.HasPrefix(err.Error(), "blocked:") {
		t.Fatalf("a deleted event was accepted again: %v", err)
	}

	// Someone else's deletion request doesn't count.
	otherPriv, otherPub := newTestKey(t)
	other := signEvent(t, priv, pub, 1, "not theirs to delete", nil, now-10)
	if err := db.ProcessDeletion(ctx, signEvent(t, otherPriv, otherPub, 5, "", [][]string{{"e", other.ID}}, now-5)); err != nil {
		t.Fatalf("foreign deletion: %v", err)
	}
	storeAll(t, db, other)

	addr := "30023:" + pub + ":post"
	article := signEvent(t, priv, pub, 30023, "v1", [][]string{{"d", "post"}}, now-20)
	storeAll(t, db, article)
	if err := db.ProcessDeletion(ctx, signEvent(t, priv, pub, 5, "", [][]string{{"a", addr}}, now-15)); err != nil {
		t.Fatalf("delete by address: %v", err)
	}
	older := signEvent(t, priv, pub, 30023, "v0", [][]string{{"d", "post"}}, now-18)
	if err := db.StoreEvent(ctx, older); err == nil || !strings.HasPrefix(err.Error(), "blocked:") {
		t.Fatalf("a version older than the address's deletion was accepted: %v", err)
	}
	newer := signEvent(t, priv, pub, 30023, "v2", [][]string{{"d", "post"}}, now-1)
	storeAll(t, db, newer)
}

// NIP-01: every filter in a REQ gets its own limit. The second filter's
// events are all older than the first's, so a shared result cap would
// return none of them (#124). An event both filters match comes back once.
func TestQuery_EachFilterGetsItsOwnLimit(t *testing.T) {
	db := openTempDB(t)
	privA, pubA := newTestKey(t)
	privB, pubB := newTestKey(t)
	now := time.Now().Unix()

	for i := 0; i < 5; i++ {
		storeAll(t, db, signEvent(t, privB, pubB, 1, fmt.Sprintf("old %d", i), nil, now-1000-int64(i)))
	}
	for i := 0; i < 10; i++ {
		storeAll(t, db, signEvent(t, privA, pubA, 1, fmt.Sprintf("new %d", i), nil, now-int64(i)))
	}

	five, two := 5, 2
	got, err := db.Query([]nostr.Filter{
		{Kinds: []int{1}, Limit: &five},
		{Authors: []string{pubB}, Limit: &two},
	}, 5)
	if err != nil {
		t.Fatal(err)
	}
	var fromA, fromB int
	for i, e := range got {
		if i > 0 && e.CreatedAt > got[i-1].CreatedAt {
			t.Fatalf("not newest first at %d", i)
		}
		if e.PubKey == pubA {
			fromA++
		} else {
			fromB++
		}
	}
	if fromA != 5 || fromB != 2 {
		t.Fatalf("got %d from the first filter and %d from the second, want 5 and 2", fromA, fromB)
	}

	// Overlapping filters: the newest kind 1 events also match authors:[A].
	got, err = db.Query([]nostr.Filter{
		{Kinds: []int{1}, Limit: &five},
		{Authors: []string{pubA}, Limit: &five},
	}, 500)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 5 {
		t.Fatalf("overlapping filters returned %d events, want 5 distinct", len(got))
	}

	// The limit argument caps a filter with no limit of its own, or a larger one.
	got, err = db.Query([]nostr.Filter{{Kinds: []int{1}}, {Authors: []string{pubB}}}, 3)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 6 {
		t.Fatalf("two filters capped at 3 each returned %d events, want 6", len(got))
	}
}

// An older version of a stored replaceable event is a duplicate, not a
// policy refusal (#125).
func TestSupersededReplaceableIsDuplicate(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	priv, pub := newTestKey(t)
	now := time.Now().Unix()

	storeAll(t, db, signEvent(t, priv, pub, 0, `{"name":"new"}`, nil, now-5))
	older := signEvent(t, priv, pub, 0, `{"name":"old"}`, nil, now-10)
	if err := db.StoreEvent(ctx, older); err == nil || !strings.HasPrefix(err.Error(), "duplicate:") {
		t.Fatalf("older kind 0: err = %v, want duplicate:", err)
	}
}

// The signature is checked once, in C, before an event is queued. A bad
// one is refused with invalid:, ephemeral events included, since those
// still go to live subscribers. A database opened for a trusted import
// skips the check.
func TestBadSignatureRefused(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	priv, pub := newTestKey(t)
	now := time.Now().Unix()

	forge := func(kind int) nostr.Event {
		evt := signEvent(t, priv, pub, kind, "forged", nil, now)
		b := []byte(evt.Sig)
		if b[0] == '0' {
			b[0] = '1'
		} else {
			b[0] = '0'
		}
		evt.Sig = string(b)
		return evt
	}
	for _, kind := range []int{1, 0, 30023, 20001, 5} {
		evt := forge(kind)
		var err error
		if kind == 5 {
			_, err = db.QueueDeletion(ctx, evt)
		} else {
			_, err = db.QueueEvent(ctx, evt)
		}
		if err == nil || err.Error() != "invalid: signature verification failed" {
			t.Errorf("kind %d with a bad signature: err = %v", kind, err)
		}
	}
	storeAll(t, db, signEvent(t, priv, pub, 1, "genuine", nil, now))

	trusted, err := OpenWithFlags(t.TempDir(), 32, 1, FlagSkipNoteVerify)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(trusted.Close)
	if err := trusted.StoreEvent(ctx, forge(1)); err != nil {
		t.Fatalf("trusted import refused an unverified signature: %v", err)
	}
}
