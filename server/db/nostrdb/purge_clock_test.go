package nostrdb

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	cfgType "github.com/0ceanslim/grain/config/types"
	"github.com/0ceanslim/grain/server/db/arrivals"
	nostr "github.com/0ceanslim/grain/server/types"
)

func purgeCfg(clock string) *cfgType.EventPurgeConfig {
	return &cfgType.EventPurgeConfig{
		Enabled:           true,
		KeepIntervalHours: 1,
		RetentionClock:    clock,
	}
}

// An event received 5h after it was written is past a 3h late-arrival
// threshold, so the received clock ages it from now and a 1h keep window
// keeps it. One received 2h late is under the threshold and is aged from
// created_at. Switching to the created_at clock purges the late one too.
func TestPurge_RetentionClock(t *testing.T) {
	db := openTempDB(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ledgerPath := filepath.Join(t.TempDir(), "arrivals.log")
	if err := db.TrackArrivals(ctx, ledgerPath, 3*time.Hour); err != nil {
		t.Fatal(err)
	}

	priv, pub := newTestKey(t)
	now := time.Now().Unix()
	late := signEvent(t, priv, pub, 1, "late arrival", nil, now-5*3600)
	prompt := signEvent(t, priv, pub, 1, "under the threshold", nil, now-2*3600)
	if err := db.StoreEvent(ctx, late); err != nil {
		t.Fatal(err)
	}
	if err := db.StoreEvent(ctx, prompt); err != nil {
		t.Fatal(err)
	}
	waitForIngest(t, db, late.ID, true)
	waitForIngest(t, db, prompt.ID, true)

	if _, ok := db.arrivals.Load().ArrivedAt(late.ID); !ok {
		t.Fatal("late arrival was not recorded")
	}
	if _, ok := db.arrivals.Load().ArrivedAt(prompt.ID); ok {
		t.Fatal("arrival under the threshold was recorded")
	}

	db.PurgeOldEvents(purgeCfg(cfgType.RetentionClockReceived), nil)
	waitForIngest(t, db, prompt.ID, false)
	time.Sleep(200 * time.Millisecond)
	waitForIngest(t, db, late.ID, true)

	db.PurgeOldEvents(purgeCfg(cfgType.RetentionClockCreatedAt), nil)
	waitForIngest(t, db, late.ID, false)

	// The entry still protects (it arrived after the cutoff), and Close
	// saves it.
	db.Close()
	saved, err := arrivals.Open(ledgerPath)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := saved.ArrivedAt(late.ID); !ok {
		t.Fatal("ledger entry was not saved on Close")
	}
}

// The kind scan must find a kind whose events are all old. The newest-N
// sample it replaces could not.
func TestKindsWithEventsBefore(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	priv, pub := newTestKey(t)
	now := time.Now().Unix()

	old := signEvent(t, priv, pub, 7777, "old", nil, now-3*3600)
	fresh := signEvent(t, priv, pub, 8888, "fresh", nil, now)
	if err := db.StoreEvent(ctx, old); err != nil {
		t.Fatal(err)
	}
	if err := db.StoreEvent(ctx, fresh); err != nil {
		t.Fatal(err)
	}
	waitForIngest(t, db, old.ID, true)
	waitForIngest(t, db, fresh.ID, true)

	started := time.Now()
	kinds := db.kindsWithEventsBefore(now - 3600)
	t.Logf("kind scan took %v", time.Since(started))
	if !slices.Contains(kinds, 7777) {
		t.Errorf("kinds %v missing 7777, which only has an old event", kinds)
	}
	if slices.Contains(kinds, 8888) {
		t.Errorf("kinds %v include 8888, which has no event before the cutoff", kinds)
	}
}

// Deletes are queued, so a page read again before they commit still shows
// them. The purge must count each event once, and reach every one, also when
// more than a page share a second.
func TestPurge_CountsEachEventOnce(t *testing.T) {
	db := openTempDB(t)
	ctx := context.Background()
	priv, pub := newTestKey(t)
	memberPriv, member := newTestKey(t)
	now := time.Now().Unix()

	const total, sameSecond = 1500, 700
	for i := 0; i < total; i++ {
		at := now - 5*3600 - int64(i)
		if i < sameSecond {
			at = now - 5*3600
		}
		evt := signEvent(t, priv, pub, 1, strconv.Itoa(i), nil, at)
		if _, err := db.QueueEvent(ctx, evt); err != nil {
			t.Fatal(err)
		}
	}
	kept := signEvent(t, memberPriv, member, 1, "member", nil, now-6*3600)
	if err := db.StoreEvent(ctx, kept); err != nil {
		t.Fatal(err)
	}
	waitForIngest(t, db, kept.ID, true)
	count := func() int {
		n, _, err := db.CountFiltered([]nostr.Filter{{Authors: []string{pub}}})
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	waitForCount := func(want int) {
		t.Helper()
		deadline := time.Now().Add(20 * time.Second)
		for count() != want {
			if time.Now().After(deadline) {
				t.Fatalf("%d events stored, want %d", count(), want)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
	waitForCount(total)

	cfg := purgeCfg(cfgType.RetentionClockCreatedAt)
	cfg.ExcludeWhitelisted = true
	if n := db.PurgeOldEvents(cfg, []string{member}); n != total {
		t.Errorf("purge reported %d deleted, want %d", n, total)
	}
	waitForCount(0)
	waitForIngest(t, db, kept.ID, true)
}

// While the whitelist is incomplete a purge can't tell members from
// strangers, so it must not run.
func TestSchedulePurge_SkipsIncompleteWhitelist(t *testing.T) {
	db := openTempDB(t)
	priv, member := newTestKey(t)
	old := signEvent(t, priv, member, 1, "member", nil, time.Now().Unix()-5*3600)
	if err := db.StoreEvent(context.Background(), old); err != nil {
		t.Fatal(err)
	}
	waitForIngest(t, db, old.ID, true)

	// run does the purge at startup and returns once the schedule has ended.
	run := func(exclude bool, whitelist func() ([]string, error)) {
		cfg := &cfgType.ServerConfig{EventPurge: *purgeCfg(cfgType.RetentionClockCreatedAt)}
		cfg.EventPurge.ExcludeWhitelisted = exclude
		cfg.EventPurge.PurgeIntervalMinutes = 60
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		db.ScheduleEventPurging(ctx, cfg, whitelist)
	}
	incomplete := func() ([]string, error) { return nil, errors.New("no member list yet") }

	run(true, incomplete)
	time.Sleep(200 * time.Millisecond)
	waitForIngest(t, db, old.ID, true)

	run(true, func() ([]string, error) { return []string{member}, nil })
	time.Sleep(200 * time.Millisecond)
	waitForIngest(t, db, old.ID, true)

	// Without exclude_whitelisted the whitelist doesn't matter.
	run(false, incomplete)
	waitForIngest(t, db, old.ID, false)
}
