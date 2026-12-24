package nostrdb

/*
#include "nostrdb.h"
#include <stdlib.h>
*/
import "C"
import (
	"context"
	"errors"
	"time"

	cfgType "github.com/0ceanslim/grain/config/types"
	"github.com/0ceanslim/grain/server/metrics"
	nostr "github.com/0ceanslim/grain/server/types"
	"github.com/0ceanslim/grain/server/utils/log"
)

// Purge tuning. These bound each run so a large backlog drains over several
// passes instead of one marathon (or, as in the RC, never): the old
// implementation issued a single {until, limit} query, which nostrdb answers in
// storage order — so it re-scanned the same head every run and never reached the
// backlog behind it.
const (
	// purgeRunBudget caps deletes per run so the DB trends to steady state
	// rather than accumulating a full retention window of backlog each pass.
	purgeRunBudget = 100000
	// purgePageSize is the per-kind page walked through the kind index.
	purgePageSize = 500
	// maxEventKind is the largest kind NIP-01 allows.
	maxEventKind = 65535
	// purgeQueueWait and purgeQueueTries bound the wait for the writer to
	// catch up, 30s in all.
	purgeQueueWait  = 10 * time.Millisecond
	purgeQueueTries = 3000
)

var errWriterQueueFull = errors.New("writer queue full")

// deleteWhenRoom queues one delete, waiting for room when the writer's queue is
// full instead of giving up on the event. For background work only.
func (db *NDB) deleteWhenRoom(id [32]byte) error {
	for try := 0; ; try++ {
		err := db.DeleteNoteByID(id)
		if !errors.Is(err, errWriterQueueFull) || try == purgeQueueTries {
			return err
		}
		time.Sleep(purgeQueueWait)
	}
}

// PurgeOldEvents removes events older than the configured retention window.
// An event's age runs from its created_at or, under the received retention
// clock, from when it arrived if it arrived late (see TrackArrivals), so an
// event received already old still gets the whole window.
//
// Whitelisted pubkeys (configured members) are excluded when ExcludeWhitelisted
// is set — the "non-member cleanup" knob that keeps member content forever while
// aging out drive-by events.
//
// It pages per kind through nostrdb's kind index, which is ordered by
// created_at, so it actually drains the backlog rather than re-scanning the same
// storage-order head each run. Deletes are capped at purgeRunBudget per run.
func (db *NDB) PurgeOldEvents(cfg *cfgType.EventPurgeConfig, whitelistedPubkeys []string) int {
	if !cfg.Enabled {
		log.DBPurge().Debug("Event purging is disabled")
		return 0
	}

	started := time.Now()
	cutoff := started.Unix() - int64(cfg.KeepIntervalHours*3600)
	log.DBPurge().Info("Starting event purge",
		"keep_hours", cfg.KeepIntervalHours,
		"retention_clock", cfg.RetentionClock,
		"cutoff_time", time.Unix(cutoff, 0).Format(time.RFC3339))

	whitelistSet := make(map[string]bool, len(whitelistedPubkeys))
	for _, pk := range whitelistedPubkeys {
		whitelistSet[pk] = true
	}
	keepKinds := make(map[int]bool, len(cfg.KeepKinds))
	for _, k := range cfg.KeepKinds {
		keepKinds[k] = true
	}

	// A late arrival stays until its arrival is past the cutoff as well.
	ledger := db.arrivals.Load()
	var arrivedAfterCutoff func(id string) bool
	if ledger != nil && cfg.AgesFromReceipt() {
		arrivedAfterCutoff = func(id string) bool {
			t, ok := ledger.ArrivedAt(id)
			return ok && t > cutoff
		}
	}

	// Which kinds to walk: the explicit list in kind mode, else every kind
	// that has an event at or before the cutoff.
	var kinds []int
	if cfg.PurgeByKindEnabled && len(cfg.KindsToPurge) > 0 {
		kinds = cfg.KindsToPurge
	} else {
		kinds = db.kindsWithEventsBefore(cutoff)
	}

	deleted, failed, keptKinds, catKinds, keptLate := 0, 0, 0, 0, 0
	for _, k := range kinds {
		if deleted >= purgeRunBudget {
			break
		}
		if keepKinds[k] {
			keptKinds++
			continue
		}
		// The purge_by_category gate applies in both modes: when the map is
		// configured, a kind's category must be explicitly enabled. Checked once
		// per kind since every event of a kind shares its category.
		if len(cfg.PurgeByCategory) > 0 && !categoryPermitsPurge(k, cfg.PurgeByCategory) {
			catKinds++
			continue
		}
		d, f, l := db.purgeKind(k, cutoff, whitelistSet, cfg.ExcludeWhitelisted, arrivedAfterCutoff, purgeRunBudget-deleted)
		deleted += d
		failed += f
		keptLate += l
	}

	// Arrivals at or before the cutoff no longer keep anything; forget them
	// in either clock mode so the ledger stays one keep window long.
	expired := 0
	if ledger != nil {
		n, err := ledger.Prune(cutoff)
		if err != nil {
			log.DBPurge().Warn("Failed to rewrite late-arrival ledger", "error", err)
		}
		expired = n
	}

	log.DBPurge().Info("Purge completed",
		"deleted", deleted,
		"failed", failed,
		"kinds_considered", len(kinds),
		"kinds_skipped_keeplist", keptKinds,
		"kinds_skipped_category", catKinds,
		"kept_late_arrivals", keptLate,
		"arrivals_expired", expired,
		"budget_hit", deleted >= purgeRunBudget,
		"duration_ms", time.Since(started).Milliseconds())
	metrics.Purged(deleted)

	return deleted
}

