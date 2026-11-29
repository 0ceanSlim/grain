package server

import (
	"sync"

	nostr "github.com/0ceanslim/grain/server/types"
)

// subIndex files every live subscription's filters by their most selective
// exact field (see CompiledFilter.IndexKey), so BroadcastEvent looks at the
// filters an event could match instead of every filter of every client.
// Before it, each stored event was matched against all subscriptions, and
// on the bench's fan-out test (1000 subscribers) that alone held a slow
// box's CPU and put live delivery seconds behind (#123).
type subIndex struct {
	mu      sync.RWMutex
	ids     map[string]refSet
	authors map[string]refSet
	tags    map[tagKey]refSet
	kinds   map[int]refSet
	all     refSet // filters with no exact field: checked against every event
}

// subRef is one filter of one subscription.
type subRef struct {
	sub    *subscription
	filter int
}

type refSet map[subRef]struct{}

type tagKey struct{ name, value string }

var liveSubs = newSubIndex()

func newSubIndex() *subIndex {
	return &subIndex{
		ids:     make(map[string]refSet),
		authors: make(map[string]refSet),
		tags:    make(map[tagKey]refSet),
		kinds:   make(map[int]refSet),
		all:     make(refSet),
	}
}

func addRef[K comparable](m map[K]refSet, k K, r subRef) {
	set := m[k]
	if set == nil {
		set = make(refSet)
		m[k] = set
	}
	set[r] = struct{}{}
}

func dropRef[K comparable](m map[K]refSet, k K, r subRef) {
	if set := m[k]; set != nil {
		delete(set, r)
		if len(set) == 0 {
			delete(m, k)
		}
	}
}

// visit files (add) or unfiles (remove) each of sub's filters.
func (x *subIndex) visit(sub *subscription, add bool) {
	for i := range sub.compiled {
		r := subRef{sub: sub, filter: i}
		key := sub.compiled[i].IndexKey()
		switch {
		case key.Field == "":
			if add {
				x.all[r] = struct{}{}
			} else {
				delete(x.all, r)
			}
		case key.Field == "kinds":
			for _, k := range key.Kinds {
				if add {
					addRef(x.kinds, k, r)
				} else {
					dropRef(x.kinds, k, r)
				}
			}
		default:
			for _, v := range key.Values {
				switch key.Field {
				case "ids":
					if add {
						addRef(x.ids, v, r)
					} else {
						dropRef(x.ids, v, r)
					}
				case "authors":
					if add {
						addRef(x.authors, v, r)
					} else {
						dropRef(x.authors, v, r)
					}
				default: // "#<tag>"
					tk := tagKey{name: key.Field[1:], value: v}
					if add {
						addRef(x.tags, tk, r)
					} else {
						dropRef(x.tags, tk, r)
					}
				}
			}
		}
	}
}

// replace swaps a subscription's old version (nil for a new one) for its
// new version (nil when it ends).
func (x *subIndex) replace(old, new *subscription) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if old != nil {
		x.visit(old, false)
	}
	if new != nil {
		x.visit(new, true)
	}
}

// matching returns each subscription with a filter that matches the event,
// once.
func (x *subIndex) matching(view *nostr.EventView) []*subscription {
	evt := view.Event
	var out []*subscription
	var hit map[*subscription]struct{}
	try := func(set refSet) {
		for r := range set {
			if hit != nil {
				if _, done := hit[r.sub]; done {
					continue
				}
			}
			if r.sub.compiled[r.filter].Matches(view) {
				if hit == nil {
					hit = make(map[*subscription]struct{})
				}
				hit[r.sub] = struct{}{}
				out = append(out, r.sub)
			}
		}
	}

	x.mu.RLock()
	defer x.mu.RUnlock()
	try(x.ids[evt.ID])
	try(x.authors[evt.PubKey])
	try(x.kinds[evt.Kind])
	for _, tag := range evt.Tags {
		if len(tag) >= 2 {
			try(x.tags[tagKey{name: tag[0], value: tag[1]}])
		}
	}
	try(x.all)
	return out
}
