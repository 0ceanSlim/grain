package server

import (
	"os"
	"testing"
)

// Flags main handles after HandleArgs must get past it when they come
// first. HandleArgs exits the process on a flag it doesn't know, which is
// how "grain --export file" failed while "grain --data-dir x --export
// file" worked.
func TestHandleArgsPassesThroughMainFlags(t *testing.T) {
	old := os.Args
	t.Cleanup(func() { os.Args = old })
	for _, flag := range []string{"--data-dir", "--import", "--export", "--kinds",
		"--authors", "--since", "--until", "--delete", "--delete-file"} {
		os.Args = []string{"grain", flag, "x"}
		if HandleArgs() {
			t.Errorf("%s: HandleArgs handled it, want it left for main", flag)
		}
	}
}
