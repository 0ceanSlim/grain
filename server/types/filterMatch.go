package relay

import "strings"

// fullHexLen is the length of a hex event id or pubkey.
const fullHexLen = 64

// CompiledFilter is a Filter prepared for matching many events, as live
// fan-out does: every stored event is checked against every subscription.
// Filter.MatchesEvent scans its lists for each event, so a home feed of a
// few hundred authors costs a few hundred string compares per event per
// subscriber; on the bench's fan-out test that scan was most of grain's CPU
// (#123). Here ids, authors and tag values are hash sets and since/until are
// plain seconds. It matches exactly the events MatchesEvent matches.
type CompiledFilter struct {
	ids, authors hexSet
	kinds        []int
	since, until int64
	hasSince     bool
	hasUntil     bool
	search       string // lowercased
	tags         []tagCond
}

// hexSet holds full-length values for exact lookup and shorter ones, kept
// as prefixes (see ParseFilter), for a scan.
type hexSet struct {
	active   bool
	full     map[string]struct{}
	fullList []string
	prefixes []string
}

type tagCond struct {
	name   string
	values map[string]struct{}
	list   []string
}

func newHexSet(values []string) hexSet {
	if len(values) == 0 {
		return hexSet{}
	}
	s := hexSet{active: true}
	for _, v := range values {
		switch {
		case len(v) == fullHexLen:
			if s.full == nil {
				s.full = make(map[string]struct{}, len(values))
			}
			if _, dup := s.full[v]; !dup {
				s.full[v] = struct{}{}
				s.fullList = append(s.fullList, v)
			}
		case len(v) < fullHexLen:
			s.prefixes = append(s.prefixes, v)
		}
		// Longer than an id can't match anything, as in MatchesEvent.
	}
	return s
}

func (s *hexSet) matches(v string) bool {
	if !s.active {
		return true
	}
	if len(v) >= fullHexLen {
		if _, ok := s.full[v[:fullHexLen]]; ok {
			return true
		}
	}
	for _, p := range s.prefixes {
		if len(v) >= len(p) && v[:len(p)] == p {
			return true
		}
	}
	return false
}

// Compile prepares the filter for repeated matching.
func (f Filter) Compile() CompiledFilter {
	c := CompiledFilter{
		ids:     newHexSet(f.IDs),
		authors: newHexSet(f.Authors),
		kinds:   f.Kinds,
	}
	if f.Since != nil {
		c.hasSince = true
		c.since = f.Since.Unix()
		if f.Since.Nanosecond() > 0 {
			c.since++ // created_at is whole seconds
		}
	}
	if f.Until != nil {
		c.hasUntil = true
		c.until = f.Until.Unix()
	}
	if f.Search != "" {
		c.search = strings.ToLower(f.Search)
	}
	for key, values := range f.Tags {
		if len(values) == 0 {
			continue
		}
		cond := tagCond{name: TagFilterName(key), values: make(map[string]struct{}, len(values))}
		for _, v := range values {
			if _, dup := cond.values[v]; !dup {
				cond.values[v] = struct{}{}
				cond.list = append(cond.list, v)
			}
		}
		c.tags = append(c.tags, cond)
	}
	return c
}

// CompileFilters compiles each filter in order.
func CompileFilters(filters []Filter) []CompiledFilter {
	out := make([]CompiledFilter, len(filters))
	for i, f := range filters {
		out[i] = f.Compile()
	}
	return out
}

// EventView is an event being matched against many filters. Its tag index
// and lowercased content are built once, on first use.
type EventView struct {
	Event   *Event
	tags    map[string][]string
	lowered string
	hasLow  bool
}

// NewEventView wraps evt for matching. evt must not change while in use.
func NewEventView(evt *Event) *EventView {
	return &EventView{Event: evt}
}

func (v *EventView) tagValues(name string) []string {
	if v.tags == nil {
		v.tags = make(map[string][]string)
		for _, tag := range v.Event.Tags {
			if len(tag) >= 2 {
				v.tags[tag[0]] = append(v.tags[tag[0]], tag[1])
			}
		}
	}
	return v.tags[name]
}

func (v *EventView) content() string {
	if !v.hasLow {
		v.lowered = strings.ToLower(v.Event.Content)
		v.hasLow = true
	}
	return v.lowered
}

// Matches reports whether the event satisfies the filter, cheapest checks
// first.
func (c *CompiledFilter) Matches(v *EventView) bool {
	evt := v.Event
	if len(c.kinds) > 0 {
		matched := false
		for _, k := range c.kinds {
			if evt.Kind == k {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if c.hasSince && evt.CreatedAt < c.since {
		return false
	}
	if c.hasUntil && evt.CreatedAt > c.until {
		return false
	}
	if !c.ids.matches(evt.ID) || !c.authors.matches(evt.PubKey) {
		return false
	}
	for i := range c.tags {
		cond := &c.tags[i]
		matched := false
		for _, val := range v.tagValues(cond.name) {
			if _, ok := cond.values[val]; ok {
				matched = true
				break
			}
		}
		if !matched {
			return false
		}
	}
	if c.search != "" && !strings.Contains(v.content(), c.search) {
		return false
	}
	return true
}

// IndexKey says where a fan-out index can file a compiled filter so that
// an event only meets the filters it could match. Field is "ids",
// "authors" or "#<tag name>", and the filter goes under each of Values; or
// Field is "kinds" and it goes under each of Kinds; or Field is "" and every
// event must be checked against it.
type IndexKey struct {
	Field  string
	Values []string
	Kinds  []int
}

// IndexKey picks the most selective exact field: ids, then authors, then
// the tag with the fewest values, then kinds. An event the filter matches
// always carries one of the values it is filed under. ids or authors with a
// prefix in the list can't be looked up exactly, so they are skipped.
func (c *CompiledFilter) IndexKey() IndexKey {
	if c.ids.active && len(c.ids.prefixes) == 0 {
		return IndexKey{Field: "ids", Values: c.ids.fullList}
	}
	if c.authors.active && len(c.authors.prefixes) == 0 {
		return IndexKey{Field: "authors", Values: c.authors.fullList}
	}
	if len(c.tags) > 0 {
		best := &c.tags[0]
		for i := range c.tags[1:] {
			if t := &c.tags[i+1]; len(t.list) < len(best.list) {
				best = t
			}
		}
		return IndexKey{Field: "#" + best.name, Values: best.list}
	}
	if len(c.kinds) > 0 {
		return IndexKey{Field: "kinds", Kinds: c.kinds}
	}
	return IndexKey{}
}
