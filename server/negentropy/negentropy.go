// Package negentropy implements negentropy range-based set reconciliation,
// protocol version 1, as NIP-77 uses it. It follows hoytech's reference
// implementation (github.com/hoytech/negentropy) message for message, so it
// interoperates with strfry and the libraries built on it.
//
// A relay is the responder: it holds a sorted snapshot of the events a
// NEG-OPEN filter matches and answers each NEG-MSG with Reconcile. A client
// is the initiator: Initiate opens the exchange and ReconcileInitiator
// answers each reply, collecting the ids each side lacks, until it returns
// done.
package negentropy

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
)

// ProtocolVersion is the first byte of every message: negentropy V1.
const ProtocolVersion = 0x61

// IDSize is the size of an item id: a nostr event id.
const IDSize = 32

const (
	fingerprintSize = 16
	maxU64          = ^uint64(0)

	// buckets is how many fingerprint ranges a mismatched range splits
	// into, and below 2*buckets items a range is sent as its ids instead.
	buckets = 16
)

const (
	modeSkip        = 0
	modeFingerprint = 1
	modeIDList      = 2
)

// Item is one element of a set: an event's created_at and id. Items sort
// by timestamp, then id.
type Item struct {
	Timestamp uint64
	ID        [IDSize]byte
}

func (a Item) compare(b Item) int {
	if a.Timestamp != b.Timestamp {
		if a.Timestamp < b.Timestamp {
			return -1
		}
		return 1
	}
	return bytes.Compare(a.ID[:], b.ID[:])
}

// Storage is an immutable, sorted set of items.
type Storage struct {
	items []Item
}

// NewStorage sorts items (in place) and drops repeats.
func NewStorage(items []Item) *Storage {
	slices.SortFunc(items, Item.compare)
	items = slices.CompactFunc(items, func(a, b Item) bool { return a == b })
	return &Storage{items: items}
}

// Size returns how many items the storage holds.
func (s *Storage) Size() int { return len(s.items) }

// findLowerBound returns the first index in [first, last) whose item is not
// below b, or last.
func (s *Storage) findLowerBound(first, last int, b Item) int {
	i, _ := slices.BinarySearchFunc(s.items[first:last], b, Item.compare)
	return first + i
}

// fingerprint is the protocol's range fingerprint: the ids summed as
// little-endian 256-bit integers mod 2^256, then the count as a varint,
// hashed with SHA-256 and cut to 16 bytes.
func (s *Storage) fingerprint(lo, hi int) [fingerprintSize]byte {
	var acc [4]uint64
	for _, it := range s.items[lo:hi] {
		var carry uint64
		for limb := 0; limb < 4; limb++ {
			v := binary.LittleEndian.Uint64(it.ID[limb*8:])
			sum := acc[limb] + v
			c1 := uint64(0)
			if sum < acc[limb] {
				c1 = 1
			}
			sum2 := sum + carry
			if sum2 < sum {
				c1 = 1
			}
			acc[limb] = sum2
			carry = c1
		}
	}
	buf := make([]byte, 32, 32+10)
	for limb := 0; limb < 4; limb++ {
		binary.LittleEndian.PutUint64(buf[limb*8:], acc[limb])
	}
	buf = appendVarint(buf, uint64(hi-lo))
	h := sha256.Sum256(buf)
	var fp [fingerprintSize]byte
	copy(fp[:], h[:fingerprintSize])
	return fp
}

// bound is a range boundary: an item, of which only the first prefixLen id
// bytes are sent (the rest are zero).
type bound struct {
	item      Item
	prefixLen int
}

func infiniteBound() bound { return bound{item: Item{Timestamp: maxU64}} }

// minimalBound is the shortest bound that separates prev from curr.
func minimalBound(prev, curr Item) bound {
	if curr.Timestamp != prev.Timestamp {
		return bound{item: Item{Timestamp: curr.Timestamp}}
	}
	shared := 0
	for shared < IDSize && curr.ID[shared] == prev.ID[shared] {
		shared++
	}
	b := bound{item: Item{Timestamp: curr.Timestamp}, prefixLen: shared + 1}
	copy(b.item.ID[:b.prefixLen], curr.ID[:b.prefixLen])
	return b
}

// ErrProtocol wraps every malformed-message error.
var ErrProtocol = errors.New("negentropy protocol error")

func protoErr(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrProtocol, fmt.Sprintf(format, args...))
}

// Negentropy is one side of one reconciliation. It isn't safe for
// concurrent use.
type Negentropy struct {
	storage        *Storage
	frameSizeLimit int
	isInitiator    bool

	lastTimestampIn  uint64
	lastTimestampOut uint64
}

// New starts a reconciliation over storage. A frameSizeLimit above zero
// caps each message at that many bytes (at least 4096): a responder that
// reaches it fingerprints the rest of the set for the next round.
func New(storage *Storage, frameSizeLimit int) (*Negentropy, error) {
	if frameSizeLimit != 0 && frameSizeLimit < 4096 {
		return nil, fmt.Errorf("frameSizeLimit too small")
	}
	return &Negentropy{storage: storage, frameSizeLimit: frameSizeLimit}, nil
}

