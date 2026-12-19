package tape

import (
	"math"
	"math/rand/v2"
	"slices"
	"testing"
)

func TestTapeCacheSeenOrAddCapsAndCollisions(t *testing.T) {
	t.Run("dedup_and_defensive_clone", func(t *testing.T) {
		c := newTapeCache(10, 1024)
		in := []uint64{1, 2, 3}
		if c.SeenOrAdd(in) {
			t.Fatal("first SeenOrAdd should return false")
		}
		// Mutate caller slice after insert; cached copy must remain untouched.
		in[0] = 999
		if !c.SeenOrAdd([]uint64{1, 2, 3}) {
			t.Fatal("expected original [1,2,3] to remain cached after caller mutation")
		}
		if c.SeenOrAdd([]uint64{999, 2, 3}) {
			t.Fatal("mutated [999,2,3] should not match cached [1,2,3]")
		}
	})

	t.Run("maxSize_cap", func(t *testing.T) {
		c := newTapeCache(2, 10_000)
		if c.SeenOrAdd([]uint64{1}) {
			t.Fatal("entry 1 should be new")
		}
		if c.SeenOrAdd([]uint64{2}) {
			t.Fatal("entry 2 should be new")
		}
		// Cache is now full (count == 2); entry 3 is not stored.
		if c.SeenOrAdd([]uint64{3}) {
			t.Fatal("entry 3 should be new")
		}
		if c.SeenOrAdd([]uint64{3}) {
			t.Fatal("entry 3 should not have been stored past maxSize")
		}
		if c.count != 2 {
			t.Fatalf("count = %d, want 2", c.count)
		}
		// Previously stored entries still hit.
		if !c.SeenOrAdd([]uint64{1}) || !c.SeenOrAdd([]uint64{2}) {
			t.Fatal("existing cached entries should still return true")
		}
	})

	t.Run("maxBytes_cap_and_oversize_entry", func(t *testing.T) {
		// Entry overhead is len(vals)*8 + 24.
		// len=1 -> 32 bytes; len=2 -> 40 bytes; len=10 -> 104 bytes.
		c := newTapeCache(100, 64)

		// Oversize single entry (104 > 64) must not be stored.
		big := make([]uint64, 10)
		if c.SeenOrAdd(big) || c.SeenOrAdd(big) {
			t.Fatal("oversize single entry must not be stored")
		}
		if c.count != 0 || c.bytes != 0 {
			t.Fatalf("oversize entry mutated cache accounting: count=%d bytes=%d", c.count, c.bytes)
		}

		// Two 32-byte entries fit exactly (64 bytes); third does not.
		if c.SeenOrAdd([]uint64{10}) {
			t.Fatal("first 32B entry should be new")
		}
		if c.SeenOrAdd([]uint64{20}) {
			t.Fatal("second 32B entry should be new")
		}
		if c.bytes != 64 || c.count != 2 {
			t.Fatalf("after 2 entries: count=%d bytes=%d, want 2, 64", c.count, c.bytes)
		}
		if c.SeenOrAdd([]uint64{30}) || c.SeenOrAdd([]uint64{30}) {
			t.Fatal("third entry should exceed maxBytes and not be stored")
		}
		// Existing entries still hit.
		if !c.SeenOrAdd([]uint64{10}) || !c.SeenOrAdd([]uint64{20}) {
			t.Fatal("cached entries should still hit")
		}
	})

	t.Run("hash_bucket_collision_safety", func(t *testing.T) {
		c := newTapeCache(10, 1024)
		target := []uint64{7, 8, 9}
		h := hashTape(target)
		// Pre-seed bucket h with a distinct colliding entry.
		c.buckets[h] = append(c.buckets[h], []uint64{1, 2, 3})
		c.count = 1
		c.bytes = 48

		// target collides on hash h, must NOT falsely match [1,2,3].
		if c.SeenOrAdd(target) {
			t.Fatal("collision caused false positive in SeenOrAdd")
		}
		if len(c.buckets[h]) != 2 {
			t.Fatalf("expected 2 entries in colliding bucket, got %d", len(c.buckets[h]))
		}
		if !c.SeenOrAdd(target) {
			t.Fatal("expected target to hit on second SeenOrAdd in colliding bucket")
		}
		// add() helper delegates to SeenOrAdd.
		c.add([]uint64{42})
		if !c.SeenOrAdd([]uint64{42}) {
			t.Fatal("expected add() to insert [42]")
		}
	})
}

