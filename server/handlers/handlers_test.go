package handlers

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/0ceanslim/grain/server/db/nostrdb"
	nostr "github.com/0ceanslim/grain/server/types"
)

// An event is acked once stored, can be read back, and a resend is a
// duplicate that's acked true.
func TestEventStoreAndDuplicate(t *testing.T) {
	c := newRecClient()
	k := newKey(t)
	evt := k.sign(t, 1, "hello", [][]string{{"t", "harness"}}, time.Now().Unix())

	send(t, c, eventMsg(t, evt))
	if ok, reason := c.ok(t, evt.ID); !ok || reason != "" {
		t.Fatalf("OK = %v %q, want true", ok, reason)
	}

	from := c.count()
	send(t, c, `["REQ","s1",{"ids":["`+evt.ID+`"]}]`)
	got, closed := c.sub(t, from, "s1")
	if closed != "" || len(got) != 1 || got[0].ID != evt.ID || got[0].Content != "hello" {
		t.Fatalf("REQ by id: %v (closed %q)", got, closed)
	}

	c2 := newRecClient()
	send(t, c2, eventMsg(t, evt))
	if ok, reason := c2.ok(t, evt.ID); !ok || !hasPrefix(reason, "duplicate:") {
		t.Fatalf("resend: OK = %v %q, want true duplicate:", ok, reason)
	}
}

// Rejections are an OK false with a machine-readable prefix, and nothing
// else: no NOTICE repeating it.
func TestEventRejections(t *testing.T) {
	k := newKey(t)
	now := time.Now().Unix()

	badSig := k.sign(t, 1, "bad sig", nil, now)
	badSig.Sig = strings.Repeat("0", 128)

	badID := k.sign(t, 1, "bad id", nil, now)
	badID.Content = "changed after signing"

	newer := k.sign(t, 0, `{"name":"new"}`, nil, now-10)
	older := k.sign(t, 0, `{"name":"old"}`, nil, now-20)

	cases := []struct {
		name   string
		setup  []nostr.Event
		evt    nostr.Event
		prefix string
	}{
		{"bad signature", nil, badSig, "invalid: signature verification failed"},
		{"id not the hash of the content", nil, badID, "invalid: event id does not match"},
		{"far future created_at", nil, k.sign(t, 1, "future", nil, now+10*365*86400), "invalid:"},
		{"empty tag", nil, k.sign(t, 1, "empty tag", [][]string{{}}, now), "invalid: empty tags"},
		{"older replaceable", []nostr.Event{newer}, older, "duplicate:"},
		{"expired", nil, k.sign(t, 1, "expired", [][]string{{"expiration", fmt.Sprint(now - 60)}}, now-120), "invalid: event is expired"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := newRecClient()
			for _, e := range tc.setup {
				send(t, c, eventMsg(t, e))
				if ok, reason := c.ok(t, e.ID); !ok {
					t.Fatalf("setup event refused: %s", reason)
				}
			}
			before := c.count()
			send(t, c, eventMsg(t, tc.evt))
			ok, reason := c.ok(t, tc.evt.ID)
			if ok || !hasPrefix(reason, tc.prefix) {
				t.Fatalf("OK = %v %q, want false %q...", ok, reason, tc.prefix)
			}
			time.Sleep(50 * time.Millisecond)
			if n := c.count() - before; n != 1 {
				t.Fatalf("a rejection sent %d messages, want just the OK", n)
			}
		})
	}
}

// Malformed EVENT messages: a named event still gets its OK; one that
// can't be read gets a NOTICE.
func TestEventMalformed(t *testing.T) {
	c := newRecClient()
	send(t, c, `["EVENT",{"id":"abc","created_at":"yesterday"}]`)
	if ok, reason := c.ok(t, "abc"); ok || reason != "invalid: malformed event" {
		t.Fatalf("OK = %v %q", ok, reason)
	}
	for _, raw := range []string{`["EVENT","not an object"]`, `["EVENT"]`, `["EVENT",{},{}]`} {
		c := newRecClient()
		send(t, c, raw)
		m, _ := c.waitFor(t, 0, func(m []interface{}) bool { return true })
		if m[0] != "NOTICE" {
			t.Fatalf("%s: got %v, want a NOTICE", raw, m)
		}
	}
}

