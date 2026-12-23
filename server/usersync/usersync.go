// Package usersync pulls users' events from their outbox relays (the write
// relays in their kind 10002) with NIP-77 negentropy, so the relay holds
// their history. Relays without NIP-77 fall back to a paged REQ. See #47.
//
// Who is synced: with any pubkeys in the whitelist registry, those users.
// With an empty registry, authors who post here, gated by user_sync's
// public_users ("nip05" by default, or "anyone").
package usersync

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/rand"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/0ceanslim/grain/client/core"
	cfgType "github.com/0ceanslim/grain/config/types"
	"github.com/0ceanslim/grain/server/negentropy"
	nostr "github.com/0ceanslim/grain/server/types"
	"github.com/0ceanslim/grain/server/utils/log"
)

// Remote is the network side: the user's relays.
type Remote interface {
	// OutboxRelays returns pubkey's NIP-65 write relays.
	OutboxRelays(pubkey string) []string
	// NegOpen starts a NIP-77 session on relay.
	NegOpen(relay string, f nostr.Filter, msg string) (NegSession, error)
	// Fetch runs a REQ on relay and returns what it sends before EOSE.
	Fetch(ctx context.Context, relay string, f nostr.Filter) []*nostr.Event
	// Publish sends evt to relay.
	Publish(ctx context.Context, relay string, evt *nostr.Event) error
	// Profile returns pubkey's latest kind 0, or nil.
	Profile(ctx context.Context, pubkey string) *nostr.Event
}

// NegSession is one open NIP-77 session.
type NegSession interface {
	Replies() <-chan NegReply
	Send(msg string) error
	Close()
}

// NegReply is a NEG-MSG payload (hex) or a NEG-ERR reason.
type NegReply = core.NegReply

// Local is this relay's store.
type Local interface {
	// Items returns (created_at, id) for every stored event f matches,
	// or an error past max.
	Items(f nostr.Filter, max int) ([]negentropy.Item, error)
	// Events returns the stored events with these ids.
	Events(ids []string) []nostr.Event
	// Store validates and stores an event fetched from another relay.
	// A duplicate isn't an error worth reporting; return ErrDuplicate.
	Store(ctx context.Context, evt nostr.Event) error
}

// ErrDuplicate is what Local.Store returns for an event already stored.
var ErrDuplicate = errors.New("duplicate")

// Options carries what the syncer reads from the rest of the relay.
type Options struct {
	Config cfgType.UserSyncConfig
	// Whitelisted returns the whitelist registry (direct, npub and domain
	// pubkeys), whether or not the whitelist is enforced.
	Whitelisted func() []string
	// PurgeFloor returns the oldest created_at worth syncing for pubkey,
	// since older events are purged anyway (zero time: no floor), and
	// whether the purge keeps replaceable events, which then sync in full.
	PurgeFloor func(pubkey string) (floor time.Time, keepsReplaceable bool)
	// SelfURL is this relay's own URL, never synced against.
	SelfURL string
	// VerifyNIP05 checks a NIP-05 identifier against a pubkey.
	VerifyNIP05 func(identifier, pubkey string) (bool, error)
}

const (
	tickEvery       = time.Minute
	concurrency     = 2
	maxRelays       = 5
	maxPublicUsers  = 10000
	frameSize       = 64 << 10
	maxRounds       = 500
	replyTimeout    = 30 * time.Second
	fetchBatch      = 200
	reqPage         = 500
	nip05Recheck    = 24 * time.Hour
	retryNoRelays   = 6 * time.Hour
	fallbackOverlap = time.Hour
	pushRetries     = 4
	fetchTries      = 3
)

// Pacing; vars so tests can shrink them.
var (
	fetchRetryWait = 5 * time.Second
	pushGap        = 100 * time.Millisecond
	pushBackoff    = time.Second
)

type user struct {
	next     time.Time // when to sync next
	last     time.Time // when the last sync finished, zero if never
	running  bool
	public   bool      // known from posting here, not from the whitelist
	gate     int       // public users: 0 unchecked, 1 passed, -1 failed
	gateNext time.Time // public users: when to check the gate again
}

