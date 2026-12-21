package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/0ceanslim/grain/config"
	"github.com/0ceanslim/grain/server/handlers"
	"github.com/0ceanslim/grain/server/metrics"
	nostr "github.com/0ceanslim/grain/server/types"
	"github.com/0ceanslim/grain/server/utils"
	"github.com/0ceanslim/grain/server/utils/log"
	"github.com/0ceanslim/grain/server/utils/wsframe"

	"golang.org/x/net/websocket"
)

// subscription is one REQ's filters, kept compiled as well for matching
// live events against (#123). The live index (liveSubs) holds it while it
// is the client's current version of that sub id.
type subscription struct {
	client   *Client
	id       string
	filters  []nostr.Filter
	compiled []nostr.CompiledFilter
}

// Client implements ClientInterface
type Client struct {
	ws            *websocket.Conn
	subscriptions map[string]*subscription
	subsClosed    bool              // set by dropSubscriptions; no sub is indexed after it
	subSeq        map[string]uint64 // subID → sequence of its latest REQ; lowest = oldest
	subCounter    uint64
	rateLimiter   *config.RateLimiter

	// Outbound message queue, at most clientOutgoingBuffer messages. The
	// dedicated writeLoop goroutine drains it and is the ONLY thing that
	// writes to ws. Callers enqueue via SendMessage and never block on the
	// network: a slow or dead peer fills the queue and gets disconnected
	// via the slow-consumer path rather than freezing the broadcaster.
	out *outQueue

	// cork batches the write loop's frames into one syscall; nil when the
	// connection didn't come through a corkListener.
	cork *corkConn

	// Timeout configuration
	writeTimeout time.Duration // Per-message write timeout
	idleTimeout  time.Duration // Connection idle timeout
	idleClosing  atomic.Bool   // set once the idle sweep starts closing it
	lastActivity time.Time     // last message from the client; see lastSeen

	// Context for cancellation
	ctx    context.Context
	cancel context.CancelFunc

	// Subscription mutex to protect concurrent subscription access
	subMu sync.RWMutex

	// One-shot NOTICE keys already sent on this connection (see NoticeOnce).
	noticesSent map[string]bool
	noticeMu    sync.Mutex

	// Debugging Information
	id          string
	ip          string
	userAgent   string
	origin      string
	connectedAt time.Time

	// Message monitoring
	messagesSent int64
	mu           sync.RWMutex // Protects lastActivity
}

// pingMsg queued on a client's outQueue asks writeLoop for a ping frame.
// Real messages are never nil.
var pingMsg []byte

// clientOutgoingBuffer is the per-client outbound queue capacity. 1024
// leaves headroom for both REQ historical-fulfillment runs (up to
// implicit_req_limit events shoved in fast) and broadcast bursts. The
// prior 256 was too tight: a REQ with limit=500 overflowed the buffer
// before writeLoop could drain a single message, triggering a spurious
// "Slow consumer detected" disconnect on a perfectly healthy client.
// At ~1KB per queued message the worst-case memory cost is ~1MB per
// client at full saturation — fine at any realistic connection count.
//
// Note: REQ fulfillment now uses SendMessageBlocking, so even if a
// future change pushes more messages than the buffer holds, the
// producer naturally backpressures rather than dropping the client.
// BroadcastEvent still uses non-blocking SendMessage (drop-on-full),
// which is correct: a single stuck peer must not freeze fan-out for
// every other subscriber.
const clientOutgoingBuffer = 1024

// clientOutgoingBytes caps the bytes one client's queue holds. REQ
// results wait for room; a broadcast that doesn't fit closes the slow
// consumer, as a full message queue does. Without it a reader that
// stops reading held up to 1024 events, 8 MB of 8 KB notes, and 1,000
// such connections took a relay with a 768 MB limit down in seconds.
const clientOutgoingBytes = 1 << 20

// errClientGone is returned by SendMessageBlocking when the client's
// context is already cancelled or the underlying websocket has been
// torn down. Treat it as "abort, this client is done" — there is no
// useful recovery beyond returning from the calling fulfillment loop.
var errClientGone = errors.New("client disconnected")

