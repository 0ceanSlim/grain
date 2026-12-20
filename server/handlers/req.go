package handlers

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"

	"github.com/0ceanslim/grain/config"
	"github.com/0ceanslim/grain/server/db/nostrdb"
	"github.com/0ceanslim/grain/server/handlers/response"
	nostr "github.com/0ceanslim/grain/server/types"
	"github.com/0ceanslim/grain/server/utils/log"
	"github.com/0ceanslim/grain/server/validation"
)

// HandleReq processes a new subscription request with proper subscription management
func HandleReq(client nostr.ClientInterface, message []interface{}) {
	if len(message) < 3 {
		log.Req().Error("Invalid REQ message format")
		response.SendClosed(client, "", "invalid: invalid REQ message format")
		return
	}

	subID, ok := message[1].(string)

	// Enforce NIP-42 authentication if required
	cfg := config.GetConfig()
	if cfg.Auth.Required {
		if !IsAuthenticated(client) {
			log.Req().Info("REQ rejected: authentication required", "sub_id", subID)
			response.SendClosed(client, subID, "auth-required: authentication is required to use this relay")
			return
		}
	}

	if !ok || len(subID) == 0 || len(subID) > 64 {
		log.Req().Error("Invalid subscription ID format or length",
			"sub_id", subID,
			"length", len(subID))
		response.SendClosed(client, "", "invalid: subscription ID must be between 1 and 64 characters long")
		return
	}

	// Per-client REQ rate limiting
	if allowed, msg := client.AllowReq(); !allowed {
		log.Req().Warn("REQ rate limit exceeded",
			"sub_id", subID,
			"reason", msg)
		response.SendClosed(client, subID, "rate-limited: "+msg)
		return
	}

	// Parse and validate filters. Strict: a malformed field rejects the whole
	// REQ rather than being dropped, since a dropped constraint widens the
	// query (see nostr.ParseFilter).
	filters, err := parseFilters(message[2:])
	if err != nil {
		log.Req().Info("Rejected malformed REQ filter", "sub_id", subID, "error", err)
		response.SendClosed(client, subID, "invalid: "+err.Error())
		return
	}

	// NIP-17 DM privacy (#73): if a filter explicitly asks for a protected
	// kind (gift wraps) but the connection isn't AUTHed, tell it to AUTH —
	// the gift wraps are only served to the p-tagged recipient. Broad filters
	// that merely *could* match a protected kind aren't rejected; their
	// protected events are silently omitted by the post-query gate below.
	if !IsAuthenticated(client) {
		for _, f := range filters {
			if FilterRequestsProtectedKind(f) {
				log.Req().Info("REQ for protected kind requires auth", "sub_id", subID)
				response.SendClosed(client, subID, "auth-required: authentication is required to read these events")
				return
			}
		}
	}

	// Check if this is a duplicate subscription (same filters)
	subscriptions := client.GetSubscriptions()
	if existingFilters, exists := subscriptions[subID]; exists {
		if areFiltersIdentical(existingFilters, filters) {
			log.Req().Debug("Duplicate subscription detected, ignoring",
				"sub_id", subID,
				"filter_count", len(filters))
			// Still send EOSE for duplicate subscriptions to satisfy client expectations.
			// Use the blocking variant for symmetry with the historical-fulfillment
			// path below — there's only one frame here, so backpressure is moot, but
			// the error return lets us bail cleanly if the client has already gone.
			_ = client.SendMessageBlocking([]interface{}{"EOSE", subID})
			return
		} else {
			log.Req().Info("Subscription updated with new filters",
				"sub_id", subID,
				"old_filter_count", len(existingFilters),
				"new_filter_count", len(filters))
		}
	}

	// At the per-client cap, a NEW sub evicts the oldest one (a replacing
	// REQ doesn't grow the count). NIP-01: a relay ending a subscription
	// must say so with CLOSED, or the client keeps waiting on a dead sub.
	if _, replacing := subscriptions[subID]; !replacing {
		maxSubs := cfg.Server.MaxSubscriptionsPerClient
		for maxSubs > 0 && client.SubscriptionCount() >= maxSubs {
			oldest, ok := client.OldestSubscription()
			if !ok {
				break
			}
			client.DeleteSubscription(oldest)
			response.SendClosed(client, oldest,
				fmt.Sprintf("error: too many subscriptions (max %d), closed the oldest", maxSubs))
			log.Req().Info("Dropped oldest subscription",
				"old_sub_id", oldest,
				"new_sub_id", subID,
				"max", maxSubs)
		}
	}

	// Add/update subscription - stays active after EOSE
	client.SetSubscription(subID, filters)
	log.Req().Info("Subscription created/updated",
		"sub_id", subID,
		"filter_count", len(filters),
		"total_subscriptions", client.SubscriptionCount())

	// Advisory only (sent after every rejection path): the query still runs.
	sendPrefixMatchNotice(client, filters)

	// Query database for historical events
	db := nostrdb.GetDB()
	if db == nil {
		log.Req().Error("Database not available", "sub_id", subID)
		response.SendClosed(client, subID, "error: database not available")
		return
	}

	// Determine effective limit from config
	effectiveLimit := 1000
	if cfg := config.GetConfig(); cfg != nil && cfg.Server.ImplicitReqLimit > 0 {
		effectiveLimit = cfg.Server.ImplicitReqLimit
	}

	// Split filters into search vs. non-search. NIP-50 search filters
	// hit nostrdb's fulltext index via TextSearch; the rest go through
	// the standard Query path. effectiveLimit is NIP-11's max_limit, a
	// clamp on each filter's limit (#124): every filter gets its own top
	// N, so a REQ returns at most max_filters_per_req times it. The reply
	// is the union, each event once.
	var nonSearch []nostr.Filter
	var searchFilters []nostr.Filter
	for _, f := range filters {
		if f.Search != "" {
			searchFilters = append(searchFilters, f)
		} else {
			nonSearch = append(nonSearch, f)
		}
	}

	// NIP-40: expired events are never served, even if the sweeper hasn't
	// reached them yet. NIP-17 DM privacy (#73): a gift wrap goes only to
	// the AUTHed p-tagged recipient, however the filter was shaped.
	nowUnix := time.Now().Unix()
	authedPubkey := GetAuthedPubkey(client)
	delivered := 0
	skippedExpired := 0
	skippedProtected := 0
	aborted := false

	// Search results are sent after the rest, minus what was already sent.
	var seen map[string]struct{}
	if len(searchFilters) > 0 {
		seen = make(map[string]struct{})
	}

	// Stored events stream out a page at a time, each sent as nostrdb
	// serializes it, with no decode into Go and back (#115). Sends block
	// until the client's writer takes the frame (see SendMessageBlocking:
	// without backpressure a large REQ overruns the per-client buffer and
	// trips the slow-consumer guard), and no read transaction is held
	// while they wait.
	if len(nonSearch) > 0 {
		prefix := eventFramePrefix(subID)
		visit := func(n nostrdb.Note, dst []byte) ([]byte, bool) {
			if ts, ok := n.Expiration(); ok && ts <= nowUnix {
				skippedExpired++
				return dst, false
			}
			if config.IsDMProtectedKind(n.Kind()) &&
				(authedPubkey == "" || !n.HasTag("p", authedPubkey)) {
				skippedProtected++
				return dst, false
			}
			if seen != nil {
				seen[n.ID()] = struct{}{}
			}
			dst = append(dst, prefix...)
			dst, err := n.AppendJSON(dst)
			if err != nil {
				log.Req().Warn("Skipping event that can't be serialized",
					"sub_id", subID, "event_id", n.ID(), "error", err)
				return dst, false
			}
			return append(dst, ']'), true
		}
		clientGone := false
		emit := func(frame []byte) error {
			if err := client.SendRawBlocking(frame); err != nil {
				clientGone = true
				return err
			}
			return nil
		}
		sent, err := db.StreamQuery(nonSearch, effectiveLimit, visit, emit)
		delivered += sent
		if err != nil {
			if !clientGone {
				log.Req().Error("Error querying events",
					"sub_id", subID,
					"error", err)
				response.SendClosed(client, subID, "error: could not query events")
				return
			}
			aborted = true
		}
	}

	for _, sf := range searchFilters {
		if aborted {
			break
		}
		evts, err := pagedTextSearch(db, sf, effectiveLimit)
		if err != nil {
			log.Req().Error("Error executing search",
				"sub_id", subID,
				"error", err)
			response.SendClosed(client, subID, "error: could not run search")
			return
		}
		for _, evt := range evts {
			if _, dup := seen[evt.ID]; dup {
				continue
			}
			seen[evt.ID] = struct{}{}
			if validation.IsExpired(evt, nowUnix) {
				skippedExpired++
				continue
			}
			if !CanServeProtectedEvent(evt, authedPubkey) {
				skippedProtected++
				continue
			}
			if err := client.SendMessageBlocking([]interface{}{"EVENT", subID, evt}); err != nil {
				aborted = true
				break
			}
			delivered++
		}
	}

	if aborted {
		// Client gone; no EOSE. The log below records how many made it.
		log.Req().Debug("REQ fulfillment aborted: client disconnected",
			"sub_id", subID,
			"delivered", delivered)
	} else {
		_ = client.SendMessageBlocking([]interface{}{"EOSE", subID})
	}

	log.Req().Info("Subscription established",
		"sub_id", subID,
		"historical_events_sent", delivered,
		"skipped_expired", skippedExpired,
		"skipped_protected", skippedProtected,
		"status", "active")

	// NOTE: Subscription remains ACTIVE after EOSE
	// It will be closed only when:
	// 1. Client sends CLOSE message
	// 2. Client disconnects
	// 3. New REQ with same subID (replaces this one)
	// 4. Subscription limit reached (oldest removed)
}

