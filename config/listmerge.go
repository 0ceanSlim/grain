package config

import (
	"fmt"
	"strings"

	cfgType "github.com/0ceanslim/grain/config/types"
	"github.com/0ceanslim/grain/server/utils"
)

// normalizePubkeys turns hex (any case) and npub entries into lowercase
// hex, dropping repeats. An entry that is neither is an error naming field,
// so a malformed key never lands in a list where it silently matches
// nothing.
func normalizePubkeys(field string, lists ...[]string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	for _, list := range lists {
		for _, raw := range list {
			s := strings.TrimSpace(raw)
			if s == "" {
				continue
			}
			var hex string
			switch {
			case strings.HasPrefix(strings.ToLower(s), "npub1"):
				h, err := decodeNpubSafe(strings.ToLower(s))
				if err != nil {
					return nil, fmt.Errorf("%s: %q is not a valid npub", field, s)
				}
				hex = h
			default:
				hex = strings.ToLower(s)
				if !utils.IsHexPubkey(hex) {
					return nil, fmt.Errorf("%s: %q is not a 64-character hex pubkey or npub", field, s)
				}
			}
			if !seen[hex] {
				seen[hex] = true
				out = append(out, hex)
			}
		}
	}
	return out, nil
}

// mergeList applies the edit an admin made from base to next onto current:
// entries removed from base go, entries added to it join, and entries that
// reached current since the page loaded (another client, an automatic ban)
// stay. With no base it is next as given.
func mergeList(current, base, next []string, haveBase bool) []string {
	if !haveBase {
		return next
	}
	in := func(list []string) map[string]bool {
		m := make(map[string]bool, len(list))
		for _, v := range list {
			m[v] = true
		}
		return m
	}
	baseSet, nextSet := in(base), in(next)
	out := []string{}
	seen := map[string]bool{}
	for _, v := range current {
		if baseSet[v] && !nextSet[v] {
			continue // removed in the form
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	for _, v := range next {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// prepareWhitelist normalizes cfg's pubkeys and, given the form's starting
// point, merges its list edits onto current.
func prepareWhitelist(cfg cfgType.WhitelistConfig, base *cfgType.WhitelistConfig, current cfgType.WhitelistConfig) (cfgType.WhitelistConfig, error) {
	next, err := normalizePubkeys("pubkey_whitelist.pubkeys", cfg.PubkeyWhitelist.Pubkeys, cfg.PubkeyWhitelist.Npubs)
	if err != nil {
		return cfg, err
	}
	for i, d := range cfg.DomainWhitelist.Domains {
		cfg.DomainWhitelist.Domains[i] = strings.ToLower(strings.TrimSpace(d))
	}
	if base == nil {
		cfg.PubkeyWhitelist.Pubkeys, cfg.PubkeyWhitelist.Npubs = next, nil
		return cfg, nil
	}
	cur, _ := normalizeLenient(current.PubkeyWhitelist.Pubkeys, current.PubkeyWhitelist.Npubs)
	was, _ := normalizeLenient(base.PubkeyWhitelist.Pubkeys, base.PubkeyWhitelist.Npubs)
	cfg.PubkeyWhitelist.Pubkeys = mergeList(cur, was, next, true)
	cfg.PubkeyWhitelist.Npubs = nil
	cfg.KindWhitelist.Kinds = mergeList(current.KindWhitelist.Kinds, base.KindWhitelist.Kinds, cfg.KindWhitelist.Kinds, true)
	cfg.DomainWhitelist.Domains = mergeList(current.DomainWhitelist.Domains, base.DomainWhitelist.Domains, cfg.DomainWhitelist.Domains, true)
	return cfg, nil
}

// prepareBlacklist is prepareWhitelist for blacklist.yml's lists.
func prepareBlacklist(cfg cfgType.BlacklistConfig, base *cfgType.BlacklistConfig, current cfgType.BlacklistConfig) (cfgType.BlacklistConfig, error) {
	banned, err := normalizePubkeys("permanent_blacklist_pubkeys", cfg.PermanentBlacklistPubkeys, cfg.PermanentBlacklistNpubs)
	if err != nil {
		return cfg, err
	}
	authors, err := normalizePubkeys("mutelist_authors", cfg.MuteListAuthors)
	if err != nil {
		return cfg, err
	}
	cfg.PermanentBanWords = trimWords(cfg.PermanentBanWords)
	cfg.TempBanWords = trimWords(cfg.TempBanWords)
	if base == nil {
		cfg.PermanentBlacklistPubkeys, cfg.PermanentBlacklistNpubs, cfg.MuteListAuthors = banned, nil, authors
		return cfg, nil
	}
	cur, _ := normalizeLenient(current.PermanentBlacklistPubkeys, current.PermanentBlacklistNpubs)
	was, _ := normalizeLenient(base.PermanentBlacklistPubkeys, base.PermanentBlacklistNpubs)
	cfg.PermanentBlacklistPubkeys = mergeList(cur, was, banned, true)
	cfg.PermanentBlacklistNpubs = nil
	curA, _ := normalizeLenient(current.MuteListAuthors)
	wasA, _ := normalizeLenient(base.MuteListAuthors)
	cfg.MuteListAuthors = mergeList(curA, wasA, authors, true)
	cfg.PermanentBanWords = mergeList(current.PermanentBanWords, trimWords(base.PermanentBanWords), cfg.PermanentBanWords, true)
	cfg.TempBanWords = mergeList(current.TempBanWords, trimWords(base.TempBanWords), cfg.TempBanWords, true)
	return cfg, nil
}

// normalizeLenient is normalizePubkeys for lists already on disk: broken
// entries are skipped rather than failing the save.
func normalizeLenient(lists ...[]string) ([]string, error) {
	var good [][]string
	for _, l := range lists {
		var keep []string
		for _, s := range l {
			if n, err := normalizePubkeys("", []string{s}); err == nil {
				keep = append(keep, n...)
			}
		}
		good = append(good, keep)
	}
	return normalizePubkeys("", good...)
}

func trimWords(words []string) []string {
	out := []string{}
	for _, w := range words {
		if w = strings.TrimSpace(w); w != "" {
			out = append(out, w)
		}
	}
	return out
}