// Track active clients.
//
// currentConnections is an atomic counter. Map mutations to `clients` and
// the matching counter delta are performed together under clientsMu so the
// counter cannot disagree with map membership. The atomic type lets the
// max-connections gate and the periodic stats reader sample the count
// without grabbing clientsMu.
//
// There are two cleanup paths for a client (CloseClient and the
// clientReader defer). Both race; whichever wins the clientsMu first
// performs the decrement, the other observes the missing map entry and
// becomes a no-op. Prior to issue #67's fix the reader defer
// unconditionally decremented after CloseClient had already done so,
// driving currentConnections deeply negative in production
// (active_connections=-1339 observed) and silently disabling the
// server.max_connections admission gate at client.go:108.
var (
	currentConnections atomic.Int64
	clients            = make(map[*websocket.Conn]*Client)
	clientsMu          sync.Mutex

	// Global stats
	totalMessagesSent int64
)

// PrintStats periodically logs messaging and connection statistics. It exits
// when ctx is cancelled so it doesn't outlive its server instance (#93).
func PrintStats(ctx context.Context) {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	// totalMessagesSent is the running total the stats API serves, so log
	// the change per interval rather than resetting it.
	last := atomic.LoadInt64(&totalMessagesSent)
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			total := atomic.LoadInt64(&totalMessagesSent)
			sent := total - last
			last = total

			log.RelayClient().Info("Connection and message statistics",
				"messages_sent", sent,
				"active_connections", currentConnections.Load(),
				"heap_mb", heapInUse()>>20,
				"heap_limit_mb", heapLimit()>>20)
		}
	}
}

func ClientHandler(ws *websocket.Conn) {
	cfg := config.GetConfig()

	// Enforce max connections. The per-rejection WARN was replaced in
	// #61 with an aggregator that emits one summary line per minute —
	// production saw 169,272 of these WARNs in 4h, drowning every other
	// signal. The rejected client still gets a NOTICE; only the
	// server-side log is aggregated.
	// The slot is reserved with a compare-and-swap, so concurrent upgrades
	// can't all pass a check made before any of them counted itself. The
	// reservation is the connection's one increment; the usual single
	// decrement on disconnect releases it.
	reserved := false
	if maxConn := cfg.Server.MaxConnections; maxConn > 0 {
		for !reserved {
			current := currentConnections.Load()
			if current >= int64(maxConn) {
				RecordRejection("max_conn", utils.GetClientIP(ws.Request()))
				websocket.Message.Send(ws, `["NOTICE","error: server at max capacity, try again later"]`)
				ws.Close()
				return
			}
			reserved = currentConnections.CompareAndSwap(current, current+1)
		}
	}

	// Refuse new connections while the heap is near heap_size_mb. A
	// burst of readers that stop reading can otherwise take the process
	// past its container's memory limit faster than GC can help.
	if heapNearLimit() {
		if reserved {
			currentConnections.Add(-1)
		}
		RecordRejection("memory", utils.GetClientIP(ws.Request()))
		websocket.Message.Send(ws, `["NOTICE","error: server is low on memory, try again later"]`)
		ws.Close()
		return
	}

	// Create context for this client connection
	ctx, cancel := context.WithCancel(context.Background())

	// Capture client info
	ip := utils.GetClientIP(ws.Request())
	userAgent := ws.Request().Header.Get("User-Agent")
	origin := ws.Request().Header.Get("Origin")

	// Create client with timeout configuration
	client := &Client{
		ws:            ws,
		subscriptions: make(map[string]*subscription),
		subSeq:        make(map[string]uint64),
		rateLimiter:   config.NewClientRateLimiter(),
		out:           newOutQueue(clientOutgoingBuffer),
		cork:          corkFrom(ws.Request().Context()),

		// Configure timeouts from config
		writeTimeout: time.Duration(cfg.Server.WriteTimeout) * time.Second,
		idleTimeout:  time.Duration(cfg.Server.IdleTimeout) * time.Second,
		lastActivity: time.Now(),

		ctx:    ctx,
		cancel: cancel,

		id:          fmt.Sprintf("c%d", time.Now().UnixNano()),
		ip:          ip,
		userAgent:   userAgent,
		origin:      origin,
		connectedAt: time.Now(),
	}

	clientsMu.Lock()
	clients[ws] = client
	connectionCount := currentConnections.Load()
	if !reserved {
		connectionCount = currentConnections.Add(1)
	}
	clientsMu.Unlock()
	metrics.ConnOpened(connectionCount)

	// Register with connection manager
	connManager.RegisterConnection(client)

	// Start the dedicated writer goroutine BEFORE any SendMessage call
	// (the AUTH challenge below is the first such call).
	go client.writeLoop()

	log.RelayClient().Info("New connection established",
		"client_id", client.id,
		"ip", ip,
		"user_agent", userAgent,
		"write_timeout_sec", cfg.Server.WriteTimeout,
		"idle_timeout_sec", cfg.Server.IdleTimeout,
		"connections", connectionCount)

	// Always send NIP-42 AUTH challenge
	challenge := utils.GenerateChallenge(32)
	handlers.SetChallengeForConnection(client, challenge)
	client.SendMessage([]interface{}{"AUTH", challenge})

	// Start processing incoming messages
	clientReader(client)
}

