package nostrdb

/*
#include "nostrdb.h"
#include <stdlib.h>
#include <string.h>
#include <stdint.h>

// grain_fill_hits copies what ordering a result needs (key, created_at,
// id) out of n query results in one cgo call.
static void grain_fill_hits(struct ndb_query_result *res, int n,
			    uint64_t *keys, int64_t *created, unsigned char *ids)
{
	int i;
	for (i = 0; i < n; i++) {
		keys[i] = res[i].note_id;
		created[i] = (int64_t)ndb_note_created_at(res[i].note);
		memcpy(ids + 32 * i, ndb_note_id(res[i].note), 32);
	}
}

// grain_parse_int64 parses s the way Go's strconv.ParseInt(s, 10, 64)
// does: an optional sign, then one or more digits, no overflow.
static int grain_parse_int64(const char *s, int64_t *out)
{
	int neg = 0;
	uint64_t v = 0, lim;

	if (*s == '+' || *s == '-') {
		neg = (*s == '-');
		s++;
	}
	if (*s == 0)
		return 0;
	lim = neg ? (uint64_t)INT64_MAX + 1 : (uint64_t)INT64_MAX;
	for (; *s; s++) {
		if (*s < '0' || *s > '9')
			return 0;
		if (v > (lim - (uint64_t)(*s - '0')) / 10)
			return 0;
		v = v * 10 + (uint64_t)(*s - '0');
	}
	*out = neg ? (int64_t)(0 - v) : (int64_t)v;
	return 1;
}

// grain_note_expiration finds the note's first NIP-40 expiration tag.
// Returns 0 when there is none, 1 with *out set when its value parses,
// and -1 when it doesn't (treated as no expiration).
static int grain_note_expiration(struct ndb_note *note, int64_t *out)
{
	struct ndb_iterator iter;
	struct ndb_str k, v;

	ndb_tags_iterate_start(note, &iter);
	while (ndb_tags_iterate_next(&iter)) {
		if (ndb_tag_count(iter.tag) < 2)
			continue;
		k = ndb_iter_tag_str(&iter, 0);
		if (k.flag == NDB_PACKED_ID || strcmp(k.str, "expiration") != 0)
			continue;
		v = ndb_iter_tag_str(&iter, 1);
		if (v.flag == NDB_PACKED_ID)
			return -1;
		return grain_parse_int64(v.str, out) ? 1 : -1;
	}
	return 0;
}

// grain_note_has_tag reports whether the note has a tag [name, value, ...].
// value is given both as text and, when it is a 64-char lowercase hex id,
// as its 32 bytes (id may be NULL), since nostrdb packs such values.
static int grain_note_has_tag(struct ndb_note *note, const char *name,
			      const char *value, const unsigned char *id)
{
	struct ndb_iterator iter;
	struct ndb_str k, v;

	ndb_tags_iterate_start(note, &iter);
	while (ndb_tags_iterate_next(&iter)) {
		if (ndb_tag_count(iter.tag) < 2)
			continue;
		k = ndb_iter_tag_str(&iter, 0);
		if (k.flag == NDB_PACKED_ID || strcmp(k.str, name) != 0)
			continue;
		v = ndb_iter_tag_str(&iter, 1);
		if (v.flag == NDB_PACKED_ID) {
			if (id != NULL && memcmp(v.id, id, 32) == 0)
				return 1;
		} else if (strcmp(v.str, value) == 0) {
			return 1;
		}
	}
	return 0;
}
*/
import "C"
import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"unsafe"

	nostr "github.com/0ceanslim/grain/server/types"
	"github.com/0ceanslim/grain/server/utils/log"
)

// streamPageSize is how many notes StreamQuery renders per read
// transaction before it releases the transaction and hands them on.
const streamPageSize = 64

// noteHit is one query match: what ordering needs, plus the note itself,
// which is only valid inside the transaction that found it.
type noteHit struct {
	key       uint64
	createdAt int64
	id        [32]byte
	note      *C.struct_ndb_note
}

