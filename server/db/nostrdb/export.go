package nostrdb

/*
#include "nostrdb.h"
#include <stdlib.h>
#include <stdint.h>

// grain_export_chunk walks note keys from *key to last, appending each
// note that matches filter (every note when filter is NULL) to buf as a
// JSON line. It stops when the next note won't fit, leaving *key on it.
// Returns 1 when the walk is done, 0 when buf is full, -1 when a single
// note is too big for an empty buf.
static int grain_export_chunk(struct ndb_txn *txn, struct ndb_filter *filter,
			      uint64_t *key, uint64_t last,
			      char *buf, int cap, int *used, int *count)
{
	size_t len;
	int n;

	for (; *key <= last; (*key)++) {
		struct ndb_note *note = ndb_get_note_by_key(txn, *key, &len);
		if (note == NULL)
			continue; // deleted
		if (filter && !ndb_filter_matches(filter, note))
			continue;
		// ndb_note_json counts the NUL it ends with, which becomes the
		// line's newline.
		n = ndb_note_json(note, buf + *used, cap - *used);
		if (n <= 0)
			return *used == 0 ? -1 : 0;
		*used += n;
		buf[*used - 1] = '\n';
		(*count)++;
	}
	return 1;
}
*/
import "C"
import (
	"fmt"
	"io"
	"unsafe"

	nostr "github.com/0ceanslim/grain/server/types"
)

// exportChunk is the size of the buffer Export fills per C call.
const exportChunk = 1 << 20

// Export writes every stored event that f matches (every event when f is
// nil) to w as JSON lines, the format --import reads, in the order they
// were stored. The JSON is nostrdb's stored copy, never decoded.
//
// It reads one consistent snapshot in a single read transaction, which
// doesn't block writers, so it's safe beside a running relay. progress, if
// set, is called after each chunk with the number of events written.
func (db *NDB) Export(w io.Writer, f *nostr.Filter, progress func(int)) (int, error) {
	var cf *C.struct_ndb_filter
	if f != nil {
		g := *f
		g.Limit = nil
		g.Search = ""
		var nf C.struct_ndb_filter
		if err := buildSingleNDBFilter(&nf, g); err != nil {
			return 0, err
		}
		defer C.ndb_filter_destroy(&nf)
		cf = &nf
	}

	size := exportChunk
	buf := (*C.char)(C.malloc(C.size_t(size)))
	defer func() { C.free(unsafe.Pointer(buf)) }()

	txn, err := db.BeginQuery()
	if err != nil {
		return 0, err
	}
	defer txn.EndQuery()

	key := C.uint64_t(1)
	last := C.ndb_last_note_key(&txn.txn)
	total := 0
	for {
		var used, count C.int
		rc := C.grain_export_chunk(&txn.txn, cf, &key, last, buf, C.int(size), &used, &count)
		if rc < 0 {
			// One note bigger than the buffer: grow it and retry.
			if size >= maxNoteJSON {
				return total, fmt.Errorf("note %d: %w", uint64(key), errNoteTooLarge)
			}
			C.free(unsafe.Pointer(buf))
			size *= 2
			buf = (*C.char)(C.malloc(C.size_t(size)))
			continue
		}
		if used > 0 {
			if _, err := w.Write(unsafe.Slice((*byte)(unsafe.Pointer(buf)), int(used))); err != nil {
				return total, err
			}
		}
		total += int(count)
		if progress != nil {
			progress(total)
		}
		if rc == 1 {
			return total, nil
		}
	}
}