// Ephemeral events are acked and handed to live subscribers, but not stored.
func TestEphemeralNotStored(t *testing.T) {
	c := newRecClient()
	k := newKey(t)
	evt := k.sign(t, 20001, "ephemeral", nil, time.Now().Unix())

	// The broadcast runs after the OK is sent, so wait for it. A late
	// broadcast from an earlier test's event is ignored.
	broadcast := make(chan struct{}, 8)
	onStored(t, func(e nostr.Event) {
		if e.ID == evt.ID {
			broadcast <- struct{}{}
		}
	})

	send(t, c, eventMsg(t, evt))
	if ok, reason := c.ok(t, evt.ID); !ok {
		t.Fatalf("ephemeral refused: %s", reason)
	}
	select {
	case <-broadcast:
	case <-time.After(3 * time.Second):
		t.Fatal("ephemeral event was not handed to live subscribers")
	}
	select {
	case <-broadcast:
		t.Fatal("ephemeral event broadcast twice")
	case <-time.After(50 * time.Millisecond):
	}
	from := c.count()
	send(t, c, `["REQ","eph",{"ids":["`+evt.ID+`"]}]`)
	if got, _ := c.sub(t, from, "eph"); len(got) != 0 {
		t.Fatal("an ephemeral event was stored")
	}
}

// Each filter in a REQ gets its own limit, results are newest first, and
// a malformed filter closes the REQ instead of widening it.
func TestReqFiltersAndLimits(t *testing.T) {
	c := newRecClient()
	a, b := newKey(t), newKey(t)
	now := time.Now().Unix()
	var all []nostr.Event
	for i := 0; i < 6; i++ {
		all = append(all, a.sign(t, 1, fmt.Sprint("a", i), nil, now-int64(i)))
		all = append(all, b.sign(t, 1, fmt.Sprint("b", i), nil, now-100-int64(i)))
	}
	for _, e := range all {
		send(t, c, eventMsg(t, e))
		if ok, reason := c.ok(t, e.ID); !ok {
			t.Fatal(reason)
		}
	}

	from := c.count()
	send(t, c, `["REQ","two",{"authors":["`+a.pub+`"],"limit":2},{"authors":["`+b.pub+`"],"limit":3}]`)
	got, closed := c.sub(t, from, "two")
	if closed != "" || len(got) != 5 {
		t.Fatalf("got %d events (closed %q), want 2 + 3", len(got), closed)
	}
	for i := 1; i < len(got); i++ {
		if got[i].CreatedAt > got[i-1].CreatedAt {
			t.Fatal("not newest first")
		}
	}
	if subs := c.GetSubscriptions(); len(subs["two"]) != 2 {
		t.Fatalf("subscription not kept live: %v", subs)
	}

	from = c.count()
	send(t, c, `["CLOSE","two"]`)
	if _, ok := c.GetSubscriptions()["two"]; ok {
		t.Fatal("CLOSE left the subscription")
	}
	time.Sleep(20 * time.Millisecond)
	if c.count() != from {
		t.Fatal("CLOSE was answered; NIP-01 sends nothing")
	}

	for _, raw := range []string{
		`["REQ","bad",{"kinds":["one"]}]`,
		`["REQ","bad",{"since":"yesterday"}]`,
		`["REQ","bad",{"authors":"` + a.pub + `"}]`,
	} {
		from := c.count()
		send(t, c, raw)
		if _, closed := c.sub(t, from, "bad"); !hasPrefix(closed, "invalid:") {
			t.Fatalf("%s: CLOSED %q, want invalid:", raw, closed)
		}
	}
}

func TestCount(t *testing.T) {
	c := newRecClient()
	k := newKey(t)
	now := time.Now().Unix()
	for i := 0; i < 4; i++ {
		e := k.sign(t, 7, "+", nil, now-int64(i))
		send(t, c, eventMsg(t, e))
		c.ok(t, e.ID)
	}
	send(t, c, `["COUNT","c1",{"authors":["`+k.pub+`"],"kinds":[7]}]`)
	m, _ := c.waitFor(t, 0, func(m []interface{}) bool { return m[0] == "COUNT" && m[1] == "c1" })
	res, _ := m[2].(map[string]interface{})
	if res["count"] != float64(4) {
		t.Fatalf("COUNT = %v, want 4", m)
	}
}

