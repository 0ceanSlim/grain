package handlers

import (
	"encoding/hex"
	"errors"
	"sync"
	"time"

	"github.com/0ceanslim/grain/config"
	"github.com/0ceanslim/grain/server/db/nostrdb"
	"github.com/0ceanslim/grain/server/negentropy"
	nostr "github.com/0ceanslim/grain/server/types"
	"github.com/0ceanslim/grain/server/utils/log"
)

// NIP-77 negentropy limits.
const (
	// negMaxItems caps how many events one sync covers. A session holds
	// 40 bytes per event until it closes, so this is 20 MB at most.
	negMaxItems = 500_000

	// negMaxSessions caps open syncs per connection.
	negMaxSessions = 4

	// negFrameSize caps each NEG-MSG the relay sends, before hex.
	negFrameSize = 64 << 10
)

// negSessions holds each connection's open syncs, by subscription id.
var (
	negMu       sync.Mutex
	negSessions = make(map[nostr.ClientInterface]map[string]*negentropy.Negentropy)
)

func sendNegErr(client nostr.ClientInterface, subID, reason string) {
	client.SendMessage([]interface{}{"NEG-ERR", subID, reason})
}

// HandleNegOpen processes ["NEG-OPEN", <sub_id>, <filter>, <hex message>].
// It snapshots what the filter matches, gated as a REQ is, and answers the
// opening message. An open sync with the same id is replaced.
func HandleNegOpen(client nostr.ClientInterface, message []interface{}) {
	subID, _ := message[1].(string)
	if len(message) != 4 {
		sendNegErr(client, subID, "error: NEG-OPEN takes a subscription id, a filter and a message")
		return
	}
	if len(subID) == 0 || len(subID) > 64 {
		sendNegErr(client, subID, "error: subscription ID must be between 1 and 64 characters long")
		return
	}
	if config.GetConfig().Auth.Required && !IsAuthenticated(client) {
		sendNegErr(client, subID, "auth-required: authentication is required to use this relay")
		return
	}
	if allowed, msg := client.AllowReq(); !allowed {
		sendNegErr(client, subID, "rate-limited: "+msg)
		return
	}

	filters, err := parseFilters(message[2:3])
	if err != nil {
		sendNegErr(client, subID, "error: "+err.Error())
		return
	}
	filter := filters[0]
	if filter.Search != "" {
		sendNegErr(client, subID, "error: search filters can't be synced")
		return
	}
	authed := GetAuthedPubkey(client)
	if FilterRequestsProtectedKind(filter) && authed == "" {
		sendNegErr(client, subID, "auth-required: authentication is required to sync these events")
		return
	}
	query, err := decodeNegMsg(message[3])
	if err != nil {
		sendNegErr(client, subID, "error: "+err.Error())
		return
	}

	// Drop any session this id replaces before counting, so a client can
	// restart a sync at the cap.
	negMu.Lock()
	open := negSessions[client]
	delete(open, subID)
	full := len(open) >= negMaxSessions
	negMu.Unlock()
	if full {
		sendNegErr(client, subID, "blocked: too many open syncs on this connection")
		return
	}

	db := nostrdb.GetDB()
	if db == nil {
		sendNegErr(client, subID, "error: database not available")
		return
	}
	items, err := db.NegentropyItems(filter, negMaxItems, time.Now().Unix(), config.DMProtectedKinds(), authed)
	if errors.Is(err, nostrdb.ErrTooManyItems) {
		sendNegErr(client, subID, "blocked: this query matches too many events; narrow the filter")
		return
	}
	if err != nil {
		log.Req().Error("NEG-OPEN query failed", "sub_id", subID, "error", err)
		sendNegErr(client, subID, "error: could not read events")
		return
	}

	neg, _ := negentropy.New(negentropy.NewStorage(items), negFrameSize)
	reply, err := neg.Reconcile(query)
	if err != nil {
		sendNegErr(client, subID, "error: "+err.Error())
		return
	}

	negMu.Lock()
	if negSessions[client] == nil {
		negSessions[client] = make(map[string]*negentropy.Negentropy)
	}
	negSessions[client][subID] = neg
	negMu.Unlock()

	client.SendMessage([]interface{}{"NEG-MSG", subID, hex.EncodeToString(reply)})
	log.Req().Info("NEG-OPEN served", "sub_id", subID, "events", len(items))
}

// HandleNegMsg processes ["NEG-MSG", <sub_id>, <hex message>].
func HandleNegMsg(client nostr.ClientInterface, message []interface{}) {
	subID, _ := message[1].(string)
	if len(message) != 3 {
		sendNegErr(client, subID, "error: NEG-MSG takes a subscription id and a message")
		return
	}

	negMu.Lock()
	neg := negSessions[client][subID]
	negMu.Unlock()
	if neg == nil {
		sendNegErr(client, subID, "closed: no open sync with this id")
		return
	}

	query, err := decodeNegMsg(message[2])
	if err == nil {
		var reply []byte
		if reply, err = neg.Reconcile(query); err == nil {
			client.SendMessage([]interface{}{"NEG-MSG", subID, hex.EncodeToString(reply)})
			return
		}
	}
	closeNeg(client, subID)
	sendNegErr(client, subID, "error: "+err.Error())
}

// HandleNegClose processes ["NEG-CLOSE", <sub_id>]. It sends nothing back.
func HandleNegClose(client nostr.ClientInterface, message []interface{}) {
	if subID, ok := message[1].(string); ok {
		closeNeg(client, subID)
	}
}

func closeNeg(client nostr.ClientInterface, subID string) {
	negMu.Lock()
	defer negMu.Unlock()
	if open := negSessions[client]; open != nil {
		delete(open, subID)
		if len(open) == 0 {
			delete(negSessions, client)
		}
	}
}

// cleanupNeg drops every sync a closing connection left open.
func cleanupNeg(client nostr.ClientInterface) {
	negMu.Lock()
	delete(negSessions, client)
	negMu.Unlock()
}

func decodeNegMsg(v interface{}) ([]byte, error) {
	s, ok := v.(string)
	if !ok {
		return nil, errors.New("negentropy message must be a hex string")
	}
	b, err := hex.DecodeString(s)
	if err != nil || len(b) == 0 {
		return nil, errors.New("negentropy message must be non-empty hex")
	}
	return b, nil
}
