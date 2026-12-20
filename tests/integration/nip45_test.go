package integration

import (
	"fmt"
	"testing"
	"time"

	"github.com/0ceanslim/grain/tests"
)

// expectCount reads frames until a COUNT for subID arrives, then returns
// (count, approximate). Fails the test on timeout.
func expectCount(t *testing.T, c *tests.TestClient, subID string, timeout time.Duration) (int, bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		msg, err := c.TryReadMessage(time.Until(deadline))
		if err != nil {
			t.Fatalf("read failed waiting for COUNT %s: %v", subID, err)
		}
		if len(msg) >= 3 && msg[0] == "COUNT" {
			if sid, _ := msg[1].(string); sid == subID {
				payload, ok := msg[2].(map[string]interface{})
				if !ok {
					t.Fatalf("COUNT payload not an object: %v", msg[2])
				}
				cf, _ := payload["count"].(float64)
				approx, _ := payload["approximate"].(bool)
				return int(cf), approx
			}
		}
	}
	t.Fatalf("timeout waiting for COUNT %s", subID)
	return 0, false
}

func sendCount(c *tests.TestClient, subID string, filters ...map[string]interface{}) {
	msg := make([]interface{}, 2+len(filters))
	msg[0] = "COUNT"
	msg[1] = subID
	for i, f := range filters {
		msg[2+i] = f
	}
	c.SendMessage(msg)
}

func TestNIP45_CountByAuthor(t *testing.T) {
	kp := tests.NewTestKeypair()
	c := tests.NewTestClient(t)
	defer c.Close()

	// Publish three events from the same author. Content must vary so
	// the per-event ID hash differs even when same-second timestamps
	// collide — otherwise the relay rejects the second/third as
	// duplicates.
	var lastID string
	for i := 0; i < 3; i++ {
		evt := kp.SignEvent(1, fmt.Sprintf("count me %d", i), nil)
		c.SendEvent(evt)
		if ok, reason := c.ExpectOK(evt.ID, 3*time.Second); !ok {
			t.Fatalf("publish %d rejected: %q", i, reason)
		}
		lastID = evt.ID
	}
	// OK is acked on enqueue; wait for the commit (FIFO, so the last implies
	// all three) before counting, else the COUNT races the async writer.
	if !c.AwaitCommit(lastID, 5*time.Second) {
		t.Fatalf("events not committed in time")
	}

	subID := tests.RandomSubID()
	sendCount(c, subID, map[string]interface{}{"authors": []string{kp.PubKey}, "kinds": []int{1}})

	count, _ := expectCount(t, c, subID, 3*time.Second)
	if count < 3 {
		t.Fatalf("expected >=3, got %d", count)
	}
}

func TestNIP45_CountEmptyResult(t *testing.T) {
	c := tests.NewTestClient(t)
	defer c.Close()

	// Random pubkey — nothing should match.
	missing := tests.NewTestKeypair()
	subID := tests.RandomSubID()
	sendCount(c, subID, map[string]interface{}{"authors": []string{missing.PubKey}})

	count, _ := expectCount(t, c, subID, 3*time.Second)
	if count != 0 {
		t.Fatalf("expected 0 matches for unknown author, got %d", count)
	}
}

// Several filters count their union exactly: an event both match counts
// once.
func TestNIP45_CountMultiFilterUnion(t *testing.T) {
	kp := tests.NewTestKeypair()
	c := tests.NewTestClient(t)
	defer c.Close()

	for _, kind := range []int{1, 7} {
		evt := kp.SignEvent(kind, "multifilter", nil)
		c.SendEvent(evt)
		if ok, reason := c.ExpectOK(evt.ID, 3*time.Second); !ok {
			t.Fatalf("publish rejected: %q", reason)
		}
		if !c.AwaitCommit(evt.ID, 5*time.Second) {
			t.Fatalf("event not committed in time")
		}
	}

	subID := tests.RandomSubID()
	sendCount(c, subID,
		map[string]interface{}{"authors": []string{kp.PubKey}},
		map[string]interface{}{"authors": []string{kp.PubKey}, "kinds": []int{1}},
	)

	count, approximate := expectCount(t, c, subID, 3*time.Second)
	if count != 2 || approximate {
		t.Fatalf("multi-filter union = %d (approximate %v), want exactly 2", count, approximate)
	}
}

// A COUNT that names no kinds still mustn't count someone's gift wraps:
// {"#p":[x]} would otherwise reveal how many DMs x has. The recipient,
// AUTHed, counts their own.
func TestNIP45_CountWithoutKindsHidesGiftWraps(t *testing.T) {
	recipient := tests.NewTestKeypair()
	wrapper := tests.NewTestKeypair()

	pub := tests.NewTestClientAt(t, tests.AuthRelayURL)
	defer pub.Close()
	wrap := wrapper.SignEvent(1059, "sealed", [][]string{{"p", recipient.PubKey}})
	pub.SendEvent(wrap)
	if ok, reason := pub.ExpectOK(wrap.ID, 5*time.Second); !ok {
		t.Fatalf("publish gift wrap: %s", reason)
	}
	// A public event behind it: commits are FIFO, so once it's queryable
	// the gift wrap is committed too.
	note := wrapper.SignEvent(1, "after the wrap", [][]string{{"p", recipient.PubKey}})
	pub.SendEvent(note)
	if ok, reason := pub.ExpectOK(note.ID, 5*time.Second); !ok {
		t.Fatalf("publish note: %s", reason)
	}
	if !pub.AwaitCommit(note.ID, 10*time.Second) {
		t.Fatal("events not committed in time")
	}

	byP := map[string]interface{}{"#p": []string{recipient.PubKey}}

	anon := tests.NewTestClientAt(t, tests.AuthRelayURL)
	defer anon.Close()
	subID := tests.RandomSubID()
	sendCount(anon, subID, byP)
	if n, _ := expectCount(t, anon, subID, 5*time.Second); n != 1 {
		t.Fatalf("anonymous COUNT #p: %d, want 1 (the note, not the gift wrap)", n)
	}
	subID = tests.RandomSubID()
	sendCount(anon, subID, map[string]interface{}{"ids": []string{wrap.ID}})
	if n, _ := expectCount(t, anon, subID, 5*time.Second); n != 0 {
		t.Fatalf("anonymous COUNT by the gift wrap's id: %d, want 0", n)
	}

	me := tests.NewTestClientAt(t, tests.AuthRelayURL)
	defer me.Close()
	if ok, reason := me.PerformAuth(recipient, tests.AuthRelayURL, 3*time.Second); !ok {
		t.Fatalf("auth: %s", reason)
	}
	subID = tests.RandomSubID()
	sendCount(me, subID, byP)
	if n, _ := expectCount(t, me, subID, 5*time.Second); n != 2 {
		t.Fatalf("recipient COUNT #p: %d, want 2 (the note and their gift wrap)", n)
	}
}
