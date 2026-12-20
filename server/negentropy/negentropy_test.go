package negentropy

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"math/rand"
	"slices"
	"testing"
)

func itemFor(i int, ts uint64) Item {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(i))
	return Item{Timestamp: ts, ID: sha256.Sum256(b[:])}
}

// sortedIDs sorts and dedupes: with frame limits an id can come back in
// more than one round, as in the reference implementation.
func sortedIDs(ids [][IDSize]byte) [][IDSize]byte {
	out := slices.Clone(ids)
	slices.SortFunc(out, func(a, b [IDSize]byte) int { return bytes.Compare(a[:], b[:]) })
	return slices.Compact(out)
}

// reconcile runs a full exchange and returns what the initiator has that
// the responder lacks, and what it needs, plus the number of round trips.
func reconcile(t *testing.T, client, relay []Item, clientLimit, relayLimit int) (have, need [][IDSize]byte, rounds int) {
	t.Helper()
	ci, err := New(NewStorage(slices.Clone(client)), clientLimit)
	if err != nil {
		t.Fatal(err)
	}
	ri, err := New(NewStorage(slices.Clone(relay)), relayLimit)
	if err != nil {
		t.Fatal(err)
	}
	msg, err := ci.Initiate()
	if err != nil {
		t.Fatal(err)
	}
	for {
		rounds++
		if rounds > 5000 {
			t.Fatal("no convergence after 5000 rounds")
		}
		if clientLimit > 0 && len(msg) > clientLimit {
			t.Fatalf("initiator message %d bytes over its limit %d", len(msg), clientLimit)
		}
		reply, err := ri.Reconcile(msg)
		if err != nil {
			t.Fatalf("responder: %v", err)
		}
		if relayLimit > 0 && len(reply) > relayLimit {
			t.Fatalf("responder message %d bytes over its limit %d", len(reply), relayLimit)
		}
		next, done, err := ci.ReconcileInitiator(reply, &have, &need)
		if err != nil {
			t.Fatalf("initiator: %v", err)
		}
		if done {
			return have, need, rounds
		}
		msg = next
	}
}

func TestReconcile_RandomSets(t *testing.T) {
	r := rand.New(rand.NewSource(7))
	for _, tc := range []struct {
		name                    string
		shared, onlyC, onlyR    int
		clientLimit, relayLimit int
		sameSecond              bool
	}{
		{name: "both empty"},
		{name: "client empty", onlyR: 500},
		{name: "relay empty", onlyC: 500},
		{name: "identical", shared: 5000},
		{name: "small diff", shared: 5000, onlyC: 3, onlyR: 4},
		{name: "big diff", shared: 20000, onlyC: 3000, onlyR: 5000},
		{name: "one second", shared: 3000, onlyC: 40, onlyR: 40, sameSecond: true},
		{name: "frame limits", shared: 20000, onlyC: 6000, onlyR: 9000, clientLimit: 8192, relayLimit: 8192},
		{name: "relay limit only", shared: 1000, onlyR: 20000, relayLimit: 4096},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var client, relay []Item
			var wantHave, wantNeed [][IDSize]byte
			n := 0
			next := func() Item {
				n++
				ts := uint64(1_700_000_000 + r.Intn(100_000))
				if tc.sameSecond {
					ts = 1_700_000_000
				}
				return itemFor(n, ts)
			}
			for i := 0; i < tc.shared; i++ {
				it := next()
				client = append(client, it)
				relay = append(relay, it)
			}
			for i := 0; i < tc.onlyC; i++ {
				it := next()
				client = append(client, it)
				wantHave = append(wantHave, it.ID)
			}
			for i := 0; i < tc.onlyR; i++ {
				it := next()
				relay = append(relay, it)
				wantNeed = append(wantNeed, it.ID)
			}
			r.Shuffle(len(client), func(i, j int) { client[i], client[j] = client[j], client[i] })
			r.Shuffle(len(relay), func(i, j int) { relay[i], relay[j] = relay[j], relay[i] })

			have, need, rounds := reconcile(t, client, relay, tc.clientLimit, tc.relayLimit)
			if !slices.Equal(sortedIDs(have), sortedIDs(wantHave)) {
				t.Errorf("have: got %d ids, want %d", len(have), len(wantHave))
			}
			if !slices.Equal(sortedIDs(need), sortedIDs(wantNeed)) {
				t.Errorf("need: got %d ids, want %d", len(need), len(wantNeed))
			}
			t.Logf("%d rounds", rounds)
		})
	}
}

func TestVarint(t *testing.T) {
	for _, n := range []uint64{0, 1, 127, 128, 255, 16383, 16384, 1 << 32, maxU64} {
		enc := appendVarint(nil, n)
		r := &reader{buf: enc}
		got, err := r.varint()
		if err != nil || got != n || r.len() != 0 {
			t.Errorf("%d: decoded %d, err %v, %d bytes left", n, got, err, r.len())
		}
	}
	// Spec examples: 0x7F, then 0x81 0x00 for 128.
	if !bytes.Equal(appendVarint(nil, 127), []byte{0x7F}) || !bytes.Equal(appendVarint(nil, 128), []byte{0x81, 0x00}) {
		t.Error("varint isn't MSB-first base-128")
	}
	r := &reader{buf: bytes.Repeat([]byte{0xFF}, 11)}
	if _, err := r.varint(); err == nil {
		t.Error("an 11-byte varint decoded")
	}
}

// The fingerprint of an empty range is SHA-256 of 32 zero bytes and a 0
// count, cut to 16 bytes, which pins the sum, count and hash layout.
func TestFingerprint_Empty(t *testing.T) {
	s := NewStorage(nil)
	want := sha256.Sum256(append(make([]byte, 32), 0))
	got := s.fingerprint(0, 0)
	if !bytes.Equal(got[:], want[:16]) {
		t.Fatalf("empty fingerprint %x, want %x", got, want[:16])
	}
	// Sums carry across limbs: 0xff..ff + 1 = 0 (mod 2^256).
	var max, one Item
	for i := range max.ID {
		max.ID[i] = 0xFF
	}
	one.ID[0] = 1
	one.Timestamp = 1
	s = NewStorage([]Item{max, one})
	sum := sha256.Sum256(append(make([]byte, 32), 2))
	got = s.fingerprint(0, 2)
	if !bytes.Equal(got[:], sum[:16]) {
		t.Fatalf("carry: fingerprint %x, want %x", got, sum[:16])
	}
}

func TestResponder_BadMessages(t *testing.T) {
	ne, _ := New(NewStorage([]Item{itemFor(1, 5)}), 0)
	for name, msg := range map[string][]byte{
		"empty":            {},
		"bad version":      {0x12},
		"truncated":        {ProtocolVersion, 0x01},
		"bad mode":         {ProtocolVersion, 0x00, 0x00, 0x07},
		"long prefix":      {ProtocolVersion, 0x00, 0x21},
		"short fp":         {ProtocolVersion, 0x00, 0x00, modeFingerprint, 1, 2, 3},
		"id list too long": {ProtocolVersion, 0x00, 0x00, modeIDList, 0x05, 1, 2},
	} {
		if _, err := ne.Reconcile(msg); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
	// Another V1-range version gets this side's version back, alone.
	out, err := ne.Reconcile([]byte{0x62})
	if err != nil || !bytes.Equal(out, []byte{ProtocolVersion}) {
		t.Errorf("version negotiation: %x, %v", out, err)
	}
}

func TestNew_FrameLimitFloor(t *testing.T) {
	if _, err := New(NewStorage(nil), 1000); err == nil {
		t.Error("a 1000-byte frame limit was accepted")
	}
}
