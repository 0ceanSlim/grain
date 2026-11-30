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
	"strings"
	"time"

	nostr "github.com/0ceanslim/grain/server/types"
	"github.com/0ceanslim/grain/server/utils/log"
)

// ProcessDeletion handles a NIP-09 kind 5 deletion and returns once the
// deletion record has committed. See QueueDeletion.
func (db *NDB) ProcessDeletion(ctx context.Context, evt nostr.Event) error {
	p, err := db.QueueDeletion(ctx, evt)
	if err != nil {
		return err
	}
	return p.Wait()
}

// QueueDeletion handles NIP-09 kind 5 deletion events. It walks the event's
// `e` and `a` tags, enforces NIP-09's same-pubkey authorization rule at each
// tag, physically removes matching events via the nostrdb writer thread
// (ndb_request_delete_note), then queues the kind-5 record itself so clients
// can still see the deletion marker per spec. The returned write resolves
// once that record has committed, and with it the deletes queued ahead of it.
//
// Tag processing is best-effort: a failure on one tag is logged and the next
// tag is still processed. The kind-5 is always ingested at the end so that a
// client querying for it still sees it, even if none of its targets existed.
func (db *NDB) QueueDeletion(ctx context.Context, evt nostr.Event) (*PendingWrite, error) {
	log.DBStore().Info("Processing deletion event",
		"event_id", evt.ID,
		"pubkey", evt.PubKey,
		"tag_count", len(evt.Tags))

	// A malformed target is refused rather than stored as if it named
	// something: the client gets "invalid:", the operator no ERROR line.
	if err := validateDeletionTargets(evt.Tags); err != nil {
		return nil, err
	}

	// Check the kind-5 itself before deleting anything it targets, so a
	// deletion nostrdb would refuse to record doesn't delete either.
	jsonStr, err := db.encodeForIngest(evt)
	if err != nil {
		return nil, err
	}

	// Hold the addresses this request deletes until it commits, so a
	// version still queued is deleted too, and one queued after this
	// isn't compared against a version that is about to go.
	var addrs []string
	for _, tag := range evt.Tags {
		if len(tag) >= 2 && tag[0] == "a" {
			addrs = append(addrs, tag[1])
		}
	}
	release := db.commits.keys.lockAll(addrs)

	for _, tag := range evt.Tags {
		if len(tag) < 2 {
			continue
		}

		switch tag[0] {
		case "e":
			// Author requested delete of a specific event by ID.
			if err := db.verifyAndDeleteByID(tag[1], evt.PubKey, evt.CreatedAt); err != nil {
				log.DBStore().Error("Failed to delete event by ID",
					"target_event_id", tag[1],
					"event_id", evt.ID,
					"error", err)
			}

		case "a":
			// Author requested delete by addressable coordinate
			// "kind:pubkey:d-tag". NIP-09 requires the coordinate's pubkey
			// to match the deleter, same as the `e` tag ownership rule.
			if err := db.verifyAndDeleteByAddr(tag[1], evt.PubKey, evt.CreatedAt); err != nil {
				log.DBStore().Error("Failed to delete addressable event",
					"coord", tag[1],
					"event_id", evt.ID,
					"error", err)
			}
		}
	}

	// Store the deletion event itself — per NIP-09 the kind-5 record stays
	// visible so clients can see the deletion marker.
	p, err := db.ingestEvent(evt, jsonStr, release)
	if err != nil {
		return nil, fmt.Errorf("failed to store deletion event: %w", err)
	}

	log.DBStore().Info("Deletion event processed", "event_id", evt.ID)
	return p, nil
}

