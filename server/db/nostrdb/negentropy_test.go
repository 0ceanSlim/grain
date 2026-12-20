package nostrdb

import (
	"context"
	"encoding/hex"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	nostr "github.com/0ceanslim/grain/server/types"
)

// NegentropyItems serves a sync the set a REQ would: no expired events,
// and gift wraps only to the recipient they're p-tagged to.
func TestNegentropyItems(t *testing.T) {
	db := openTempDB(t)
	priv, pub := newTestKey(t)
	_, alice := newTestKey(t)
	_, bob := newTestKey(t)
	ctx := context.Background()
	now := time.Now().Unix()

	note := signEvent(t, priv, pub, 1, "kept", nil, now-10)
	expired := signEvent(t, priv, pub, 1, "gone", [][]string{{"expiration", strconv.FormatInt(now-1, 10)}}, now-20)
	later := signEvent(t, priv, pub, 1, "not yet", [][]string{{"expiration", strconv.FormatInt(now+3600, 10)}}, now-30)
	toAlice := signEvent(t, priv, pub, 1059, "wrap", [][]string{{"p", alice}}, now-40)
	toBob := signEvent(t, priv, pub, 1059, "wrap", [][]string{{"p", bob}}, now-50)
	for _, e := range []nostr.Event{note, expired, later, toAlice, toBob} {
		if err := db.StoreEvent(ctx, e); err != nil {
			t.Fatalf("store: %v", err)
		}
		waitForIngest(t, db, e.ID, true)
	}

	ids := func(authed string, f nostr.Filter) []string {
		t.Helper()
		items, err := db.NegentropyItems(f, 100, now, []int{1059}, authed)
		if err != nil {
			t.Fatalf("NegentropyItems: %v", err)
		}
		var out []string
		for _, it := range items {
			id := hex.EncodeToString(it.ID[:])
			out = append(out, id)
			var ev *nostr.Event
			for _, e := range []nostr.Event{note, expired, later, toAlice, toBob} {
				if e.ID == id {
					ev = &e
				}
			}
			if ev == nil || int64(it.Timestamp) != ev.CreatedAt {
				t.Errorf("item %s: timestamp %d doesn't match a stored event", id, it.Timestamp)
			}
		}
		slices.Sort(out)
		return out
	}
	want := func(es ...nostr.Event) []string {
		var out []string
		for _, e := range es {
			out = append(out, e.ID)
		}
		slices.Sort(out)
		return out
	}
	all := nostr.Filter{Authors: []string{pub}}

	if got := ids("", all); !slices.Equal(got, want(note, later)) {
		t.Errorf("anonymous: got %v", got)
	}
	if got := ids(alice, all); !slices.Equal(got, want(note, later, toAlice)) {
		t.Errorf("alice: got %v", got)
	}
	limit := 1
	if got := ids(bob, nostr.Filter{Kinds: []int{1059}, Limit: &limit}); !slices.Equal(got, want(toBob)) {
		t.Errorf("bob, gift wraps, limit ignored: got %v", got)
	}

	if _, err := db.NegentropyItems(all, 1, now, nil, ""); !errors.Is(err, ErrTooManyItems) {
		t.Errorf("over the cap: err %v, want ErrTooManyItems", err)
	}
	if items, err := db.NegentropyItems(all, 4, now, nil, ""); err != nil || len(items) != 4 {
		t.Errorf("exactly at the cap: %d items, err %v", len(items), err)
	}
	if items, err := db.NegentropyItems(nostr.Filter{Authors: []string{alice}}, 10, now, nil, ""); err != nil || len(items) != 0 {
		t.Errorf("no matches: %d items, err %v", len(items), err)
	}
}
