package nostrdb

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"os"
	"path/filepath"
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

// lastTxnID reads the id of the last commit from the two meta pages at the
// head of data.mdb. Every commit raises it by one.
func lastTxnID(t *testing.T, dir string) uint64 {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, "data.mdb"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// Page header, then magic, version, address, map size, two database
	// records and the last page number come before the txn id.
	const magicAt, txnAt = 16, 16 + 24 + 2*48 + 8
	var last uint64
	for _, page := range []int64{0, int64(os.Getpagesize())} {
		buf := make([]byte, txnAt+8)
		if _, err := f.ReadAt(buf, page); err != nil {
			t.Fatal(err)
		}
		if m := binary.LittleEndian.Uint32(buf[magicAt:]); m != 0xBEEFC0DE {
			t.Fatalf("no LMDB meta page at %d: magic %x", page, m)
		}
		last = max(last, binary.LittleEndian.Uint64(buf[txnAt:]))
	}
	return last
}

// A text pass is a second commit, so a note without text must not cause one.
// Relays that take events one at a time pay a disk sync for each.
func TestDeferredFulltextSkipsNotesWithoutText(t *testing.T) {
	priv, pub := newTestKey(t)
	ctx := context.Background()
	ts := time.Now().Unix() - 5000
	dir := t.TempDir()
	open := func() *NDB {
		t.Helper()
		db, err := OpenWithOptions(dir, Options{MapSizeMB: 32, IngestThreads: 1})
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		return db
	}
	store := func(db *NDB, kind int, content string) {
		t.Helper()
		ts++
		if err := db.StoreEvent(ctx, signEvent(t, priv, pub, kind, content, nil, ts)); err != nil {
			t.Fatal(err)
		}
	}

	db := open()
	store(db, 1, "aardvark burrows")
	if got := searchEventually(t, db, "aardvark", 1, 1); len(got) != 1 {
		t.Fatalf("stored note never became searchable: %v", got)
	}

	before := lastTxnID(t, dir)
	const reactions = 5
	for i := 0; i < reactions; i++ {
		store(db, 7, "+")
	}
	// An extra pass would run 100 ms after the write. Nothing announces that
	// it didn't, so give it time to.
	time.Sleep(400 * time.Millisecond)
	if got := lastTxnID(t, dir) - before; got != reactions {
		t.Errorf("%d reactions took %d commits, want %d", reactions, got, reactions)
	}

	// The next text note is indexed over the gap they left.
	store(db, 1, "badger setts")
	if got := searchEventually(t, db, "badger", 1, 1); len(got) != 1 {
		t.Fatalf("text note after reactions wasn't indexed: %v", got)
	}

	// A gap left at shutdown is no trouble for the next run.
	store(db, 7, "+")
	db.Close()
	db = open()
	defer db.Close()
	store(db, 1, "capybara lounges")
	if got := searchEventually(t, db, "capybara", 1, 1); len(got) != 1 {
		t.Fatalf("text note after a restart wasn't indexed: %v", got)
	}

	// Enough of them do cause one pass, so the gap can't grow without end.
	before = lastTxnID(t, dir)
	const many = 1024
	for i := 0; i < many; i++ {
		store(db, 7, "+")
	}
	deadline := time.Now().Add(3 * time.Second)
	for lastTxnID(t, dir)-before <= many && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := lastTxnID(t, dir) - before; got != many+1 {
		t.Errorf("%d reactions took %d commits, want %d", many, got, many+1)
	}
}