// kindsWithEventsBefore returns every kind with at least one stored event at
// or before cutoff, by probing each kind number through the kind index with a
// limit-1 query. It replaces a newest-50000 sample, which never saw a kind
// whose events were all older than the sample, so those were never purged.
// Ephemeral kinds and kind 2 are never stored and are skipped.
func (db *NDB) kindsWithEventsBefore(cutoff int64) []int {
	txn, err := db.BeginQuery()
	if err != nil {
		log.DBPurge().Error("Failed to begin query for purge kind scan", "error", err)
		return nil
	}
	defer txn.EndQuery()

	until := time.Unix(cutoff, 0)
	one := 1
	var kinds []int
	for k := 0; k <= maxEventKind; k++ {
		if k == 2 || (k >= 20000 && k < 30000) {
			continue
		}
		events, err := txn.Query([]nostr.Filter{{
			Kinds: []int{k},
			Until: &until,
			Limit: &one,
		}}, 1)
		if err != nil {
			log.DBPurge().Warn("Purge kind scan query failed", "kind", k, "error", err)
			continue
		}
		if len(events) > 0 {
			kinds = append(kinds, k)
		}
	}
	return kinds
}

// purgeKind walks one kind's index from cutoff backwards, deleting events
// until the kind is drained or the budget is spent. It skips whitelisted
// authors when excludeWhitelisted is set, and events keepLate reports as
// arrived after the cutoff (nil under the created_at clock). Paging is
// created_at-ordered (the kind index), so it reaches the whole backlog.
// Deletes commit on the writer thread, so a page can show events already
// queued for deletion; asked keeps those from being counted again.
// Returns (deleted, failed, kept as late arrivals).
func (db *NDB) purgeKind(kind int, cutoff int64, whitelistSet map[string]bool, excludeWhitelisted bool, keepLate func(id string) bool, budget int) (int, int, int) {
	if budget <= 0 {
		return 0, 0, 0
	}
	deleted, failed := 0, 0
	keptLate := make(map[string]struct{}) // by id: a window can be re-queried
	asked := make(map[string]struct{})
	until, waits := cutoff, 0

	for deleted < budget {
		lim := purgePageSize
		untilTime := time.Unix(until, 0)
		events, err := db.Query([]nostr.Filter{{
			Kinds: []int{kind},
			Until: &untilTime,
			Limit: &lim,
		}}, purgePageSize)
		if err != nil {
			log.DBPurge().Warn("Purge query failed for kind", "kind", kind, "error", err)
			break
		}
		if len(events) == 0 {
			break
		}

		oldest := until
		del, pending := 0, 0
		for _, evt := range events {
			if evt.CreatedAt < oldest {
				oldest = evt.CreatedAt
			}
			if excludeWhitelisted && whitelistSet[evt.PubKey] {
				continue
			}
			if keepLate != nil && keepLate(evt.ID) {
				keptLate[evt.ID] = struct{}{}
				continue
			}
			if _, ok := asked[evt.ID]; ok {
				pending++
				continue
			}
			idBytes, err := hexToBytes32(evt.ID)
			if err != nil {
				failed++
				continue
			}
			var id32 [32]byte
			copy(id32[:], idBytes)
			if err := db.deleteWhenRoom(id32); err != nil {
				// The writer is stuck or the database closed: stop here.
				log.DBPurge().Warn("Purge delete refused", "kind", kind, "error", err)
				return deleted, failed + 1, len(keptLate)
			}
			asked[evt.ID] = struct{}{}
			deleted++
			del++
			if deleted >= budget {
				break
			}
		}

		// Advance the cursor. When we deleted from this window, re-query at the
		// same oldest (inclusive) so same-second remainders are still reached;
		// this terminates because each such pass queues at least one new event.
		// A full page of one second that is only waiting on the writer may hide
		// more behind it, so give the writer time. Otherwise (a boundary of only
		// kept events), step strictly past it.
		switch {
		case del > 0:
			until, waits = oldest, 0
		case pending > 0 && len(events) == purgePageSize && oldest == until && waits < purgeQueueTries:
			waits++
			time.Sleep(purgeQueueWait)
		default:
			until, waits = oldest-1, 0
		}
	}
	return deleted, failed, len(keptLate)
}

