// Package collections provides small, zero-dependency generic data structures shared
// across homun's internal runtime packages.
package collections

import "fmt"

// ReorderBuffer buffers out-of-order results indexed by monotonic sequence number [Next, Next+window)
// and emits them strictly in index order via Pop, avoiding hash-map allocations on hot loops.
type ReorderBuffer[T any] struct {
	slots []T
	ready []bool
	next  int
}

// NewReorderBuffer creates a ReorderBuffer with capacity for window in-flight indices.
// Panics if window <= 0.
func NewReorderBuffer[T any](window int) ReorderBuffer[T] {
	if window <= 0 {
		panic(fmt.Sprintf("collections.NewReorderBuffer: window (%d) must be positive", window))
	}
	return ReorderBuffer[T]{
		slots: make([]T, window),
		ready: make([]bool, window),
	}
}

// Put stores value at index within [Next(), Next()+window).
// Panics if index is outside the active window or already populated.
func (b *ReorderBuffer[T]) Put(index int, value T) {
	w := len(b.slots)
	if index < b.next || index >= b.next+w {
		panic(fmt.Sprintf("collections.ReorderBuffer.Put: index %d out of active window [%d, %d)", index, b.next, b.next+w))
	}
	slot := index % w
	if b.ready[slot] {
		panic(fmt.Sprintf("collections.ReorderBuffer.Put: duplicate index %d", index))
	}
	b.slots[slot] = value
	b.ready[slot] = true
}

// Pop removes and returns the value at Next() if ready, clearing the slot to release
// references and advancing Next() by 1.
func (b *ReorderBuffer[T]) Pop() (T, bool) {
	var zero T
	slot := b.next % len(b.slots)
	if !b.ready[slot] {
		return zero, false
	}
	v := b.slots[slot]
	b.slots[slot] = zero
	b.ready[slot] = false
	b.next++
	return v, true
}

// Next returns the next sequence index expected by Pop.
func (b *ReorderBuffer[T]) Next() int {
	return b.next
}
