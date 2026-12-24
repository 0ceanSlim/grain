package config

import (
	"errors"
	"slices"
	"testing"

	cfgType "github.com/0ceanslim/grain/config/types"
)

func newTestCache() *PubkeyCache {
	return &PubkeyCache{whitelistDomainPubkeys: map[string]map[string]bool{}}
}

// An outage at a whitelisted domain must not turn its members into
// strangers: the next purge would delete their history.
func TestRefreshWhitelist_DomainOutageKeepsMembers(t *testing.T) {
	oldCfg, oldFetch := whitelistCfg, fetchDomainPubkeys
	t.Cleanup(func() { whitelistCfg, fetchDomainPubkeys = oldCfg, oldFetch })
	whitelistCfg = &cfgType.WhitelistConfig{}
	whitelistCfg.PubkeyWhitelist.Pubkeys = []string{"direct"}
	whitelistCfg.DomainWhitelist.Domains = []string{"a.test"}
	members, down := []string{"m1", "m2"}, true
	fetchDomainPubkeys = func(string) ([]string, error) {
		if down {
			return nil, errors.New("unreachable")
		}
		return members, nil
	}
	want := func(pc *PubkeyCache, complete bool, pks ...string) {
		t.Helper()
		got := pc.GetWhitelistedPubkeys()
		slices.Sort(got)
		if !slices.Equal(got, pks) {
			t.Errorf("whitelisted = %v, want %v", got, pks)
		}
		if err := pc.WhitelistComplete(); (err == nil) != complete {
			t.Errorf("WhitelistComplete() = %v, want complete=%v", err, complete)
		}
	}

	pc := newTestCache()
	want(pc, false) // nothing loaded yet

	pc.RefreshWhitelist()
	want(pc, false, "direct") // never reached the domain

	down = false
	pc.RefreshWhitelist()
	want(pc, true, "direct", "m1", "m2")

	down = true
	pc.RefreshWhitelist()
	want(pc, true, "direct", "m1", "m2") // outage: last list stands

	down, members = false, []string{"m2"}
	pc.RefreshWhitelist()
	want(pc, true, "direct", "m2") // a real removal still counts

	down = true
	whitelistCfg.DomainWhitelist.Domains = nil
	pc.RefreshWhitelist()
	want(pc, true, "direct") // so does removing the domain
}