// Initiate returns the opening message and makes this side the initiator.
func (n *Negentropy) Initiate() ([]byte, error) {
	if n.isInitiator {
		return nil, errors.New("already initiated")
	}
	n.isInitiator = true
	n.lastTimestampOut = 0
	out := []byte{ProtocolVersion}
	out = n.splitRange(out, 0, n.storage.Size(), infiniteBound())
	return out, nil
}

// Reconcile answers a message as the responder.
func (n *Negentropy) Reconcile(query []byte) ([]byte, error) {
	if n.isInitiator {
		return nil, errors.New("initiator not asking for have/need IDs")
	}
	return n.reconcileAux(query, nil, nil)
}

// ReconcileInitiator processes the responder's reply. It appends the ids
// only this side has to have and the ids only the other side has to need,
// and returns the next message, or done when the sets are reconciled.
//
// When a frame size limit cuts a message short, the ranges after the cut
// are fingerprinted again as one, so an id can be appended in more than
// one round, as in the reference implementation. Callers dedupe.
func (n *Negentropy) ReconcileInitiator(query []byte, have, need *[][IDSize]byte) (next []byte, done bool, err error) {
	if !n.isInitiator {
		return nil, false, errors.New("non-initiator asking for have/need IDs")
	}
	out, err := n.reconcileAux(query, have, need)
	if err != nil {
		return nil, false, err
	}
	if len(out) == 1 {
		return nil, true, nil
	}
	return out, false, nil
}

func (n *Negentropy) reconcileAux(query []byte, have, need *[][IDSize]byte) ([]byte, error) {
	n.lastTimestampIn, n.lastTimestampOut = 0, 0
	r := &reader{buf: query}
	full := []byte{ProtocolVersion}

	version, err := r.byte()
	if err != nil {
		return nil, protoErr("empty message")
	}
	if version < 0x60 || version > 0x6F {
		return nil, protoErr("invalid protocol version byte %#x", version)
	}
	if version != ProtocolVersion {
		if n.isInitiator {
			return nil, protoErr("unsupported protocol version %#x requested", version)
		}
		// A responder answers an unknown version with its own, alone.
		return full, nil
	}

	storageSize := n.storage.Size()
	prevBound := bound{}
	prevIndex := 0
	skip := false

	for r.len() > 0 {
		var o []byte
		doSkip := func() {
			if skip {
				skip = false
				o = n.appendBound(o, prevBound)
				o = appendVarint(o, modeSkip)
			}
		}

		currBound, err := n.readBound(r)
		if err != nil {
			return nil, err
		}
		mode, err := r.varint()
		if err != nil {
			return nil, err
		}

		lower := prevIndex
		upper := n.storage.findLowerBound(prevIndex, storageSize, currBound.item)

		switch mode {
		case modeSkip:
			skip = true

		case modeFingerprint:
			theirs, err := r.bytes(fingerprintSize)
			if err != nil {
				return nil, err
			}
			ours := n.storage.fingerprint(lower, upper)
			if !bytes.Equal(theirs, ours[:]) {
				doSkip()
				o = n.splitRange(o, lower, upper, currBound)
			} else {
				skip = true
			}

		case modeIDList:
			numIDs, err := r.varint()
			if err != nil {
				return nil, err
			}
			if numIDs > uint64(r.len()/IDSize) {
				return nil, protoErr("id list longer than the message")
			}
			theirs := make(map[[IDSize]byte]struct{}, numIDs)
			for i := uint64(0); i < numIDs; i++ {
				b, _ := r.bytes(IDSize)
				var id [IDSize]byte
				copy(id[:], b)
				theirs[id] = struct{}{}
			}

			if n.isInitiator {
				skip = true
				for _, it := range n.storage.items[lower:upper] {
					if _, ok := theirs[it.ID]; ok {
						delete(theirs, it.ID)
					} else {
						*have = append(*have, it.ID)
					}
				}
				for id := range theirs {
					*need = append(*need, id)
				}
			} else {
				doSkip()
				endBound := currBound
				var ids []byte
				count := 0
				for i := lower; i < upper; i++ {
					if n.exceeded(len(full), len(o)+len(ids)) {
						endBound = bound{item: n.storage.items[i], prefixLen: IDSize}
						upper = i
						break
					}
					ids = append(ids, n.storage.items[i].ID[:]...)
					count++
				}
				o = n.appendBound(o, endBound)
				o = appendVarint(o, modeIDList)
				o = appendVarint(o, uint64(count))
				o = append(o, ids...)
				full = append(full, o...)
				o = o[:0]
			}

		default:
			return nil, protoErr("unexpected mode %d", mode)
		}

		if n.exceeded(len(full), len(o)) {
			// Out of room: stop here, and fingerprint everything
			// after for the other side to come back to.
			rest := n.storage.fingerprint(upper, storageSize)
			full = n.appendBound(full, infiniteBound())
			full = appendVarint(full, modeFingerprint)
			full = append(full, rest[:]...)
			break
		}
		full = append(full, o...)

		prevIndex = upper
		prevBound = currBound
	}

	return full, nil
}

