package nostrdb

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	nostr "github.com/0ceanslim/grain/server/types"
)

// streamAll collects StreamQuery's output as parsed events.
func streamAll(t *testing.T, db *NDB, filters []nostr.Filter, limit int) []nostr.Event {
	t.Helper()
	var got []nostr.Event
	_, err := db.StreamQuery(filters, limit,
		func(n Note, dst []byte) ([]byte, bool) {
			out, err := n.AppendJSON(dst)
			if err != nil {
				t.Fatalf("AppendJSON: %v", err)
			}
			return out, true
		},
		func(frame []byte) error {
			var evt nostr.Event
			if err := json.Unmarshal(frame, &evt); err != nil {
				t.Fatalf("frame isn't an event: %v: %s", err, frame)
			}
			got = append(got, evt)
			return nil
		})
	if err != nil {
		t.Fatalf("StreamQuery: %v", err)
	}
	return got
}

func eventIDs(evts []nostr.Event) []string {
	ids := make([]string, len(evts))
	for i, e := range evts {
		ids[i] = e.ID
	}
	return ids
}

// StreamQuery returns what Query returns, in the same order, across pages
// and for a union of filters.
func TestStreamQuery_MatchesQuery(t *testing.T) {
	db := openTempDB(t)
	priv, pub := newTestKey(t)
	base := time.Now().Unix() - 10000

	// 3 events a second, so same-second order matters at page edges.
	var evts []nostr.Event
	for i := 0; i < 200; i++ {
		kind := 1
		if i%4 == 0 {
			kind = 7
		}
		evts = append(evts, signEvent(t, priv, pub, kind, "n", [][]string{{"t", "x"}}, base+int64(i/3)))
	}
	storeAll(t, db, evts...)

	l150, l40 := 150, 40
	for name, filters := range map[string][]nostr.Filter{
		"one filter, 3 pages": {{Kinds: []int{1}}},
		"limit":               {{Authors: []string{pub}, Limit: &l150}},
		"union with overlap": {
			{Kinds: []int{7}},
			{Tags: map[string][]string{"t": {"x"}}, Limit: &l40},
			{Authors: []string{pub}, Limit: &l40},
		},
	} {
		want, err := db.Query(filters, 1000)
		if err != nil {
			t.Fatalf("%s: Query: %v", name, err)
		}
		got := streamAll(t, db, filters, 1000)
		if !reflect.DeepEqual(eventIDs(got), eventIDs(want)) {
			t.Errorf("%s: stream order differs from Query (%d vs %d events)", name, len(got), len(want))
			continue
		}
		for i := range got {
			if !reflect.DeepEqual(got[i], want[i]) {
				t.Errorf("%s: event %d differs:\n stream %+v\n query  %+v", name, i, got[i], want[i])
				break
			}
		}
	}
}

// The JSON a note streams as is the event that was stored, byte for byte
// in every field, so its id and signature still check out.
func TestStreamQuery_JSONRoundTrip(t *testing.T) {
	db := openTempDB(t)
	priv, pub := newTestKey(t)

	q, bs, nl, tab := string(rune(34)), string(rune(92)), string(rune(10)), string(rune(9))
	content := "a & b <c> " + q + "quoted" + q + " " + bs + " line" + nl + "tab" + tab +
		string(rune(1)) + " ünïcode 🌾 " + string(rune(0x2028))
	tags := [][]string{
		{"p", strings.Repeat("ab", 32)},
		{"e", strings.Repeat("CD", 32), "wss://relay.example", "reply"},
		{"t", "x"},
		{"subject", "<&>" + q},
		{"empty", ""},
	}
	evt := signEvent(t, priv, pub, 1, content, tags, time.Now().Unix()-5)
	storeAll(t, db, evt)

	got := streamAll(t, db, []nostr.Filter{{IDs: []string{evt.ID}}}, 10)
	if len(got) != 1 {
		t.Fatalf("got %d events, want 1", len(got))
	}
	if !reflect.DeepEqual(got[0], evt) {
		t.Fatalf("streamed event differs:\n got  %+v\n want %+v", got[0], evt)
	}
	h := sha256.Sum256(got[0].Commitment())
	if hex.EncodeToString(h[:]) != evt.ID {
		t.Fatal("streamed event's id doesn't match its content")
	}
}