func TestSourceSubSchemaHashAndAddShrinkHintEdgeCases(t *testing.T) {
	t.Run("SubSchemaHash_parity_and_bounds", func(t *testing.T) {
		// Record prefix choices + a parent span wrapping a sub-trace, then compare
		// SubSchemaHash against a standalone ExactReplaySource running only the sub-trace.
		s := NewCheckSource(rand.New(rand.NewPCG(1, 2)), 0.5, Limits{})
		outerSpan := s.BeginSpan(SpanLabel, "outer")
		_ = s.Draw(10)

		startChoice := s.ChoiceLen()
		startSpan := s.SpanLen()

		subSpanA := s.BeginSpan(SpanLabel, "subA")
		v1 := s.Draw(5)
		subSpanB := s.BeginSpan(SpanElement, "subB")
		v2 := s.Draw(7)
		s.EndSpan(subSpanB)
		s.EndSpan(subSpanA)
		s.EndSpan(outerSpan)

		gotHash := s.SubSchemaHash(startChoice, startSpan)

		standalone := NewExactReplaySource([]uint64{v1, v2}, Limits{})
		a := standalone.BeginSpan(SpanLabel, "subA")
		_ = standalone.Draw(5)
		b := standalone.BeginSpan(SpanElement, "subB")
		_ = standalone.Draw(7)
		standalone.EndSpan(b)
		standalone.EndSpan(a)
		wantHash := SchemaHash(standalone.Choices(), standalone.Spans())

		if gotHash != wantHash {
			t.Fatalf("SubSchemaHash = %#x, standalone SchemaHash = %#x", gotHash, wantHash)
		}

		// Negative and out-of-range offsets must clamp safely without panicking.
		if s.SubSchemaHash(-5, -5) != SchemaHash(s.Choices(), s.Spans()) {
			t.Fatal("SubSchemaHash(-5, -5) should equal full SchemaHash")
		}
		if s.SubSchemaHash(999, 999) != SchemaHash(nil, nil) {
			t.Fatal("SubSchemaHash(999, 999) should equal empty SchemaHash")
		}
		// Span starting before startChoice must be skipped cleanly.
		_ = s.SubSchemaHash(startChoice, 0)
	})

	t.Run("AddShrinkHint_mode_and_arg_guards", func(t *testing.T) {
		// No-op outside ModeShrink.
		checkSrc := NewCheckSource(rand.New(rand.NewPCG(3, 4)), 0.5, Limits{})
		_ = checkSrc.Draw(10)
		checkSrc.AddShrinkHint(1, []uint64{0})
		if len(checkSrc.ShrinkHints()) != 0 {
			t.Fatalf("expected no shrink hints in ModeCheck, got %v", checkSrc.ShrinkHints())
		}

		// ModeShrink guards: lastN<=0, lastN>len, empty replacement ignored; valid hint defensively copied.
		shrinkSrc := NewShrinkSource([]uint64{4, 5, 6}, Limits{})
		_ = shrinkSrc.Draw(10)
		_ = shrinkSrc.Draw(10)
		shrinkSrc.AddShrinkHint(0, []uint64{1})
		shrinkSrc.AddShrinkHint(-1, []uint64{1})
		shrinkSrc.AddShrinkHint(3, []uint64{1}) // only 2 choices drawn so far
		shrinkSrc.AddShrinkHint(1, nil)
		shrinkSrc.AddShrinkHint(1, []uint64{})
		if len(shrinkSrc.ShrinkHints()) != 0 {
			t.Fatalf("expected invalid shrink hints to be ignored, got %v", shrinkSrc.ShrinkHints())
		}

		cand := []uint64{0, 1}
		shrinkSrc.AddShrinkHint(2, cand)
		cand[0] = 99 // mutate caller slice after call
		hints := shrinkSrc.ShrinkHints()
		if len(hints) != 1 || hints[0].Start != 0 || hints[0].End != 2 || !slices.Equal(hints[0].Cand, []uint64{0, 1}) {
			t.Fatalf("unexpected ShrinkHints: %+v", hints)
		}
	})
}

func TestSourceCancelSpanEdgeCases(t *testing.T) {
	s := NewCheckSource(rand.New(rand.NewPCG(5, 6)), 0.5, Limits{})

	// Invalid IDs are no-ops.
	s.CancelSpan(-1)
	s.CancelSpan(0)
	s.CancelSpan(99)

	// 1. Cancelling top-of-stack last span removes it from s.spans.
	id0 := s.BeginSpan(SpanElement, "drop_me")
	s.CancelSpan(id0)
	if s.SpanLen() != 0 || len(s.spanStack) != 0 {
		t.Fatalf("expected span truncated on top-last cancel: spans=%d stack=%d", s.SpanLen(), len(s.spanStack))
	}

	// 2. Cancelling top-of-stack span that is NOT the last element in s.spans
	//    (because a child span was opened and closed inside it) sets End=Start without truncating.
	parent := s.BeginSpan(SpanLabel, "parent")
	_ = s.Draw(3)
	child := s.BeginSpan(SpanElement, "child")
	_ = s.Draw(3)
	s.EndSpan(child)
	s.CancelSpan(parent)
	if s.SpanLen() != 2 {
		t.Fatalf("expected non-last span NOT truncated: spans=%d", s.SpanLen())
	}
	if s.spans[parent].End != s.spans[parent].Start {
		t.Fatalf("expected cancelled parent End==Start, got %+v", s.spans[parent])
	}

	// 3. Cancelling a non-top nested span unwinds the stack via EndSpan(id).
	outer := s.BeginSpan(SpanLabel, "outer")
	_ = s.Draw(2)
	inner := s.BeginSpan(SpanLabel, "inner")
	_ = s.Draw(2)
	s.CancelSpan(outer)
	if len(s.spanStack) != 0 {
		t.Fatalf("expected spanStack unwound on non-top nested CancelSpan, got %v", s.spanStack)
	}
	if s.spans[inner].End != s.ChoiceLen() || s.spans[outer].End != s.ChoiceLen() {
		t.Fatalf("expected unwound spans closed at %d, got outer=%+v inner=%+v", s.ChoiceLen(), s.spans[outer], s.spans[inner])
	}

	// 4. Cancelling an already-closed span collapses End to Start safely.
	s.CancelSpan(inner)
	if s.spans[inner].End != s.spans[inner].Start {
		t.Fatalf("expected already-closed cancelled span End==Start, got %+v", s.spans[inner])
	}
}

