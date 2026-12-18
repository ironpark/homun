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