// Syncer runs user sync. Create one with New, start it with Run.
type Syncer struct {
	opts   Options
	remote Remote
	local  Local

	mu    sync.Mutex
	users map[string]*user
	now   func() time.Time
	sem   chan struct{}
	wg    sync.WaitGroup
}

// New returns a syncer. Nothing runs until Run.
func New(opts Options, remote Remote, local Local) *Syncer {
	if opts.Config.MaxEventsPerUser <= 0 {
		opts.Config.MaxEventsPerUser = cfgType.DefaultUserSyncMaxEvents
	}
	if opts.Config.IntervalHours <= 0 {
		opts.Config.IntervalHours = cfgType.DefaultUserSyncIntervalHours
	}
	if opts.Config.PublicUsers == "" {
		opts.Config.PublicUsers = cfgType.UserSyncPublicNIP05
	}
	return &Syncer{
		opts:   opts,
		remote: remote,
		local:  local,
		users:  make(map[string]*user),
		now:    time.Now,
		sem:    make(chan struct{}, concurrency),
	}
}

// Run syncs users until ctx ends, checking every minute who is due.
func (s *Syncer) Run(ctx context.Context) {
	log.UserSync().Info("User sync started",
		"interval_hours", s.opts.Config.IntervalHours,
		"public_users", s.opts.Config.PublicUsers,
		"push", s.opts.Config.Push)
	t := time.NewTicker(tickEvery)
	defer t.Stop()
	for {
		s.tick(ctx)
		select {
		case <-ctx.Done():
			s.wg.Wait()
			return
		case <-t.C:
		}
	}
}

// Seen records that pubkey posted here. On a relay with an empty whitelist
// that makes them a sync candidate.
func (s *Syncer) Seen(pubkey string) {
	if len(pubkey) != 64 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.users[pubkey]; ok || len(s.users) >= maxPublicUsers {
		return
	}
	s.users[pubkey] = &user{public: true, next: s.now()}
}

// interval returns the sync interval with up to 10% jitter, so users
// added together drift apart.
func (s *Syncer) interval() time.Duration {
	d := time.Duration(s.opts.Config.IntervalHours) * time.Hour
	return d + time.Duration(rand.Int63n(int64(d)/10+1))
}

// tick refreshes the audience and starts syncs for users who are due.
func (s *Syncer) tick(ctx context.Context) {
	var wl []string
	if s.opts.Whitelisted != nil {
		wl = s.opts.Whitelisted()
	}
	now := s.now()

	s.mu.Lock()
	if len(wl) > 0 {
		in := make(map[string]bool, len(wl))
		for _, pk := range wl {
			in[pk] = true
			u, ok := s.users[pk]
			if !ok {
				s.users[pk] = &user{next: now}
				continue
			}
			u.public = false
		}
		// The whitelist decides: public candidates and removed users go.
		for pk, u := range s.users {
			if !in[pk] && !u.running {
				delete(s.users, pk)
			}
		}
	}
	if len(wl) == 0 {
		// Whitelist emptied: only authors seen posting stay.
		for pk, u := range s.users {
			if !u.public && !u.running {
				delete(s.users, pk)
			}
		}
	}
	type due struct {
		pk   string
		next time.Time
	}
	var ready []due
	for pk, u := range s.users {
		if u.running || now.Before(u.next) {
			continue
		}
		ready = append(ready, due{pk, u.next})
	}
	s.mu.Unlock()

	sort.Slice(ready, func(i, j int) bool { return ready[i].next.Before(ready[j].next) })
	for _, d := range ready {
		select {
		case s.sem <- struct{}{}:
		default:
			return // busy; the rest wait for the next tick
		}
		if ctx.Err() != nil {
			<-s.sem
			return
		}
		s.mu.Lock()
		u := s.users[d.pk]
		if u == nil || u.running {
			s.mu.Unlock()
			<-s.sem
			continue
		}
		u.running = true
		s.mu.Unlock()

		s.wg.Add(1)
		go func(pk string) {
			defer s.wg.Done()
			defer func() { <-s.sem }()
			s.runUser(ctx, pk)
		}(d.pk)
	}
}

