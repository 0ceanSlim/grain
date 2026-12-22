package handlers

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/0ceanslim/grain/server/db/nostrdb"
	nostr "github.com/0ceanslim/grain/server/types"
)

// A search for more notes than nostrdb returns per call (128) is paged. It
// has to reach every match, whatever else is in the index: one old note
// with a longer word used to send the second page back to its date, past
// everything in between.
func TestSearchPagesThroughEveryMatch(t *testing.T) {
	k := newKey(t)
	base := time.Now().Unix() - 100_000
	const n = 300
	events := []nostr.Event{k.sign(t, 1, "numbatish", nil, base-50_000)}
	want := map[string]bool{}
	for i := int64(0); i < n; i++ {
		e := k.sign(t, 1, fmt.Sprintf("numbat %d saw a numbat near the other numbat", i), nil, base+i)
		events = append(events, e)
		want[e.ID] = true
	}
	db := nostrdb.GetDB()
	ctx := context.Background()
	for _, e := range events {
		if err := db.StoreEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
	}

	f := nostr.Filter{Kinds: []int{1}, Search: "numbat"}
	deadline := time.Now().Add(5 * time.Second)
	for {
		got, err := pagedTextSearch(db, f, 500)
		if err != nil {
			t.Fatal(err)
		}
		found, seen := 0, map[string]bool{}
		for _, e := range got {
			if seen[e.ID] {
				t.Fatalf("%s came back twice", e.ID[:8])
			}
			seen[e.ID] = true
			if want[e.ID] {
				found++
			}
		}
		if found == n {
			break
		}
		if time.Now().After(deadline) { // text is indexed after the commit
			t.Fatalf("found %d of %d notes", found, n)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
