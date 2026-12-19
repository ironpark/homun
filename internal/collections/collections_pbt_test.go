package collections_test

import (
	"fmt"
	"maps"
	"slices"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/collections"
	"github.com/ironpark/homun/stateful"
)

func TestReorderBuffer_PBT_MatchesMapOracle(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		window := ht.Draw("window", gen.IntRange(1, 16))
		totalOps := ht.Draw("ops", gen.IntRange(0, 64))

		rb := collections.NewReorderBuffer[int](window)
		ref := make(map[int]int, window)
		refNext := 0

		for range totalOps {
			// Choose Put on a free slot in [next, next+window) or Pop.
			var freeOffsets []int
			for off := range window {
				if _, used := ref[refNext+off]; !used {
					freeOffsets = append(freeOffsets, off)
				}
			}
			doPut := ht.Draw("do_put", gen.Bool())
			if doPut && len(freeOffsets) > 0 {
				pick := ht.Draw("slot_idx", gen.IntRange(0, len(freeOffsets)-1))
				idx := refNext + freeOffsets[pick]
				val := ht.Draw("val", gen.IntRange(-1000, 1000))
				rb.Put(idx, val)
				ref[idx] = val
			} else {
				got, ok := rb.Pop()
				want, wantOK := ref[refNext]
				if ok != wantOK || (ok && got != want) {
					ht.Fatalf("Pop mismatch at next=%d: got=(%d,%v) want=(%d,%v)", refNext, got, ok, want, wantOK)
				}
				if wantOK {
					delete(ref, refNext)
					refNext++
				}
			}
			if rb.Next() != refNext {
				ht.Fatalf("Next() = %d, want %d", rb.Next(), refNext)
			}
		}

		// Drain remaining consecutive entries.
		for {
			got, ok := rb.Pop()
			want, wantOK := ref[refNext]
			if ok != wantOK || (ok && got != want) {
				ht.Fatalf("drain Pop mismatch at next=%d: got=(%d,%v) want=(%d,%v)", refNext, got, ok, want, wantOK)
			}
			if !wantOK {
				break
			}
			delete(ref, refNext)
			refNext++
		}
	}, homun.WithChecks(100), homun.WithSeed(101), homun.WithNoCache())
}

func TestRingBuffer_PBT_MatchesSliceOracle(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		limit := ht.Draw("limit", gen.IntRange(1, 16))
		vals := ht.Draw("vals", gen.SliceOf(gen.IntRange(-100, 100), 0, 64))

		var rb collections.RingBuffer[int]
		var ref []int
		for i, v := range vals {
			evicted := rb.Push(v, limit)
			wantEvicted := len(ref) == limit
			if evicted != wantEvicted {
				ht.Fatalf("step %d: Push evicted=%v, want %v (limit=%d)", i, evicted, wantEvicted, limit)
			}
			if wantEvicted {
				ref = append(ref[1:], v)
			} else {
				ref = append(ref, v)
			}
			if rb.Len() != len(ref) {
				ht.Fatalf("step %d: Len()=%d, want %d", i, rb.Len(), len(ref))
			}
		}

		if got := rb.Snapshot(); !slices.Equal(got, ref) {
			ht.Fatalf("Snapshot()=%v, want %v", got, ref)
		}
		var iterated []int
		rb.ForEach(func(v int) { iterated = append(iterated, v) })
		if !slices.Equal(iterated, ref) {
			ht.Fatalf("ForEach()=%v, want %v", iterated, ref)
		}
	}, homun.WithChecks(100), homun.WithSeed(102), homun.WithNoCache())
}