func (s *Syncer) runUser(ctx context.Context, pk string) {
	s.mu.Lock()
	u := s.users[pk]
	public, gate, gateNext, last := u.public, u.gate, u.gateNext, u.last
	s.mu.Unlock()

	next := s.now().Add(s.interval())
	finished := false
	defer func() {
		s.mu.Lock()
		if u := s.users[pk]; u != nil {
			u.running = false
			u.next = next
			if finished {
				u.last = s.now()
			}
		}
		s.mu.Unlock()
	}()

	if public && s.opts.Config.PublicUsers != cfgType.UserSyncPublicAnyone {
		if gate == 0 || !s.now().Before(gateNext) {
			gate = s.checkNIP05(ctx, pk)
			s.mu.Lock()
			if u := s.users[pk]; u != nil {
				u.gate, u.gateNext = gate, s.now().Add(nip05Recheck)
			}
			s.mu.Unlock()
		}
		if gate < 0 {
			next = s.now().Add(nip05Recheck)
			return
		}
	}

	relays := s.relaysFor(pk)
	if len(relays) == 0 {
		log.UserSync().Debug("No outbox relays", "pubkey", pk)
		next = s.now().Add(retryNoRelays)
		return
	}
	st := s.syncUser(ctx, pk, relays, last)
	finished = ctx.Err() == nil
	log.UserSync().Info("User synced",
		"pubkey", pk,
		"relays", len(relays),
		"fetched", st.fetched,
		"stored", st.stored,
		"pushed", st.pushed,
		"fallback_relays", st.fallback,
		"missed", st.missed)
}

// relaysFor returns up to maxRelays of pk's outbox relays, skipping this
// relay itself.
func (s *Syncer) relaysFor(pk string) []string {
	self := strings.TrimRight(strings.ToLower(s.opts.SelfURL), "/")
	var out []string
	for _, r := range s.remote.OutboxRelays(pk) {
		if self != "" && strings.TrimRight(strings.ToLower(r), "/") == self {
			continue
		}
		out = append(out, r)
		if len(out) == maxRelays {
			break
		}
	}
	return out
}

// checkNIP05 returns 1 when pk's profile carries a NIP-05 that verifies,
// else -1.
func (s *Syncer) checkNIP05(ctx context.Context, pk string) int {
	if s.opts.VerifyNIP05 == nil {
		return -1
	}
	p := s.remote.Profile(ctx, pk)
	if p == nil {
		return -1
	}
	var meta struct {
		NIP05 string `json:"nip05"`
	}
	if json.Unmarshal([]byte(p.Content), &meta) != nil || meta.NIP05 == "" {
		return -1
	}
	ok, err := s.opts.VerifyNIP05(meta.NIP05, pk)
	if err != nil || !ok {
		log.UserSync().Debug("NIP-05 not verified", "pubkey", pk, "nip05", meta.NIP05, "error", err)
		return -1
	}
	return 1
}

type stats struct {
	fetched, stored, pushed, fallback int
	missed                            int // ids a relay has that never arrived
}

// replaceableKinds are the replaceable kinds worth keeping past a purge
// floor: profile, follows and the common NIP-51 and relay lists.
var replaceableKinds = []int{0, 3, 10000, 10001, 10002, 10003, 10004, 10005,
	10006, 10007, 10009, 10012, 10015, 10030, 10050, 10063, 10096, 10101, 10102}

// filtersFor builds the sync filters for pk: their events, the configured
// kinds, no older than the window or the purge floor. When the purge floor
// cuts in and the purge keeps replaceable events, a second filter covers
// those kinds without the floor, so an old profile still syncs.
func (s *Syncer) filtersFor(pk string) []nostr.Filter {
	f := nostr.Filter{Authors: []string{pk}}
	if len(s.opts.Config.Kinds) > 0 {
		f.Kinds = append([]int(nil), s.opts.Config.Kinds...)
	}
	var window time.Time
	if d := s.opts.Config.SinceDays; d > 0 {
		window = s.now().AddDate(0, 0, -d)
	}
	since := window
	var floor time.Time
	keeps := false
	if s.opts.PurgeFloor != nil {
		floor, keeps = s.opts.PurgeFloor(pk)
		if floor.After(since) {
			since = floor
		}
	}
	if !since.IsZero() {
		f.Since = &since
	}
	out := []nostr.Filter{f}
	if !since.Equal(window) && keeps {
		r := nostr.Filter{Authors: []string{pk}}
		for _, k := range replaceableKinds {
			if len(s.opts.Config.Kinds) == 0 || containsInt(s.opts.Config.Kinds, k) {
				r.Kinds = append(r.Kinds, k)
			}
		}
		if len(r.Kinds) > 0 {
			if !window.IsZero() {
				r.Since = &window
			}
			out = append(out, r)
		}
	}
	return out
}

