package nostrdb

/*
#include "nostrdb.h"
#include <stdlib.h>
*/
import "C"
import (
	"context"
	"fmt"
	"strconv"

	nostr "github.com/0ceanslim/grain/server/types"
	"github.com/0ceanslim/grain/server/utils/log"
)

// StoreEvent stores a Nostr event and returns once it has committed.
// See QueueEvent.
func (db *NDB) StoreEvent(ctx context.Context, evt nostr.Event) error {
	p, err := db.QueueEvent(ctx, evt)
	if err != nil {
		return err
	}
	return p.Wait()
}

// QueueEvent hands a Nostr event to nostrdb and returns the pending write;
// the event isn't stored, or visible to queries, until its Wait returns
// nil. nostrdb handles parsing and indexing. For replaceable and
// addressable events we enforce the NIP-01 replacement rules ourselves,
// since nostrdb does not.
func (db *NDB) QueueEvent(ctx context.Context, evt nostr.Event) (*PendingWrite, error) {
	category := determineEventCategory(evt.Kind)

	log.DBStore().Debug("Processing event for storage",
		"event_id", evt.ID,
		"kind", evt.Kind,
		"category", category,
		"pubkey", evt.PubKey)

	// Encode and check first. This is the event's signature check, and an
	// event that isn't stored is still handed to live subscribers. It also
	// comes before the supersede deletes below: if nostrdb then refused
	// the new version, the author would be left with neither.
	jsonStr, err := db.encodeForIngest(evt)
	if err != nil {
		return nil, err
	}

	switch {
	case evt.Kind == 2:
		// Deprecated event kind
		log.DBStore().Debug("Ignoring deprecated event kind 2", "event_id", evt.ID)
		return nil, nil

	case evt.Kind >= 20000 && evt.Kind < 30000:
		// Ephemeral events are not stored
		log.DBStore().Info("Ephemeral event received and ignored",
			"event_id", evt.ID, "kind", evt.Kind)
		return nil, nil
	}

	switch {
	case isReplaceable(evt.Kind):
		return db.storeReplaceable(ctx, evt, jsonStr)

	case isAddressable(evt.Kind):
		return db.storeAddressable(ctx, evt, jsonStr)

	default:
		// Regular events and unknown kinds: just ingest
		if err := db.refuseIfDeleted(evt, ""); err != nil {
			return nil, err
		}
		return db.ingestEvent(evt, jsonStr, nil)
	}
}

// ingestEvent feeds an event into nostrdb for storage and tracks it until
// it commits. jsonStr must come from encodeForIngest. release, if not nil,
// runs once the write resolves, or at once if it can't be queued.
func (db *NDB) ingestEvent(evt nostr.Event, jsonStr string, release func()) (*PendingWrite, error) {
	idBytes, err := hexToBytes32(evt.ID)
	if err != nil {
		if release != nil {
			release()
		}
		return nil, fmt.Errorf("invalid: event id: %w", err)
	}
	var id [32]byte
	copy(id[:], idBytes)

	// Track before queueing, so a deletion that follows on the same
	// connection finds this write and waits for it.
	p := db.track(id, release)

	// Wrap in ["EVENT", <event>] format that ndb_process_event expects
	wrapped := `["EVENT","` + evt.ID[:8] + `",` + jsonStr + `]`
	if err := db.ProcessEvent(wrapped); err != nil {
		err = fmt.Errorf("failed to ingest event kind %d: %w", evt.Kind, err)
		db.untrack(p, err)
		return nil, err
	}

	// NIP-40: register a future expiration with the in-memory tracker.
	// No-op if the event has no expiration tag or the tracker isn't set.
	db.trackIfExpiring(evt)
	db.noteArrival(evt)

	log.DBStore().Info("Event queued",
		"event_id", evt.ID, "kind", evt.Kind, "pubkey", evt.PubKey)
	return p, nil
}

// addrOf is the NIP-01 address of a replaceable (d = "") or addressable
// event, in the kind:pubkey:d form an a tag uses.
func addrOf(kind int, pubkey, d string) string {
	return strconv.Itoa(kind) + ":" + pubkey + ":" + d
}

// storeReplaceable handles NIP-01 replaceable events (kinds 0, 3, 10000-19999).
// Only the most recent event per (pubkey, kind) is kept.
//
// The address stays locked from this check until the write commits, so a
// second version sent before the first has landed is compared against it.
// A second copy of the stored event is already done. Replacing it with
// itself would lose it: the delete is queued, so nostrdb drops the new copy
// as one it still has, then deletes the old one.
func (db *NDB) storeReplaceable(ctx context.Context, evt nostr.Event, jsonStr string) (*PendingWrite, error) {
	release := db.commits.keys.lock(addrOf(evt.Kind, evt.PubKey, ""))

	if err := db.refuseIfDeleted(evt, addrOf(evt.Kind, evt.PubKey, "")); err != nil {
		release()
		return nil, err
	}

	txn, err := db.BeginQuery()
	if err != nil {
		release()
		return nil, fmt.Errorf("failed to begin query for replaceable check: %w", err)
	}

	// Look for existing event with same pubkey and kind
	limit := 1
	filters := []nostr.Filter{{
		Authors: []string{evt.PubKey},
		Kinds:   []int{evt.Kind},
		Limit:   &limit,
	}}

	existing, err := txn.Query(filters, 1)
	txn.EndQuery()

	if err != nil {
		release()
		return nil, fmt.Errorf("failed to query existing replaceable event: %w", err)
	}

	if len(existing) > 0 {
		old := existing[0]
		if old.ID == evt.ID {
			release()
			return nil, nil
		}
		// Reject if existing is newer, or same timestamp with lower ID (NIP-01 tiebreak)
		if old.CreatedAt > evt.CreatedAt || (old.CreatedAt == evt.CreatedAt && old.ID < evt.ID) {
			log.DBStore().Info("Rejecting replaceable event - newer version exists",
				"event_id", evt.ID, "existing_id", old.ID, "kind", evt.Kind)
			release()
			// duplicate:, not blocked: nothing is wrong with the event, the
			// relay already holds a newer version (#125).
			return nil, fmt.Errorf("duplicate: a newer version of this kind %d event is stored", evt.Kind)
		}
		// New event wins — physically remove the superseded version so
		// queries with limits, until-cursors, or history walks don't see
		// stale kinds. Delete BEFORE ingest so a power loss mid-op leaves
		// the old version in place (worst case) rather than neither.
		if err := db.deleteByHexID(old.ID); err != nil {
			log.DBStore().Warn("Failed to remove superseded replaceable",
				"old_id", old.ID, "new_id", evt.ID, "kind", evt.Kind, "error", err)
		}
	}

	return db.ingestEvent(evt, jsonStr, release)
}

