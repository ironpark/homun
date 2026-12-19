package collections

import "math"

const minQueueCap = 8

// Queue is a growable, zero-value-ready circular FIFO queue with amortized O(1) Push and O(1) Pop.
// Pop, Drain, and Reset clear vacated slots so removed pointer values become immediately GC-eligible.
type Queue[T any] struct {
	buf   []T
	head  int
	count int
}

// Push appends v to the back of the queue, doubling capacity when full.
func (q *Queue[T]) Push(v T) {
	if q.count == len(q.buf) {
		q.grow()
	}
	tail := (q.head + q.count) & (len(q.buf) - 1)
	q.buf[tail] = v
	q.count++
}

func (q *Queue[T]) grow() {
	if len(q.buf) > math.MaxInt/2 {
		panic("collections.Queue: capacity overflow")
	}
	newCap := len(q.buf) * 2
	if newCap < minQueueCap {
		newCap = minQueueCap
	}
	next := make([]T, newCap)
	if q.count > 0 {
		n := copy(next, q.buf[q.head:])
		copy(next[n:], q.buf[:q.count-n])
	}
	q.buf = next
	q.head = 0
}

// Pop removes and returns the front element, or (zero, false) if empty.
// Clears the vacated slot to avoid retaining references.
func (q *Queue[T]) Pop() (T, bool) {
	var zero T
	if q.count == 0 {
		return zero, false
	}
	v := q.buf[q.head]
	q.buf[q.head] = zero
	q.head = (q.head + 1) & (len(q.buf) - 1)
	q.count--
	if q.count == 0 {
		q.head = 0
	}
	return v, true
}

// Peek returns the front element without removing it, or (zero, false) if empty.
func (q *Queue[T]) Peek() (T, bool) {
	var zero T
	if q.count == 0 {
		return zero, false
	}
	return q.buf[q.head], true
}

// Len returns the number of elements currently queued.
func (q *Queue[T]) Len() int {
	return q.count
}

// Drain removes and returns all queued elements in FIFO order, clearing vacated slots.
// Returns nil if the queue is empty.
func (q *Queue[T]) Drain() []T {
	if q.count == 0 {
		return nil
	}
	out := make([]T, q.count)
	n := copy(out, q.buf[q.head:])
	if n < q.count {
		copy(out[n:], q.buf[:q.count-n])
	}
	clear(q.buf)
	q.head = 0
	q.count = 0
	return out
}

// Reset removes all elements and clears backing slots while retaining allocated capacity.
func (q *Queue[T]) Reset() {
	if q.count == 0 {
		return
	}
	clear(q.buf)
	q.head = 0
	q.count = 0
}
