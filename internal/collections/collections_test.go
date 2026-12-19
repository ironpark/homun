package collections

import (
	"slices"
	"testing"
)

func TestReorderBufferOrderWrapReleaseAndGuards(t *testing.T) {
	b := NewReorderBuffer[*int](4)
	if b.Next() != 0 {
		t.Fatalf("Next() = %d, want 0", b.Next())
	}
	if _, ok := b.Pop(); ok {
		t.Fatal("expected empty Pop")
	}

	v0, v1, v2, v3, v4, v5 := 10, 20, 30, 40, 50, 60
	// Insert out of order across wrap-around boundary.
	b.Put(2, &v2)
	b.Put(0, &v0)
	b.Put(3, &v3)
	if got, ok := b.Pop(); !ok || *got != 10 {
		t.Fatalf("Pop 0 = %v, %v", got, ok)
	}
	if _, ok := b.Pop(); ok {
		t.Fatal("expected Pop 1 blocked until index 1 arrives")
	}
	b.Put(4, &v4)
	b.Put(1, &v1)
	if got, ok := b.Pop(); !ok || *got != 20 {
		t.Fatalf("Pop 1 = %v, %v", got, ok)
	}
	b.Put(5, &v5)

	got := []int{20}
	for {
		p, ok := b.Pop()
		if !ok {
			break
		}
		got = append(got, *p)
	}
	if !slices.Equal(got, []int{20, 30, 40, 50, 60}) || b.Next() != 6 {
		t.Fatalf("got=%v next=%d", got, b.Next())
	}
	// Verify popped slots cleared to nil (no retained pointer references).
	for i, slot := range b.slots {
		if slot != nil {
			t.Fatalf("slot %d retained pointer after Pop", i)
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
	assertPanics("non-positive window", func() { _ = NewReorderBuffer[int](0) })
	assertPanics("below window", func() { b.Put(5, &v5) })
	assertPanics("above window", func() { b.Put(10, &v5) })
	b.Put(6, &v0)
	assertPanics("duplicate index", func() { b.Put(6, &v1) })
}

func TestRingBufferOrderAndEviction(t *testing.T) {
	var r RingBuffer[int]
	if r.Push(1, 0) || r.Len() != 0 {
		t.Fatal("limit=0 must be no-op")
	}
	for i := 1; i <= 3; i++ {
		if r.Push(i, 3) {
			t.Fatalf("unexpected eviction at %d", i)
		}
	}
	if !r.Push(4, 3) || !r.Push(5, 3) {
		t.Fatal("expected evictions once full")
	}
	if got := r.Snapshot(); !slices.Equal(got, []int{3, 4, 5}) {
		t.Fatalf("Snapshot() = %v, want [3 4 5]", got)
	}
	var iterated []int
	r.ForEach(func(v int) { iterated = append(iterated, v) })
	if !slices.Equal(iterated, []int{3, 4, 5}) {
		t.Fatalf("ForEach = %v, want [3 4 5]", iterated)
	}
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		r.Push(6, 5)
	}()
	if !panicked {
		t.Fatal("expected panic when RingBuffer.Push limit changes after earlier positive Push")
	}
}

func TestSetOperations(t *testing.T) {
	s := NewSet[string](4)
	if !s.Add("a") || s.Add("a") {
		t.Fatal("Add return value mismatch")
	}
	if !s.Has("a") || s.Has("b") || s.Len() != 1 {
		t.Fatal("Has/Len mismatch")
	}
	s.Delete("a")
	if s.Has("a") || s.Len() != 0 {
		t.Fatal("Delete mismatch")
	}
}

func TestQueueWrapGrowReleaseAndDrain(t *testing.T) {
	var q Queue[*int]
	if q.Len() != 0 {
		t.Fatalf("zero Len() = %d, want 0", q.Len())
	}
	if _, ok := q.Pop(); ok {
		t.Fatal("expected empty Pop")
	}
	if _, ok := q.Peek(); ok {
		t.Fatal("expected empty Peek")
	}
	if got := q.Drain(); got != nil {
		t.Fatalf("empty Drain() = %v, want nil", got)
	}

	vals := make([]int, 20)
	for i := range vals {
		vals[i] = i + 1
	}

	// Fill initial 8-slot buffer, pop 5 to advance head, then push 12 more to force wrap + grow.
	for i := range 8 {
		q.Push(&vals[i])
	}
	for i := range 5 {
		got, ok := q.Pop()
		if !ok || *got != vals[i] {
			t.Fatalf("Pop %d = (%v, %v), want %d", i, got, ok, vals[i])
		}
		if q.buf[i] != nil {
			t.Fatalf("slot %d retained reference after Pop", i)
		}
	}
	for i := 8; i < 20; i++ {
		q.Push(&vals[i])
	}
	if q.Len() != 15 {
		t.Fatalf("Len() = %d, want 15", q.Len())
	}
	if p, ok := q.Peek(); !ok || *p != vals[5] {
		t.Fatalf("Peek() = (%v, %v), want %d", p, ok, vals[5])
	}

	drained := q.Drain()
	if len(drained) != 15 || q.Len() != 0 {
		t.Fatalf("Drain len=%d remaining=%d, want 15/0", len(drained), q.Len())
	}
	for i, p := range drained {
		if *p != vals[5+i] {
			t.Fatalf("drained[%d] = %d, want %d", i, *p, vals[5+i])
		}
	}
	for i, p := range q.buf {
		if p != nil {
			t.Fatalf("slot %d retained reference after Drain", i)
		}
	}

	q.Push(&vals[0])
	q.Push(&vals[1])
	q.Reset()
	if q.Len() != 0 || q.buf[0] != nil || q.buf[1] != nil {
		t.Fatalf("Reset did not clear queue state/refs")
	}
}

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
	for i, p := range h.items[:cap(h.items)] {
		if p != nil {
			t.Fatalf("backing slot %d retained pointer after Pop", i)
		}
	}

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
	var zeroHeap Heap[int]
	assertPanics("zero-value Push", func() { zeroHeap.Push(1) })
	if zeroHeap.Len() != 0 {
		t.Fatalf("zeroHeap.Len() after panicked Push = %d, want 0", zeroHeap.Len())
	}
}