func (s *Syncer) syncUser(ctx context.Context, pk string, relays []string, last time.Time) stats {
	var st stats
	for _, f := range s.filtersFor(pk) {
		s.syncFilter(ctx, pk, relays, last, f, &st)
	}
	return st
}

func (s *Syncer) syncFilter(ctx context.Context, pk string, relays []string, last time.Time, f nostr.Filter, st *stats) {
	items, err := s.local.Items(f, s.opts.Config.MaxEventsPerUser)
	if err != nil {
		log.UserSync().Warn("Too many local events to compare; using REQ", "pubkey", pk, "error", err)
		items = nil
	}
	for _, relay := range relays {
		if ctx.Err() != nil {
			return
		}
		var have, need [][negentropy.IDSize]byte
		ok := false
		if items != nil {
			ok = s.negotiate(ctx, relay, f, items, &have, &need)
		}
		if !ok {
			st.fallback++
			s.fallback(ctx, pk, relay, f, last, st)
			continue
		}
		s.fetchNeeded(ctx, pk, relay, f, dedupe(need), st)
		if s.opts.Config.Push {
			s.pushHave(ctx, relay, dedupe(have), st)
		}
	}
}

// negotiate runs one NIP-77 session. false means the relay refused or
// didn't answer, and the caller falls back to REQ.
func (s *Syncer) negotiate(ctx context.Context, relay string, f nostr.Filter, items []negentropy.Item, have, need *[][negentropy.IDSize]byte) bool {
	// NewStorage sorts in place; work on a copy so each relay starts clean.
	neg, err := negentropy.New(negentropy.NewStorage(append([]negentropy.Item(nil), items...)), frameSize)
	if err != nil {
		return false
	}
	first, err := neg.Initiate()
	if err != nil {
		return false
	}
	sess, err := s.remote.NegOpen(relay, f, hex.EncodeToString(first))
	if err != nil {
		log.UserSync().Debug("NEG-OPEN failed", "relay", relay, "error", err)
		return false
	}
	defer sess.Close()

	timer := time.NewTimer(replyTimeout)
	defer timer.Stop()
	for round := 0; round < maxRounds; round++ {
		var r NegReply
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			log.UserSync().Debug("No NIP-77 reply", "relay", relay)
			return false
		case r = <-sess.Replies():
		}
		if r.Err != "" {
			log.UserSync().Debug("NEG-ERR", "relay", relay, "reason", r.Err)
			return false
		}
		q, err := hex.DecodeString(r.Msg)
		if err != nil {
			return false
		}
		next, done, err := neg.ReconcileInitiator(q, have, need)
		if err != nil {
			log.UserSync().Debug("Negentropy error", "relay", relay, "error", err)
			return false
		}
		if done {
			return true
		}
		if err := sess.Send(hex.EncodeToString(next)); err != nil {
			return false
		}
		timer.Reset(replyTimeout)
	}
	return false
}

func dedupe(ids [][negentropy.IDSize]byte) []string {
	seen := make(map[[negentropy.IDSize]byte]bool, len(ids))
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			out = append(out, hex.EncodeToString(id[:]))
		}
	}
	return out
}

// fetchNeeded pulls the events only the relay has, by id, in batches. A
// request that times out or drops leaves ids behind, so those are asked
// for again until they arrive or a whole round brings nothing.
func (s *Syncer) fetchNeeded(ctx context.Context, pk, relay string, f nostr.Filter, ids []string, st *stats) {
	for try := 0; try < fetchTries && len(ids) > 0; try++ {
		if try > 0 && !s.sleep(ctx, fetchRetryWait) {
			break
		}
		var missed []string
		for i := 0; i < len(ids) && ctx.Err() == nil; i += fetchBatch {
			batch := ids[i:min(i+fetchBatch, len(ids))]
			got := make(map[string]bool, len(batch))
			for _, ev := range s.remote.Fetch(ctx, relay, nostr.Filter{IDs: batch}) {
				if ev != nil {
					got[ev.ID] = true
				}
				s.store(ctx, pk, f, ev, st)
			}
			for _, id := range batch {
				if !got[id] {
					missed = append(missed, id)
				}
			}
		}
		stuck := try > 0 && len(missed) == len(ids)
		ids = missed
		if stuck {
			break
		}
	}
	st.missed += len(ids)
}