// refuseIfDeleted refuses an event its author has already deleted. A
// deletion request stays stored, so it works as a tombstone: one naming
// the event's id in an e tag, or, when addr is set, the event's address in
// an a tag, covers the event if it is no older than the event.
//
// The refusal says blocked:, not duplicate:. The relay may never hold the
// event, and a NIP-09 deletion is a standing request from its author, so
// this is a policy refusal (#125).
func (db *NDB) refuseIfDeleted(evt nostr.Event, addr string) error {
	limit := 1
	since := time.Unix(evt.CreatedAt, 0)
	filters := []nostr.Filter{{
		Authors: []string{evt.PubKey},
		Kinds:   []int{5},
		Tags:    map[string][]string{"e": {evt.ID}},
		Since:   &since,
		Limit:   &limit,
	}}
	if addr != "" {
		filters = append(filters, nostr.Filter{
			Authors: []string{evt.PubKey},
			Kinds:   []int{5},
			Tags:    map[string][]string{"a": {addr}},
			Since:   &since,
			Limit:   &limit,
		})
	}

	found, err := db.Query(filters, 1)
	if err != nil {
		return fmt.Errorf("failed to check for a deletion request: %w", err)
	}
	if len(found) > 0 {
		log.DBStore().Info("Refusing an event its author deleted",
			"event_id", evt.ID, "deletion_id", found[0].ID)
		return fmt.Errorf("blocked: this event was deleted by its author")
	}
	return nil
}

// verifyAndDeleteByID enforces NIP-09's same-pubkey rule and physically removes
// the target event. If the target doesn't exist this is a silent no-op. If the
// target exists but was created *after* the deletion event, the delete is
// refused (NIP-09's past-only semantics — a later event at the same ID would
// have a different ID, but we apply the same rule defensively).
func (db *NDB) verifyAndDeleteByID(eventID, requesterPubKey string, deleteCreatedAt int64) error {
	// A target still queued, typically sent just before this deletion on
	// the same connection, isn't in the database yet; let it land first.
	if idBytes, err := hexToBytes32(eventID); err == nil {
		var id [32]byte
		copy(id[:], idBytes)
		db.awaitPending(id)
	}

	txn, err := db.BeginQuery()
	if err != nil {
		return err
	}

	target, err := txn.GetNoteByID(eventID)
	txn.EndQuery()
	if err != nil {
		return fmt.Errorf("error looking up event %s: %w", eventID, err)
	}

	if target == nil {
		log.DBStore().Debug("Deletion target not found", "event_id", eventID)
		return nil
	}

	// NIP-09: deletion only applies to events by the same author. Another
	// author's event is simply not deleted; that's not a failure.
	if target.PubKey != requesterPubKey {
		log.DBStore().Info("Deletion target belongs to another pubkey; ignored",
			"event_id", eventID,
			"event_pubkey", target.PubKey,
			"requester_pubkey", requesterPubKey)
		return nil
	}

	// NIP-09 is past-only: a deletion request cannot remove an event that
	// was created after the deletion event's own created_at.
	if target.CreatedAt > deleteCreatedAt {
		log.DBStore().Debug("Deletion skipped - target is newer than delete event",
			"event_id", eventID,
			"target_created_at", target.CreatedAt,
			"delete_created_at", deleteCreatedAt)
		return nil
	}

	idBytes, err := hexToBytes32(eventID)
	if err != nil {
		return fmt.Errorf("invalid target id %s: %w", eventID, err)
	}
	var id32 [32]byte
	copy(id32[:], idBytes)

	if err := db.DeleteNoteByID(id32); err != nil {
		return fmt.Errorf("ndb delete failed: %w", err)
	}

	log.DBStore().Info("Event deleted",
		"event_id", eventID, "pubkey", requesterPubKey)
	return nil
}

