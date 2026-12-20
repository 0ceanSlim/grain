package server

import (
	"strings"
	"testing"
)

func TestParseExportArgs(t *testing.T) {
	pk := strings.Repeat("ab", 32)
	file, f, err := ParseExportArgs([]string{"--data-dir", "/x", "--export", "out.jsonl",
		"--kinds", "1, 7", "--authors", strings.ToUpper(pk), "--since", "100", "--until", "200"})
	if err != nil || file != "out.jsonl" || f == nil {
		t.Fatalf("got %q %v %v", file, f, err)
	}
	if len(f.Kinds) != 2 || f.Kinds[1] != 7 || f.Authors[0] != pk ||
		f.Since.Unix() != 100 || f.Until.Unix() != 200 {
		t.Errorf("filter: %+v", f)
	}

	if file, f, err := ParseExportArgs([]string{"--export", "-"}); err != nil || file != "-" || f != nil {
		t.Errorf("plain export: %q %v %v", file, f, err)
	}
	if file, _, err := ParseExportArgs([]string{"--import", "x"}); err != nil || file != "" {
		t.Errorf("no export: %q %v", file, err)
	}
	for _, bad := range [][]string{
		{"--export"},
		{"--export", "x", "--kinds", "one"},
		{"--export", "x", "--authors", "abc"},
		{"--export", "x", "--since", "-5"},
		{"--kinds", "1"},
	} {
		if _, _, err := ParseExportArgs(bad); err == nil {
			t.Errorf("%v: no error", bad)
		}
	}
}