// storeAddressable handles NIP-01 parameterized replaceable events (kinds 30000-39999).
// Only the most recent event per (pubkey, kind, d-tag) is kept.
// The address stays locked until the write commits, as in storeReplaceable.
func (db *NDB) storeAddressable(ctx context.Context, evt nostr.Event, jsonStr string) (*PendingWrite, error) {
	dTag := addressableD(evt.Tags)
	release := db.commits.keys.lock(addrOf(evt.Kind, evt.PubKey, dTag))

	if err := db.refuseIfDeleted(evt, addrOf(evt.Kind, evt.PubKey, dTag)); err != nil {
		release()
		return nil, err
	}

	// Newest first, so existing[0] is the version to compare against.
	existing, err := db.addressableVersions(evt.PubKey, evt.Kind, dTag)
	if err != nil {
		release()
		return nil, fmt.Errorf("failed to query existing addressable event: %w", err)
	}

	if len(existing) > 0 {
		old := existing[0]
		if old.ID == evt.ID {
			release()
			return nil, nil
		}
		if old.CreatedAt > evt.CreatedAt || (old.CreatedAt == evt.CreatedAt && old.ID < evt.ID) {
			log.DBStore().Info("Rejecting addressable event - newer version exists",
				"event_id", evt.ID, "existing_id", old.ID,
				"kind", evt.Kind, "d_tag", dTag)
			release()
			return nil, fmt.Errorf("duplicate: a newer version of this kind %d event with d-tag %q is stored", evt.Kind, dTag)
		}
		// Physically remove the superseded addressable version — see the
		// comment in storeReplaceable for the ordering rationale.
		if err := db.deleteByHexID(old.ID); err != nil {
			log.DBStore().Warn("Failed to remove superseded addressable",
				"old_id", old.ID, "new_id", evt.ID,
				"kind", evt.Kind, "d_tag", dTag, "error", err)
		}
	}

	return db.ingestEvent(evt, jsonStr, release)
}

// deleteByHexID is a small helper used by the supersede paths: decode the
// hex id, dispatch to DeleteNoteByID.
func (db *NDB) deleteByHexID(hexID string) error {
	idBytes, err := hexToBytes32(hexID)
	if err != nil {
		return fmt.Errorf("invalid hex id: %w", err)
	}
	var id32 [32]byte
	copy(id32[:], idBytes)
	return db.DeleteNoteByID(id32)
}

// isReplaceable returns true for NIP-01 replaceable event kinds.
func isReplaceable(kind int) bool {
	return kind == 0 || kind == 3 || (kind >= 10000 && kind < 20000)
}

// isAddressable returns true for NIP-01 parameterized replaceable event kinds.
func isAddressable(kind int) bool {
	return kind >= 30000 && kind < 40000
}

// determineEventCategory returns a human-readable category for a kind.
func determineEventCategory(kind int) string {
	switch {
	case kind == 0 || kind == 3 || (kind >= 10000 && kind < 20000):
		return "replaceable"
	case kind >= 20000 && kind < 30000:
		return "ephemeral"
	case kind >= 30000 && kind < 40000:
		return "addressable"
	case kind == 5:
		return "deletion"
	default:
		return "regular"
	}
}

// addressableScanLimit bounds the scan for an empty d value: the newest
// events of one author and kind. Far more than any author keeps at one kind.
const addressableScanLimit = 500

// addressableD returns an addressable event's d value: the first d tag's
// value, or "" when there is none. NIP-01 treats a missing or empty d tag
// as the empty string, so those are one address.
func addressableD(tags [][]string) string {
	for _, tag := range tags {
		if len(tag) >= 1 && tag[0] == "d" {
			if len(tag) >= 2 {
				return tag[1]
			}
			return ""
		}
	}
	return ""
}

// addressableVersions returns the stored events at (pubkey, kind, d),
// newest first. A #d filter can't match an event with no d tag, so the
// empty d is found by scanning the author's events of that kind.
func (db *NDB) addressableVersions(pubkey string, kind int, d string) ([]nostr.Event, error) {
	filter := nostr.Filter{
		Authors: []string{pubkey},
		Kinds:   []int{kind},
	}
	limit := addressableScanLimit
	if d != "" {
		filter.Tags = map[string][]string{"d": {d}}
	}
	filter.Limit = &limit

	events, err := db.Query([]nostr.Filter{filter}, limit)
	if err != nil {
		return nil, err
	}
	if d != "" {
		return events, nil
	}
	var out []nostr.Event
	for _, e := range events {
		if addressableD(e.Tags) == "" {
			out = append(out, e)
		}
	}
	return out, nil
}
