package collections

import (
	"slices"
	"testing"
)

func TestHeapOrderReplaceTopFixResetAndRelease(t *testing.T) {
	h := NewHeap(func(a, b *int) bool { return *a < *b })
	if h.Len() != 0 {
		t.Fatalf("empty Len() = %d, want 0", h.Len())
	}
	if _, ok := h.Peek(); ok {
		t.Fatal("expected empty Peek")
	}
	if _, ok := h.Pop(); ok {
		t.Fatal("expected empty Pop")
	}
	x := 1
	if _, ok := h.ReplaceTop(&x); ok {
		t.Fatal("expected empty ReplaceTop")
	}

	// ReplaceTop at len == 1 and with new < old.
	single := 10
	h.Push(&single)
	smaller := 3
	if prev, ok := h.ReplaceTop(&smaller); !ok || *prev != 10 {
		t.Fatalf("ReplaceTop(len=1) = (%v, %v), want 10", prev, ok)
	}
	if top, ok := h.Peek(); !ok || *top != 3 {
		t.Fatalf("Peek after ReplaceTop(len=1) = (%v, %v), want 3", top, ok)
	}
	h.Reset()
	// Empty Reset is a safe no-op.
	h.Reset()

	vals := []int{7, 3, 9, 1, 5, 3, 8, 2}
	for i := range vals {
		h.Push(&vals[i])
	}
	top, ok := h.Peek()
	if !ok || *top != 1 {
		t.Fatalf("Peek() = (%v, %v), want 1", top, ok)
	}
	repl := 6
	prev, ok := h.ReplaceTop(&repl)
	if !ok || *prev != 1 {
		t.Fatalf("ReplaceTop() = (%v, %v), want 1", prev, ok)
	}

	var got []int
	for h.Len() > 0 {
		p, ok := h.Pop()
		if !ok {
			t.Fatal("unexpected empty Pop")
		}
		got = append(got, *p)
	}
	want := []int{2, 3, 3, 5, 6, 7, 8, 9}
	if !slices.Equal(got, want) {
		t.Fatalf("popped = %v, want %v", got, want)
	}
	backing := h.items[:cap(h.items)]
	for i, p := range backing {
		if p != nil {
			t.Fatalf("backing slot %d retained pointer after Pop", i)
		}
	}

	// Fix after mutating elements up and down on a height >= 3 heap, then drain completely.
	m := []int{10, 20, 30, 40, 50, 60, 70, 80, 90}
	for i := range m {
		h.Push(&m[i])
	}
	*h.items[7] = 1
	h.Fix(7)
	if p, _ := h.Peek(); *p != 1 {
		t.Fatalf("Peek after Fix(up, height>=3) = %d, want 1", *p)
	}
	*h.items[0] = 99
	h.Fix(0)
	if p, _ := h.Peek(); *p != 10 {
		t.Fatalf("Peek after Fix(down, height>=3) = %d, want 10", *p)
	}
	var drained []int
	for h.Len() > 0 {
		p, _ := h.Pop()
		drained = append(drained, *p)
	}
	wantDrained := []int{10, 20, 30, 40, 50, 60, 70, 90, 99}
	if !slices.Equal(drained, wantDrained) {
		t.Fatalf("drained after Fix = %v, want %v", drained, wantDrained)
	}

	h.Reset()
	if h.Len() != 0 {
		t.Fatalf("Len after Reset = %d, want 0", h.Len())
	}
	for i, p := range h.items[:cap(h.items)] {
		if p != nil {
			t.Fatalf("backing slot %d retained pointer after Reset", i)
		}
	}

	assertPanics := func(name string, fn func()) {
		t.Helper()
		defer func() {
			if recover() == nil {
				t.Fatalf("%s: expected panic", name)
			}
		}()
		fn()
	}
	assertPanics("nil less", func() { _ = NewHeap[int](nil) })
	assertPanics("Fix out of range", func() { h.Fix(0) })
	assertPanics("Fix negative index", func() { h.Fix(-1) })
	var zeroHeap Heap[int]
	assertPanics("zero-value Push", func() { zeroHeap.Push(1) })
	if zeroHeap.Len() != 0 {
		t.Fatalf("zeroHeap.Len() after panicked Push = %d, want 0", zeroHeap.Len())
	}
}
