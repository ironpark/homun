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
