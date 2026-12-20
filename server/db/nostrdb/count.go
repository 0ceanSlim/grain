package nostrdb

/*
#include "nostrdb.h"
#include <stdlib.h>
#include <stdint.h>

// COUNT runs as one nostrdb visitor query: the plan walks its index and
// matches each note in C, and the visitor counts. With several filters
// the visitor collects note keys instead, so a note two filters match is
// counted once.
struct grain_count {
	uint64_t cap;   // stop at this many visits
	uint64_t n;     // visits so far
	uint64_t *keys; // collected keys, when collecting
	int collect;
	int oom;
};

static enum ndb_visitor_action grain_count_visit(void *ctx, struct ndb_query_result *res)
{
	struct grain_count *c = ctx;
	if (c->collect)
		c->keys[c->n] = res->note_id;
	c->n++;
	return c->n >= c->cap ? NDB_VISITOR_STOP : NDB_VISITOR_CONT;
}

static int grain_cmp_u64(const void *a, const void *b)
{
	uint64_t x = *(const uint64_t *)a, y = *(const uint64_t *)b;
	return x < y ? -1 : x > y;
}

// grain_count runs the filters and sets *count to how many distinct notes
// they match, stopping at cap. *capped is set when it stopped there.
// Returns 0 on failure.
static int grain_count(struct ndb_txn *txn, struct ndb_filter *filters,
		       int num_filters, uint64_t cap, uint64_t *count,
		       int *capped)
{
	struct grain_count c = { .cap = cap };
	uint64_t i, uniq;
	int rc;

	if (num_filters > 1) {
		c.collect = 1;
		c.keys = malloc(cap * sizeof(uint64_t));
		if (c.keys == NULL)
			return 0;
	}

	// A visitor that stops makes the query report failure.
	rc = ndb_query_visit(txn, filters, num_filters, grain_count_visit, &c);
	*capped = c.n >= cap;
	if (!rc && !*capped) {
		free(c.keys);
		return 0;
	}

	if (c.collect) {
		qsort(c.keys, c.n, sizeof(uint64_t), grain_cmp_u64);
		uniq = 0;
		for (i = 0; i < c.n; i++) {
			if (i == 0 || c.keys[i] != c.keys[i - 1])
				uniq++;
		}
		free(c.keys);
		*count = uniq;
	} else {
		*count = c.n;
	}
	return 1;
}
*/
import "C"
import (
	"fmt"
	"unsafe"

	nostr "github.com/0ceanslim/grain/server/types"
	"github.com/0ceanslim/grain/server/utils/log"
)

// countHardCap bounds the work of one COUNT. A count that reaches it is
// reported as the cap, `approximate: true` per NIP-45.
const countHardCap = 1_000_000

// CountFiltered returns how many stored events match any of filters,
// counted inside nostrdb with no events copied out (#116). Each event is
// counted once however many filters match it. The bool is true only when
// the count reached countHardCap: with several filters that cap applies
// to their matches before overlaps are taken out.
//
// Filter limits are ignored: NIP-45 counts every match.
func (db *NDB) CountFiltered(filters []nostr.Filter) (int, bool, error) {
	if len(filters) == 0 {
		return 0, false, nil
	}

	cFilters := (*[1 << 16]C.struct_ndb_filter)(C.calloc(C.size_t(len(filters)), C.size_t(unsafe.Sizeof(C.struct_ndb_filter{}))))
	if cFilters == nil {
		return 0, false, fmt.Errorf("out of memory")
	}
	defer C.free(unsafe.Pointer(cFilters))

	built := 0
	for i, f := range filters {
		f.Limit = nil
		f.Search = ""
		if err := buildSingleNDBFilter(&cFilters[built], f); err != nil {
			log.DBQuery().Warn("Dropping unconvertible filter from COUNT",
				"index", i, "error", err)
			continue
		}
		built++
	}
	defer func() {
		for i := 0; i < built; i++ {
			C.ndb_filter_destroy(&cFilters[i])
		}
	}()
	if built == 0 {
		return 0, false, fmt.Errorf("failed to build ndb filters: no convertible filters in request")
	}

	txn, err := db.BeginQuery()
	if err != nil {
		return 0, false, err
	}
	defer txn.EndQuery()

	var count C.uint64_t
	var capped C.int
	if C.grain_count(&txn.txn, &cFilters[0], C.int(built), countHardCap, &count, &capped) == 0 {
		return 0, false, fmt.Errorf("ndb count query failed")
	}

	approximate := capped != 0
	total := int(count)
	if approximate {
		total = countHardCap
	}
	log.DBQuery().Debug("Count completed",
		"filter_count", built,
		"total", total,
		"approximate", approximate)
	return total, approximate, nil
}
