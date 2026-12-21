package core

import (
	"fmt"
	"sync"

	nostr "github.com/0ceanslim/grain/server/types"
)

// NegReply is a relay's answer in a NIP-77 negentropy session: Msg holds the
// hex payload of a NEG-MSG, Err the reason of a NEG-ERR.
type NegReply struct {
	Msg string
	Err string
}

// NegSession is one NIP-77 session with one relay over the shared pool. The
// caller drives the protocol: read a reply from Replies, answer with Send,
// and Close when done. Replies is never closed; bound the wait with a
// context or timer, since a dropped connection just goes quiet.
type NegSession struct {
	ID      string
	Relay   string
	Replies <-chan NegReply

	pool      *RelayPool
	closeOnce sync.Once
}

// NegOpen leases relay on the shared pool and sends NEG-OPEN with filter and
// the initiator's first message (hex). Replies for the session start flowing
// on the returned session's Replies.
func (c *Client) NegOpen(relay string, filter nostr.Filter, msg string) (*NegSession, error) {
	url, ok := normalizeRelayURL(relay)
	if !ok {
		return nil, fmt.Errorf("invalid relay url: %q", relay)
	}
	pool := c.relayPool
	if _, err := pool.Acquire(url); err != nil {
		return nil, err
	}
	id := "neg_" + generateSubscriptionID()
	ch := make(chan NegReply, 4)
	pool.messageRouter.registerNeg(id, ch)
	s := &NegSession{ID: id, Relay: url, Replies: ch, pool: pool}
	if err := pool.SendMessage(url, []interface{}{"NEG-OPEN", id, filter, msg}); err != nil {
		s.release()
		return nil, err
	}
	return s, nil
}

// Send answers the relay's last message with the next NEG-MSG.
func (s *NegSession) Send(msg string) error {
	return s.pool.SendMessage(s.Relay, []interface{}{"NEG-MSG", s.ID, msg})
}

// Close sends NEG-CLOSE, stops routing replies and drops the lease. Safe to
// call more than once.
func (s *NegSession) Close() {
	s.closeOnce.Do(func() {
		_ = s.pool.SendMessage(s.Relay, []interface{}{"NEG-CLOSE", s.ID})
		s.release()
	})
}

func (s *NegSession) release() {
	s.pool.messageRouter.unregisterNeg(s.ID)
	s.pool.Release(s.Relay)
}

func (mr *MessageRouter) registerNeg(id string, ch chan NegReply) {
	mr.mu.Lock()
	if mr.negSessions == nil {
		mr.negSessions = make(map[string]chan NegReply)
	}
	mr.negSessions[id] = ch
	mr.mu.Unlock()
}

func (mr *MessageRouter) unregisterNeg(id string) {
	mr.mu.Lock()
	delete(mr.negSessions, id)
	mr.mu.Unlock()
}

// routeNeg hands a NEG-MSG or NEG-ERR to its session. It never blocks the
// reader: the protocol has one message in flight, so a full buffer means the
// session stopped listening.
func (mr *MessageRouter) routeNeg(id string, r NegReply) {
	mr.mu.RLock()
	ch := mr.negSessions[id]
	mr.mu.RUnlock()
	if ch == nil {
		return
	}
	select {
	case ch <- r:
	default:
	}
}
