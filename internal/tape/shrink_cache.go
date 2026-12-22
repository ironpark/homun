package tape

import (
	"slices"
)

// tapeCache is a bounded, byte-capped, collision-safe set of evaluated choice sequences.
type tapeCache struct {
	buckets  map[uint64][][]uint64
	count    int
	bytes    int
	maxSize  int
	maxBytes int
}

func newTapeCache(maxSize, maxBytes int) *tapeCache {
	return &tapeCache{
		buckets:  make(map[uint64][][]uint64),
		maxSize:  maxSize,
		maxBytes: maxBytes,
	}
}

func hashTape(vals []uint64) uint64 {
	h := fnvWriteUint64LE(fnvOffset64, uint64(len(vals)))
	for _, v := range vals {
		h = fnvWriteUint64LE(h, v)
	}
	return h
}

func (c *tapeCache) add(vals []uint64) {
	_ = c.SeenOrAdd(vals)
}

func (c *tapeCache) has(vals []uint64) bool {
	h := hashTape(vals)
	for _, existing := range c.buckets[h] {
		if slices.Equal(existing, vals) {
			return true
		}
	}
	return false
}

// SeenOrAdd checks whether vals is already cached and inserts a clone if not (subject to
// maxSize and maxBytes caps), computing the FNV-1a hash only once. Returns true if already seen.
func (c *tapeCache) SeenOrAdd(vals []uint64) bool {
	h := hashTape(vals)
	for _, existing := range c.buckets[h] {
		if slices.Equal(existing, vals) {
			return true
		}
	}
	entryBytes := len(vals)*8 + 24
	if c.count < c.maxSize && c.bytes+entryBytes <= c.maxBytes {
		c.buckets[h] = append(c.buckets[h], slices.Clone(vals))
		c.count++
		c.bytes += entryBytes
	}
	return false
}