// checkIdle is the idle sweep's look at one connection. A client that
// has sent nothing for pingAfter gets a ping; one that has sent nothing,
// not even a pong, past its idle timeout is closed, with a notice saying
// why. Live clients answer pings on their own (browsers and websocket
// libraries do), so a quiet subscriber stays as long as it likes and only
// a dead or broken peer reaches the timeout. The pings also keep proxies
// in front of the relay from cutting quiet connections.
func (c *Client) checkIdle(now time.Time, pingAfter time.Duration) {
	if c.ctx.Err() != nil || c.idleClosing.Load() {
		return
	}
	idle := now.Sub(c.lastSeen())
	if c.idleTimeout > 0 && idle > c.idleTimeout && c.idleClosing.CompareAndSwap(false, true) {
		log.RelayClient().Info("Closing idle connection",
			"client_id", c.id,
			"idle_duration_sec", int(idle.Seconds()),
			"idle_timeout_sec", int(c.idleTimeout.Seconds()))
		go func() {
			// Best effort notice, then close.
			c.sendNoticeNoTimeout("Connection closed due to inactivity")
			c.CloseClient()
		}()
		return
	}
	if idle >= pingAfter {
		// A full queue means writes are in flight already; skip the ping.
		c.out.tryPush(pingMsg)
	}
}

// lastSeen is when the client last sent anything: a message, or any
// bytes at all (pongs included) when the connection is a corkConn.
func (c *Client) lastSeen() time.Time {
	c.mu.RLock()
	t := c.lastActivity
	c.mu.RUnlock()
	if c.cork != nil {
		if r := c.cork.LastRead(); r.After(t) {
			t = r
		}
	}
	return t
}

// updateActivity updates the last activity timestamp
func (c *Client) updateActivity() {
	c.mu.Lock()
	c.lastActivity = time.Now()
	c.mu.Unlock()
}

// marshalWire encodes a relay message without encoding/json's HTML escaping.
// "\u0026" for & is valid JSON, but clients that ingest relay messages with
// nostrdb (Damus, Notedeck) can't parse \u escapes and drop the message.
func marshalWire(msg interface{}) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(msg); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buf.Bytes(), []byte{'\n'}), nil
}

// Implement `ClientInterface` methods

// SendMessage marshals and enqueues a message for delivery to the client.
// It NEVER blocks on the network — the dedicated writeLoop goroutine drains
// the queue. If the per-client buffer is full, the consumer is treated as
// slow/dead: the message is dropped and the connection is closed. This is
// the load-bearing fix for the broadcaster lockup: a single stuck peer can
// no longer freeze BroadcastEvent for every other client.
func (c *Client) SendMessage(msg interface{}) {
	select {
	case <-c.ctx.Done():
		return // Connection is closing
	default:
	}

	if c.ws == nil {
		return
	}

	jsonMsg, err := marshalWire(msg)
	if err != nil {
		log.RelayClient().Error("Failed to marshal message",
			"client_id", c.id,
			"error", err)
		return
	}

	if !c.out.tryPush(jsonMsg) {
		// Buffer full = slow consumer. Close the connection so we stop
		// trying to deliver to a peer that can't keep up. Done in a
		// goroutine to avoid any chance of deadlock with a caller that
		// holds locks (e.g. clientsMu released before BroadcastEvent
		// iterates, but be defensive).
		log.RelayClient().Warn("Slow consumer detected, closing connection",
			"client_id", c.id,
			"ip", c.ip,
			"buffer_capacity", clientOutgoingBuffer)
		c.markDisconnected()
		go c.CloseClient()
	}
}

