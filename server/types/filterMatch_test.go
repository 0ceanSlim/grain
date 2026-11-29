package relay

import (
	"fmt"
	"math/rand"
	"testing"
	"time"
)

// The compiled matcher must agree with MatchesEvent on every filter and
// event; it is only a faster way to get the same answer (#123).
func TestCompiledFilterAgreesWithMatchesEvent(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	hex := func(n int) string {
		const digits = "0123456789abcdef"
		b := make([]byte, n)
		for i := range b {
			b[i] = digits[rng.Intn(4)] // a small alphabet so prefixes collide
		}
		return string(b)
	}
	pool := make([]string, 12)
	for i := range pool {
		pool[i] = hex(64)
	}
	pick := func() string {
		v := pool[rng.Intn(len(pool))]
		switch rng.Intn(4) {
		case 0:
			return v[:1+rng.Intn(63)] // a prefix
		case 1:
			return hex(64) // matches nothing
		}
		return v
	}
	list := func() []string {
		if rng.Intn(2) == 0 {
			return nil
		}
		out := make([]string, 1+rng.Intn(5))
		for i := range out {
			out[i] = pick()
		}
		return out
	}
	words := []string{"Grain", "relay", "nostr", "GM", "bench"}
	base := time.Now().Unix()

	matched := 0
	for i := 0; i < 20000; i++ {
		f := Filter{IDs: list(), Authors: list(), Tags: map[string][]string{}}
		if rng.Intn(2) == 0 {
			f.Kinds = []int{rng.Intn(3), rng.Intn(3)}
		}
		if rng.Intn(3) == 0 {
			s := time.Unix(base+int64(rng.Intn(10)), 0)
			f.Since = &s
		}
		if rng.Intn(3) == 0 {
			u := time.Unix(base+int64(rng.Intn(10)), 0)
			f.Until = &u
		}
		if rng.Intn(3) == 0 {
			f.Tags["p"] = []string{pool[rng.Intn(len(pool))], pool[rng.Intn(len(pool))]}
		}
		if rng.Intn(4) == 0 {
			f.Tags["#t"] = []string{words[rng.Intn(len(words))]}
		}
		if rng.Intn(5) == 0 {
			f.Search = words[rng.Intn(len(words))]
		}

		evt := Event{
			ID:        pool[rng.Intn(len(pool))],
			PubKey:    pool[rng.Intn(len(pool))],
			Kind:      rng.Intn(3),
			CreatedAt: base + int64(rng.Intn(10)),
			Content:   fmt.Sprintf("%s and %s", words[rng.Intn(len(words))], words[rng.Intn(len(words))]),
			Tags:      [][]string{{"p", pool[rng.Intn(len(pool))]}, {"t", words[rng.Intn(len(words))]}, {"e"}},
		}

		c := f.Compile()
		if got, want := c.Matches(NewEventView(&evt)), f.MatchesEvent(evt); got != want {
			t.Fatalf("case %d: compiled %v, MatchesEvent %v\nfilter %+v\nevent %+v", i, got, want, f, evt)
		} else if got {
			matched++
		}
	}
	if matched < 1000 || matched > 19000 {
		t.Fatalf("%d of 20000 cases matched; the cases don't exercise both outcomes", matched)
	}
	t.Logf("%d of 20000 cases matched", matched)
}

// A view's tag index is built once and shared by every filter it meets.
func TestEventViewReusedAcrossFilters(t *testing.T) {
	evt := Event{Kind: 1, Tags: [][]string{{"p", "a"}, {"p", "b"}}}
	v := NewEventView(&evt)
	for _, want := range []string{"a", "b"} {
		c := Filter{Tags: map[string][]string{"p": {want}}}.Compile()
		if !c.Matches(v) {
			t.Fatalf("#p %s didn't match", want)
		}
	}
	if c := (Filter{Tags: map[string][]string{"p": {"c"}}}).Compile(); c.Matches(v) {
		t.Fatal("#p c matched")
	}
}