func TestSet_StatefulPBT_MatchesMapModel(t *testing.T) {
	keyGen := gen.IntRange(0, 12)
	stateful.Run(t, stateful.Config[collections.Set[int], map[int]bool]{
		MaxSteps: 40,
		NewSUT:   func() collections.Set[int] { return collections.NewSet[int](4) },
		NewModel: func() map[int]bool { return make(map[int]bool) },
		Actions: []stateful.ActionSpec[collections.Set[int], map[int]bool]{
			stateful.StaticRule("Add", 3, keyGen,
				func(s collections.Set[int], k int) bool { return s.Add(k) },
				func(m *map[int]bool, k int, added bool) error {
					want := !(*m)[k]
					(*m)[k] = true
					if added != want {
						return fmt.Errorf("Add(%d)=%v, want %v", k, added, want)
					}
					return nil
				},
			),
			stateful.StaticRule("Has", 2, keyGen,
				func(s collections.Set[int], k int) bool { return s.Has(k) },
				func(m *map[int]bool, k int, ok bool) error {
					if ok != (*m)[k] {
						return fmt.Errorf("Has(%d)=%v, want %v", k, ok, (*m)[k])
					}
					return nil
				},
			),
			stateful.StaticRule("Delete", 2, keyGen,
				func(s collections.Set[int], k int) struct{} { s.Delete(k); return struct{}{} },
				func(m *map[int]bool, k int, _ struct{}) error {
					delete(*m, k)
					return nil
				},
			),
		},
		CheckInvariant: func(s collections.Set[int], m map[int]bool) error {
			if s.Len() != len(m) {
				return fmt.Errorf("Len()=%d, want %d", s.Len(), len(m))
			}
			for k := range maps.Keys(m) {
				if !s.Has(k) {
					return fmt.Errorf("missing expected key %d", k)
				}
			}
			return nil
		},
	}, homun.WithChecks(80), homun.WithSeed(103), homun.WithNoCache())
}

func TestQueue_StatefulPBT_MatchesSliceOracle(t *testing.T) {
	valGen := gen.IntRange(-1000, 1000)
	stateful.Run(t, stateful.Config[*collections.Queue[int], []int]{
		MaxSteps: 60,
		NewSUT:   func() *collections.Queue[int] { return &collections.Queue[int]{} },
		NewModel: func() []int { return nil },
		Actions: []stateful.ActionSpec[*collections.Queue[int], []int]{
			stateful.StaticRule("Push", 5, valGen,
				func(q *collections.Queue[int], v int) struct{} { q.Push(v); return struct{}{} },
				func(m *[]int, v int, _ struct{}) error {
					*m = append(*m, v)
					return nil
				},
			),
			stateful.StaticRule("Pop", 4, gen.Const(struct{}{}),
				func(q *collections.Queue[int], _ struct{}) popRes {
					v, ok := q.Pop()
					return popRes{val: v, ok: ok}
				},
				func(m *[]int, _ struct{}, got popRes) error {
					if len(*m) == 0 {
						if got.ok {
							return fmt.Errorf("Pop on empty returned (%d, true)", got.val)
						}
						return nil
					}
					want := (*m)[0]
					*m = (*m)[1:]
					if !got.ok || got.val != want {
						return fmt.Errorf("Pop = (%d, %v), want (%d, true)", got.val, got.ok, want)
					}
					return nil
				},
			),
			stateful.StaticRule("Peek", 2, gen.Const(struct{}{}),
				func(q *collections.Queue[int], _ struct{}) popRes {
					v, ok := q.Peek()
					return popRes{val: v, ok: ok}
				},
				func(m *[]int, _ struct{}, got popRes) error {
					if len(*m) == 0 {
						if got.ok {
							return fmt.Errorf("Peek on empty returned (%d, true)", got.val)
						}
						return nil
					}
					if !got.ok || got.val != (*m)[0] {
						return fmt.Errorf("Peek = (%d, %v), want (%d, true)", got.val, got.ok, (*m)[0])
					}
					return nil
				},
			),
			stateful.StaticRule("Drain", 1, gen.Const(struct{}{}),
				func(q *collections.Queue[int], _ struct{}) []int { return q.Drain() },
				func(m *[]int, _ struct{}, got []int) error {
					if !slices.Equal(got, *m) {
						return fmt.Errorf("Drain = %v, want %v", got, *m)
					}
					*m = nil
					return nil
				},
			),
			stateful.StaticRule("Reset", 1, gen.Const(struct{}{}),
				func(q *collections.Queue[int], _ struct{}) struct{} { q.Reset(); return struct{}{} },
				func(m *[]int, _ struct{}, _ struct{}) error {
					*m = nil
					return nil
				},
			),
		},
		CheckInvariant: func(q *collections.Queue[int], m []int) error {
			if q.Len() != len(m) {
				return fmt.Errorf("Len() = %d, want %d", q.Len(), len(m))
			}
			return nil
		},
	}, homun.WithChecks(100), homun.WithSeed(104), homun.WithNoCache())
}