// SendMessageBlocking enqueues a message with backpressure: it blocks
// until the writeLoop drains a slot or the connection's context is
// cancelled. Use this from REQ historical-fulfillment loops where the
// producer and consumer must stay in step — never from BroadcastEvent,
// where one stuck peer must not freeze fan-out for every other
// subscriber (BroadcastEvent uses SendMessage, which drops on full).
//
// Returns errClientGone when the connection is already torn down or
// becomes torn down while we're waiting for buffer space. Callers
// should treat any error as "abort, this client is done" — there is
// no useful recovery beyond returning from the fulfillment loop.
//
// This split exists because the prior single-path SendMessage produced
// spurious "Slow consumer detected" disconnects under REQ load: the
// REQ loop iterated through up to implicit_req_limit events at memory
// speed (~10µs per Marshal+enqueue) while writeLoop drained at
// network speed (~100-500µs per WS write). Producer ran ~10-50× faster
// than consumer, the 256-slot buffer filled near-instantly, and the
// 257th SendMessage call hit the default branch and disconnected a
// healthy client mid-fulfillment. See req.go's historical-event loop
// for the canonical caller.
func (c *Client) SendMessageBlocking(msg interface{}) error {
	// Fast-path bail when the connection is already torn down — avoids
	// doing the json.Marshal work just to fail in the select below.
	select {
	case <-c.ctx.Done():
		return errClientGone
	default:
	}

	jsonMsg, err := marshalWire(msg)
	if err != nil {
		log.RelayClient().Error("Failed to marshal message",
			"client_id", c.id,
			"error", err)
		return err
	}

	// No c.ws nil-check here: in production c.ws is always set by the
	// time any caller reaches this function, and the ctx-cancel path
	// below cleanly handles the case where writeLoop never started
	// (the only way the channel never drains). Keeping the guard would
	// just shadow a real construction bug behind a benign-looking
	// "client gone" error.
	if c.out.push(c.ctx, jsonMsg) != nil {
		return errClientGone
	}
	return nil
}

// SendRawBlocking enqueues an already-encoded message with the same
// backpressure as SendMessageBlocking. The caller must not modify frame
// afterwards: writeLoop sends it as is, later.
func (c *Client) SendRawBlocking(frame []byte) error {
	select {
	case <-c.ctx.Done():
		return errClientGone
	default:
	}
	if c.out.push(c.ctx, frame) != nil {
		return errClientGone
	}
	return nil
}

// writeLoop is the only goroutine that writes to c.ws. It drains the
// outbound queue, applies the per-message write deadline, and exits
// when the context is cancelled. Centralising writes removes the need
// for a write mutex and removes the deadlock surface that froze the
// broadcaster when a single peer stalled.
func (c *Client) writeLoop() {
	defer func() {
		// On exit, drain any remaining queued messages without writing
		// so SendMessage callers blocked in `select` cases see ctx.Done.
		// (Best-effort; the channel is GC'd, no need to close it.)
		log.RelayClient().Debug("Write loop exited", "client_id", c.id)
	}()

	for {
		jsonMsg, ok := c.out.pop(c.ctx)
		if !ok {
			return
		}
		sent, err := c.writeBatch(jsonMsg)
		if err != nil {
			// The write already logged + marked disconnected; trigger
			// full close and exit.
			go c.CloseClient()
			return
		}
		// Update stats only on successful delivery. A write isn't
		// activity: it can succeed into the kernel's buffer for a peer
		// that's long gone. Only what the client sends counts.
		atomic.AddInt64(&c.messagesSent, int64(sent))
		atomic.AddInt64(&totalMessagesSent, int64(sent))
	}
}

// writeBatchMax bounds how many queued messages share one flush, so a
// steady stream still reaches the socket in good time.
const writeBatchMax = 256

// writeBatch writes first and whatever else is already queued, up to
// writeBatchMax, then flushes them in one syscall when the connection is
// corkable (see corkConn). It returns how many messages it wrote.
func (c *Client) writeBatch(first []byte) (int, error) {
	if c.cork == nil {
		if err := c.writeOne(first); err != nil {
			return 0, err
		}
		return countMsg(first), nil
	}
	c.cork.Cork()
	sent := 0
	err := c.writeOne(first)
	if err == nil {
		sent = countMsg(first)
	}
drain:
	for err == nil && sent < writeBatchMax {
		msg, ok := c.out.tryPop()
		if !ok {
			break drain
		}
		if err = c.writeOne(msg); err == nil {
			sent += countMsg(msg)
		}
	}
	if ferr := c.uncork(); err == nil {
		err = ferr
	}
	return sent, err
}

// countMsg is 1 for a message and 0 for a ping, which isn't one.
func countMsg(msg []byte) int {
	if msg == nil {
		return 0
	}
	return 1
}

