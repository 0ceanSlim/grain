package integration

import (
	"bufio"
	"encoding/binary"
	"io"
	"net"
	"net/http"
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

// grain-timecheck runs with read_timeout: 2 and idle_timeout: 3. A client
// that subscribes and then says nothing for longer than both must stay
// connected and keep getting events. read_timeout bounds reading a
// message, not waiting for one, and the relay pings quiet clients: the
// pongs our websocket library sends while it waits in Read count as the
// client being there. Quiet subscribers used to be dropped.
func TestQuietSubscriberOutlivesReadTimeout(t *testing.T) {
	kp := tests.NewTestKeypair()
	sub := tests.NewTestClientAt(t, tests.TimeCheckRelayURL)
	defer sub.Close()
	sub.Subscribe("quiet", map[string]interface{}{"authors": []string{kp.PubKey}})
	sub.ExpectEOSE("quiet", 3*time.Second)

	// Eight seconds of silence, well past both timeouts. Nothing should
	// arrive, and the read must time out on our side, not end in EOF.
	if msg, err := sub.TryReadMessage(8 * time.Second); err == nil {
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

// A client that never answers pings is closed once idle_timeout (3 s on
// grain-timecheck) passes. This one speaks websocket by hand, reads
// frames without answering any, and expects pings and then the close.
func TestUnansweredPingsClose(t *testing.T) {
	conn, err := net.Dial("tcp", strings.TrimPrefix(tests.TimeCheckRelayURL, "ws://"))
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	conn.Write([]byte("GET / HTTP/1.1\r\nHost: 127.0.0.1\r\nUpgrade: websocket\r\n" +
		"Connection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\n" +
		"Sec-WebSocket-Version: 13\r\nOrigin: http://localhost/\r\n\r\n"))
	r := bufio.NewReader(conn)
	resp, err := http.ReadResponse(r, nil)
	if err != nil || resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("upgrade: %v %v", resp, err)
	}

	start := time.Now()
	pings := 0
	for {
		op, err := readFrame(r)
		if err != nil {
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatalf("still open after %v and %d pings", time.Since(start), pings)
			}
			break // the relay hung up
		}
		if op == 0x9 {
			pings++
		}
		if op == 0x8 {
			break
		}
	}
	if pings == 0 {
		t.Fatal("closed without a ping first")
	}
	t.Logf("closed after %v, %d pings unanswered", time.Since(start).Round(100*time.Millisecond), pings)
}

// readFrame reads one unmasked server frame and returns its opcode.
func readFrame(r *bufio.Reader) (byte, error) {
	var h [2]byte
	if _, err := io.ReadFull(r, h[:]); err != nil {
		return 0, err
	}
	n := int64(h[1] & 0x7f)
	switch n {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, err
		}
		n = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, err
		}
		n = int64(binary.BigEndian.Uint64(ext[:]))
	}
	if _, err := io.CopyN(io.Discard, r, n); err != nil {
		return 0, err
	}
	return h[0] & 0x0f, nil
}
