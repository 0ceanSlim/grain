package usersync

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"sync"
	"testing"
	"time"

	cfgType "github.com/0ceanslim/grain/config/types"
	"github.com/0ceanslim/grain/server/negentropy"
	nostr "github.com/0ceanslim/grain/server/types"
)

const pk = "aa00000000000000000000000000000000000000000000000000000000000000"

func ev(n int, author string, kind int, ts int64) nostr.Event {
	return nostr.Event{ID: fmt.Sprintf("%064x", n), PubKey: author, Kind: kind, CreatedAt: ts}
}

func items(evs map[string]nostr.Event, f nostr.Filter) []negentropy.Item {
	var out []negentropy.Item
	for _, e := range evs {
		if !matches(f, e) {
			continue
		}
		var it negentropy.Item
		it.Timestamp = uint64(e.CreatedAt)
		b, _ := hex.DecodeString(e.ID)
		copy(it.ID[:], b)
		out = append(out, it)
	}
	return out
}

func matches(f nostr.Filter, e nostr.Event) bool {
	if len(f.IDs) > 0 && !containsStr(f.IDs, e.ID) {
		return false
	}
	if len(f.Authors) > 0 && !containsStr(f.Authors, e.PubKey) {
		return false
	}
	if len(f.Kinds) > 0 && !containsInt(f.Kinds, e.Kind) {
		return false
	}
	if f.Since != nil && e.CreatedAt < f.Since.Unix() {
		return false
	}
	if f.Until != nil && e.CreatedAt > f.Until.Unix() {
		return false
	}
	return true
}

func containsStr(xs []string, x string) bool {
	for _, v := range xs {
		if v == x {
			return true
		}
	}
	return false
}

// fakeRelay is one remote relay: a store and a negentropy responder.
type fakeRelay struct {
	fetches     int
	dropFetches map[int]bool // which Fetch calls get nothing back
	maxPage     int
	ignoreUntil bool
	mu          sync.Mutex
	evs         map[string]nostr.Event
	noNIP77     bool
	published   []string
	opened      []nostr.Filter
	// rateLimitEvery refuses every nth publish as rate limited.
	rateLimitEvery int
	publishes      int
}

type fakeSession struct {
	r       *fakeRelay
	neg     *negentropy.Negentropy
	replies chan NegReply
}

func (s *fakeSession) Replies() <-chan NegReply { return s.replies }
func (s *fakeSession) Close()                   {}
func (s *fakeSession) Send(msg string) error {
	q, _ := hex.DecodeString(msg)
	out, err := s.neg.Reconcile(q)
	if err != nil {
		s.replies <- NegReply{Err: err.Error()}
		return nil
	}
	s.replies <- NegReply{Msg: hex.EncodeToString(out)}
	return nil
}

type fakeRemote struct {
	relays  map[string]*fakeRelay
	outbox  map[string][]string
	profile map[string]string // pubkey -> nip05
}

func (r *fakeRemote) OutboxRelays(p string) []string { return r.outbox[p] }

func (r *fakeRemote) NegOpen(relay string, f nostr.Filter, msg string) (NegSession, error) {
	fr := r.relays[relay]
	fr.mu.Lock()
	defer fr.mu.Unlock()
	fr.opened = append(fr.opened, f)
	s := &fakeSession{r: fr, replies: make(chan NegReply, 1)}
	if fr.noNIP77 {
		return s, nil // never answers
	}
	s.neg, _ = negentropy.New(negentropy.NewStorage(items(fr.evs, f)), 4096)
	return s, s.Send(msg)
}

