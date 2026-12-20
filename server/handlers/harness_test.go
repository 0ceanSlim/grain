package handlers

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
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
	nostr "github.com/0ceanslim/grain/server/types"
)

// The handler tests drive EVENT, REQ, CLOSE, COUNT and AUTH the way the
// connection's read loop does, against the example configs and a real
// nostrdb in a temp dir, and read back what each handler sent.

const testRelayURL = "ws://relay.test"

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "grain-handlers")
	if err != nil {
		panic(err)
	}
	examples := filepath.Join("..", "..", "docs", "examples")
	cfg, err := config.LoadConfig(filepath.Join(examples, "config.example.yml"))
	if err != nil {
		panic(err)
	}
	if _, err := config.LoadWhitelistConfig(filepath.Join(examples, "whitelist.example.yml")); err != nil {
		panic(err)
	}
	if _, err := config.LoadBlacklistConfig(filepath.Join(examples, "blacklist.example.yml")); err != nil {
		panic(err)
	}
	cfg.Auth.Required = false
	cfg.Auth.RelayURL = testRelayURL
	config.SetConfigForTesting(cfg)
	config.SetRateLimit(cfg)
	config.SetSizeLimit(cfg)

	db, err := nostrdb.Open(dir, 64, 1)
	if err != nil {
		panic(err)
	}
	nostrdb.SetGlobalDB(db)
	OnEventStored = func(evt nostr.Event) {
		hookMu.Lock()
		h := storedHook
		hookMu.Unlock()
		if h != nil {
			h(evt)
		}
	}

	code := m.Run()
	db.Close()
	os.RemoveAll(dir)
	os.Exit(code)
}

// OnEventStored is set once, in TestMain: finishEvent reads it from its
// own goroutine, so a test swaps storedHook under hookMu instead.
var (
	hookMu     sync.Mutex
	storedHook func(nostr.Event)
)

// onStored routes stored and ephemeral events to fn until the test ends.
func onStored(t *testing.T, fn func(nostr.Event)) {
	hookMu.Lock()
	storedHook = fn
	hookMu.Unlock()
	t.Cleanup(func() {
		hookMu.Lock()
		storedHook = nil
		hookMu.Unlock()
	})
}

// recClient is a ClientInterface that keeps every message sent to it.
type recClient struct {
	mu     sync.Mutex
	msgs   [][]interface{}
	subs   map[string][]nostr.Filter
	notify chan struct{}
}

func newRecClient() *recClient {
	return &recClient{subs: map[string][]nostr.Filter{}, notify: make(chan struct{}, 1)}
}

func (c *recClient) record(msg interface{}) {
	// Round trip through JSON so the message reads as a client would see it.
	b, err := json.Marshal(msg)
	if err != nil {
		panic(err)
	}
	var parsed []interface{}
	if err := json.Unmarshal(b, &parsed); err != nil {
		panic(err)
	}
	c.mu.Lock()
	c.msgs = append(c.msgs, parsed)
	c.mu.Unlock()
	select {
	case c.notify <- struct{}{}:
	default:
	}
}

func (c *recClient) SendMessage(msg interface{})               { c.record(msg) }
func (c *recClient) SendMessageBlocking(msg interface{}) error { c.record(msg); return nil }
func (c *recClient) SendRawBlocking(frame []byte) error {
	c.record(json.RawMessage(append([]byte(nil), frame...)))
	return nil
}
func (c *recClient) GetWS() *websocket.Conn { return nil }
func (c *recClient) GetSubscriptions() map[string][]nostr.Filter {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string][]nostr.Filter, len(c.subs))
	for k, v := range c.subs {
		out[k] = v
	}
	return out
}
func (c *recClient) SetSubscription(id string, f []nostr.Filter) {
	c.mu.Lock()
	c.subs[id] = f
	c.mu.Unlock()
}
func (c *recClient) DeleteSubscription(id string) { c.mu.Lock(); delete(c.subs, id); c.mu.Unlock() }
func (c *recClient) SubscriptionCount() int       { c.mu.Lock(); defer c.mu.Unlock(); return len(c.subs) }
func (c *recClient) OldestSubscription() (string, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for id := range c.subs {
		return id, true
	}
	return "", false
}
func (c *recClient) ForEachSubscription(fn func(string, []nostr.Filter)) {
	for id, f := range c.GetSubscriptions() {
		fn(id, f)
	}
}
func (c *recClient) NoticeOnce(string) bool                { return true }
func (c *recClient) CloseClient()                          {}
func (c *recClient) IsConnected() bool                     { return true }
func (c *recClient) AllowReq() (bool, string)              { return true, "" }
func (c *recClient) AllowEvent(int, string) (bool, string) { return true, "" }