// uncork flushes the corked frames under the write deadline.
func (c *Client) uncork() error {
	if c.writeTimeout > 0 {
		c.ws.SetWriteDeadline(time.Now().Add(c.writeTimeout))
		defer c.ws.SetWriteDeadline(time.Time{})
	}
	if err := c.cork.Uncork(); err != nil {
		c.markDisconnected()
		if !isConnectionClosed(err) {
			log.RelayClient().Warn("Failed to send message",
				"error", err,
				"client_id", c.id)
		}
		return err
	}
	return nil
}

// writeOne does the synchronous wire write for a single already-marshalled
// message, or a ping frame when jsonMsg is pingMsg (nil). Only writeLoop should call this. Returns an error if the write
// failed in a way that should terminate the connection.
func (c *Client) writeOne(jsonMsg []byte) error {
	if c.writeTimeout > 0 {
		deadline := time.Now().Add(c.writeTimeout)
		if err := c.ws.SetWriteDeadline(deadline); err != nil {
			if !isConnectionClosed(err) {
				log.RelayClient().Error("Failed to set write deadline",
					"client_id", c.id,
					"timeout_sec", int(c.writeTimeout.Seconds()),
					"error", err)
			}
			c.markDisconnected()
			return err
		}
	}

	var err error
	if jsonMsg == nil {
		// A ping. ws.Write sends a frame of ws.PayloadType, which nothing
		// else here uses: messages go through websocket.Message.Send.
		c.ws.PayloadType = websocket.PingFrame
		_, err = c.ws.Write(nil)
		c.ws.PayloadType = websocket.TextFrame
	} else {
		err = websocket.Message.Send(c.ws, string(jsonMsg))
	}

	if c.writeTimeout > 0 {
		c.ws.SetWriteDeadline(time.Time{})
	}

	if err != nil {
		c.markDisconnected()
		if !isConnectionClosed(err) {
			if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
				log.RelayClient().Warn("Write timeout sending message",
					"client_id", c.id,
					"timeout_sec", int(c.writeTimeout.Seconds()))
			} else {
				log.RelayClient().Warn("Failed to send message",
					"error", err,
					"client_id", c.id,
					"error_type", fmt.Sprintf("%T", err))
			}
		}
		return err
	}

	return nil
}

// IsConnected returns true if the client connection is still active
func (c *Client) IsConnected() bool {
	select {
	case <-c.ctx.Done():
		return false
	default:
		return true
	}
}

// markDisconnected marks the client as disconnected (internal use)
func (c *Client) markDisconnected() {
	c.cancel() // This will make IsConnected() return false
}

// Helper function to check if error is due to closed connection
func isConnectionClosed(err error) bool {
	if err == nil {
		return false
	}
	errStr := err.Error()
	return strings.Contains(errStr, "broken pipe") ||
		strings.Contains(errStr, "connection reset") ||
		strings.Contains(errStr, "use of closed network connection") ||
		strings.Contains(errStr, "connection refused")
}

// sendNoticeNoTimeout sends a notice without timeout (for cleanup scenarios)
func (c *Client) sendNoticeNoTimeout(message string) {
	notice := []interface{}{"NOTICE", message}
	jsonMsg, err := marshalWire(notice)
	if err != nil {
		return // Best effort
	}

	// Cleanup-path send. By the time this runs the writer goroutine has
	// usually already exited (ctx cancelled), so we write directly here.
	// Use a tight deadline so a dead peer can't hang the cleanup path.
	if c.ws == nil {
		return
	}
	c.ws.SetWriteDeadline(time.Now().Add(time.Second))
	_ = websocket.Message.Send(c.ws, string(jsonMsg))
	c.ws.SetWriteDeadline(time.Time{})
}

func (c *Client) GetWS() *websocket.Conn {
	return c.ws
}

func (c *Client) ClientInfo() string {
	return fmt.Sprintf(
		"Client Info - ID: %s, IP: %s, User-Agent: %s, Origin: %s, Connected At: %s, Active Subscriptions: %d",
		c.id,
		c.ip,
		c.userAgent,
		c.origin,
		c.connectedAt.Format(time.RFC3339),
		c.SubscriptionCount(),
	)
}

func (c *Client) GetSubscriptions() map[string][]nostr.Filter {
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	// Return a shallow copy so callers can't mutate the map without the lock
	cp := make(map[string][]nostr.Filter, len(c.subscriptions))
	for k, v := range c.subscriptions {
		cp[k] = v.filters
	}
	return cp
}

