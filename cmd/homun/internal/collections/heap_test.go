package collections

import (
	"slices"
	"testing"
)

func TestHeapOrderReplaceTopFixResetAndRelease(t *testing.T) {
	h := NewHeap(func(a, b *int) bool { return *a < *b })
	if h.Len() != 0 {
		t.Fatalf("zero Len() = %d, want 0", h.Len())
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

	// Fix after mutating a middle element up and down.
	m := []int{10, 20, 30}
	for i := range m {
		h.Push(&m[i])
	}
	*h.items[1] = 1
	h.Fix(1)
	if p, _ := h.Peek(); *p != 1 {
		t.Fatalf("Peek after Fix(up) = %d, want 1", *p)
	}
	*h.items[0] = 99
	h.Fix(0)
	if p, _ := h.Peek(); *p != 10 {
		t.Fatalf("Peek after Fix(down) = %d, want 10", *p)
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
}
