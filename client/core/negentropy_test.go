package core

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	nostr "github.com/0ceanslim/grain/server/types"
	"golang.org/x/net/websocket"
)

// negEchoRelay answers NEG-OPEN with a NEG-MSG echoing the payload, the
// first NEG-MSG with a NEG-ERR, and records every frame it gets.
type negEchoRelay struct {
	url    string
	mu     sync.Mutex
	frames []string
}

func newNegEchoRelay(t *testing.T) *negEchoRelay {
	r := &negEchoRelay{}
	srv := httptest.NewServer(websocket.Handler(func(ws *websocket.Conn) {
		for {
			var msg string
			if websocket.Message.Receive(ws, &msg) != nil {
				return
			}
			r.mu.Lock()
			r.frames = append(r.frames, msg)
			r.mu.Unlock()
			var f []json.RawMessage
			if json.Unmarshal([]byte(msg), &f) != nil || len(f) < 2 {
				continue
			}
			var typ, id string
			json.Unmarshal(f[0], &typ)
			json.Unmarshal(f[1], &id)
			var reply []interface{}
			switch typ {
			case "NEG-OPEN":
				var payload string
				json.Unmarshal(f[3], &payload)
				reply = []interface{}{"NEG-MSG", id, payload}
			case "NEG-MSG":
				reply = []interface{}{"NEG-ERR", id, "blocked: too many records"}
			default:
				continue
			}
			b, _ := json.Marshal(reply)
			websocket.Message.Send(ws, string(b))
		}
	}))
	r.url = "ws://" + strings.TrimPrefix(srv.URL, "http://")
	t.Cleanup(srv.Close)
	return r
}

func (r *negEchoRelay) seen(prefix string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range r.frames {
		if strings.HasPrefix(f, prefix) {
			return true
		}
	}
	return false
}

func TestNegSessionRoutesReplies(t *testing.T) {
	relay := newNegEchoRelay(t)
	c := NewClient(DefaultConfig())
	defer c.Close()

	s, err := c.NegOpen(relay.url, nostr.Filter{Authors: []string{strings.Repeat("a", 64)}}, "6100")
	if err != nil {
		t.Fatal(err)
	}
	wait := func() NegReply {
		select {
		case r := <-s.Replies:
			return r
		case <-time.After(5 * time.Second):
			t.Fatal("no reply")
		}
		return NegReply{}
	}
	if r := wait(); r.Msg != "6100" || r.Err != "" {
		t.Fatalf("first reply = %+v, want the echoed message", r)
	}
	if err := s.Send("61"); err != nil {
		t.Fatal(err)
	}
	if r := wait(); r.Err != "blocked: too many records" {
		t.Fatalf("second reply = %+v, want the NEG-ERR", r)
	}
	if !relay.seen(`["NEG-OPEN","` + s.ID + `",{"authors"`) {
		t.Fatalf("NEG-OPEN frame missing or malformed: %v", relay.frames)
	}

	s.Close()
	s.Close() // twice is fine
	deadline := time.Now().Add(5 * time.Second)
	for !relay.seen(`["NEG-CLOSE","` + s.ID + `"]`) {
		if time.Now().After(deadline) {
			t.Fatal("no NEG-CLOSE")
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.relayPool.messageRouter.mu.RLock()
	n := len(c.relayPool.messageRouter.negSessions)
	c.relayPool.messageRouter.mu.RUnlock()
	if n != 0 {
		t.Fatalf("%d sessions still routed after Close", n)
	}
}