// ScheduleEventPurging runs periodic event purging at the configured interval.
// It returns when ctx is cancelled so the loop doesn't outlive the server
// instance (and its now-closed DB handle) on a config-reload restart (#93).
//
// getWhitelistedPubkeys returns an error while the whitelist is incomplete.
// With exclude_whitelisted on, a purge then would delete the history of
// whoever is missing from it, so that run is skipped.
func (db *NDB) ScheduleEventPurging(ctx context.Context, cfg *cfgType.ServerConfig, getWhitelistedPubkeys func() ([]string, error)) {
	if !cfg.EventPurge.Enabled {
		log.DBPurge().Info("Event purging is disabled in configuration")
		return
	}

	purgeInterval := time.Duration(cfg.EventPurge.PurgeIntervalMinutes) * time.Minute
	if purgeInterval <= 0 {
		// Load and admin writes reject this; a ticker of 0 would panic.
		purgeInterval = 240 * time.Minute
	}
	log.DBPurge().Info("Starting scheduled event purging",
		"interval_minutes", cfg.EventPurge.PurgeIntervalMinutes,
		"keep_hours", cfg.EventPurge.KeepIntervalHours)

	ticker := time.NewTicker(purgeInterval)
	defer ticker.Stop()

	purge := func() int {
		whitelisted, err := getWhitelistedPubkeys()
		if err != nil && cfg.EventPurge.ExcludeWhitelisted {
			log.DBPurge().Warn("Skipping purge until the whitelist is complete", "reason", err)
			return 0
		}
		return db.PurgeOldEvents(&cfg.EventPurge, whitelisted)
	}

	// Run initial purge if not disabled
	if !cfg.EventPurge.DisableAtStartup {
		log.DBPurge().Info("Running initial purge at startup")
		purge()
	}

	for {
		select {
		case <-ctx.Done():
			log.DBPurge().Info("Event purging stopping")
			return
		case <-ticker.C:
			log.DBPurge().Info("Running scheduled purge")
			purged := purge()
			log.DBPurge().Info("Scheduled purging completed", "purged", purged)
		}
	}
}

// purgeCategoryForKind returns the v0.4-compatible category name used by
// the `purge_by_category` config map. Names match the v0.4 MongoDB-era
// server/utils/determineEventCategory.go exactly so pre-existing operator
// configs keep working unchanged.
func purgeCategoryForKind(kind int) string {
	switch {
	case kind == 0, kind == 3, kind >= 10000 && kind < 20000:
		return "replaceable"
	case kind == 1, kind >= 4 && kind < 45, kind >= 1000 && kind < 10000:
		return "regular"
	case kind == 2:
		return "deprecated"
	case kind >= 20000 && kind < 30000:
		return "ephemeral"
	case kind >= 30000 && kind < 40000:
		return "parameterized_replaceable"
	default:
		return "unknown"
	}
}

// categoryPermitsPurge looks an event up in the configured
// purge_by_category map and returns true when the event's category is
// explicitly enabled. Accepts "addressable" as a v0.5 alias for
// "parameterized_replaceable" so configs using either name work.
func categoryPermitsPurge(kind int, m map[string]bool) bool {
	cat := purgeCategoryForKind(kind)
	if v, ok := m[cat]; ok {
		return v
	}
	// Alias: accept "addressable" <-> "parameterized_replaceable".
	if cat == "parameterized_replaceable" {
		if v, ok := m["addressable"]; ok {
			return v
		}
	}
	if cat == "addressable" {
		if v, ok := m["parameterized_replaceable"]; ok {
			return v
		}
	}
	return false
}
