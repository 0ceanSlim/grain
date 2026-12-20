package nostrdb

/*
#include "nostrdb.h"
#include <stdlib.h>
#include <stdint.h>
#include <string.h>
#include "grain_note.h"

// One negentropy item, laid out as negentropy.Item: created_at, then id.
struct grain_neg_item {
	uint64_t ts;
	unsigned char id[32];
};

struct grain_neg_ctx {
	struct grain_neg_item *items;
	uint64_t n, alloc, cap;
	int oom;

	int64_t now;
	const uint64_t *hidden_kinds;
	int num_hidden;
	const char *authed;        // hex pubkey, or NULL
	const unsigned char *authed_id;
};

static enum ndb_visitor_action grain_neg_visit(void *ctx, struct ndb_query_result *res)
{
	struct grain_neg_ctx *c = ctx;
	struct ndb_note *note = res->note;
	uint32_t kind = ndb_note_kind(note);
	int64_t exp;
	int i;

	// a gift wrap is only its p-tagged recipient's to see
	for (i = 0; i < c->num_hidden; i++) {
		if (c->hidden_kinds[i] == kind) {
			if (c->authed == NULL ||
			    !grain_note_has_tag(note, "p", c->authed, c->authed_id))
				return NDB_VISITOR_CONT;
			break;
		}
	}
	if (grain_note_expiration(note, &exp) == 1 && exp <= c->now)
		return NDB_VISITOR_CONT;

	if (c->n == c->alloc) {
		uint64_t want = c->alloc ? c->alloc * 2 : 1024;
		if (want > c->cap + 1)
			want = c->cap + 1;
		struct grain_neg_item *grown = realloc(c->items, want * sizeof(*grown));
		if (grown == NULL) {
			c->oom = 1;
			return NDB_VISITOR_STOP;
		}
		c->items = grown;
		c->alloc = want;
	}
	c->items[c->n].ts = ndb_note_created_at(note);
	memcpy(c->items[c->n].id, ndb_note_id(note), 32);
	c->n++;
	// one past the cap says there are too many
	return c->n > c->cap ? NDB_VISITOR_STOP : NDB_VISITOR_CONT;
}

static int grain_neg_collect(struct ndb_txn *txn, struct ndb_filter *filter,
			     struct grain_neg_ctx *c)
{
	int rc = ndb_query_visit(txn, filter, 1, grain_neg_visit, c);
	// a visitor that stops makes the query report failure
	return rc || (c->n > c->cap && !c->oom);
}
*/
import "C"
import (
	"encoding/hex"
	"errors"
	"fmt"
	"unsafe"

	"github.com/0ceanslim/grain/server/negentropy"
	nostr "github.com/0ceanslim/grain/server/types"
)

// NegentropyItems copies C items straight into negentropy.Items.
func init() {
	if unsafe.Sizeof(negentropy.Item{}) != unsafe.Sizeof(C.struct_grain_neg_item{}) ||
		unsafe.Offsetof(negentropy.Item{}.ID) != unsafe.Offsetof(C.struct_grain_neg_item{}.id) {
		panic("negentropy.Item and grain_neg_item layouts differ")
	}
}

// ErrTooManyItems is returned by NegentropyItems when the filter matches
// more events than the caller allows.
var ErrTooManyItems = errors.New("too many matching events")

// NegentropyItems returns the created_at and id of every stored event that
// f matches, for a NIP-77 negentropy session, unsorted. The filter's limit
// is ignored: a sync covers everything the filter matches.
//
// It leaves out what a REQ wouldn't serve: expired events (NIP-40), and
// events of hiddenKinds not p-tagged with authed (NIP-17 gift wraps; authed
// is the connection's AUTHed pubkey, or empty). Past max matches it stops
// and returns ErrTooManyItems.
func (db *NDB) NegentropyItems(f nostr.Filter, max int, now int64, hiddenKinds []int, authed string) ([]negentropy.Item, error) {
	f.Limit = nil
	f.Search = ""

	var nf C.struct_ndb_filter
	if err := buildSingleNDBFilter(&nf, f); err != nil {
		return nil, err
	}
	defer C.ndb_filter_destroy(&nf)

	ctx := (*C.struct_grain_neg_ctx)(C.calloc(1, C.size_t(unsafe.Sizeof(C.struct_grain_neg_ctx{}))))
	if ctx == nil {
		return nil, fmt.Errorf("out of memory")
	}
	defer C.free(unsafe.Pointer(ctx))
	ctx.cap = C.uint64_t(max)
	ctx.now = C.int64_t(now)

	if len(hiddenKinds) > 0 {
		kinds := (*C.uint64_t)(C.malloc(C.size_t(8 * len(hiddenKinds))))
		defer C.free(unsafe.Pointer(kinds))
		ks := unsafe.Slice(kinds, len(hiddenKinds))
		for i, k := range hiddenKinds {
			ks[i] = C.uint64_t(k)
		}
		ctx.hidden_kinds = kinds
		ctx.num_hidden = C.int(len(hiddenKinds))
	}
	if authed != "" {
		cAuthed := C.CString(authed)
		defer C.free(unsafe.Pointer(cAuthed))
		ctx.authed = cAuthed
		if len(authed) == 64 && isLowerHex(authed) {
			id := (*C.uchar)(C.malloc(32))
			defer C.free(unsafe.Pointer(id))
			hex.Decode(unsafe.Slice((*byte)(unsafe.Pointer(id)), 32), []byte(authed))
			ctx.authed_id = id
		}
	}

	txn, err := db.BeginQuery()
	if err != nil {
		return nil, err
	}
	ok := C.grain_neg_collect(&txn.txn, &nf, ctx)
	txn.EndQuery()
	defer C.free(unsafe.Pointer(ctx.items))

	switch {
	case ctx.oom != 0:
		return nil, fmt.Errorf("out of memory collecting negentropy items")
	case ok == 0:
		return nil, fmt.Errorf("ndb negentropy query failed")
	case uint64(ctx.n) > uint64(max):
		return nil, ErrTooManyItems
	}

	n := int(ctx.n)
	items := make([]negentropy.Item, n)
	if n > 0 {
		src := unsafe.Slice((*negentropy.Item)(unsafe.Pointer(ctx.items)), n)
		copy(items, src)
	}
	return items, nil
}