// queryHits runs the (non-search) filters within txn. Each filter gets its
// own limit, capped at limit (#124). The result is their union, newest
// first, same-second matches lowest id first as NIP-01 orders them, each
// note once.
func (txn *Txn) queryHits(filters []nostr.Filter, limit int) ([]noteHit, error) {
	// NIP-01: a filter with limit 0 asks for no stored events, only live
	// ones, and nostrdb would read 0 as no limit.
	wanted := make([]nostr.Filter, 0, len(filters))
	for _, f := range filters {
		if f.Limit == nil || *f.Limit != 0 {
			wanted = append(wanted, f)
		}
	}
	filters = wanted
	if len(filters) == 0 {
		return nil, nil
	}

	if limit <= 0 {
		limit = 1000
	}
	if limit > maxQueryResults {
		limit = maxQueryResults
	}

	// A filter that fails to convert (a malformed #q address, say) is
	// dropped with a warning: one bad filter shouldn't sink the client's
	// valid ones. Only an all-bad request errors.
	var hits []noteHit
	var seen map[uint64]struct{} // only a union of several filters can repeat a note
	if len(filters) > 1 {
		seen = make(map[uint64]struct{})
	}
	var results []C.struct_ndb_query_result
	var keys []uint64
	var created []int64
	var ids []byte
	built := 0
	for i, f := range filters {
		capacity := limit
		if f.Limit != nil && *f.Limit > 0 && *f.Limit < capacity {
			capacity = *f.Limit
		}

		var nf C.struct_ndb_filter
		if err := buildSingleNDBFilter(&nf, f); err != nil {
			// buildSingleNDBFilter already destroyed the failed filter.
			log.DBQuery().Warn("Dropping unconvertible filter from REQ",
				"index", i, "error", err)
			continue
		}
		built++

		if cap(results) < capacity {
			results = make([]C.struct_ndb_query_result, capacity)
			keys = make([]uint64, capacity)
			created = make([]int64, capacity)
			ids = make([]byte, 32*capacity)
		}
		var count C.int
		rc := C.ndb_query(&txn.txn, &nf, 1, &results[0], C.int(capacity), &count)
		C.ndb_filter_destroy(&nf)
		if rc == 0 {
			return nil, fmt.Errorf("ndb_query failed")
		}
		n := int(count)
		if n == 0 {
			continue
		}
		C.grain_fill_hits(&results[0], count,
			(*C.uint64_t)(unsafe.Pointer(&keys[0])),
			(*C.int64_t)(unsafe.Pointer(&created[0])),
			(*C.uchar)(unsafe.Pointer(&ids[0])))

		if hits == nil {
			hits = make([]noteHit, 0, n)
		}
		for j := 0; j < n; j++ {
			if results[j].note == nil {
				continue
			}
			if seen != nil {
				if _, dup := seen[keys[j]]; dup {
					continue
				}
				seen[keys[j]] = struct{}{}
			}
			h := noteHit{key: keys[j], createdAt: created[j], note: results[j].note}
			copy(h.id[:], ids[32*j:32*j+32])
			hits = append(hits, h)
		}
	}

	if built == 0 {
		return nil, fmt.Errorf("failed to build ndb filters: no convertible filters in request")
	}

	// nostrdb orders a filter's results by created_at alone, and a union
	// of filters not at all.
	slices.SortFunc(hits, func(a, b noteHit) int {
		if a.createdAt != b.createdAt {
			if a.createdAt > b.createdAt {
				return -1
			}
			return 1
		}
		return bytes.Compare(a.id[:], b.id[:])
	})

	log.DBQuery().Debug("Query executed",
		"filter_count", len(filters),
		"results", len(hits),
		"limit", limit)
	return hits, nil
}

// Note is a stored note, readable only inside the visit callback that
// StreamQuery hands it to: its memory belongs to the read transaction.
type Note struct {
	p *C.struct_ndb_note
}

// Kind returns the note's kind.
func (n Note) Kind() int { return int(C.ndb_note_kind(n.p)) }

// CreatedAt returns the note's created_at.
func (n Note) CreatedAt() int64 { return int64(C.ndb_note_created_at(n.p)) }

// ID returns the note's id as hex.
func (n Note) ID() string {
	return hex.EncodeToString(unsafe.Slice((*byte)(unsafe.Pointer(C.ndb_note_id(n.p))), 32))
}