// store keeps ev if it is one the sync asked for: pk's, and matching the
// filter. A relay sending anything else is ignored.
func (s *Syncer) store(ctx context.Context, pk string, f nostr.Filter, ev *nostr.Event, st *stats) {
	if ev == nil || ev.PubKey != pk {
		return
	}
	if len(f.Kinds) > 0 && !containsInt(f.Kinds, ev.Kind) {
		return
	}
	if f.Since != nil && ev.CreatedAt < f.Since.Unix() {
		return
	}
	st.fetched++
	err := s.local.Store(ctx, *ev)
	switch {
	case err == nil:
		st.stored++
	case errors.Is(err, ErrDuplicate):
	default:
		log.UserSync().Debug("Synced event refused", "id", ev.ID, "reason", err)
	}
}

func containsInt(xs []int, x int) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// pushHave sends the relay the events only this relay has, paced so the
// relay's rate limiter doesn't refuse them, backing off when it does.
func (s *Syncer) pushHave(ctx context.Context, relay string, ids []string, st *stats) {
	for i := 0; i < len(ids) && ctx.Err() == nil; i += fetchBatch {
		end := min(i+fetchBatch, len(ids))
		for _, ev := range s.local.Events(ids[i:end]) {
			ev := ev
			if s.publish(ctx, relay, &ev) {
				st.pushed++
			}
		}
	}
}

// publish sends one event, retrying a rate-limit refusal with a growing
// wait. It reports whether the relay took it.
func (s *Syncer) publish(ctx context.Context, relay string, ev *nostr.Event) bool {
	wait := pushBackoff
	for try := 0; ; try++ {
		if !s.sleep(ctx, pushGap) {
			return false
		}
		err := s.remote.Publish(ctx, relay, ev)
		if err == nil {
			return true
		}
		if !strings.Contains(strings.ToLower(err.Error()), "rate") || try == pushRetries {
			log.UserSync().Debug("Push refused", "relay", relay, "id", ev.ID, "error", err)
			return false
		}
		if !s.sleep(ctx, wait) {
			return false
		}
		wait *= 2
	}
}

// sleep waits d unless ctx ends first, reporting whether it waited.
func (s *Syncer) sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// fallback pages back through a REQ for relays without NIP-77: from now
// to the last sync (less an hour of overlap), or to the window floor on
// a first sync, at most MaxEventsPerUser events. A short page isn't the
// end: relays cap a REQ below what it asks for, so it pages until one
// comes back empty.
func (s *Syncer) fallback(ctx context.Context, pk, relay string, f nostr.Filter, last time.Time, st *stats) {
	q := f
	if !last.IsZero() {
		since := last.Add(-fallbackOverlap)
		if q.Since == nil || since.After(*q.Since) {
			q.Since = &since
		}
	}
	limit := reqPage
	q.Limit = &limit
	seen := 0
	for seen < s.opts.Config.MaxEventsPerUser && ctx.Err() == nil {
		evs := s.remote.Fetch(ctx, relay, q)
		if len(evs) == 0 {
			return
		}
		oldest := evs[0].CreatedAt
		for _, ev := range evs {
			if ev == nil {
				continue
			}
			if ev.CreatedAt < oldest {
				oldest = ev.CreatedAt
			}
			s.store(ctx, pk, f, ev, st)
		}
		seen += len(evs)
		if q.Until != nil && oldest > q.Until.Unix() {
			return // the relay ignores until, so paging gets nowhere
		}
		// Next page: strictly older. Events sharing the oldest second
		// beyond a page are rare enough to accept missing.
		until := time.Unix(oldest-1, 0)
		if q.Since != nil && until.Before(*q.Since) {
			return
		}
		q.Until = &until
	}
}
