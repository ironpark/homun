package linearize

import (
	"slices"
)

const (
	fnvOffset64 uint64 = 14695981039346656037
	fnvPrime64  uint64 = 1099511628211
)

func fnvMixUint64(h, v uint64) uint64 {
	h ^= v & 0xff
	h *= fnvPrime64
	h ^= (v >> 8) & 0xff
	h *= fnvPrime64
	h ^= (v >> 16) & 0xff
	h *= fnvPrime64
	h ^= (v >> 24) & 0xff
	h *= fnvPrime64
	h ^= (v >> 32) & 0xff
	h *= fnvPrime64
	h ^= (v >> 40) & 0xff
	h *= fnvPrime64
	h ^= (v >> 48) & 0xff
	h *= fnvPrime64
	h ^= (v >> 56) & 0xff
	h *= fnvPrime64
	return h
}

type cacheEntry[M any] struct {
	bits0 uint64
	bits  []uint64
	model M
}

type stateCache[M any] struct {
	equal   func(a, b M) bool
	hash    func(M) uint64
	buckets map[uint64][]cacheEntry[M]
	count   int
	maxSize int
}

func newStateCache[M any](equal func(a, b M) bool, hash func(M) uint64, maxSize int) *stateCache[M] {
	return &stateCache[M]{
		equal:   equal,
		hash:    hash,
		buckets: make(map[uint64][]cacheEntry[M]),
		maxSize: maxSize,
	}
}

func (c *stateCache[M]) bucketKeySingle(bits0 uint64, m M) (key uint64, panicked bool, panicVal any) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
		}
	}()
	h := fnvMixUint64(fnvOffset64, bits0)
	if c.hash != nil {
		h = fnvMixUint64(h, c.hash(m))
	}
	return h, false, nil
}

func (c *stateCache[M]) bucketKey(bits []uint64, m M) (key uint64, panicked bool, panicVal any) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
		}
	}()
	h := fnvOffset64
	for _, w := range bits {
		h = fnvMixUint64(h, w)
	}
	if c.hash != nil {
		h = fnvMixUint64(h, c.hash(m))
	}
	return h, false, nil
}

func (c *stateCache[M]) hasSingle(bits0 uint64, m M) (hit bool, key uint64, bucketFull bool, panicked bool, panicVal any) {
	k, p, pv := c.bucketKeySingle(bits0, m)
	if p {
		return false, 0, false, true, pv
	}
	bucket := c.buckets[k]
	if len(bucket) >= maxBucketLen {
		bucketFull = true
	}
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
		}
	}()
	for _, entry := range bucket {
		if entry.bits0 == bits0 && c.equal(entry.model, m) {
			return true, k, bucketFull, false, nil
		}
	}
	return false, k, bucketFull, false, nil
}

const maxBucketLen = 64

func (c *stateCache[M]) isFull() bool {
	return c.count >= c.maxSize
}

func (c *stateCache[M]) addSingleWithKey(k, bits0 uint64, m M) (panicked bool, panicVal any) {
	if c.count >= c.maxSize {
		return false, nil
	}
	bucket := c.buckets[k]
	if len(bucket) >= maxBucketLen {
		return false, nil
	}
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
		}
	}()
	for _, entry := range bucket {
		if entry.bits0 == bits0 && c.equal(entry.model, m) {
			return false, nil
		}
	}
	c.buckets[k] = append(bucket, cacheEntry[M]{
		bits0: bits0,
		model: m,
	})
	c.count++
	return false, nil
}

func (c *stateCache[M]) has(bits []uint64, m M) (hit bool, key uint64, bucketFull bool, panicked bool, panicVal any) {
	k, p, pv := c.bucketKey(bits, m)
	if p {
		return false, 0, false, true, pv
	}
	bucket := c.buckets[k]
	if len(bucket) >= maxBucketLen {
		bucketFull = true
	}
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
		}
	}()
	for _, entry := range bucket {
		if slices.Equal(entry.bits, bits) && c.equal(entry.model, m) {
			return true, k, bucketFull, false, nil
		}
	}
	return false, k, bucketFull, false, nil
}

func (c *stateCache[M]) addWithKey(k uint64, bits []uint64, m M) (panicked bool, panicVal any) {
	if c.count >= c.maxSize {
		return false, nil
	}
	bucket := c.buckets[k]
	if len(bucket) >= maxBucketLen {
		return false, nil
	}
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
		}
	}()
	for _, entry := range bucket {
		if slices.Equal(entry.bits, bits) && c.equal(entry.model, m) {
			return false, nil
		}
	}
	c.buckets[k] = append(bucket, cacheEntry[M]{
		bits:  slices.Clone(bits),
		model: m,
	})
	c.count++
	return false, nil
}