// send dispatches a raw client message as the read loop does.
func send(t *testing.T, c *recClient, raw string) {
	t.Helper()
	var parts []json.RawMessage
	if err := json.Unmarshal([]byte(raw), &parts); err != nil {
		t.Fatalf("bad test message %s: %v", raw, err)
	}
	var typ string
	json.Unmarshal(parts[0], &typ)
	if typ == "EVENT" {
		HandleEvent(c, parts)
		return
	}
	var msg []interface{}
	json.Unmarshal([]byte(raw), &msg)
	switch typ {
	case "REQ":
		HandleReq(c, msg)
	case "CLOSE":
		HandleClose(c, msg)
	case "COUNT":
		HandleCount(c, msg)
	case "AUTH":
		HandleAuth(c, msg)
	default:
		t.Fatalf("unknown message type %q", typ)
	}
}

// waitFor returns the first message (in order, starting at from) that
// match accepts, waiting up to 3 s for it, and its index.
func (c *recClient) waitFor(t *testing.T, from int, match func([]interface{}) bool) ([]interface{}, int) {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		c.mu.Lock()
		for i := from; i < len(c.msgs); i++ {
			if match(c.msgs[i]) {
				m := c.msgs[i]
				c.mu.Unlock()
				return m, i
			}
		}
		c.mu.Unlock()
		select {
		case <-c.notify:
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			c.mu.Lock()
			defer c.mu.Unlock()
			t.Fatalf("no matching message; got %v", c.msgs[from:])
			return nil, 0
		}
	}
}

func (c *recClient) count() int { c.mu.Lock(); defer c.mu.Unlock(); return len(c.msgs) }

// ok waits for the OK for id and returns its accepted flag and reason.
func (c *recClient) ok(t *testing.T, id string) (bool, string) {
	t.Helper()
	m, _ := c.waitFor(t, 0, func(m []interface{}) bool {
		return len(m) == 4 && m[0] == "OK" && m[1] == id
	})
	return m[2].(bool), m[3].(string)
}

// sub collects a REQ's stored events up to EOSE, or its CLOSED reason.
func (c *recClient) sub(t *testing.T, from int, subID string) (events []nostr.Event, closed string) {
	t.Helper()
	for i := from; ; {
		m, at := c.waitFor(t, i, func(m []interface{}) bool {
			return len(m) >= 2 && m[1] == subID && (m[0] == "EVENT" || m[0] == "EOSE" || m[0] == "CLOSED")
		})
		i = at + 1
		switch m[0] {
		case "EOSE":
			return events, ""
		case "CLOSED":
			return events, m[2].(string)
		}
		b, _ := json.Marshal(m[2])
		var evt nostr.Event
		json.Unmarshal(b, &evt)
		events = append(events, evt)
	}
}

type testKey struct {
	priv *btcec.PrivateKey
	pub  string
}

func newKey(t *testing.T) testKey {
	t.Helper()
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	return testKey{priv, hex.EncodeToString(schnorr.SerializePubKey(priv.PubKey()))}
}

func (k testKey) sign(t *testing.T, kind int, content string, tags [][]string, ts int64) nostr.Event {
	t.Helper()
	if tags == nil {
		tags = [][]string{}
	}
	evt := nostr.Event{PubKey: k.pub, CreatedAt: ts, Kind: kind, Tags: tags, Content: content}
	h := sha256.Sum256(evt.Commitment())
	evt.ID = hex.EncodeToString(h[:])
	sig, err := schnorr.Sign(k.priv, h[:])
	if err != nil {
		t.Fatal(err)
	}
	evt.Sig = hex.EncodeToString(sig.Serialize())
	return evt
}

func eventMsg(t *testing.T, evt nostr.Event) string {
	t.Helper()
	b, err := json.Marshal(evt)
	if err != nil {
		t.Fatal(err)
	}
	return `["EVENT",` + string(b) + `]`
}

func mustJSON(t *testing.T, v interface{}) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func hasPrefix(s, p string) bool { return strings.HasPrefix(s, p) }
