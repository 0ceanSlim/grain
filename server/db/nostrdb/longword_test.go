package nostrdb

import (
	"context"
	"strings"
	"testing"
)

// A word too long for an index key, a Cashu token say, isn't a write
// failure, and the words around it stay searchable.
func TestTextSearchSkipsOverlongWords(t *testing.T) {
	db := openTempDB(t)
	priv, pub := newTestKey(t)
	before := db.WriteErrorCount()
	for i, n := range []int{100, 440, 460, 480, 500, 600, 1200, 5000} {
		content := "before " + strings.Repeat("x", n) + " after"
		evt := signEvent(t, priv, pub, 1, content, nil, 1700000000+int64(i))
		if err := db.StoreEvent(context.Background(), evt); err != nil {
			t.Fatalf("%d bytes: %v", n, err)
		}
		if !present(t, db, evt.ID) {
			t.Fatalf("%d bytes: not stored", n)
		}
	}
	for _, w := range []string{"before", "after"} {
		if got := searchEventually(t, db, w, 1, 8); len(got) != 8 {
			t.Errorf("%q found %d of 8 notes", w, len(got))
		}
	}
	if got := db.WriteErrorCount() - before; got != 0 {
		t.Errorf("%d write errors for notes that were stored", got)
	}
}