// verifyAndDeleteByAddr parses a NIP-09 `a` tag value of the form
// "kind:pubkey:d-tag", enforces that the coordinate's pubkey matches the
// deleter (NIP-09 same-author rule — this check was entirely missing before),
// queries nostrdb for events at that coordinate with created_at <= the
// deletion event's timestamp, and physically deletes each match.
func (db *NDB) verifyAndDeleteByAddr(coord, requesterPubKey string, deleteCreatedAt int64) error {
	parts := strings.SplitN(coord, ":", 3)
	if len(parts) != 3 {
		return fmt.Errorf("malformed a tag value %q", coord)
	}
	kindStr, coordPubkey, dTag := parts[0], parts[1], parts[2]

	kind, err := strconv.Atoi(kindStr)
	if err != nil {
		return fmt.Errorf("invalid kind in a tag %q: %w", coord, err)
	}

	// NIP-09 same-author rule for addressable deletes; another author's
	// coordinate is ignored, as for e tags.
	if coordPubkey != requesterPubKey {
		log.DBStore().Info("Addressable deletion target belongs to another pubkey; ignored",
			"coord", coord,
			"coord_pubkey", coordPubkey,
			"requester_pubkey", requesterPubKey)
		return nil
	}

	// Query the coordinate. For non-addressable kinds (replaceable 0/3/1xxxx)
	// the `d` tag is absent — drop it from the filter in that case. An
	// addressable coordinate with an empty d also covers events with no d tag.
	var matches []nostr.Event
	if isAddressable(kind) {
		matches, err = db.addressableVersions(coordPubkey, kind, dTag)
	} else {
		limit := 100
		matches, err = db.Query([]nostr.Filter{{
			Authors: []string{coordPubkey},
			Kinds:   []int{kind},
			Limit:   &limit,
		}}, limit)
	}
	if err != nil {
		return fmt.Errorf("coordinate query failed: %w", err)
	}

	deleted := 0
	for _, m := range matches {
		// Past-only: a later event at the same coordinate survives.
		if m.CreatedAt > deleteCreatedAt {
			continue
		}
		idBytes, err := hexToBytes32(m.ID)
		if err != nil {
			log.DBStore().Warn("Skipping bad id in coord match",
				"coord", coord, "id", m.ID, "error", err)
			continue
		}
		var id32 [32]byte
		copy(id32[:], idBytes)
		if err := db.DeleteNoteByID(id32); err != nil {
			log.DBStore().Error("Addressable delete failed",
				"coord", coord, "event_id", m.ID, "error", err)
			continue
		}
		deleted++
	}

	log.DBStore().Info("Addressable events deleted",
		"coord", coord,
		"deleted", deleted,
		"scanned", len(matches))
	return nil
}

// validateDeletionTargets refuses a deletion request whose e or a tag can't
// name an event: an e target must be a 64-character hex id, an a target a
// kind:pubkey:d-tag coordinate with a numeric kind and a hex pubkey.
func validateDeletionTargets(tags [][]string) error {
	for i, tag := range tags {
		if len(tag) == 0 {
			continue
		}
		switch tag[0] {
		case "e":
			if len(tag) < 2 {
				return fmt.Errorf("invalid: deletion tag %d: e tag has no event id", i)
			}
			if _, err := hexToBytes32(tag[1]); err != nil {
				return fmt.Errorf("invalid: deletion tag %d: e target %q is not a 64-character hex event id", i, tag[1])
			}
		case "a":
			if len(tag) < 2 {
				return fmt.Errorf("invalid: deletion tag %d: a tag has no coordinate", i)
			}
			parts := strings.SplitN(tag[1], ":", 3)
			if len(parts) != 3 {
				return fmt.Errorf("invalid: deletion tag %d: a target %q is not kind:pubkey:d-tag", i, tag[1])
			}
			if k, err := strconv.Atoi(parts[0]); err != nil || k < 0 || k > 65535 {
				return fmt.Errorf("invalid: deletion tag %d: a target %q has no valid kind", i, tag[1])
			}
			if _, err := hexToBytes32(parts[1]); err != nil {
				return fmt.Errorf("invalid: deletion tag %d: a target %q has no valid pubkey", i, tag[1])
			}
		}
	}
	return nil
}
