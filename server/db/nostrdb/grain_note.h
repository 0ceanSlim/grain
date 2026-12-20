// Note readers shared by the cgo preambles in this package. Each preamble
// is compiled on its own, so these are static inline.
#ifndef GRAIN_NOTE_H
#define GRAIN_NOTE_H

#include "nostrdb.h"
#include <stdint.h>
#include <string.h>

// grain_parse_int64 parses s the way Go's strconv.ParseInt(s, 10, 64)
// does: an optional sign, then one or more digits, no overflow.
static inline int grain_parse_int64(const char *s, int64_t *out)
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
static inline int grain_note_expiration(struct ndb_note *note, int64_t *out)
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
static inline int grain_note_has_tag(struct ndb_note *note, const char *name,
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

#endif
