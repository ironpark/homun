package tape

import (
	"slices"
	"testing"
)

func evalWithSource(fn func(s *Source) bool) func([]uint64) EvalResult {
	return func(cand []uint64) EvalResult {
		s := NewShrinkSource(cand, Limits{})
		var failed bool
		func() {
			defer func() {
				if r := recover(); r != nil {
					if _, ok := r.(OverrunSignal); ok {
						failed = false
						return
					}
					if _, ok := r.(DiscardSignal); ok {
						failed = false
						return
					}
					panic(r)
				}
			}()
			failed = fn(s)
		}()
		s.CloseOpenSpans()
		out := OutcomePass
		if failed {
			out = OutcomeFail
		}
		return EvalResult{
			Outcome:   out,
			Choices:   s.Choices(),
			Canonical: s.RawValues(),
			Spans:     s.Spans(),
			Sig:       FailureSig{ID: "test"},
		}
	}
}

func TestNewShrinkPasses(t *testing.T) {
	t.Run("SpanMerge_flattens_nested_lists", func(t *testing.T) {
		eval := evalWithSource(func(s *Source) bool {
			total := 0
			for range 100 {
				spOuter := s.BeginSpan(SpanElement, "")
				if !s.DrawBool(0.5) {
					s.CancelSpan(spOuter)
					break
				}
				for range 100 {
					spInner := s.BeginSpan(SpanElement, "")
					if !s.DrawBool(0.5) {
						s.CancelSpan(spInner)
						break
					}
					_ = s.Draw(0)
					s.EndSpan(spInner)
					total++
				}
				s.EndSpan(spOuter)
			}
			return total > 4
		})

		// Two inner lists: [0, 0] and [0, 0, 0] -> total 5 > 4.
		initTape := []uint64{
			1, 1, 0, 1, 0, 0,
			1, 1, 0, 1, 0, 1, 0, 0,
			0,
		}
		init := eval(initTape)
		if init.Outcome != OutcomeFail {
			t.Fatal("initial tape must fail")
		}
		res := Shrink(init, ShrinkConfig{MaxRuns: 200}, eval)
		if res.Status != ShrinkConverged {
			t.Fatalf("expected converged, got %s", res.Status)
		}
		// Merged single list of 5 zeros: [1, 1,0, 1,0, 1,0, 1,0, 1,0, 0, 0] (length 13).
		want := []uint64{1, 1, 0, 1, 0, 1, 0, 1, 0, 1, 0, 0, 0}
		if !slices.Equal(res.Best, want) {
			t.Fatalf("got %v, want %v", res.Best, want)
		}

		// Nested minLen>=1 sequences where each inner element 0 had its ignored continue bit
		// shrunk to 0: splicing B into A must normalize B's first inner continue bit to 1.
		evalMin1 := evalWithSource(func(s *Source) bool {
			seen := map[uint64]bool{}
			for i := range 20 {
				spOuter := s.BeginSpan(SpanElement, "")
				bOuter := s.DrawBool(0.5)
				if i >= 1 && !bOuter {
					s.CancelSpan(spOuter)
					break
				}
				for j := range 20 {
					spInner := s.BeginSpan(SpanElement, "")
					bInner := s.DrawBool(0.5)
					if j >= 1 && !bInner {
						s.CancelSpan(spInner)
						break
					}
					seen[s.Draw(100)] = true
					s.EndSpan(spInner)
				}
				s.EndSpan(spOuter)
			}
			return len(seen) >= 3
		})
		// Outer 0: [0 (minLen=1), 0 (inner minLen=1), 0, 0 (stop)]
		// Outer 1: [1 (cont),     0 (inner minLen=1), 1, 1, 2, 0 (stop)]
		// Outer stop: 0
		initMin1 := evalMin1([]uint64{0, 0, 0, 0, 1, 0, 1, 1, 2, 0, 0})
		resMin1 := Shrink(initMin1, ShrinkConfig{MaxRuns: 200}, evalMin1)
		if resMin1.Status != ShrinkConverged {
			t.Fatalf("minLen=1 merge expected converged, got %s", resMin1.Status)
		}
		wantMin1 := []uint64{0, 0, 0, 1, 1, 1, 2, 0, 0}
		if !slices.Equal(resMin1.Best, wantMin1) {
			t.Fatalf("minLen=1 merge got %v, want %v", resMin1.Best, wantMin1)
		}

		// Nested minLen=2 merge (Astra S1): BOTH mandatory inner bits of B shrunk to 0
		// must be normalized to 1 when splicing B into A.
		evalMin2 := evalWithSource(func(s *Source) bool {
			seen := map[uint64]bool{}
			for i := range 20 {
				spOuter := s.BeginSpan(SpanElement, "")
				bOuter := s.DrawBool(0.5)
				if i >= 1 && !bOuter {
					s.CancelSpan(spOuter)
					break
				}
				for j := range 20 {
					spInner := s.BeginSpan(SpanElement, "")
					bInner := s.DrawBool(0.5)
					if j >= 2 && !bInner {
						s.CancelSpan(spInner)
						break
					}
					seen[s.Draw(100)] = true
					s.EndSpan(spInner)
				}
				s.EndSpan(spOuter)
			}
			return len(seen) >= 4
		})
		// Outer 0: [0, 0,1, 0,2, 0]  Outer 1: [1, 0,3, 0,4, 0]  Outer stop: 0 (13 choices)
		// Merged:  [0, 0,1, 0,2, 1,3, 1,4, 0, 0] (11 choices)
		resMin2 := Shrink(evalMin2([]uint64{0, 0, 1, 0, 2, 0, 1, 0, 3, 0, 4, 0, 0}), ShrinkConfig{MaxRuns: 200}, evalMin2)
		if resMin2.Status != ShrinkConverged || len(resMin2.Best) != 11 {
			t.Fatalf("minLen=2 merge got status=%s len=%d best=%v, want converged len=11",
				resMin2.Status, len(resMin2.Best), resMin2.Best)
		}
	})

	t.Run("LengthElemShrink_shrinks_FlatMap_fixed_slice", func(t *testing.T) {
		eval := evalWithSource(func(s *Source) bool {
			n := int(s.Draw(99)) + 1
			maxV := uint64(0)
			for range n {
				v := s.Draw(1000)
				if v > maxV {
					maxV = v
				}
			}
			return maxV >= 900
		})

		// n=5, elems=[0, 0, 0, 0, 950] -> should shrink to n=1, [900] => [0, 900].
		init := eval([]uint64{4, 0, 0, 0, 0, 950})
		res := Shrink(init, ShrinkConfig{MaxRuns: 200}, eval)
		if res.Status != ShrinkConverged {
			t.Fatalf("expected converged, got %s", res.Status)
		}
		want := []uint64{0, 900}
		if !slices.Equal(res.Best, want) {
			t.Fatalf("got %v, want %v", res.Best, want)
		}

		// Regression (Astra S2): when BOTH first and last elements are required
		// ([4, 1, 0, 0, 0, 2]), interior probe shrinks to [1, 1, 2].
		evalEnds := evalWithSource(func(s *Source) bool {
			n := int(s.Draw(99)) + 1
			xs := make([]uint64, n)
			for i := range n {
				xs[i] = s.Draw(10)
			}
			return len(xs) >= 2 && xs[0] == 1 && xs[len(xs)-1] == 2
		})
		resEnds := Shrink(evalEnds([]uint64{4, 1, 0, 0, 0, 2}), ShrinkConfig{MaxRuns: 200}, evalEnds)
		if resEnds.Status != ShrinkConverged || !slices.Equal(resEnds.Best, []uint64{1, 1, 2}) {
			t.Fatalf("interior lengthlist got status=%s best=%v, want converged [1 1 2]", resEnds.Status, resEnds.Best)
		}
	})

	t.Run("SpanDeleteReindex_shrinks_index_cycle", func(t *testing.T) {
		eval := evalWithSource(func(s *Source) bool {
			var xs []int
			for range 20 {
				sp := s.BeginSpan(SpanElement, "")
				if !s.DrawBool(0.5) {
					s.CancelSpan(sp)
					break
				}
				xs = append(xs, int(s.Draw(10)))
				s.EndSpan(sp)
			}
			for _, v := range xs {
				if v >= len(xs) {
					return false
				}
			}
			for i, j := range xs {
				if i != j && xs[j] == i {
					return true
				}
			}
			return false
		})

		// [0, 0, 3, 2] -> 2-cycle at indices 2<->3, must reindex down to [1, 0].
		init := eval([]uint64{1, 0, 1, 0, 1, 3, 1, 2, 0})
		res := Shrink(init, ShrinkConfig{MaxRuns: 300}, eval)
		if res.Status != ShrinkConverged {
			t.Fatalf("expected converged, got %s", res.Status)
		}
		want := []uint64{1, 1, 1, 0, 0}
		if !slices.Equal(res.Best, want) {
			t.Fatalf("got %v, want %v", res.Best, want)
		}
	})

	t.Run("PairDeltaAndRedistribute_delta_and_transfer", func(t *testing.T) {
		// 1. Simultaneous delta decrease: x >= 10 && |x-y| == 1 starting near MaxInt64.
		const bigMax uint64 = (1 << 62) - 1
		evalDiff := evalWithSource(func(s *Source) bool {
			x := s.Draw(bigMax) + 1
			y := s.Draw(bigMax) + 1
			if x < 10 {
				return false
			}
			return (x > y && x-y == 1) || (y > x && y-x == 1)
		})
		initDiff := evalDiff([]uint64{bigMax - 2, bigMax - 1})
		resDiff := Shrink(initDiff, ShrinkConfig{MaxRuns: 500}, evalDiff)
		if resDiff.Status != ShrinkConverged {
			t.Fatalf("expected converged, got %s", resDiff.Status)
		}
		if !slices.Equal(resDiff.Best, []uint64{9, 8}) {
			t.Fatalf("diff got %v, want [9 8] ((10, 9))", resDiff.Best)
		}

		// 2. Redistribution: a + b >= 1000 with max=1000 -> shrinks to [0, 1000].
		evalSum := evalWithSource(func(s *Source) bool {
			a := s.Draw(1000)
			b := s.Draw(1000)
			return a+b >= 1000
		})
		initSum := evalSum([]uint64{600, 400})
		resSum := Shrink(initSum, ShrinkConfig{MaxRuns: 300}, evalSum)
		if resSum.Status != ShrinkConverged {
			t.Fatalf("expected converged, got %s", resSum.Status)
		}
		if !slices.Equal(resSum.Best, []uint64{0, 1000}) {
			t.Fatalf("sum got %v, want [0 1000]", resSum.Best)
		}

		// 3. Zigzag zero-crossing lowering: x0 + 3 == x1 in [-10, 10] (zigzag ranks 0->0, 1->+1, 2->-1, ...).
		// Both (-3, 0) [6, 0] and (+1, +4) [1, 7] must reach (0, +3) [0, 5].
		decodeZZ := func(r uint64) int {
			if r == 0 {
				return 0
			}
			if r%2 == 1 {
				return int((r + 1) / 2)
			}
			return -int(r / 2)
		}
		evalZZ := evalWithSource(func(s *Source) bool {
			a := decodeZZ(s.Draw(20))
			b := decodeZZ(s.Draw(20))
			return a+3 == b
		})
		for _, start := range [][]uint64{{6, 0}, {1, 7}} {
			r := Shrink(evalZZ(start), ShrinkConfig{MaxRuns: 200}, evalZZ)
			if r.Status != ShrinkConverged || !slices.Equal(r.Best, []uint64{0, 5}) {
				t.Fatalf("zigzag start=%v got status=%s best=%v, want converged [0 5]", start, r.Status, r.Best)
			}
		}

		// 4. Exponential upper-bound probes collapse 20 huge 63-bit values with x[i] >= i well under 500 runs.
		const big63 uint64 = (1 << 63) - 1
		eval20 := evalWithSource(func(s *Source) bool {
			for i := range 20 {
				if s.Draw(big63) < uint64(i) {
					return false
				}
			}
			return true
		})
		raw20 := make([]uint64, 20)
		for i := range raw20 {
			raw20[i] = big63 - uint64(i*997)
		}
		res20 := Shrink(eval20(raw20), ShrinkConfig{MaxRuns: 1000}, eval20)
		if res20.Status != ShrinkConverged || res20.Runs > 500 {
			t.Fatalf("20x63-bit threshold shrink got status=%s runs=%d (want converged, <= 500)", res20.Status, res20.Runs)
		}
		for i, v := range res20.Best {
			if v != uint64(i) {
				t.Fatalf("res20.Best[%d] = %d, want %d", i, v, i)
			}
		}
	})

	t.Run("SpanOrderNormalize_sorts_sibling_elements", func(t *testing.T) {
		eval := evalWithSource(func(s *Source) bool {
			seen := map[uint64]bool{}
			for range 20 {
				sp := s.BeginSpan(SpanElement, "")
				if !s.DrawBool(0.5) {
					s.CancelSpan(sp)
					break
				}
				seen[s.Draw(100)] = true
				s.EndSpan(sp)
			}
			return len(seen) >= 3
		})

		// Unsorted [2, 0, 1] -> sorted [0, 1, 2].
		init := eval([]uint64{1, 2, 1, 0, 1, 1, 0})
		res := Shrink(init, ShrinkConfig{MaxRuns: 200}, eval)
		if res.Status != ShrinkConverged {
			t.Fatalf("expected converged, got %s", res.Status)
		}
		want := []uint64{1, 0, 1, 1, 1, 2, 0}
		if !slices.Equal(res.Best, want) {
			t.Fatalf("got %v, want %v", res.Best, want)
		}

		// Variable-width elements (Astra S2 + Opus S1):
		//   - [1, 9] followed by [1, 2, 7] MUST reorder to [1, 2, 7, 1, 9, 0] (concat-lex smaller).
		//   - [1, 0, 0] followed by [1, 5] is ALREADY concat-lex minimal (0 wasted swaps).
		evalVarWidth := evalWithSource(func(s *Source) bool {
			var saw9, saw27 bool
			for range 10 {
				sp := s.BeginSpan(SpanElement, "")
				if !s.DrawBool(0.5) {
					s.CancelSpan(sp)
					break
				}
				v := s.Draw(10)
				if v == 9 {
					saw9 = true
				} else if v == 2 {
					if s.Draw(10) == 7 {
						saw27 = true
					}
				}
				s.EndSpan(sp)
			}
			return saw9 && saw27
		})
		initVW := evalVarWidth([]uint64{1, 9, 1, 2, 7, 0})
		resVW := Shrink(initVW, ShrinkConfig{MaxRuns: 200}, evalVarWidth)
		if resVW.Status != ShrinkConverged {
			t.Fatalf("var-width expected converged, got %s", resVW.Status)
		}
		if !slices.Equal(resVW.Best, []uint64{1, 2, 7, 1, 9, 0}) {
			t.Fatalf("var-width got %v, want [1 2 7 1 9 0]", resVW.Best)
		}
	})

	t.Run("ReviewRegressions_OverheadReceiverZeroAndBudget", func(t *testing.T) {
		// Regression (Astra M1): fixed-length 128-byte always-fail MUST converge to all-zero
		// cleanly without Stage 2 burning budget before Pass 3 zeroes the bytes.
		eval128 := evalWithSource(func(s *Source) bool {
			for range 128 {
				_ = s.Draw(255)
			}
			return true
		})
		raw128 := make([]uint64, 128)
		for i := range raw128 {
			raw128[i] = uint64((i*37 + 13) % 255)
		}
		res128 := Shrink(eval128(raw128), ShrinkConfig{MaxRuns: 1000}, eval128)
		if res128.Status != ShrinkConverged {
			t.Fatalf("128-byte always-fail expected converged, got %s (runs=%d)", res128.Status, res128.Runs)
		}
		for i, v := range res128.Best {
			if v != 0 {
				t.Fatalf("128-byte always-fail left non-zero byte at %d: %d (runs=%d)", i, v, res128.Runs)
			}
		}
		if res128.Runs > 200 {
			t.Fatalf("128-byte always-fail took too many runs: %d (want <= 200)", res128.Runs)
		}

		// Regression (Astra M3 + Opus M1): 16 independent minimal scalars [300..315] MUST
		// converge cleanly well below default MaxRuns=1000.
		eval16 := evalWithSource(func(s *Source) bool {
			for i := range 16 {
				if s.Draw(65535) < uint64(300+i) {
					return false
				}
			}
			return true
		})
		raw16 := make([]uint64, 16)
		for i := range raw16 {
			raw16[i] = uint64(300 + i)
		}
		res16 := Shrink(eval16(raw16), ShrinkConfig{MaxRuns: 1000}, eval16)
		if res16.Status != ShrinkConverged {
			t.Fatalf("16 independent scalars expected converged, got %s (runs=%d)", res16.Status, res16.Runs)
		}
		if res16.Runs > 450 {
			t.Fatalf("16 independent scalars took too many runs: %d (want <= 450)", res16.Runs)
		}

		// Regression (Astra S1): receiver==0 pair [1000, 0] with a+b>=1000 MUST reach [0, 1000].
		evalSum := evalWithSource(func(s *Source) bool {
			return s.Draw(1000)+s.Draw(1000) >= 1000
		})
		resSum := Shrink(evalSum([]uint64{1000, 0}), ShrinkConfig{MaxRuns: 200}, evalSum)
		if resSum.Status != ShrinkConverged || !slices.Equal(resSum.Best, []uint64{0, 1000}) {
			t.Fatalf("[1000, 0] sum shrink got status=%s best=%v, want converged [0 1000]", resSum.Status, resSum.Best)
		}

		// Regression (Opus M1): 50 scalars where only index 25 must equal 77 must stay cheap (< 150 runs).
		evalOne := evalWithSource(func(s *Source) bool {
			hit := false
			for i := range 50 {
				v := s.Draw(1000)
				if i == 25 && v == 77 {
					hit = true
				}
			}
			return hit
		})
		raw50 := make([]uint64, 50)
		for i := range raw50 {
			raw50[i] = uint64((i*29 + 7) % 200)
		}
		raw50[25] = 77
		resOne := Shrink(evalOne(raw50), ShrinkConfig{MaxRuns: 1000}, evalOne)
		if resOne.Status != ShrinkConverged || resOne.Runs > 150 {
			t.Fatalf("50 scalars one==77 got status=%s runs=%d (want converged, <= 150)", resOne.Status, resOne.Runs)
		}

		// Regression (Opus M1): 50 scalars with sum > 2000 MUST converge under default MaxRuns=1000
		// (must NOT exhaust budget in Stage 2 pair redistribution).
		evalSum50 := evalWithSource(func(s *Source) bool {
			var sum uint64
			for range 50 {
				sum += s.Draw(200)
			}
			return sum > 2000
		})
		rawSum50 := make([]uint64, 50)
		for i := range rawSum50 {
			rawSum50[i] = uint64(50 + (i*17)%150)
		}
		resSum50 := Shrink(evalSum50(rawSum50), ShrinkConfig{MaxRuns: 1000}, evalSum50)
		if resSum50.Status != ShrinkConverged {
			t.Fatalf("50 scalars sum>2000 expected converged, got %s (runs=%d)", resSum50.Status, resSum50.Runs)
		}

		// Regression (Astra M2): 4096-choice boolean run with 0 index-domain targets must allocate
		// negligibly in runSpanDeleteReindex (no per-element tape cloning).
		var boolTape []uint64
		for range 2048 {
			boolTape = append(boolTape, 1, 1)
		}
		boolTape = append(boolTape, 0)
		evalBool := evalWithSource(func(s *Source) bool {
			n := 0
			for range 2048 {
				sp := s.BeginSpan(SpanElement, "")
				if !s.DrawBool(0.5) {
					s.CancelSpan(sp)
					break
				}
				_ = s.DrawBool(0.5)
				s.EndSpan(sp)
				n++
			}
			return n >= 2048
		})
		resBool := Shrink(evalBool(boolTape), ShrinkConfig{MaxRuns: 50}, evalBool)
		if resBool.Runs > 50 {
			t.Fatalf("boolean run exceeded MaxRuns: %d", resBool.Runs)
		}
	})

	t.Run("span_first_full_group_delete_collapses_irrelevant_slice_in_one_step", func(t *testing.T) {
		// Irrelevant 16-element slice followed by a single failing flag:
		// full-group deletion collapses all 16 elements to 0 in a single shrink evaluation.
		var raw []uint64
		for range 16 {
			raw = append(raw, 1, 7)
		}
		raw = append(raw, 0, 1) // stop bit + failing flag

		evalFn := evalWithSource(func(s *Source) bool {
			for range 20 {
				sp := s.BeginSpan(SpanElement, "")
				if !s.DrawBool(0.5) {
					s.CancelSpan(sp)
					break
				}
				_ = s.Draw(10)
				s.EndSpan(sp)
			}
			return s.DrawBool(0.5)
		})
		res := Shrink(evalFn(raw), ShrinkConfig{MaxRuns: 50}, evalFn)
		if res.Status != ShrinkConverged {
			t.Fatalf("expected converged, got %s", res.Status)
		}
		if !slices.Equal(res.Best, []uint64{0, 1}) {
			t.Fatalf("expected full-group deletion to reach [0 1], got %v", res.Best)
		}
		// Step 0 verify (1) + full-group delete (1) + final checks (<= 4).
		if res.Runs > 8 {
			t.Fatalf("expected span-first full-group delete in <= 8 runs, took %d", res.Runs)
		}
	})

	t.Run("parallel_batch_matches_sequential_shortlex_exactly", func(t *testing.T) {
		// Regression for non-prefix shortlex trap: a*a + b >= 90 from [10, 80] MUST reach [4, 74],
		// never trapped at [10, 0], and w=4 must match w=1 identically.
		evalQuad := evalWithSource(func(s *Source) bool {
			a := s.Draw(20)
			b := s.Draw(80)
			return a*a+b >= 90
		})
		initQuad := evalQuad([]uint64{10, 80})
		seqQuad := Shrink(initQuad, ShrinkConfig{MaxRuns: 200}, evalQuad)
		parQuad := Shrink(initQuad, ShrinkConfig{
			MaxRuns: 200,
			Workers: 4,
			EvalBatch: func(cands [][]uint64) []EvalResult {
				out := make([]EvalResult, len(cands))
				for i, c := range cands {
					out[i] = evalQuad(c)
				}
				return out
			},
		}, evalQuad)
		if !slices.Equal(seqQuad.Best, []uint64{4, 74}) || !slices.Equal(parQuad.Best, []uint64{4, 74}) {
			t.Fatalf("shortlex minimality mismatch: seq=%v par=%v (want [4 74])", seqQuad.Best, parQuad.Best)
		}
		if seqQuad.Runs != parQuad.Runs {
			t.Fatalf("expected identical committed runs across w=1 and w=4: seq=%d par=%d", seqQuad.Runs, parQuad.Runs)
		}
	})
}