// eventFramePrefix is the start of an EVENT message for subID, up to where
// the event's JSON goes.
func eventFramePrefix(subID string) []byte {
	var buf bytes.Buffer
	buf.WriteString(`["EVENT",`)
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // as marshalWire: clients choke on \u0026
	_ = enc.Encode(subID)    // a string always encodes
	b := bytes.TrimSuffix(buf.Bytes(), []byte{'\n'})
	return append(b, ',')
}

// parseFilters strictly parses the filter objects of a REQ or COUNT. Filters
// that are well-formed but can never match (an empty ids/authors/kinds/#tag
// list) are dropped, so the result can be empty: the REQ then just gets EOSE.
func parseFilters(raw []interface{}) ([]nostr.Filter, error) {
	// One subscription slot holds the whole list, and every live event is
	// matched against each filter in it, so the list is capped.
	if c := config.GetConfig(); c != nil && c.Server.MaxFiltersPerReq > 0 && len(raw) > c.Server.MaxFiltersPerReq {
		return nil, fmt.Errorf("too many filters (%d, max %d)", len(raw), c.Server.MaxFiltersPerReq)
	}
	filters := make([]nostr.Filter, 0, len(raw))
	for i, r := range raw {
		obj, ok := r.(map[string]interface{})
		if !ok {
			return nil, fmt.Errorf("filter %d is not an object", i)
		}
		f, matchable, err := nostr.ParseFilter(obj)
		if err != nil {
			return nil, fmt.Errorf("filter %d: %w", i, err)
		}
		if matchable {
			filters = append(filters, f)
		}
	}
	return filters, nil
}

