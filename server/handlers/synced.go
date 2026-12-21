package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/0ceanslim/grain/config"
	"github.com/0ceanslim/grain/server/db/nostrdb"
	nostr "github.com/0ceanslim/grain/server/types"
	"github.com/0ceanslim/grain/server/validation"
)

// ErrSyncedDuplicate is returned by StoreSynced for an event already stored.
var ErrSyncedDuplicate = errors.New("duplicate")

// StoreSynced stores an event that user sync fetched from another relay. It
// runs the same checks as an EVENT from a client except the ones tied to a
// connection: AUTH, NIP-70 and the per-client rate limiter. The signature
// is checked in nostrdb when the event is queued. It waits for the commit,
// then hands the event to live subscribers. Synced events aren't forwarded
// to backup relays: they came from the author's own relays.
func StoreSynced(ctx context.Context, evt nostr.Event) error {
	cfg := config.GetConfig()
	if cfg == nil {
		return errors.New("no config")
	}
	if !validation.ValidateEventTimestamp(evt, cfg) {
		return errors.New("invalid: created_at out of range")
	}
	if validation.IsExpired(evt, time.Now().Unix()) {
		return errors.New("invalid: expired")
	}
	if !validation.CheckEventID(evt) {
		return errors.New("invalid: id does not match content")
	}
	for _, tag := range evt.Tags {
		if len(tag) == 0 {
			return errors.New("invalid: empty tag")
		}
	}
	if r := validation.CheckBlacklistAndWhitelistCached(evt); !r.Valid {
		return errors.New(r.Message)
	}
	raw, err := json.Marshal(evt)
	if err != nil {
		return err
	}
	if r := validation.CheckSizeLimits(evt, len(raw)); !r.Valid {
		return errors.New(r.Message)
	}

	db := nostrdb.GetDB()
	if db == nil {
		return errors.New("database not available")
	}
	dup, err := db.CheckDuplicateEvent(evt)
	if err != nil {
		return err
	}
	if dup {
		return ErrSyncedDuplicate
	}
	if evt.Kind != 5 && db.MapUsageFraction() >= nostrdb.MapUsageRejectFraction {
		return errors.New("relay storage is full")
	}

	var pending *nostrdb.PendingWrite
	if evt.Kind == 5 {
		pending, err = db.QueueDeletion(ctx, evt)
	} else {
		pending, err = db.QueueEvent(ctx, evt)
	}
	if err != nil {
		return err
	}
	if err := pending.Wait(); err != nil {
		return err
	}
	if OnEventStored != nil {
		OnEventStored(evt)
	}
	return nil
}
