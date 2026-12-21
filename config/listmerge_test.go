package config

import (
	"reflect"
	"strings"
	"testing"

	cfgType "github.com/0ceanslim/grain/config/types"
)

const (
	hexA = "aa00000000000000000000000000000000000000000000000000000000000000"
	hexB = "bb00000000000000000000000000000000000000000000000000000000000000"
	hexC = "cc00000000000000000000000000000000000000000000000000000000000000"
)

func TestMergeListKeepsConcurrentAdds(t *testing.T) {
	current := []string{"a", "b", "c"} // c arrived after the page loaded
	base := []string{"a", "b"}
	next := []string{"a", "d"} // removed b, added d
	got := mergeList(current, base, next, true)
	if !reflect.DeepEqual(got, []string{"a", "c", "d"}) {
		t.Fatalf("merge = %v, want [a c d]", got)
	}
	if got := mergeList(current, nil, next, false); !reflect.DeepEqual(got, next) {
		t.Fatalf("no base: %v, want next as given", got)
	}
}

func TestNormalizePubkeys(t *testing.T) {
	got, err := normalizePubkeys("f", []string{strings.ToUpper(hexA), hexA, " " + hexB + " "})
	if err != nil || !reflect.DeepEqual(got, []string{hexA, hexB}) {
		t.Fatalf("got %v, %v", got, err)
	}
	if _, err := normalizePubkeys("f", []string{"abc"}); err == nil {
		t.Fatalf("short hex accepted")
	}
}

func TestPrepareWhitelistMerges(t *testing.T) {
	var current, base, next cfgType.WhitelistConfig
	current.PubkeyWhitelist.Pubkeys = []string{hexA, hexB, hexC} // C added via allowpubkey
	base.PubkeyWhitelist.Pubkeys = []string{hexA, hexB}
	next.PubkeyWhitelist.Pubkeys = []string{hexA} // admin removed B
	out, err := prepareWhitelist(next, &base, current)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(out.PubkeyWhitelist.Pubkeys, []string{hexA, hexC}) {
		t.Fatalf("pubkeys = %v, want [A C]", out.PubkeyWhitelist.Pubkeys)
	}
	next.PubkeyWhitelist.Pubkeys = []string{"not-a-key"}
	if _, err := prepareWhitelist(next, &base, current); err == nil {
		t.Fatalf("bad pubkey accepted")
	}
}

func TestContainsWordIgnoresCase(t *testing.T) {
	if !containsWord(strings.ToLower("Buy NOW cheap"), "buy now") {
		t.Fatalf("case-insensitive match failed")
	}
	if containsWord("anything", "  ") {
		t.Fatalf("blank word matched")
	}
}
