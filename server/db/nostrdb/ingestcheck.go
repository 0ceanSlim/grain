package nostrdb

/*
#include "nostrdb.h"
#include "secp256k1.h"
#include <stdlib.h>

static void *grain_secp_new(void) {
	return secp256k1_context_create(SECP256K1_CONTEXT_NONE);
}
*/
import "C"
import (
	"bytes"
	"errors"
	"fmt"
	"sync"
	"unsafe"

	nostr "github.com/0ceanslim/grain/server/types"
	"github.com/0ceanslim/grain/server/utils/log"
)

// errBadSignature is checkIngestable's answer for a note whose id is right
// but whose signature doesn't verify.
var errBadSignature = errors.New("signature verification failed")

// secp is the libsecp256k1 context for signature checks. Verifying only
// reads it, so every goroutine shares one.
var (
	secpOnce sync.Once
	secp     unsafe.Pointer
)

func secpContext() unsafe.Pointer {
	secpOnce.Do(func() { secp = C.grain_secp_new() })
	return secp
}

// encodeForIngest serializes evt for ndb_process_event and checks,
// synchronously, that nostrdb will take it: it runs nostrdb's own parser
// and id derivation over the exact JSON the ingester will get, and checks
// the signature with libsecp256k1. This is the relay's one signature check
// for stored and ephemeral events, so nostrdb's ingester is opened with its
// own check off (see OpenWithOptions); a database opened with
// FlagSkipNoteVerify, for a trusted import, skips the signature here too.
//
// Callers run this before anything destructive (supersede deletes, NIP-09
// deletes), so a replacement nostrdb would refuse never costs the author
// the version it was meant to replace.
func (db *NDB) encodeForIngest(evt nostr.Event) (string, error) {
	js := eventToJSON(evt)
	err := checkIngestable(js, db.verifySigs)
	if err == nil {
		return js, nil
	}
	if errors.Is(err, errBadSignature) {
		log.DBStore().Info("Event rejected: bad signature",
			"event_id", evt.ID, "kind", evt.Kind, "pubkey", evt.PubKey)
		return "", fmt.Errorf("invalid: %w", err)
	}
	log.DBStore().Error("nostrdb would drop event; refusing it",
		"event_id", evt.ID,
		"kind", evt.Kind,
		"pubkey", evt.PubKey,
		"size_bytes", len(js),
		"reason", err,
		"event", evt.ForLog(16<<10))
	return "", fmt.Errorf("nostrdb cannot store event: %w", err)
}

// checkIngestable runs nostrdb's own parser and id derivation over a note's
// JSON, and with verify, checks its signature. A NUL byte ends the parse
// early in C, so content holding one fails here too, which is right:
// nostrdb cannot store it.
func checkIngestable(js string, verify bool) error {
	n := len(js)

	// Same note buffer sizing as ndb_ingester_process_event.
	bufSize := max(n*8, 4096)
	buf := C.malloc(C.size_t(bufSize))
	if buf == nil {
		return fmt.Errorf("out of memory")
	}
	defer C.free(buf)

	cJSON := C.CString(js)
	defer C.free(unsafe.Pointer(cJSON))

	var note *C.struct_ndb_note
	if C.ndb_note_from_json(cJSON, C.int(n), &note, (*C.uchar)(buf), C.int(bufSize)) <= 0 || note == nil {
		return fmt.Errorf("event JSON does not parse")
	}

	// The commitment re-escapes strings, so give it room beyond the JSON.
	scratchSize := 2*n + 4096
	scratch := C.malloc(C.size_t(scratchSize))
	if scratch == nil {
		return fmt.Errorf("out of memory")
	}
	defer C.free(scratch)

	var id [32]byte
	if C.ndb_calculate_id(note, (*C.uchar)(scratch), C.int(scratchSize), (*C.uchar)(unsafe.Pointer(&id[0]))) == 0 {
		return fmt.Errorf("could not compute event id")
	}
	if !bytes.Equal(id[:], C.GoBytes(unsafe.Pointer(C.ndb_note_id(note)), 32)) {
		return fmt.Errorf("event id does not match its content as nostrdb reads it")
	}
	// ndb_note_verify derives the id again before the signature check;
	// next to the signature that costs little.
	if verify && C.ndb_note_verify(secpContext(), (*C.uchar)(scratch), C.size_t(scratchSize), note) == 0 {
		return errBadSignature
	}
	return nil
}
