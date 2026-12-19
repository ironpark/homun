package stateful

import (
	"cmp"
	"maps"
	"math"
	"slices"
)

const (
	modelHashOffset64 uint64 = 14695981039346656037
	modelHashPrime64  uint64 = 1099511628211
)

// ModelHasher computes deterministic, collision-resistant FNV-1a 64-bit hashes for
// ParallelConfig.HashModel implementations without reflection or hash/maphash seed randomization.
//
// Strings, byte slices, slices, maps, and Bundles are length-prefixed to prevent boundary
// collisions (e.g. WriteString("ab"); WriteString("c") != WriteString("a"); WriteString("bc")).
// WriteFloat64 normalizes -0.0 to +0.0 and canonicalizes all NaN bit patterns.
type ModelHasher struct {
	h uint64
}

// NewModelHasher returns a fresh ModelHasher initialized with the FNV-1a 64-bit offset basis.
func NewModelHasher() *ModelHasher {
	return &ModelHasher{h: modelHashOffset64}
}

// WriteBool feeds a boolean value into the hash state.
func (h *ModelHasher) WriteBool(v bool) {
	var b uint64
	if v {
		b = 1
	}
	h.h = (h.h ^ b) * modelHashPrime64
}

// WriteInt feeds a signed int into the hash state using a width-independent 64-bit encoding.
func (h *ModelHasher) WriteInt(v int) {
	h.WriteInt64(int64(v))
}

// WriteInt64 feeds a signed 64-bit integer into the hash state.
func (h *ModelHasher) WriteInt64(v int64) {
	h.WriteUint64(uint64(v))
}

// WriteUint64 feeds an unsigned 64-bit integer into the hash state in little-endian byte order.
func (h *ModelHasher) WriteUint64(v uint64) {
	x := h.h
	x = (x ^ uint64(byte(v))) * modelHashPrime64
	x = (x ^ uint64(byte(v>>8))) * modelHashPrime64
	x = (x ^ uint64(byte(v>>16))) * modelHashPrime64
	x = (x ^ uint64(byte(v>>24))) * modelHashPrime64
	x = (x ^ uint64(byte(v>>32))) * modelHashPrime64
	x = (x ^ uint64(byte(v>>40))) * modelHashPrime64
	x = (x ^ uint64(byte(v>>48))) * modelHashPrime64
	x = (x ^ uint64(byte(v>>56))) * modelHashPrime64
	h.h = x
}

// WriteFloat64 feeds a float64 into the hash state, normalizing -0.0 to +0.0 and
// canonicalizing all NaN bit patterns to math.Float64bits(math.NaN()).
func (h *ModelHasher) WriteFloat64(v float64) {
	switch {
	case math.IsNaN(v):
		h.WriteUint64(math.Float64bits(math.NaN()))
	case v == 0:
		h.WriteUint64(0)
	default:
		h.WriteUint64(math.Float64bits(v))
	}
}

// WriteString feeds a length-prefixed string into the hash state.
func (h *ModelHasher) WriteString(s string) {
	h.WriteUint64(uint64(len(s)))
	x := h.h
	for i := range len(s) {
		x = (x ^ uint64(s[i])) * modelHashPrime64
	}
	h.h = x
}

// WriteBytes feeds a length-prefixed byte slice into the hash state.
func (h *ModelHasher) WriteBytes(b []byte) {
	h.WriteUint64(uint64(len(b)))
	x := h.h
	for _, c := range b {
		x = (x ^ uint64(c)) * modelHashPrime64
	}
	h.h = x
}

// Sum64 returns the current 64-bit hash value.
func (h *ModelHasher) Sum64() uint64 {
	return h.h
}

// HashSlice writes len(xs) followed by each element via writeElem into h.
func HashSlice[E any](h *ModelHasher, xs []E, writeElem func(*ModelHasher, E)) {
	if h == nil {
		panic("stateful.HashSlice: hasher must not be nil")
	}
	if writeElem == nil {
		panic("stateful.HashSlice: writeElem must not be nil")
	}
	h.WriteUint64(uint64(len(xs)))
	for _, e := range xs {
		writeElem(h, e)
	}
}

// HashMap writes len(m) followed by each key/value pair in sorted key order into h,
// producing identical hashes regardless of Go map iteration or insertion order.
func HashMap[K cmp.Ordered, V any](h *ModelHasher, m map[K]V, writeKey func(*ModelHasher, K), writeVal func(*ModelHasher, V)) {
	if h == nil {
		panic("stateful.HashMap: hasher must not be nil")
	}
	if writeKey == nil {
		panic("stateful.HashMap: writeKey must not be nil")
	}
	if writeVal == nil {
		panic("stateful.HashMap: writeVal must not be nil")
	}
	h.WriteUint64(uint64(len(m)))
	if len(m) == 0 {
		return
	}
	keys := slices.Sorted(maps.Keys(m))
	for _, k := range keys {
		writeKey(h, k)
		writeVal(h, m[k])
	}
}