func (c *Client) SetSubscription(subID string, filters []nostr.Filter) {
	c.subMu.Lock()
	defer c.subMu.Unlock()
	if c.subsClosed {
		return // the connection is gone; don't index a sub nothing will remove
	}
	sub := &subscription{client: c, id: subID, filters: filters, compiled: nostr.CompileFilters(filters)}
	liveSubs.replace(c.subscriptions[subID], sub)
	c.subscriptions[subID] = sub
	// Re-issuing a REQ counts as use, so a replaced sub moves to the back
	// of the eviction queue.
	c.subCounter++
	c.subSeq[subID] = c.subCounter
}

func (c *Client) DeleteSubscription(subID string) {
	c.subMu.Lock()
	defer c.subMu.Unlock()
	if old, ok := c.subscriptions[subID]; ok {
		liveSubs.replace(old, nil)
	}
	delete(c.subscriptions, subID)
	delete(c.subSeq, subID)
}

// dropSubscriptions ends every subscription and takes them out of the live
// index. Both teardown paths call it; it is idempotent.
func (c *Client) dropSubscriptions() {
	c.subMu.Lock()
	defer c.subMu.Unlock()
	c.subsClosed = true
	for subID, sub := range c.subscriptions {
		liveSubs.replace(sub, nil)
		delete(c.subscriptions, subID)
	}
	clear(c.subSeq)
}

// sendIfCurrent sends msg only while sub is still the client's version of
// its sub id, so a CLOSE or a replacing REQ stops the old filters at once.
func (c *Client) sendIfCurrent(sub *subscription, msg interface{}) {
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	if c.subscriptions[sub.id] == sub {
		c.SendMessage(msg)
	}
}

// OldestSubscription returns the subscription whose latest REQ is oldest —
// the one to evict when the per-client cap is reached.
func (c *Client) OldestSubscription() (string, bool) {
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	oldest, found := "", false
	var oldestSeq uint64
	for id, seq := range c.subSeq {
		if !found || seq < oldestSeq {
			oldest, oldestSeq, found = id, seq, true
		}
	}
	return oldest, found
}

// NoticeOnce reports whether the NOTICE identified by key has not been sent
// on this connection yet, and marks it sent. For advisory notices that would
// be noise if repeated on every REQ.
func (c *Client) NoticeOnce(key string) bool {
	c.noticeMu.Lock()
	defer c.noticeMu.Unlock()
	if c.noticesSent[key] {
		return false
	}
	if c.noticesSent == nil {
		c.noticesSent = make(map[string]bool)
	}
	c.noticesSent[key] = true
	return true
}

func (c *Client) SubscriptionCount() int {
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	return len(c.subscriptions)
}

func (c *Client) ForEachSubscription(fn func(subID string, filters []nostr.Filter)) {
	c.subMu.RLock()
	defer c.subMu.RUnlock()
	for subID, sub := range c.subscriptions {
		fn(subID, sub.filters)
	}
}

// AllowReq checks this client's per-connection REQ rate limiter.
func (c *Client) AllowReq() (bool, string) {
	if c.rateLimiter == nil {
		return true, ""
	}
	return c.rateLimiter.AllowReq()
}

// AllowEvent checks this client's per-connection event rate limiter.
func (c *Client) AllowEvent(kind int, category string) (bool, string) {
	if c.rateLimiter == nil {
		return true, ""
	}
	return c.rateLimiter.AllowEvent(kind, category)
}

// CloseClient closes the client connection and cleans up resources.
//
// Both this function and the clientReader defer race to clean up a given
// client — whichever wins clientsMu first performs the decrement and the
// other observes the missing map entry as a no-op. The exists guard is
// load-bearing for #67's fix: without it the same connection's lifecycle
// produced two decrements (once here, once in the reader defer), driving
// currentConnections deeply negative and silently disabling the
// max_connections admission gate.
func (c *Client) CloseClient() {
	// Cancel context first to stop all goroutines
	c.cancel()

	// Remove from client tracking
	clientsMu.Lock()
	_, exists := clients[c.ws]
	var remaining int64
	if exists {
		delete(clients, c.ws)
		remaining = currentConnections.Add(-1)
	}
	clientsMu.Unlock()

	// Only proceed if we were actually tracking this client
	if !exists {
		return
	}

	// Unregister from connection manager
	connManager.RemoveConnection(c)

	// Clear all subscriptions
	c.dropSubscriptions()

	// Close WebSocket connection
	if c.ws != nil {
		c.ws.Close()
	}

	log.RelayClient().Debug("Client connection closed and cleaned up",
		"client_id", c.id,
		"remaining_connections", remaining)
}