func TestSourceDrawWeightedPathsSwarmAndOverflow(t *testing.T) {
	t.Run("heap_paths_gt8_and_gt16_across_all_swarm_regimes", func(t *testing.T) {
		// Find deterministic seeds that activate each Swarm regime (0, 1, 2) with swarmAllActive==false.
		seeds := [3]uint64{}
		found := [3]bool{}
		for seed := uint64(1); !(found[0] && found[1] && found[2]); seed++ {
			probe := NewCheckSource(rand.New(rand.NewPCG(seed, seed+1)), 0.5, Limits{})
			probe.EnableSwarm(seed)
			if !probe.swarmAllActive && !found[probe.swarmRegime] {
				found[probe.swarmRegime] = true
				seeds[probe.swarmRegime] = seed
			}
		}

		// 20 weights (>8 and >16) with interspersed zero weights that must NEVER be selected.
		weights := make([]int, 20)
		posCount := 0
		for i := range weights {
			if i%5 == 0 {
				weights[i] = 0
			} else {
				weights[i] = i + 1
				posCount++
			}
		}

		for regime, seed := range seeds {
			s := NewCheckSource(rand.New(rand.NewPCG(seed, 99)), 0.5, Limits{})
			s.EnableSwarm(seed)
			if s.swarmAllActive || int(s.swarmRegime) != regime {
				t.Fatalf("seed %d did not select regime %d", seed, regime)
			}
			for range 60 {
				idx := s.DrawWeighted(weights)
				if idx < 0 || idx >= len(weights) || weights[idx] == 0 {
					t.Fatalf("regime %d selected invalid/zero-weight index %d", regime, idx)
				}
			}
			for _, ch := range s.Choices() {
				if ch.Max != uint64(posCount-1) {
					t.Fatalf("regime %d mutated Choice.Max = %d, want %d", regime, ch.Max, posCount-1)
				}
			}
		}
	})

	t.Run("swarm_near_MaxInt_overflow_guards", func(t *testing.T) {
		// Each weight is math.MaxInt/2 + 1: sum of 3 is ~1.5*MaxInt < MaxUint64 (valid total),
		// while w*2 (regime 1) and w*4 (regime 2) would overflow int without guards.
		// Using 4 weights of math.MaxInt/2 + 1 has total = 2*MaxInt + 2 = MaxUint64 + 1 -> overflows!
		// Using 3 weights of math.MaxInt/2 + 1 has total = 3*(2^62) < MaxUint64 (safe!).
		nearHalfMax := math.MaxInt/2 + 1
		weights := []int{nearHalfMax, nearHalfMax, nearHalfMax}

		for seed := uint64(1); seed <= 30; seed++ {
			s := NewCheckSource(rand.New(rand.NewPCG(seed, 7)), 0.5, Limits{})
			s.EnableSwarm(seed)
			idx := s.DrawWeighted(weights)
			if idx < 0 || idx >= len(weights) {
				t.Fatalf("seed %d: out-of-range index %d", seed, idx)
			}
		}
	})

	t.Run("invalid_weights_and_uint64_overflow_panic", func(t *testing.T) {
		cases := []struct {
			name    string
			weights []int
		}{
			{"empty", nil},
			{"negative", []int{1, -2, 3}},
			{"all_zero", []int{0, 0, 0}},
			{"uint64_total_overflow", []int{math.MaxInt, math.MaxInt, math.MaxInt}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				s := NewCheckSource(rand.New(rand.NewPCG(1, 2)), 0.5, Limits{})
				defer func() {
					if recover() == nil {
						t.Fatalf("DrawWeighted(%s): expected panic", tc.name)
					}
				}()
				_ = s.DrawWeighted(tc.weights)
			})
		}
	})
}

func TestSourceChargeStepZeroChoiceLimit(t *testing.T) {
	s := NewCheckSource(rand.New(rand.NewPCG(1, 2)), 0.5, Limits{MaxDraws: 5})
	for range 5 {
		s.ChargeStep()
	}
	if s.ChoiceLen() != 0 {
		t.Fatalf("expected 0 choices recorded, got %d", s.ChoiceLen())
	}

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		s.ChargeStep()
	}()
	sig, ok := recovered.(DiscardSignal)
	if !ok || sig.Reason != "max steps exceeded" {
		t.Fatalf("expected DiscardSignal{Reason: \"max steps exceeded\"}, got %#v", recovered)
	}
}