// Expiration returns the note's NIP-40 expiration, as
// validation.EventExpiration reads it: the first expiration tag, and no
// expiration when its value isn't an integer.
func (n Note) Expiration() (int64, bool) {
	var ts C.int64_t
	if C.grain_note_expiration(n.p, &ts) != 1 {
		return 0, false
	}
	return int64(ts), true
}

// HasTag reports whether the note has a tag whose first two elements are
// name and value.
func (n Note) HasTag(name, value string) bool {
	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))
	cValue := C.CString(value)
	defer C.free(unsafe.Pointer(cValue))

	var idPtr *C.uchar
	var id [32]byte
	if len(value) == 64 && isLowerHex(value) {
		hex.Decode(id[:], []byte(value))
		idPtr = (*C.uchar)(unsafe.Pointer(&id[0]))
	}
	return C.grain_note_has_tag(n.p, cName, cValue, idPtr) == 1
}

func isLowerHex(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// errNoteTooLarge is returned by AppendJSON for a note whose JSON won't
// fit in maxNoteJSON.
var errNoteTooLarge = errors.New("note JSON exceeds the size limit")

// maxNoteJSON bounds AppendJSON's buffer growth.
const maxNoteJSON = 16 << 20

// AppendJSON appends the note's NIP-01 JSON to dst, as nostrdb stores and
// serializes it, with no decode into Go.
func (n Note) AppendJSON(dst []byte) ([]byte, error) {
	need := 1024
	for {
		if cap(dst)-len(dst) < need {
			grown := make([]byte, len(dst), max(2*cap(dst), len(dst)+need))
			copy(grown, dst)
			dst = grown
		}
		free := cap(dst) - len(dst)
		buf := dst[len(dst):cap(dst)]
		// ndb_note_json counts the NUL it ends with.
		rc := int(C.ndb_note_json(n.p, (*C.char)(unsafe.Pointer(&buf[0])), C.int(free)))
		if rc > 0 {
			return dst[:len(dst)+rc-1], nil
		}
		if free >= maxNoteJSON {
			return dst, errNoteTooLarge
		}
		need = 2 * free
	}
}

// StreamQuery runs the (non-search) filters and hands their matches to
// visit, newest first, each note once, the same set and order Query
// returns. It reads a page of notes per read transaction: visit runs inside
// the transaction and appends whatever it wants sent to dst (returning
// false to skip the note), then the transaction ends and emit gets each
// appended frame. So a slow emit, such as a client's socket, never holds a
// reader open, and only one page is held in memory at a time.
//
// It returns how many frames emit accepted. An emit error stops the stream
// and is returned as is.
func (db *NDB) StreamQuery(filters []nostr.Filter, limit int,
	visit func(n Note, dst []byte) ([]byte, bool),
	emit func(frame []byte) error) (int, error) {

	txn, err := db.BeginQuery()
	if err != nil {
		return 0, err
	}
	hits, err := txn.queryHits(filters, limit)
	if err != nil {
		txn.EndQuery()
		return 0, err
	}

	sent := 0
	var frames [][]byte
	for start := 0; start < len(hits); start += streamPageSize {
		end := min(start+streamPageSize, len(hits))
		if start > 0 {
			// Later pages look their notes up again: the note pointers
			// from the query died with its transaction. A note deleted
			// in between is skipped.
			if txn, err = db.BeginQuery(); err != nil {
				return sent, err
			}
		}
		var buf []byte
		frames = frames[:0]
		var ends []int
		for i := start; i < end; i++ {
			note := hits[i].note
			if start > 0 {
				var size C.size_t
				note = C.ndb_get_note_by_key(&txn.txn, C.uint64_t(hits[i].key), &size)
				if note == nil {
					continue
				}
			}
			before := len(buf)
			var ok bool
			buf, ok = visit(Note{p: note}, buf)
			if !ok {
				buf = buf[:before]
				continue
			}
			ends = append(ends, len(buf))
		}
		txn.EndQuery()

		prev := 0
		for _, e := range ends {
			frames = append(frames, buf[prev:e:e])
			prev = e
		}
		for _, f := range frames {
			if err := emit(f); err != nil {
				return sent, err
			}
			sent++
		}
	}
	if len(hits) == 0 {
		txn.EndQuery()
	}
	return sent, nil
}
