// Package collections provides small, zero-dependency generic data structures for cmd/homun.
package collections

import "fmt"

// Heap is a generic, zero-reflection binary min-heap ordered by less.
// Pop and Reset clear vacated slots so removed pointer values become immediately GC-eligible.
type Heap[T any] struct {
	items []T
	less  func(a, b T) bool
}

// NewHeap returns an empty Heap ordered by less (where less(a, b) means a comes before b).
// Panics if less is nil.
func NewHeap[T any](less func(a, b T) bool) *Heap[T] {
	if less == nil {
		panic("collections.NewHeap: less must not be nil")
	}
	return &Heap[T]{less: less}
}

// Len returns the number of elements currently in the heap.
func (h *Heap[T]) Len() int {
	return len(h.items)
}

// Push inserts v into the heap in O(log n) time.
func (h *Heap[T]) Push(v T) {
	if h.less == nil {
		panic("collections.Heap: must be constructed with NewHeap")
	}
	h.items = append(h.items, v)
	h.up(len(h.items) - 1)
}

// Peek returns the minimum element without removing it, or (zero, false) if empty.
func (h *Heap[T]) Peek() (T, bool) {
	var zero T
	if len(h.items) == 0 {
		return zero, false
	}
	return h.items[0], true
}

// Pop removes and returns the minimum element in O(log n) time, or (zero, false) if empty.
// Clears the vacated slot to avoid retaining references.
func (h *Heap[T]) Pop() (T, bool) {
	var zero T
	n := len(h.items)
	if n == 0 {
		return zero, false
	}
	minItem := h.items[0]
	last := n - 1
	h.items[0] = h.items[last]
	h.items[last] = zero
	h.items = h.items[:last]
	if last > 0 {
		h.down(0, last)
	}
	return minItem, true
}

// ReplaceTop replaces the root element with v and restores the heap invariant in a single
// O(log n) sift-down, returning the previous root and true (or (zero, false) if empty).
func (h *Heap[T]) ReplaceTop(v T) (T, bool) {
	var zero T
	if len(h.items) == 0 {
		return zero, false
	}
	prev := h.items[0]
	h.items[0] = v
	h.down(0, len(h.items))
	return prev, true
}

// Fix re-establishes the heap ordering after the element at index i has changed.
// Panics if i is out of range [0, Len()).
func (h *Heap[T]) Fix(i int) {
	if i < 0 || i >= len(h.items) {
		panic(fmt.Sprintf("collections.Heap.Fix: index %d out of range [0, %d)", i, len(h.items)))
	}
	if !h.down(i, len(h.items)) {
		h.up(i)
	}
}

// Reset removes all elements and clears backing slots while retaining allocated capacity.
func (h *Heap[T]) Reset() {
	if len(h.items) == 0 {
		return
	}
	clear(h.items)
	h.items = h.items[:0]
}

func (h *Heap[T]) up(j int) {
	for {
		i := (j - 1) / 2
		if i == j || !h.less(h.items[j], h.items[i]) {
			break
		}
		h.items[i], h.items[j] = h.items[j], h.items[i]
		j = i
	}
}

func (h *Heap[T]) down(i0, n int) bool {
	i := i0
	for {
		j1 := 2*i + 1
		if j1 >= n || j1 < 0 {
			break
		}
		j := j1
		if j2 := j1 + 1; j2 < n && h.less(h.items[j2], h.items[j1]) {
			j = j2
		}
		if !h.less(h.items[j], h.items[i]) {
			break
		}
		h.items[i], h.items[j] = h.items[j], h.items[i]
		i = j
	}
	return i > i0
}
