package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"golang.org/x/net/websocket"

	"github.com/0ceanslim/grain/config"
	"github.com/0ceanslim/grain/server/db/nostrdb"
	"github.com/0ceanslim/grain/server/handlers"
	nostr "github.com/0ceanslim/grain/server/types"
)

// These tests run the relay end to end over real websockets: the read
// loop, the batching write loop, subscriptions and live fan-out, against
// the example configs and a nostrdb in a temp dir.

var (
	relayOnce sync.Once
	relayAddr string
	relayErr  error
)

func startTestRelay(t *testing.T) string {
	t.Helper()
	relayOnce.Do(func() {
		dir, err := os.MkdirTemp("", "grain-relay-test")
		if err != nil {
			relayErr = err
			return
		}
		examples := filepath.Join("..", "docs", "examples")
		cfg, err := config.LoadConfig(filepath.Join(examples, "config.example.yml"))
		if err != nil {
			relayErr = err
			return
		}
		if _, err := config.LoadWhitelistConfig(filepath.Join(examples, "whitelist.example.yml")); err != nil {
			relayErr = err
			return
		}
		if _, err := config.LoadBlacklistConfig(filepath.Join(examples, "blacklist.example.yml")); err != nil {
			relayErr = err
			return
		}
		cfg.Auth.Required = false
		cfg.Server.MaxConnections = 0
		// The tests pipeline hundreds of events on one connection.
		rl := &cfg.RateLimit
		rl.WsLimit, rl.WsBurst = 1e6, 1e6
		rl.EventLimit, rl.EventBurst = 1e6, 1e6
		rl.ReqLimit, rl.ReqBurst = 1e6, 1e6
		rl.CategoryLimits, rl.KindLimits = nil, nil
		config.SetConfigForTesting(cfg)
		config.SetRateLimit(cfg)
		config.SetSizeLimit(cfg)

		db, err := nostrdb.Open(dir, 64, 1)
		if err != nil {
			relayErr = err
			return
		}
		nostrdb.SetGlobalDB(db)
		handlers.OnEventStored = BroadcastEvent

		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			relayErr = err
			return
		}
		srv := &http.Server{Handler: wsServer, ConnContext: withCorkConn}
		go srv.Serve(corkListener{ln})
		relayAddr = "ws://" + ln.Addr().String() + "/"
	})
	if relayErr != nil {
		t.Fatalf("start relay: %v", relayErr)
	}
	return relayAddr
}

// testConn is one client connection, reading every message into a channel.
type testConn struct {
	ws   *websocket.Conn
	msgs chan []json.RawMessage
}

func dialRelay(t *testing.T) *testConn {
	t.Helper()
	addr := startTestRelay(t)
	ws, err := websocket.Dial(addr, "", "http://localhost/")
	if err != nil {
		t.Fatal(err)
	}
	c := &testConn{ws: ws, msgs: make(chan []json.RawMessage, 4096)}
	go func() {
		for {
			var raw string
			if err := websocket.Message.Receive(ws, &raw); err != nil {
				close(c.msgs)
				return
			}
			var parts []json.RawMessage
			if json.Unmarshal([]byte(raw), &parts) == nil {
				c.msgs <- parts
			}
		}
	}()
	t.Cleanup(func() { ws.Close() })
	// Every connection opens with the NIP-42 challenge.
	if m := c.next(t); typeOf(m) != "AUTH" {
		t.Fatalf("first message %s, want AUTH", m)
	}
	return c
}

func (c *testConn) send(t *testing.T, msg string) {
	t.Helper()
	if err := websocket.Message.Send(c.ws, msg); err != nil {
		t.Fatal(err)
	}
}

func (c *testConn) next(t *testing.T) []json.RawMessage {
	t.Helper()
	select {
	case m, ok := <-c.msgs:
		if !ok {
			t.Fatal("connection closed")
		}
		return m
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a message")
		return nil
	}
}

func typeOf(m []json.RawMessage) string {
	var s string
	if len(m) > 0 {
		json.Unmarshal(m[0], &s)
	}
	return s
}

func str(m []json.RawMessage, i int) string {
	var s string
	if i < len(m) {
		json.Unmarshal(m[i], &s)
	}
	return s
}

