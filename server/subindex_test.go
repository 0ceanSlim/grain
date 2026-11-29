package server

import (
	"math/rand"
	"sort"
	"testing"
	"time"

	nostr "github.com/0ceanslim/grain/server/types"
)

func newIndexedSub(x *subIndex, id string, filters ...nostr.Filter) *subscription {
	sub := &subscription{id: id, filters: filters, compiled: nostr.CompileFilters(filters)}
	x.replace(nil, sub)
	return sub
}

func ids(subs []*subscription) []string {
	out := make([]string, 0, len(subs))
	for _, s := range subs {
		out = append(out, s.id)
	}
	sort.Strings(out)
	return out
}

// The index must find exactly the subscriptions a full scan with
// MatchesEvent finds, each once (#123).
func TestSubIndexAgreesWithFullScan(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	hex := func() string {
		const digits = "0123456789abcdef"
		b := make([]byte, 64)
		for i := range b {
			b[i] = digits[rng.Intn(16)]
		}
		return string(b)
	}
	keys := make([]string, 8)
	for i := range keys {
		keys[i] = hex()
	}
	some := func() []string {
		out := make([]string, 1+rng.Intn(3))
		for i := range out {
			out[i] = keys[rng.Intn(len(keys))]
			if rng.Intn(6) == 0 {
				out[i] = out[i][:1+rng.Intn(10)] // a prefix: not indexable
			}
		}
		return out
	}
	randomFilter := func() nostr.Filter {
		f := nostr.Filter{Tags: map[string][]string{}}
		if rng.Intn(4) == 0 {
			f.IDs = some()
		}
		if rng.Intn(2) == 0 {
			f.Authors = some()
		}
		if rng.Intn(2) == 0 {
			f.Kinds = []int{rng.Intn(3)}
		}
		if rng.Intn(2) == 0 {
			f.Tags["p"] = some()
		}
		if rng.Intn(4) == 0 {
			f.Tags["e"] = some()
		}
		if rng.Intn(5) == 0 {
			s := time.Unix(int64(rng.Intn(5)), 0)
			f.Since = &s
		}
		return f
	}

	x := newSubIndex()
	var subs []*subscription
	for i := 0; i < 300; i++ {
		filters := []nostr.Filter{randomFilter()}
		if rng.Intn(3) == 0 {
			filters = append(filters, randomFilter())
		}
		subs = append(subs, newIndexedSub(x, string(rune('A'+i%26))+string(rune('a'+i/26)), filters...))
	}
	// Some subs end or are replaced, as CLOSE and a re-sent REQ do.
	live := map[*subscription]bool{}
	for _, s := range subs {
		live[s] = true
	}
	for i := 0; i < 60; i++ {
		s := subs[rng.Intn(len(subs))]
		if !live[s] {
			continue
		}
		delete(live, s)
		if rng.Intn(2) == 0 {
			x.replace(s, nil)
			continue
		}
		next := &subscription{id: s.id, filters: []nostr.Filter{randomFilter()}}
		next.compiled = nostr.CompileFilters(next.filters)
		x.replace(s, next)
		live[next] = true
	}

	hits := 0
	for i := 0; i < 3000; i++ {
		evt := nostr.Event{
			ID:        keys[rng.Intn(len(keys))],
			PubKey:    keys[rng.Intn(len(keys))],
			Kind:      rng.Intn(3),
			CreatedAt: int64(rng.Intn(5)),
			Tags:      [][]string{{"p", keys[rng.Intn(len(keys))]}, {"p", keys[rng.Intn(len(keys))]}, {"e", keys[rng.Intn(len(keys))]}},
		}
		var want []*subscription
		for s := range live {
			for _, f := range s.filters {
				if f.MatchesEvent(evt) {
					want = append(want, s)
					break
				}
			}
		}
		got := x.matching(nostr.NewEventView(&evt))
		g, w := ids(got), ids(want)
		if len(g) != len(w) {
			t.Fatalf("event %d: index found %v, full scan %v", i, g, w)
		}
		for j := range g {
			if g[j] != w[j] {
				t.Fatalf("event %d: index found %v, full scan %v", i, g, w)
			}
		}
		hits += len(got)
	}
	if hits == 0 {
		t.Fatal("no event matched any subscription; the test checks nothing")
	}
	t.Logf("%d deliveries over 3000 events", hits)
}

// Ending every subscription leaves the index empty, so a closed
// connection costs fan-out nothing.
func TestSubIndexEmptiesOnRemove(t *testing.T) {
	x := newSubIndex()
	a := newIndexedSub(x, "a", nostr.Filter{Authors: []string{"aa"}}, nostr.Filter{Kinds: []int{1}})
	b := newIndexedSub(x, "b", nostr.Filter{Tags: map[string][]string{"p": {"x", "y"}}}, nostr.Filter{})
	x.replace(a, nil)
	x.replace(b, nil)
	if len(x.ids)+len(x.authors)+len(x.tags)+len(x.kinds)+len(x.all) != 0 {
		t.Fatalf("index not empty: ids %d authors %d tags %d kinds %d all %d",
			len(x.ids), len(x.authors), len(x.tags), len(x.kinds), len(x.all))
	}
}