// clientReader reads messages from the WebSocket connection and processes them
func clientReader(client *Client) {
	ws := client.ws
	defer func() {
		// Mark as disconnected first
		client.markDisconnected()

		// Release per-connection auth state (NIP-42 challenge + session).
		// Those maps live in the handlers package and are keyed by the
		// client pointer; nothing else removes the entries, so skipping
		// this pins the whole client object graph forever — see #92. This
		// defer is the always-run teardown path, so it's the right home
		// for the cleanup; the call is idempotent.
		handlers.CleanupClient(client)
		client.dropSubscriptions()

		// Clean up tracking when function exits. The exists check pairs
		// with the same check in CloseClient — see #67. Either path may
		// fire first; the second observes the empty map slot and skips
		// the decrement.
		clientsMu.Lock()
		_, exists := clients[ws]
		var remaining int64
		if exists {
			delete(clients, ws)
			remaining = currentConnections.Add(-1)
		} else {
			remaining = currentConnections.Load()
		}
		clientsMu.Unlock()

		if exists {
			// Unregister from connection manager only if we were the
			// path that cleaned up tracking; otherwise CloseClient
			// already did it.
			connManager.RemoveConnection(client)
		}

		// Close the connection if not already closed (idempotent).
		ws.Close()

		log.RelayClient().Debug("Client reader exited and connection cleaned up",
			"client_id", client.id,
			"remaining_connections", remaining)
	}()

	// Clients may split a message across frames, and Message.Receive
	// returns one frame per call; see package wsframe. Each frame is
	// scanned once, and text that never becomes a message is dropped
	// instead of holding back the ones after it. A message that grows past
	// max_event_size closes the connection.
	tooLarge := false
	frames := wsframe.Joiner{Gap: wsframe.DefaultGap}
	frames.OnDrop = func(held int, reason string) {
		if reason == wsframe.DropTooLarge {
			tooLarge = true
			log.RelayClient().Warn("Message buffer exceeds max event size, closing connection",
				"client_id", client.id,
				"buffer_size", held,
				"max_event_size", frames.Max)
			return
		}
		log.RelayClient().Debug("Dropped a client message that never finished",
			"client_id", client.id,
			"buffer_size", held,
			"reason", reason)
	}

	// No read deadline while waiting for a message. A client that
	// subscribes and then says nothing is still a client: it used to be
	// dropped after read_timeout, because the deadline covered the wait
	// as well as the read. Silence is idle_timeout's job (the connection
	// manager's sweep). Clear the deadline net/http set for the upgrade
	// request, which outlives the hijack.
	ws.SetReadDeadline(time.Time{})

	for {
		// Check if context is cancelled
		select {
		case <-client.ctx.Done():
			log.RelayClient().Debug("Client reader stopping due to context cancellation",
				"client_id", client.id)
			return
		default:
		}

		var chunk string
		err := websocket.Message.Receive(ws, &chunk)
		if err != nil {
			handleReadError(err, client)
			return
		}

		if client.rateLimiter != nil {
			if allowed, msg := client.rateLimiter.AllowWs(); !allowed {
				log.RelayClient().Warn("WebSocket rate limit exceeded",
					"client_id", client.id,
					"reason", msg)

				// Send notice and close connection due to rate limiting
				client.sendNoticeNoTimeout("rate-limited: " + msg)
				return
			}
		}

		// Update activity on successful message receive
		client.updateActivity()

		// Use configurable max event size as message buffer limit
		maxEventSize := config.GetConfig().RateLimit.MaxEventSize
		if maxEventSize <= 0 {
			maxEventSize = 1024 * 1024 // Default to 1MB if not configured
		}
		frames.Max = maxEventSize

		fullMessage, ok := frames.Add(chunk, time.Now())
		if tooLarge {
			return
		}
		if !ok {
			log.RelayClient().Debug("Waiting for full JSON message",
				"client_id", client.id,
				"max_allowed", maxEventSize)
			continue
		}

		// Split the message into its elements without decoding them, so
		// an EVENT, the message a relay gets most, is decoded once,
		// straight into an Event.
		var parts []json.RawMessage
		err = json.Unmarshal([]byte(fullMessage), &parts)
		if err != nil {
			log.RelayClient().Error("JSON parse error",
				"error", err,
				"client_id", client.id,
				"message_length", len(fullMessage))
			continue
		}

		if len(parts) == 0 {
			log.RelayClient().Warn("Empty message received",
				"client_id", client.id)
			continue
		}

		var messageType string
		if err := json.Unmarshal(parts[0], &messageType); err != nil {
			log.RelayClient().Warn("Invalid message type",
				"client_id", client.id,
				"message_type", string(parts[0][:min(len(parts[0]), 32)]))
			continue
		}

		if messageType == "EVENT" {
			log.RelayClient().Debug("Processing EVENT message",
				"client_id", client.id,
				"message_parts", len(parts))
			handlers.HandleEvent(client, parts)
			continue
		}

		var message []interface{}
		if err := json.Unmarshal([]byte(fullMessage), &message); err != nil {
			continue // can't fail: it parsed as an array above
		}

		// Process message based on type
		switch messageType {
		case "REQ":
			log.RelayClient().Debug("Processing REQ message",
				"client_id", client.id,
				"message_parts", len(message))
			metrics.Req()
			handlers.HandleReq(client, message)
		case "CLOSE":
			subID := "unknown"
			if len(message) > 1 {
				if id, ok := message[1].(string); ok {
					subID = id
				}
			}
			log.RelayClient().Debug("Processing CLOSE message",
				"client_id", client.id,
				"sub_id", subID)
			handlers.HandleClose(client, message)
		case "AUTH":
			log.RelayClient().Debug("Processing AUTH message",
				"client_id", client.id)
			handlers.HandleAuth(client, message)
		case "COUNT":
			log.RelayClient().Debug("Processing COUNT message",
				"client_id", client.id,
				"message_parts", len(message))
			metrics.Count()
			handlers.HandleCount(client, message)
		case "PING":
			// Application-level keepalive used by some clients (not a
			// NIP). Reply with PONG so the WARN log doesn't fire and
			// the client knows the relay is alive.
			client.SendMessage([]interface{}{"PONG"})
		case "NEG-OPEN", "NEG-MSG", "NEG-CLOSE":
			// NIP-77 negentropy sync. Every one names a subscription id.
			if len(message) < 2 {
				continue
			}
			if _, ok := message[1].(string); !ok {
				continue
			}
			log.RelayClient().Debug("Processing negentropy message",
				"type", messageType,
				"client_id", client.id)
			switch messageType {
			case "NEG-OPEN":
				metrics.NegOpen()
				handlers.HandleNegOpen(client, message)
			case "NEG-MSG":
				handlers.HandleNegMsg(client, message)
			default:
				handlers.HandleNegClose(client, message)
			}
		default:
			log.RelayClient().Warn("Unknown message type",
				"type", messageType,
				"client_id", client.id,
				"message_preview", func() string {
					if len(fullMessage) > 200 {
						return fullMessage[:200] + "..."
					}
					return fullMessage
				}())
		}
	}
}

