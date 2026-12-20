package relay

import "golang.org/x/net/websocket"

// ClientInterface abstracts WebSocket clients
type ClientInterface interface {
	SendMessage(msg interface{})
	// SendMessageBlocking enqueues with backpressure for REQ-fulfillment
	// loops that need producer/consumer rate parity. Never call from
	// BroadcastEvent. Returns non-nil if the client has gone away.
	SendMessageBlocking(msg interface{}) error
	// SendRawBlocking is SendMessageBlocking for a message that is already
	// wire JSON, such as a REQ result rendered straight from storage.
	SendRawBlocking(frame []byte) error
	GetWS() *websocket.Conn
	GetSubscriptions() map[string][]Filter
	SetSubscription(subID string, filters []Filter)
	DeleteSubscription(subID string)
	SubscriptionCount() int
	// OldestSubscription returns the sub whose latest REQ is oldest, for
	// eviction at the per-client cap.
	OldestSubscription() (string, bool)
	ForEachSubscription(fn func(subID string, filters []Filter))
	// NoticeOnce reports whether the NOTICE keyed by key is new on this
	// connection, marking it sent.
	NoticeOnce(key string) bool
	CloseClient()
	IsConnected() bool
	// AllowReq checks the client's per-connection REQ rate limiter.
	// Returns (true, "") if allowed, (false, reason) if rate limited.
	AllowReq() (bool, string)
	// AllowEvent checks the client's per-connection event rate limiter.
	AllowEvent(kind int, category string) (bool, string)
}
