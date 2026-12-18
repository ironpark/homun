package collections

import "fmt"

// RingBuffer is a bounded FIFO ring buffer retaining the most recent elements in insertion order.
// The zero value is ready for use; limit must remain constant across Push calls once positive.
type RingBuffer[T any] struct {
	buf   []T
	head  int
	limit int
}

// Push appends v to the ring buffer capped at limit elements, returning true if an older
// element was evicted to make room. If limit <= 0, Push is a no-op returning false.
// Panics if limit changes after an earlier positive Push.
func (r *RingBuffer[T]) Push(v T, limit int) (evicted bool) {
	if limit <= 0 {
		return false
	}
	if r.limit == 0 {
		r.limit = limit
	} else if r.limit != limit {
		panic(fmt.Sprintf("collections.RingBuffer.Push: limit changed from %d to %d", r.limit, limit))
	}
	if len(r.buf) < limit {
		r.buf = append(r.buf, v)
		return false
	}
	r.buf[r.head] = v
	r.head++
	if r.head == limit {
		r.head = 0
	}
	return true
}

// ForEach invokes fn on each retained element in oldest-to-newest order.
func (r *RingBuffer[T]) ForEach(fn func(T)) {
	for _, ev := range r.buf[r.head:] {
		fn(ev)
	}
	for _, ev := range r.buf[:r.head] {
		fn(ev)
	}
}

// Snapshot returns a newly allocated slice of all retained elements in oldest-to-newest order.
func (r *RingBuffer[T]) Snapshot() []T {
	if len(r.buf) == 0 {
		return nil
	}
	out := make([]T, len(r.buf))
	if r.head == 0 {
		copy(out, r.buf)
	} else {
		k := copy(out, r.buf[r.head:])
		copy(out[k:], r.buf[:r.head])
	}
	return out
}

// Len returns the number of elements currently retained.
func (r *RingBuffer[T]) Len() int {
	return len(r.buf)
}