func (r *fakeRemote) Fetch(_ context.Context, relay string, f nostr.Filter) []*nostr.Event {
	fr := r.relays[relay]
	fr.mu.Lock()
	defer fr.mu.Unlock()
	fr.fetches++
	if fr.dropFetches[fr.fetches] {
		return nil // timed out
	}
	if fr.ignoreUntil {
		f.Until = nil
	}
	var out []*nostr.Event
	for _, e := range fr.evs {
		if matches(f, e) {
			e := e
			out = append(out, &e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	if f.Limit != nil && len(out) > *f.Limit {
		out = out[:*f.Limit]
	}
	if fr.maxPage > 0 && len(out) > fr.maxPage {
		out = out[:fr.maxPage]
	}
	return out
}

func (r *fakeRemote) Publish(_ context.Context, relay string, e *nostr.Event) error {
	fr := r.relays[relay]
	fr.mu.Lock()
	defer fr.mu.Unlock()
	fr.publishes++
	if fr.rateLimitEvery > 0 && fr.publishes%fr.rateLimitEvery == 0 {
		return errors.New("rate-limited: slow down")
	}
	fr.evs[e.ID] = *e
	fr.published = append(fr.published, e.ID)
	return nil
}

func (r *fakeRemote) Profile(_ context.Context, p string) *nostr.Event {
	n, ok := r.profile[p]
	if !ok {
		return nil
	}
	return &nostr.Event{PubKey: p, Kind: 0, Content: `{"nip05":"` + n + `"}`}
}

type fakeLocal struct {
	mu  sync.Mutex
	evs map[string]nostr.Event
}

func (l *fakeLocal) Items(f nostr.Filter, max int) ([]negentropy.Item, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	it := items(l.evs, f)
	if len(it) > max {
		return nil, errors.New("too many")
	}
	return it, nil
}

func (l *fakeLocal) Events(ids []string) []nostr.Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []nostr.Event
	for _, id := range ids {
		if e, ok := l.evs[id]; ok {
			out = append(out, e)
		}
	}
	return out
}

func (l *fakeLocal) Store(_ context.Context, e nostr.Event) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.evs[e.ID]; ok {
		return ErrDuplicate
	}
	l.evs[e.ID] = e
	return nil
}

func setup(n int) (*fakeRemote, *fakeLocal) {
	now := time.Now().Unix()
	remote := map[string]nostr.Event{}
	local := map[string]nostr.Event{}
	for i := 0; i < n; i++ {
		e := ev(i, pk, 1, now-int64(i)*60)
		switch i % 3 {
		case 0:
			remote[e.ID] = e
		case 1:
			local[e.ID] = e
		default:
			remote[e.ID] = e
			local[e.ID] = e
		}
	}
	// Someone else's event on the same relay: never pulled.
	other := ev(n+1, "bb"+pk[2:], 1, now)
	remote[other.ID] = other
	r := &fakeRemote{
		relays: map[string]*fakeRelay{"wss://a": {evs: remote}},
		outbox: map[string][]string{pk: {"wss://a"}},
	}
	return r, &fakeLocal{evs: local}
}

func newSyncer(c cfgType.UserSyncConfig, r Remote, l Local) *Syncer {
	return New(Options{Config: c, Whitelisted: func() []string { return []string{pk} }}, r, l)
}

func TestSyncPullsMissing(t *testing.T) {
	r, l := setup(3000)
	s := newSyncer(cfgType.UserSyncConfig{}, r, l)
	st := s.syncUser(context.Background(), pk, []string{"wss://a"}, time.Time{})
	if st.fallback != 0 {
		t.Fatalf("fell back to REQ")
	}
	if st.stored != 1000 {
		t.Fatalf("stored %d, want 1000", st.stored)
	}
	if len(l.evs) != 3000 {
		t.Fatalf("local has %d, want 3000", len(l.evs))
	}
	if st.pushed != 0 || len(r.relays["wss://a"].published) != 0 {
		t.Fatalf("pushed without push on")
	}
}

// A request that times out must not leave a hole in someone's history.
func TestSyncRetriesLostBatches(t *testing.T) {
	fetchRetryWait = 0
	r, l := setup(3000)
	r.relays["wss://a"].dropFetches = map[int]bool{2: true, 3: true, 6: true}
	s := newSyncer(cfgType.UserSyncConfig{}, r, l)
	st := s.syncUser(context.Background(), pk, []string{"wss://a"}, time.Time{})
	if st.stored != 1000 || st.missed != 0 {
		t.Fatalf("stored %d missed %d, want 1000 and 0", st.stored, st.missed)
	}
}

// A relay that lists events it won't serve is given up on.
func TestSyncGivesUpOnUnservedEvents(t *testing.T) {
	fetchRetryWait = 0
	r, l := setup(300)
	fr := r.relays["wss://a"]
	fr.dropFetches = map[int]bool{}
	for i := 1; i <= 20; i++ {
		fr.dropFetches[i] = true
	}
	s := newSyncer(cfgType.UserSyncConfig{}, r, l)
	st := s.syncUser(context.Background(), pk, []string{"wss://a"}, time.Time{})
	if st.stored != 0 || st.missed != 100 || fr.fetches != 2 {
		t.Fatalf("stored %d missed %d fetches %d, want 0, 100 and 2", st.stored, st.missed, fr.fetches)
	}
}

func TestSyncPush(t *testing.T) {
	pushGap, pushBackoff = 0, time.Millisecond
	r, l := setup(300)
	r.relays["wss://a"].rateLimitEvery = 7
	s := newSyncer(cfgType.UserSyncConfig{Push: true}, r, l)
	st := s.syncUser(context.Background(), pk, []string{"wss://a"}, time.Time{})
	if st.pushed != 100 {
		t.Fatalf("pushed %d, want 100", st.pushed)
	}
}

func TestSyncFallbackPages(t *testing.T) {
	r, l := setup(3000)
	r.relays["wss://a"].noNIP77 = true
	s := newSyncer(cfgType.UserSyncConfig{}, r, l)
	// Don't wait the real reply timeout in a test.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan stats)
	go func() { done <- s.syncFallbackOnly(ctx) }()
	st := <-done
	if st.stored != 1000 {
		t.Fatalf("fallback stored %d, want 1000", st.stored)
	}
}

// A relay may cap a REQ below the page size asked for.
func TestSyncFallbackShortPages(t *testing.T) {
	r, l := setup(3000)
	r.relays["wss://a"].maxPage = 100
	s := newSyncer(cfgType.UserSyncConfig{}, r, l)
	if st := s.syncFallbackOnly(context.Background()); st.stored != 1000 {
		t.Fatalf("fallback stored %d, want 1000", st.stored)
	}
}

func TestSyncFallbackStopsWhenUntilIgnored(t *testing.T) {
	r, l := setup(300)
	fr := r.relays["wss://a"]
	fr.maxPage, fr.ignoreUntil = 50, true
	s := newSyncer(cfgType.UserSyncConfig{}, r, l)
	s.syncFallbackOnly(context.Background())
	if fr.fetches != 2 {
		t.Fatalf("asked %d times, want 2", fr.fetches)
	}
}

// syncFallbackOnly runs the REQ path alone, as syncUser does after a relay
// fails to answer NEG-OPEN.
func (s *Syncer) syncFallbackOnly(ctx context.Context) stats {
	var st stats
	s.fallback(ctx, pk, "wss://a", s.filtersFor(pk)[0], time.Time{}, &st)
	return st
}

func TestFilterWindowAndKinds(t *testing.T) {
	r, l := setup(10)
	floor := time.Now().Add(-2 * time.Hour)
	keeps := false
	s := New(Options{
		Config:     cfgType.UserSyncConfig{Kinds: []int{0, 1, 7}, SinceDays: 30},
		PurgeFloor: func(string) (time.Time, bool) { return floor, keeps },
	}, r, l)
	fs := s.filtersFor(pk)
	if len(fs) != 1 || fs[0].Since == nil || fs[0].Since.Unix() != floor.Unix() {
		t.Fatalf("filters = %+v, want one at the purge floor %v", fs, floor)
	}
	if len(fs[0].Kinds) != 3 {
		t.Fatalf("kinds = %v", fs[0].Kinds)
	}

	// The purge keeps replaceable events: kind 0 syncs again, back to the window.
	keeps = true
	fs = s.filtersFor(pk)
	if len(fs) != 2 || len(fs[1].Kinds) != 1 || fs[1].Kinds[0] != 0 {
		t.Fatalf("filters = %+v, want a second for kind 0", fs)
	}
	if fs[1].Since == nil || time.Since(*fs[1].Since) < 29*24*time.Hour {
		t.Fatalf("replaceable filter since = %v, want the 30 day window", fs[1].Since)
	}

	s.opts.PurgeFloor = nil
	fs = s.filtersFor(pk)
	if len(fs) != 1 || fs[0].Since == nil || time.Since(*fs[0].Since) < 29*24*time.Hour {
		t.Fatalf("since = %v, want 30 days back", fs[0].Since)
	}
}

func TestStoreRejectsOtherAuthors(t *testing.T) {
	r, l := setup(0)
	s := newSyncer(cfgType.UserSyncConfig{Kinds: []int{1}}, r, l)
	var st stats
	f := s.filtersFor(pk)[0]
	other := ev(1, "bb"+pk[2:], 1, time.Now().Unix())
	wrongKind := ev(2, pk, 7, time.Now().Unix())
	s.store(context.Background(), pk, f, &other, &st)
	s.store(context.Background(), pk, f, &wrongKind, &st)
	if len(l.evs) != 0 {
		t.Fatalf("stored events the sync didn't ask for")
	}
}

func TestAudience(t *testing.T) {
	r, l := setup(0)
	var wl []string
	s := New(Options{Whitelisted: func() []string { return wl }}, r, l)
	s.sem = make(chan struct{}) // nothing starts; we only look at users
	other := "bb" + pk[2:]

	s.Seen(other)
	s.tick(context.Background())
	if _, ok := s.users[other]; !ok {
		t.Fatalf("empty whitelist: poster should be a candidate")
	}

	wl = []string{pk}
	s.tick(context.Background())
	if _, ok := s.users[other]; ok {
		t.Fatalf("whitelist set: poster should be dropped")
	}
	if _, ok := s.users[pk]; !ok {
		t.Fatalf("whitelisted user missing")
	}

	wl = nil
	s.tick(context.Background())
	if _, ok := s.users[pk]; ok {
		t.Fatalf("whitelist emptied: former whitelisted user should go")
	}
}

func TestNIP05Gate(t *testing.T) {
	r, l := setup(0)
	other := "bb" + pk[2:]
	r.profile = map[string]string{pk: "me@example.com", other: "them@example.com"}
	s := New(Options{VerifyNIP05: func(id, p string) (bool, error) {
		return id == "me@example.com" && p == pk, nil
	}}, r, l)
	if s.checkNIP05(context.Background(), pk) != 1 {
		t.Fatalf("valid NIP-05 refused")
	}
	if s.checkNIP05(context.Background(), other) != -1 {
		t.Fatalf("invalid NIP-05 passed")
	}
	if s.checkNIP05(context.Background(), "cc"+pk[2:]) != -1 {
		t.Fatalf("no profile passed")
	}
}

func TestRelaysForSkipsSelf(t *testing.T) {
	r, l := setup(0)
	r.outbox[pk] = []string{"wss://self.example/", "wss://a", "wss://b", "wss://c", "wss://d", "wss://e", "wss://f"}
	s := New(Options{SelfURL: "wss://self.example"}, r, l)
	got := s.relaysFor(pk)
	if len(got) != maxRelays || got[0] != "wss://a" {
		t.Fatalf("relays = %v", got)
	}
}
