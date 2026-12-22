package nostrdb

import (
	"context"
	"fmt"
	"testing"
	"time"

	nostr "github.com/0ceanslim/grain/server/types"
)

// A search returns the newest notes with the word, each once. A note that
// repeats the word used to take a result slot per mention, and the scan
// used to open with the oldest note holding the next longer word.
func TestTextSearchNewestNotesOnce(t *testing.T) {
	priv, pub := newTestKey(t)
	ctx := context.Background()
	db := openTempDB(t)
	base := time.Now().Unix() - 100_000
	store := func(content string, ts int64) string {
		t.Helper()
		e := signEvent(t, priv, pub, 1, content, nil, ts)
		if err := db.StoreEvent(ctx, e); err != nil {
			t.Fatal(err)
		}
		return e.ID
	}

	old := store("wombatish things from long ago", base-50_000)
	const n = 30
	var ids []string
	for i := int64(0); i < n; i++ {
		ids = append(ids, store(fmt.Sprintf("wombat number %d met a wombat and another wombat", i), base+i))
	}
	both := store("quoll and wombat, quoll and wombat", base+n)
	ids = append(ids, both)
	searchEventually(t, db, "quoll", 1, 1)

	run := func(query string, limit int) []string {
		t.Helper()
		got, err := db.TextSearch(query, nostr.Filter{Kinds: []int{1}}, limit)
		if err != nil {
			t.Fatal(err)
		}
		out := make([]string, 0, len(got))
		for _, e := range got {
			out = append(out, e.ID)
		}
		return out
	}

	got := run("wombat", 20)
	if len(got) != 20 {
		t.Fatalf("limit 20 returned %d notes", len(got))
	}
	for i, id := range got {
		if want := ids[len(ids)-1-i]; id != want {
			t.Fatalf("result %d is %s, want %s (newest first)", i, id[:8], want[:8])
		}
	}
	if got := run("wombat", 100); len(got) != len(ids) {
		t.Errorf("found %d notes, want %d", len(got), len(ids))
	}
	if got := run("quoll wombat", 20); len(got) != 1 || got[0] != both {
		t.Errorf("two words: got %v, want only %s", got, both[:8])
	}
	// Part of a word still finds a longer one when nothing closer matches.
	if got := run("wombatis", 20); len(got) == 0 || got[0] != old {
		t.Errorf("partial word: got %v, want %s", got, old[:8])
	}
}