// handleReadError handles errors that occur during reading from the WebSocket connection
func handleReadError(err error, client *Client) {
	clientID := client.id

	// Determine error type and log appropriately
	if errors.Is(err, io.EOF) {
		log.RelayClient().Info("Client disconnected normally",
			"client_id", clientID)
	} else if netErr, ok := err.(net.Error); ok && netErr.Timeout() {
		log.RelayClient().Info("Client read timeout",
			"client_id", clientID)
	} else if isConnectionClosed(err) {
		log.RelayClient().Debug("Connection closed during read",
			"client_id", clientID)
	} else {
		log.RelayClient().Error("WebSocket read error",
			"error", err,
			"client_id", clientID,
			"error_type", fmt.Sprintf("%T", err))
	}
}

// BroadcastEvent sends an event to all connected clients whose active
// subscriptions match the event. This is the real-time delivery mechanism
// required by NIP-01: after EOSE, new matching events are pushed to subscribers.
func BroadcastEvent(evt nostr.Event) {
	// NIP-17 DM privacy (#73): a gift wrap is broadcast only to the connection
	// AUTHed as its p-tagged recipient. Resolve "is this event protected?"
	// once here so the normal (non-DM) hot path skips the per-client auth
	// lookup entirely; only gift wraps pay for the per-connection check.
	protected := config.IsDMProtectedKind(evt.Kind)
	for _, sub := range liveSubs.matching(nostr.NewEventView(&evt)) {
		c := sub.client
		if !c.IsConnected() {
			continue
		}
		if protected && !handlers.CanServeProtectedEvent(evt, handlers.GetAuthedPubkey(c)) {
			continue
		}
		c.sendIfCurrent(sub, []interface{}{"EVENT", sub.id, evt})
	}
}

// Start stats monitoring. ctx bounds all the spawned background goroutines to
// the lifetime of the server instance (#93).
func InitStatsMonitoring(ctx context.Context) {
	go PrintStats(ctx)
	startConnectionRejectionInfrastructure(ctx)
}