// AUTH with the connection's challenge and the relay's URL is accepted;
// a wrong challenge or relay is refused.
func TestAuth(t *testing.T) {
	k := newKey(t)
	now := time.Now().Unix()
	auth := func(challenge, relay string) nostr.Event {
		return k.sign(t, 22242, "", [][]string{{"challenge", challenge}, {"relay", relay}}, now)
	}
	for _, tc := range []struct {
		name             string
		challenge, relay string
		want             bool
	}{
		{"right challenge and relay", "chal-1", testRelayURL, true},
		{"wrong challenge", "other", testRelayURL, false},
		{"wrong relay", "chal-1", "ws://elsewhere.test", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newRecClient()
			SetChallengeForConnection(c, "chal-1")
			t.Cleanup(func() { CleanupClient(c) })
			evt := auth(tc.challenge, tc.relay)
			send(t, c, `["AUTH",`+mustJSON(t, evt)+`]`)
			ok, reason := c.ok(t, evt.ID)
			if ok != tc.want || IsAuthenticated(c) != tc.want {
				t.Fatalf("OK = %v %q, authed %v; want %v", ok, reason, IsAuthenticated(c), tc.want)
			}
		})
	}
}

// A kind 5 removes its author's event, and the deleted event can't be
// published again.
func TestDeletion(t *testing.T) {
	c := newRecClient()
	k := newKey(t)
	now := time.Now().Unix()
	note := k.sign(t, 1, "delete me", nil, now-10)
	send(t, c, eventMsg(t, note))
	c.ok(t, note.ID)

	del := k.sign(t, 5, "", [][]string{{"e", note.ID}}, now-5)
	send(t, c, eventMsg(t, del))
	if ok, reason := c.ok(t, del.ID); !ok {
		t.Fatalf("deletion refused: %s", reason)
	}
	from := c.count()
	send(t, c, `["REQ","gone",{"ids":["`+note.ID+`"]}]`)
	if got, _ := c.sub(t, from, "gone"); len(got) != 0 {
		t.Fatal("deleted event still returned")
	}

	c2 := newRecClient()
	send(t, c2, eventMsg(t, note))
	if ok, reason := c2.ok(t, note.ID); ok || !hasPrefix(reason, "blocked:") {
		t.Fatalf("republished deleted event: OK = %v %q", ok, reason)
	}
}

// A REQ streams only what this connection may see: no expired events, and
// gift wraps only to their AUTHed recipient. An odd subscription id still
// comes back as sent.
func TestReqOmitsExpiredAndOthersGiftWraps(t *testing.T) {
	k, r := newKey(t), newKey(t)
	now := time.Now().Unix()
	plain := k.sign(t, 1, "plain", nil, now-30)
	expired := k.sign(t, 1, "expired", [][]string{{"expiration", fmt.Sprint(now - 10)}}, now-40)
	wrap := k.sign(t, 1059, "sealed", [][]string{{"p", r.pub}}, now-20)
	db := nostrdb.GetDB()
	for _, e := range []nostr.Event{plain, expired, wrap} {
		// Straight to the store: the EVENT handler would refuse the
		// expired one.
		if err := db.StoreEvent(context.Background(), e); err != nil {
			t.Fatal(err)
		}
	}

	subID := `s"&<` + string(rune(92)) + "é"
	req := `["REQ",` + mustJSON(t, subID) + `,{"authors":["` + k.pub + `"]}]`

	c := newRecClient()
	from := c.count()
	send(t, c, req)
	got, closed := c.sub(t, from, subID)
	if closed != "" || len(got) != 1 || got[0].ID != plain.ID {
		t.Fatalf("unauthenticated: got %v (closed %q), want only the plain note", eventIDsOf(got), closed)
	}
	if !reflect.DeepEqual(got[0], plain) {
		t.Fatalf("served event differs from the stored one:\n got  %+v\n want %+v", got[0], plain)
	}

	rc := newRecClient()
	SetChallengeForConnection(rc, "chal-r")
	t.Cleanup(func() { CleanupClient(rc) })
	auth := r.sign(t, 22242, "", [][]string{{"challenge", "chal-r"}, {"relay", testRelayURL}}, now)
	send(t, rc, `["AUTH",`+mustJSON(t, auth)+`]`)
	if ok, reason := rc.ok(t, auth.ID); !ok {
		t.Fatal(reason)
	}
	from = rc.count()
	send(t, rc, req)
	got, closed = rc.sub(t, from, subID)
	if closed != "" || len(got) != 2 || got[0].ID != wrap.ID || got[1].ID != plain.ID {
		t.Fatalf("recipient: got %v (closed %q), want the wrap then the plain note", eventIDsOf(got), closed)
	}
}

func eventIDsOf(evts []nostr.Event) []string {
	ids := make([]string, len(evts))
	for i, e := range evts {
		ids[i] = e.ID
	}
	return ids
}
