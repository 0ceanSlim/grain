package integration

import (
	"net"
	"strings"
	"testing"
	"time"

	"github.com/0ceanslim/grain/tests"
)

// Tests run against grain-timecheck (port 8187) with a ±60s drift window.

func TestTimeCheck_TooOld(t *testing.T) {
	kp := tests.NewTestKeypair()
	client := tests.NewTestClientAt(t, tests.TimeCheckRelayURL)
	defer client.Close()

	evt := kp.SignEventAt(1, "from the past", nil, time.Now().Add(-5*time.Minute).Unix())
	client.SendEvent(evt)
	ok, reason := client.ExpectOK(evt.ID, 3*time.Second)
	if ok {
		t.Fatalf("expected too-old event to be rejected")
	}
	if !strings.Contains(reason, "invalid: event created_at timestamp is out of allowed range") {
		t.Fatalf("expected timestamp reject, got %q", reason)
	}
}

func TestTimeCheck_TooNew(t *testing.T) {
	kp := tests.NewTestKeypair()
	client := tests.NewTestClientAt(t, tests.TimeCheckRelayURL)
	defer client.Close()

	evt := kp.SignEventAt(1, "from the future", nil, time.Now().Add(5*time.Minute).Unix())
	client.SendEvent(evt)
	ok, reason := client.ExpectOK(evt.ID, 3*time.Second)
	if ok {
		t.Fatalf("expected too-new event to be rejected")
	}
	if !strings.Contains(reason, "invalid: event created_at timestamp is out of allowed range") {
		t.Fatalf("expected timestamp reject, got %q", reason)
	}
}

func TestTimeCheck_WithinRange(t *testing.T) {
	kp := tests.NewTestKeypair()
	client := tests.NewTestClientAt(t, tests.TimeCheckRelayURL)
	defer client.Close()

	evt := kp.SignEventAt(1, "just right", nil, time.Now().Unix())
	client.SendEvent(evt)
	ok, reason := client.ExpectOK(evt.ID, 3*time.Second)
	if !ok {
		t.Fatalf("expected in-range event to be accepted, got %q", reason)
	}
}

// grain-timecheck runs with read_timeout: 2. A client that subscribes and
// then says nothing for longer than that must stay connected and keep
// getting events: read_timeout bounds reading a message, not waiting for
// one. It used to drop quiet subscribers.
func TestQuietSubscriberOutlivesReadTimeout(t *testing.T) {
	kp := tests.NewTestKeypair()
	sub := tests.NewTestClientAt(t, tests.TimeCheckRelayURL)
	defer sub.Close()
	sub.Subscribe("quiet", map[string]interface{}{"authors": []string{kp.PubKey}})
	sub.ExpectEOSE("quiet", 3*time.Second)

	// Five seconds of silence, over twice read_timeout. Nothing should
	// arrive, and the read must time out on our side, not end in EOF.
	if msg, err := sub.TryReadMessage(5 * time.Second); err == nil {
		t.Fatalf("unexpected message while quiet: %v", msg)
	} else if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
		t.Fatalf("relay dropped a quiet subscriber: %v", err)
	}

	pub := tests.NewTestClientAt(t, tests.TimeCheckRelayURL)
	defer pub.Close()
	evt := kp.SignEvent(1, "for the quiet one", nil)
	pub.SendEvent(evt)
	if ok, reason := pub.ExpectOK(evt.ID, 3*time.Second); !ok {
		t.Fatalf("publish rejected: %q", reason)
	}
	msg := sub.ReadMessage(3 * time.Second)
	if len(msg) < 3 || msg[0] != "EVENT" || msg[1] != "quiet" {
		t.Fatalf("quiet subscriber got %v, want its EVENT", msg)
	}
}