// exceeded reports whether a message of size bytes plus pending would
// pass the frame size limit, keeping 200 bytes for the closing range.
func (n *Negentropy) exceeded(size, pending int) bool {
	return n.frameSizeLimit != 0 && size+pending > n.frameSizeLimit-200
}

// splitRange appends ranges covering [lower, upper): the ids themselves if
// there are few, or buckets fingerprints.
func (n *Negentropy) splitRange(o []byte, lower, upper int, upperBound bound) []byte {
	numElems := upper - lower
	if numElems < buckets*2 {
		o = n.appendBound(o, upperBound)
		o = appendVarint(o, modeIDList)
		o = appendVarint(o, uint64(numElems))
		for _, it := range n.storage.items[lower:upper] {
			o = append(o, it.ID[:]...)
		}
		return o
	}

	perBucket := numElems / buckets
	withExtra := numElems % buckets
	curr := lower
	for i := 0; i < buckets; i++ {
		size := perBucket
		if i < withExtra {
			size++
		}
		fp := n.storage.fingerprint(curr, curr+size)
		curr += size

		next := upperBound
		if curr != upper {
			next = minimalBound(n.storage.items[curr-1], n.storage.items[curr])
		}
		o = n.appendBound(o, next)
		o = appendVarint(o, modeFingerprint)
		o = append(o, fp[:]...)
	}
	return o
}

func (n *Negentropy) appendBound(o []byte, b bound) []byte {
	o = n.appendTimestamp(o, b.item.Timestamp)
	o = appendVarint(o, uint64(b.prefixLen))
	return append(o, b.item.ID[:b.prefixLen]...)
}

// appendTimestamp encodes ts as the protocol does: 0 for infinity, else 1
// plus the difference from the previous timestamp in this message.
func (n *Negentropy) appendTimestamp(o []byte, ts uint64) []byte {
	if ts == maxU64 {
		n.lastTimestampOut = maxU64
		return appendVarint(o, 0)
	}
	delta := ts - n.lastTimestampOut
	n.lastTimestampOut = ts
	return appendVarint(o, delta+1)
}

func (n *Negentropy) readBound(r *reader) (bound, error) {
	ts, err := n.readTimestamp(r)
	if err != nil {
		return bound{}, err
	}
	l, err := r.varint()
	if err != nil {
		return bound{}, err
	}
	if l > IDSize {
		return bound{}, protoErr("bound id prefix too long")
	}
	prefix, err := r.bytes(int(l))
	if err != nil {
		return bound{}, err
	}
	b := bound{item: Item{Timestamp: ts}, prefixLen: int(l)}
	copy(b.item.ID[:], prefix)
	return b, nil
}

func (n *Negentropy) readTimestamp(r *reader) (uint64, error) {
	ts, err := r.varint()
	if err != nil {
		return 0, err
	}
	if ts == 0 {
		ts = maxU64
	} else {
		ts--
	}
	if n.lastTimestampIn == maxU64 || ts == maxU64 {
		n.lastTimestampIn = maxU64
		return maxU64, nil
	}
	ts += n.lastTimestampIn
	if ts < n.lastTimestampIn {
		// Overflowed: as far as the protocol goes, that's infinity.
		ts = maxU64
	}
	n.lastTimestampIn = ts
	return ts, nil
}

// appendVarint appends n base-128, most significant group first, with the
// high bit set on every byte but the last.
func appendVarint(o []byte, n uint64) []byte {
	if n == 0 {
		return append(o, 0)
	}
	var tmp [10]byte
	i := len(tmp)
	for n != 0 {
		i--
		tmp[i] = byte(n & 0x7F)
		n >>= 7
	}
	for j := i; j < len(tmp)-1; j++ {
		tmp[j] |= 0x80
	}
	return append(o, tmp[i:]...)
}

type reader struct {
	buf []byte
}

func (r *reader) len() int { return len(r.buf) }

func (r *reader) byte() (byte, error) {
	if len(r.buf) == 0 {
		return 0, protoErr("message ends early")
	}
	b := r.buf[0]
	r.buf = r.buf[1:]
	return b, nil
}

func (r *reader) bytes(n int) ([]byte, error) {
	if n > len(r.buf) {
		return nil, protoErr("message ends early")
	}
	b := r.buf[:n]
	r.buf = r.buf[n:]
	return b, nil
}

func (r *reader) varint() (uint64, error) {
	var res uint64
	for {
		b, err := r.byte()
		if err != nil {
			return 0, err
		}
		if res > maxU64>>7 {
			return 0, protoErr("varint overflows 64 bits")
		}
		res = res<<7 | uint64(b&0x7F)
		if b&0x80 == 0 {
			return res, nil
		}
	}
}