type popRes struct {
	val int
	ok  bool
}

func TestHeap_StatefulPBT_MatchesSortedSliceOracle(t *testing.T) {
	valGen := gen.IntRange(-500, 500)
	stateful.Run(t, stateful.Config[*collections.Heap[int], []int]{
		MaxSteps: 60,
		NewSUT:   func() *collections.Heap[int] { return collections.NewHeap(func(a, b int) bool { return a < b }) },
		NewModel: func() []int { return nil },
		Actions: []stateful.ActionSpec[*collections.Heap[int], []int]{
			stateful.StaticRule("Push", 5, valGen,
				func(h *collections.Heap[int], v int) struct{} { h.Push(v); return struct{}{} },
				func(m *[]int, v int, _ struct{}) error {
					*m = append(*m, v)
					slices.Sort(*m)
					return nil
				},
			),
			stateful.StaticRule("Pop", 4, gen.Const(struct{}{}),
				func(h *collections.Heap[int], _ struct{}) popRes {
					v, ok := h.Pop()
					return popRes{val: v, ok: ok}
				},
				func(m *[]int, _ struct{}, got popRes) error {
					if len(*m) == 0 {
						if got.ok {
							return fmt.Errorf("Pop on empty returned (%d, true)", got.val)
						}
						return nil
					}
					want := (*m)[0]
					*m = (*m)[1:]
					if !got.ok || got.val != want {
						return fmt.Errorf("Pop = (%d, %v), want (%d, true)", got.val, got.ok, want)
					}
					return nil
				},
			),
			stateful.StaticRule("Peek", 2, gen.Const(struct{}{}),
				func(h *collections.Heap[int], _ struct{}) popRes {
					v, ok := h.Peek()
					return popRes{val: v, ok: ok}
				},
				func(m *[]int, _ struct{}, got popRes) error {
					if len(*m) == 0 {
						if got.ok {
							return fmt.Errorf("Peek on empty returned (%d, true)", got.val)
						}
						return nil
					}
					if !got.ok || got.val != (*m)[0] {
						return fmt.Errorf("Peek = (%d, %v), want (%d, true)", got.val, got.ok, (*m)[0])
					}
					return nil
				},
			),
			stateful.StaticRule("ReplaceTop", 3, valGen,
				func(h *collections.Heap[int], v int) popRes {
					prev, ok := h.ReplaceTop(v)
					return popRes{val: prev, ok: ok}
				},
				func(m *[]int, v int, got popRes) error {
					if len(*m) == 0 {
						if got.ok {
							return fmt.Errorf("ReplaceTop on empty returned (%d, true)", got.val)
						}
						return nil
					}
					want := (*m)[0]
					(*m)[0] = v
					slices.Sort(*m)
					if !got.ok || got.val != want {
						return fmt.Errorf("ReplaceTop(%d) = (%d, %v), want (%d, true)", v, got.val, got.ok, want)
					}
					return nil
				},
			),
			stateful.StaticRule("Reset", 1, gen.Const(struct{}{}),
				func(h *collections.Heap[int], _ struct{}) struct{} { h.Reset(); return struct{}{} },
				func(m *[]int, _ struct{}, _ struct{}) error {
					*m = nil
					return nil
				},
			),
		},
		CheckInvariant: func(h *collections.Heap[int], m []int) error {
			if h.Len() != len(m) {
				return fmt.Errorf("Len() = %d, want %d", h.Len(), len(m))
			}
			if len(m) > 0 {
				top, ok := h.Peek()
				if !ok || top != m[0] {
					return fmt.Errorf("Peek() = (%d, %v), want (%d, true)", top, ok, m[0])
				}
			}
			return nil
		},
	}, homun.WithChecks(100), homun.WithSeed(105), homun.WithNoCache())
}
