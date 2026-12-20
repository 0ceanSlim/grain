package nostrdb

import (
	"context"
	"encoding/hex"
	"testing"
	"time"

	nostr "github.com/0ceanslim/grain/server/types"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
)

// search runs a NIP-50 query constrained to one kind and returns the ids.
func search(t *testing.T, db *NDB, query string, kind int) []string {
	t.Helper()
	txn, err := db.BeginQuery()
	if err != nil {
		t.Fatalf("begin query: %v", err)
	}
	defer txn.EndQuery()
	got, err := txn.TextSearch(query, nostr.Filter{Kinds: []int{kind}}, 10)
	if err != nil {
		t.Fatalf("text search: %v", err)
	}
	ids := make([]string, 0, len(got))
	for _, e := range got {
		ids = append(ids, e.ID)
	}
	return ids
}

// searchEventually polls search until it returns want results or 3 s
// pass. Text is indexed after the note commits (#118), so a fresh note
// can take a moment to become searchable.
func searchEventually(t *testing.T, db *NDB, query string, kind, want int) []string {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		got := search(t, db, query, kind)
		if len(got) == want || time.Now().After(deadline) {
			return got
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Issue #71: the fulltext kind set is configurable and defaults to
// {0, 1, 30023}. A kind-0 profile is searchable out of the box; a kind
// outside the set is not until an operator opts it in.
func TestFulltextKinds_DefaultAndOptIn(t *testing.T) {
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatalf("genkey: %v", err)
	}
	pub := hex.EncodeToString(schnorr.SerializePubKey(priv.PubKey()))
	ctx := context.Background()
	ts := time.Now().Unix()

	profile := signEvent(t, priv, pub, 0, `{"name":"quokka","about":"marsupial enjoyer"}`, nil, ts)
	reaction := signEvent(t, priv, pub, 7, "platypus approves", [][]string{{"e", "0000000000000000000000000000000000000000000000000000000000000001"}}, ts)

	t.Run("default_indexes_profiles_not_reactions", func(t *testing.T) {
		db := openTempDB(t) // Open -> DefaultFulltextKinds
		for _, e := range []nostr.Event{profile, reaction} {
			if err := db.StoreEvent(ctx, e); err != nil {
				t.Fatalf("store kind %d: %v", e.Kind, err)
			}
			waitForIngest(t, db, e.ID, true)
		}
		if got := searchEventually(t, db, "quokka", 0, 1); len(got) != 1 || got[0] != profile.ID {
			t.Fatalf("kind-0 search: got %v, want [%s]", got, profile.ID)
		}
		// Both notes were indexed in the same pass, so this is final.
		if got := search(t, db, "platypus", 7); len(got) != 0 {
			t.Fatalf("kind-7 search on default set: got %v, want none", got)
		}
	})

	t.Run("opt_in_kind", func(t *testing.T) {
		db, err := OpenWithOptions(t.TempDir(), Options{
			MapSizeMB:     32,
			IngestThreads: 1,
			FulltextKinds: []int{7},
		})
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		t.Cleanup(db.Close)
		for _, e := range []nostr.Event{profile, reaction} {
			if err := db.StoreEvent(ctx, e); err != nil {
				t.Fatalf("store kind %d: %v", e.Kind, err)
			}
			waitForIngest(t, db, e.ID, true)
		}
		if got := searchEventually(t, db, "platypus", 7, 1); len(got) != 1 || got[0] != reaction.ID {
			t.Fatalf("kind-7 search after opt-in: got %v, want [%s]", got, reaction.ID)
		}
		if got := search(t, db, "quokka", 0); len(got) != 0 {
			t.Fatalf("kind-0 search with set {7}: got %v, want none", got)
		}
	})

	t.Run("too_many_kinds_rejected", func(t *testing.T) {
		kinds := make([]int, MaxFulltextKinds+1)
		for i := range kinds {
			kinds[i] = i
		}
		if _, err := OpenWithOptions(t.TempDir(), Options{MapSizeMB: 32, FulltextKinds: kinds}); err == nil {
			t.Fatal("expected an error for 65 fulltext kinds")
		}
	})
}

// #118: text is indexed after the note commits, in batches. A note is
// searchable shortly after it is stored, a clean shutdown indexes whatever
// is still waiting, and notes stored while text indexing was off (as after
// a crash) are indexed when the database next opens.
func TestDeferredFulltext(t *testing.T) {
	priv, pub := newTestKey(t)
	ctx := context.Background()
	ts := time.Now().Unix() - 100
	dir := t.TempDir()
	open := func(flags int) *NDB {
		t.Helper()
		db, err := OpenWithOptions(dir, Options{MapSizeMB: 32, IngestThreads: 1, Flags: flags})
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		return db
	}

	db := open(0)
	a := signEvent(t, priv, pub, 1, "aardvark burrows", nil, ts)
	if err := db.StoreEvent(ctx, a); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if got := searchEventually(t, db, "aardvark", 1, 1); len(got) != 1 {
		t.Fatalf("stored note never became searchable: %v", got)
	}
	if lag := time.Since(start); lag > time.Second {
		t.Errorf("search lagged the write by %v", lag)
	}

	// Stored and closed at once: the shutdown pass indexes it.
	b := signEvent(t, priv, pub, 1, "badger setts", nil, ts+1)
	if err := db.StoreEvent(ctx, b); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db = open(0)
	if got := search(t, db, "badger", 1); len(got) != 1 {
		t.Fatalf("note stored before a clean shutdown wasn't indexed: %v", got)
	}
	db.Close()

	// Stored with text indexing off (1<<2, NO_FULLTEXT), so above the
	// watermark and unindexed, like notes a crash left behind.
	db = open(1 << 2)
	c := signEvent(t, priv, pub, 1, "capybara lounges", nil, ts+2)
	if err := db.StoreEvent(ctx, c); err != nil {
		t.Fatal(err)
	}
	db.Close()
	db = open(0)
	defer db.Close()
	if got := searchEventually(t, db, "capybara", 1, 1); len(got) != 1 {
		t.Fatalf("unindexed note wasn't picked up on open: %v", got)
	}

	// Deleting the newest note frees its key for the next one, which then
	// sits at or below the watermark and has to be indexed as it's written.
	d := signEvent(t, priv, pub, 1, "dugong grazes", nil, ts+3)
	if err := db.StoreEvent(ctx, d); err != nil {
		t.Fatal(err)
	}
	searchEventually(t, db, "dugong", 1, 1)
	idBytes, _ := hex.DecodeString(d.ID)
	var id [32]byte
	copy(id[:], idBytes)
	if err := db.DeleteNoteByID(id); err != nil {
		t.Fatal(err)
	}
	waitForIngest(t, db, d.ID, false)
	if got := search(t, db, "dugong", 1); len(got) != 0 {
		t.Fatalf("deleted note still searchable: %v", got)
	}
	e := signEvent(t, priv, pub, 1, "echidna forages", nil, ts+4)
	if err := db.StoreEvent(ctx, e); err != nil {
		t.Fatal(err)
	}
	if got := searchEventually(t, db, "echidna", 1, 1); len(got) != 1 {
		t.Fatalf("note on a reused key wasn't indexed: %v", got)
	}
}
