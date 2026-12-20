package integration

import (
	"crypto/sha256"
	"encoding/hex"
	"slices"
	"testing"
	"time"

	"github.com/0ceanslim/grain/server/negentropy"
	"github.com/0ceanslim/grain/tests"
)

// expectNeg reads frames until a NEG-MSG or NEG-ERR for subID arrives.
func expectNeg(t *testing.T, c *tests.TestClient, subID string) []interface{} {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		msg, err := c.TryReadMessage(time.Until(deadline))
		if err != nil {
			t.Fatalf("read failed waiting for %s: %v", subID, err)
		}
		if len(msg) == 3 && (msg[0] == "NEG-MSG" || msg[0] == "NEG-ERR") && msg[1] == subID {
			return msg
		}
	}
	t.Fatalf("no NEG-MSG or NEG-ERR for %s", subID)
	return nil
}

// NIP-77: a client holding part of an author's events, plus one the relay
// never saw, syncs with the relay and learns exactly which ids each side
// lacks.
func TestNIP77_Sync(t *testing.T) {
	client := tests.NewTestClient(t)
	defer client.Close()
	kp := tests.NewTestKeypair()

	var all []negentropy.Item
	var ids []string
	for i := 0; i < 5; i++ {
		evt := kp.SignEventAt(1, "negentropy sync", nil, time.Now().Unix()-int64(i))
		client.SendEvent(evt)
		if ok, msg := client.ExpectOK(evt.ID, 5*time.Second); !ok {
			t.Fatalf("publish rejected: %s", msg)
		}
		if !client.AwaitCommit(evt.ID, 5*time.Second) {
			t.Fatalf("event %s never committed", evt.ID)
		}
		var it negentropy.Item
		it.Timestamp = uint64(evt.CreatedAt)
		hex.Decode(it.ID[:], []byte(evt.ID))
		all = append(all, it)
		ids = append(ids, evt.ID)
	}

	// The client has the first two, and one the relay doesn't.
	local := append([]negentropy.Item(nil), all[:2]...)
	extra := negentropy.Item{Timestamp: uint64(time.Now().Unix()), ID: sha256.Sum256([]byte("not on the relay"))}
	local = append(local, extra)

	neg, err := negentropy.New(negentropy.NewStorage(local), 0)
	if err != nil {
		t.Fatal(err)
	}
	msg, _ := neg.Initiate()
	subID := tests.RandomSubID()
	client.SendMessage([]interface{}{"NEG-OPEN", subID,
		map[string]interface{}{"authors": []string{kp.PubKey}, "kinds": []int{1}},
		hex.EncodeToString(msg)})

	var have, need [][32]byte
	for round := 0; ; round++ {
		if round > 20 {
			t.Fatal("sync didn't finish in 20 rounds")
		}
		reply := expectNeg(t, client, subID)
		if reply[0] != "NEG-MSG" {
			t.Fatalf("got %v", reply)
		}
		raw, err := hex.DecodeString(reply[2].(string))
		if err != nil {
			t.Fatalf("NEG-MSG isn't hex: %v", err)
		}
		next, done, err := neg.ReconcileInitiator(raw, &have, &need)
		if err != nil {
			t.Fatalf("reconcile: %v", err)
		}
		if done {
			break
		}
		client.SendMessage([]interface{}{"NEG-MSG", subID, hex.EncodeToString(next)})
	}
	client.SendMessage([]interface{}{"NEG-CLOSE", subID})

	hexes := func(in [][32]byte) []string {
		var out []string
		for _, id := range in {
			out = append(out, hex.EncodeToString(id[:]))
		}
		slices.Sort(out)
		return slices.Compact(out)
	}
	wantNeed := append([]string(nil), ids[2:]...)
	slices.Sort(wantNeed)
	if got := hexes(need); !slices.Equal(got, wantNeed) {
		t.Errorf("need: got %v, want %v", got, wantNeed)
	}
	if got := hexes(have); !slices.Equal(got, []string{hex.EncodeToString(extra.ID[:])}) {
		t.Errorf("have: got %v", got)
	}

	// The session is gone after NEG-CLOSE.
	client.SendMessage([]interface{}{"NEG-MSG", subID, hex.EncodeToString(msg)})
	if reply := expectNeg(t, client, subID); reply[0] != "NEG-ERR" {
		t.Errorf("NEG-MSG after NEG-CLOSE: got %v, want NEG-ERR", reply)
	}
}

// A message in a protocol version the relay doesn't speak gets the
// relay's version back, alone, and malformed input gets NEG-ERR.
func TestNIP77_VersionAndErrors(t *testing.T) {
	client := tests.NewTestClient(t)
	defer client.Close()
	filter := map[string]interface{}{"kinds": []int{1}, "authors": []string{tests.NewTestKeypair().PubKey}}

	subID := tests.RandomSubID()
	client.SendMessage([]interface{}{"NEG-OPEN", subID, filter, "62"})
	if reply := expectNeg(t, client, subID); reply[0] != "NEG-MSG" || reply[2] != "61" {
		t.Errorf("version 0x62: got %v, want [NEG-MSG %s 61]", reply, subID)
	}

	for name, m := range map[string]interface{}{
		"not hex":     "zz",
		"bad version": "12",
		"truncated":   "6101",
	} {
		subID := tests.RandomSubID()
		client.SendMessage([]interface{}{"NEG-OPEN", subID, filter, m})
		if reply := expectNeg(t, client, subID); reply[0] != "NEG-ERR" {
			t.Errorf("%s: got %v, want NEG-ERR", name, reply)
		}
	}

	subID = tests.RandomSubID()
	client.SendMessage([]interface{}{"NEG-OPEN", subID, map[string]interface{}{"search": "x"}, "6100"})
	if reply := expectNeg(t, client, subID); reply[0] != "NEG-ERR" {
		t.Errorf("search filter: got %v, want NEG-ERR", reply)
	}
}