// prefixMatchNotice is sent (once per connection) when a REQ or COUNT uses
// partial ids/authors. Prefix lookups are nonstandard — NIP-01 now wants full
// 64-char ids and most relays reject shorter ones — but grain keeps them on
// purpose (glyphbyte.dev looks events up by their leading bytes), so the
// query still runs; the NOTICE just says what the client is getting.
const prefixMatchNotice = "ids/authors shorter than 64 hex chars are matched as prefixes: " +
	"results can't be verified against a full id and may include more events than you expected"

func sendPrefixMatchNotice(client nostr.ClientInterface, filters []nostr.Filter) {
	for _, f := range filters {
		if f.HasPrefixMatch() {
			if client.NoticeOnce("prefix-match") {
				response.SendNotice(client, prefixMatchNotice)
			}
			return
		}
	}
}

// areFiltersIdentical compares two filter slices to detect duplicates
func areFiltersIdentical(filters1, filters2 []nostr.Filter) bool {
	if len(filters1) != len(filters2) {
		return false
	}

	// Simple approach: serialize both and compare hashes
	hash1 := hashFilters(filters1)
	hash2 := hashFilters(filters2)

	return hash1 == hash2
}

// pagedTextSearch runs the NIP-50 search on `f` and pages through the
// nostrdb 128-result-per-call cap until either the filter's limit (at most
// effectiveLimit) is filled, the search is exhausted, or the filter's Since bound is
// crossed. Same Until-cursor pattern as the expiration bootstrap, and
// the same caveat: a second split across pages loses its remainder.
func pagedTextSearch(db *nostrdb.NDB, f nostr.Filter, effectiveLimit int) ([]nostr.Event, error) {
	const pageSize = 128
	if f.Limit != nil && *f.Limit == 0 {
		return nil, nil // NIP-01: live events only
	}
	remaining := effectiveLimit
	if f.Limit != nil && *f.Limit > 0 && *f.Limit < remaining {
		remaining = *f.Limit
	}

	var acc []nostr.Event
	cursor := f.Until
	for remaining > 0 {
		page := f
		page.Until = cursor

		want := pageSize
		if remaining < want {
			want = remaining
		}
		events, err := db.TextSearch(f.Search, page, want)
		if err != nil {
			return nil, err
		}
		if len(events) == 0 {
			break
		}
		acc = append(acc, events...)
		remaining -= len(events)

		if len(events) < pageSize {
			break
		}

		// Advance cursor strictly older than the oldest result on this
		// page. nostrdb returns newest-first per the descending order
		// we set in TextSearch.
		oldestTs := events[0].CreatedAt
		for _, e := range events {
			if e.CreatedAt < oldestTs {
				oldestTs = e.CreatedAt
			}
		}
		next := time.Unix(oldestTs-1, 0)
		if f.Since != nil && next.Before(*f.Since) {
			break
		}
		cursor = &next
	}
	return acc, nil
}

// hashFilters creates a deterministic hash of filter contents
func hashFilters(filters []nostr.Filter) string {
	// Serialize filters to JSON for comparison
	data, err := json.Marshal(filters)
	if err != nil {
		return "" // If serialization fails, treat as different
	}

	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:])
}