func signTest(t *testing.T, priv *btcec.PrivateKey, kind int, content string, tags [][]string) nostr.Event {
	t.Helper()
	if tags == nil {
		tags = [][]string{}
	}
	evt := nostr.Event{
		PubKey:    hex.EncodeToString(schnorr.SerializePubKey(priv.PubKey())),
		CreatedAt: time.Now().Unix(),
		Kind:      kind,
		Tags:      tags,
		Content:   content,
	}
	h := sha256.Sum256(evt.Commitment())
	evt.ID = hex.EncodeToString(h[:])
	sig, err := schnorr.Sign(priv, h[:])
	if err != nil {
		t.Fatal(err)
	}
	evt.Sig = hex.EncodeToString(sig.Serialize())
	return evt
}

func eventJSON(t *testing.T, evt nostr.Event) string {
	b, err := json.Marshal(evt)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Publish over one connection; a REQ on another returns the stored events
// newest first then EOSE, and a live event reaches the subscriber.
func TestRelayPublishQueryAndFanout(t *testing.T) {
	pub, sub := dialRelay(t), dialRelay(t)
	priv, _ := btcec.NewPrivateKey()
	tag := "relaytest" + hex.EncodeToString(priv.PubKey().SerializeCompressed()[:4])

	// Pipelined: all EVENTs sent before reading an OK.
	const n = 300
	ids := map[string]bool{}
	for i := 0; i < n; i++ {
		evt := signTest(t, priv, 1, strings.Repeat("x", i), [][]string{{"t", tag}})
		ids[evt.ID] = true
		pub.send(t, `["EVENT",`+eventJSON(t, evt)+`]`)
	}
	for i := 0; i < n; i++ {
		m := pub.next(t)
		if typeOf(m) != "OK" || !ids[str(m, 1)] || string(m[2]) != "true" {
			t.Fatalf("got %s, want an OK true", m)
		}
	}

	sub.send(t, `["REQ","q",{"#t":["`+tag+`"],"limit":500}]`)
	got := 0
	for {
		m := sub.next(t)
		if typeOf(m) == "EOSE" {
			break
		}
		if typeOf(m) != "EVENT" || str(m, 1) != "q" {
			t.Fatalf("got %s during the stored events", m)
		}
		var evt nostr.Event
		json.Unmarshal(m[2], &evt)
		if !ids[evt.ID] {
			t.Fatalf("REQ returned an event it didn't ask for: %s", evt.ID)
		}
		got++
	}
	if got != n {
		t.Fatalf("REQ returned %d of %d events", got, n)
	}

	live := signTest(t, priv, 1, "live", [][]string{{"t", tag}})
	other := signTest(t, priv, 1, "not for this sub", [][]string{{"t", "elsewhere"}})
	pub.send(t, `["EVENT",`+eventJSON(t, other)+`]`)
	pub.send(t, `["EVENT",`+eventJSON(t, live)+`]`)
	m := sub.next(t)
	var evt nostr.Event
	json.Unmarshal(m[2], &evt)
	if typeOf(m) != "EVENT" || str(m, 1) != "q" || evt.ID != live.ID {
		t.Fatalf("live delivery: got %s, want the live event", m)
	}

	// After CLOSE, nothing more arrives.
	sub.send(t, `["CLOSE","q"]`)
	time.Sleep(100 * time.Millisecond)
	pub.send(t, `["EVENT",`+eventJSON(t, signTest(t, priv, 1, "after close", [][]string{{"t", tag}}))+`]`)
	select {
	case m := <-sub.msgs:
		t.Fatalf("message after CLOSE: %s", m)
	case <-time.After(300 * time.Millisecond):
	}
}

// PING, a refused NEG-OPEN and a bad REQ each get their answer.
func TestRelayOddMessages(t *testing.T) {
	c := dialRelay(t)
	c.send(t, `["PING"]`)
	if m := c.next(t); typeOf(m) != "PONG" {
		t.Fatalf("PING: got %s", m)
	}
	c.send(t, `["NEG-OPEN","n",{},"00"]`)
	if m := c.next(t); typeOf(m) != "NEG-ERR" || str(m, 1) != "n" {
		t.Fatalf("NEG-OPEN: got %s", m)
	}
	c.send(t, `["REQ","",{}]`)
	if m := c.next(t); typeOf(m) != "CLOSED" || !strings.HasPrefix(str(m, 2), "invalid:") {
		t.Fatalf("REQ with an empty sub id: got %s", m)
	}
}