// Note.Expiration reads the tag as validation.EventExpiration does, and
// Note.HasTag matches packed and unpacked values.
func TestNote_ExpirationAndHasTag(t *testing.T) {
	db := openTempDB(t)
	priv, pub := newTestKey(t)
	ts := time.Now().Unix() - 50
	lower := strings.Repeat("ab", 32)
	upper := strings.Repeat("AB", 32)

	cases := []struct {
		tags    [][]string
		exp     int64
		hasExp  bool
		pLower  bool
		pUpper  bool
		pShort  bool
		comment string
	}{
		{tags: [][]string{{"expiration", "1700000000"}}, exp: 1700000000, hasExp: true, comment: "plain"},
		{tags: [][]string{{"expiration", "+7"}}, exp: 7, hasExp: true, comment: "signed"},
		{tags: [][]string{{"expiration", "-3"}}, exp: -3, hasExp: true, comment: "negative"},
		{tags: [][]string{{"expiration", "5"}}, exp: 5, hasExp: true, comment: "packed short"},
		{tags: [][]string{{"expiration", "abc"}}, comment: "malformed"},
		{tags: [][]string{{"expiration", " 5"}}, comment: "space"},
		{tags: [][]string{{"expiration", "9223372036854775808"}}, comment: "overflow"},
		{tags: [][]string{{"expiration", "-9223372036854775808"}}, exp: -9223372036854775808, hasExp: true, comment: "min"},
		{tags: [][]string{{"expiration"}}, comment: "no value"},
		{tags: [][]string{{"expiration", "x"}, {"expiration", "9"}}, comment: "first tag wins"},
		{tags: [][]string{{"p", lower}}, pLower: true, comment: "packed p"},
		{tags: [][]string{{"p", upper}}, pUpper: true, comment: "uppercase p"},
		{tags: [][]string{{"p", "ab"}}, pShort: true, comment: "short p"},
		{tags: [][]string{{"P", lower}, {"pp", lower}}, comment: "other names"},
	}
	var evts []nostr.Event
	for i, c := range cases {
		evts = append(evts, signEvent(t, priv, pub, 1000+i, c.comment, c.tags, ts))
	}
	storeAll(t, db, evts...)

	for i, c := range cases {
		var exp int64
		var hasExp, pLower, pUpper, pShort bool
		visited := false
		_, err := db.StreamQuery([]nostr.Filter{{IDs: []string{evts[i].ID}}}, 1,
			func(n Note, dst []byte) ([]byte, bool) {
				visited = true
				exp, hasExp = n.Expiration()
				pLower, pUpper, pShort = n.HasTag("p", lower), n.HasTag("p", upper), n.HasTag("p", "ab")
				if n.Kind() != 1000+i || n.CreatedAt() != ts || n.ID() != evts[i].ID {
					t.Errorf("%s: wrong kind, created_at or id", c.comment)
				}
				return dst, false
			}, func([]byte) error { return nil })
		if err != nil || !visited {
			t.Fatalf("%s: not visited (err %v)", c.comment, err)
		}
		if exp != c.exp || hasExp != c.hasExp {
			t.Errorf("%s: Expiration = %d, %v; want %d, %v", c.comment, exp, hasExp, c.exp, c.hasExp)
		}
		if pLower != c.pLower || pUpper != c.pUpper || pShort != c.pShort {
			t.Errorf("%s: HasTag lower/upper/short = %v/%v/%v; want %v/%v/%v",
				c.comment, pLower, pUpper, pShort, c.pLower, c.pUpper, c.pShort)
		}
	}
}

// An emit error stops the stream and comes back unchanged.
func TestStreamQuery_EmitErrorStops(t *testing.T) {
	db := openTempDB(t)
	priv, pub := newTestKey(t)
	base := time.Now().Unix() - 1000
	var evts []nostr.Event
	for i := 0; i < 100; i++ {
		evts = append(evts, signEvent(t, priv, pub, 1, "n", nil, base+int64(i)))
	}
	storeAll(t, db, evts...)

	gone := errors.New("gone")
	calls := 0
	sent, err := db.StreamQuery([]nostr.Filter{{Authors: []string{pub}}}, 1000,
		func(n Note, dst []byte) ([]byte, bool) {
			out, err := n.AppendJSON(dst)
			return out, err == nil
		},
		func([]byte) error {
			calls++
			if calls == 3 {
				return gone
			}
			return nil
		})
	if err != gone || sent != 2 || calls != 3 {
		t.Fatalf("sent %d, calls %d, err %v; want 2, 3, gone", sent, calls, err)
	}
}
