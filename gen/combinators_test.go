package gen_test

import (
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

type lockedPayload struct {
	mu sync.Mutex
	id int
}

func genLockedPayload() homun.Gen[*lockedPayload] {
	return homun.Custom(func(s *homun.Source) *lockedPayload {
		p := new(lockedPayload)
		p.id = s.Draw(gen.IntRange(1, 100))
		return p
	})
}

func TestOrNilZeroTapeTermination(t *testing.T) {
	// For 0 < nilProb < 1, zero-value Choice-Tape must yield nil without invoking g.
	g := gen.OrNil(0.2, homun.Custom(func(_ *homun.Source) *int {
		v := 42
		return &v
	}))

	var minimal *int
	res := homun.Run("ornil_zero_tape", func(ht *homun.T) {
		v := ht.Draw("v", g)
		if v == nil || *v > 0 {
			minimal = v
			ht.Fatal("always fail")
		}
	}, homun.WithChecks(30), homun.WithSeed(7))
	if res.Passed {
		t.Fatal("expected failure")
	}
	if minimal != nil {
		t.Fatalf("expected OrNil(0.2, ...) to shrink to nil (all-zero tape), got %v", *minimal)
	}

	// nilProb=0.0 skips the bool choice and draws directly from g even on all-zero tape.
	var zeroChoiceMinimal *int
	res0 := homun.Run("ornil_prob_zero", func(ht *homun.T) {
		v := ht.Draw("v", gen.OrNil(0.0, gen.IntRange(1, 50).Map(func(x int) *int { return &x })))
		zeroChoiceMinimal = v
		ht.Fatal("always fail")
	}, homun.WithChecks(10), homun.WithSeed(7))
	if res0.Passed {
		t.Fatal("expected failure")
	}
	if zeroChoiceMinimal == nil || *zeroChoiceMinimal != 1 {
		t.Fatalf("expected OrNil(0.0, ...) to shrink to &1 with no nil choice, got %v", zeroChoiceMinimal)
	}
	if res0.MinChoices != 1 {
		t.Fatalf("expected OrNil(0.0, ...) to consume 1 choice (no bool draw), got %d", res0.MinChoices)
	}

	// nilProb=1.0 returns nil with 0 draws without invoking g.
	called := false
	alwaysNil := gen.OrNil(1.0, homun.Custom(func(_ *homun.Source) *int {
		called = true
		v := 99
		return &v
	}))
	res1 := homun.Run("ornil_prob_one", func(ht *homun.T) {
		if got := ht.Draw("p", alwaysNil); got != nil {
			ht.Fatalf("expected nil for nilProb=1.0, got %v", *got)
		}
		ht.Fatal("check draw count")
	}, homun.WithChecks(10), homun.WithSeed(11))
	if res1.Passed {
		t.Fatal("expected failure")
	}
	if res1.MinChoices != 0 {
		t.Fatalf("expected OrNil(1.0, ...) to consume 0 choices, got %d", res1.MinChoices)
	}
	if called {
		t.Fatal("expected inner generator not to be invoked when nilProb=1.0")
	}
}

func TestPtrOrNilBoundaries(t *testing.T) {
	// nilProb=0.0 draws elem directly with no bool choice (all-zero tape yields non-nil minimal value).
	var minVal *int
	res0 := homun.Run("ptrornil_prob_zero", func(ht *homun.T) {
		p := ht.Draw("p", gen.PtrOrNil(0.0, gen.IntRange(5, 50)))
		minVal = p
		ht.Fatal("always fail")
	}, homun.WithChecks(10), homun.WithSeed(3))
	if res0.Passed {
		t.Fatal("expected failure")
	}
	if minVal == nil || *minVal != 5 {
		t.Fatalf("expected PtrOrNil(0.0, ...) to shrink to &5, got %v", minVal)
	}
	if res0.MinChoices != 1 {
		t.Fatalf("expected PtrOrNil(0.0, ...) to consume 1 choice, got %d", res0.MinChoices)
	}

	// nilProb=1.0 returns nil with 0 draws without invoking elem.
	called := false
	res1 := homun.Run("ptrornil_prob_one", func(ht *homun.T) {
		p := ht.Draw("p", gen.PtrOrNil(1.0, homun.Custom(func(_ *homun.Source) int {
			called = true
			return 42
		})))
		if p != nil {
			ht.Fatalf("expected nil for PtrOrNil(1.0, ...), got %v", *p)
		}
		ht.Fatal("check draw count")
	}, homun.WithChecks(10), homun.WithSeed(5))
	if res1.Passed {
		t.Fatal("expected failure")
	}
	if res1.MinChoices != 0 {
		t.Fatalf("expected PtrOrNil(1.0, ...) to consume 0 choices, got %d", res1.MinChoices)
	}
	if called {
		t.Fatal("expected elem generator not to be invoked when nilProb=1.0")
	}
}

func TestOrNilDistributionAndNoCopy(t *testing.T) {
	const runs = 200
	nilCount := 0
	nonNilCount := 0
	homun.Check(t, func(ht *homun.T) {
		p := ht.Draw("p", gen.OrNil(0.5, genLockedPayload()))
		if p == nil {
			nilCount++
			return
		}
		nonNilCount++
		p.mu.Lock()
		id := p.id
		p.mu.Unlock()
		if id < 1 || id > 100 {
			ht.Fatalf("unexpected id %d", id)
		}
	}, homun.WithChecks(runs), homun.WithSeed(42))

	if nilCount == 0 || nonNilCount == 0 {
		t.Fatalf("expected mix of nil and non-nil at nilProb=0.5, got nil=%d nonNil=%d", nilCount, nonNilCount)
	}

	// nilProb=0.0 should always draw non-nil in Check mode and preserve exact pointer identity.
	sentinel := &lockedPayload{id: 77}
	homun.Check(t, func(ht *homun.T) {
		p := ht.Draw("p", gen.OrNil(0.0, gen.Const(sentinel)))
		if p != sentinel {
			ht.Fatalf("expected exact pointer identity %p, got %p", sentinel, p)
		}
	}, homun.WithChecks(50), homun.WithSeed(13))
}

func TestOrNilShrinksToNilAndInnerValue(t *testing.T) {
	// Case 1: failure occurs for both nil and non-nil -> shrinks to nil.
	var lastA *int
	resA := homun.Run("ornil_shrink_nil", func(ht *homun.T) {
		p := ht.Draw("p", gen.OrNil(0.2, gen.IntRange(1, 100).Map(func(v int) *int { return &v })))
		lastA = p
		ht.Fatal("fail always")
	}, homun.WithChecks(50), homun.WithSeed(1))
	if resA.Passed {
		t.Fatal("expected failure")
	}
	if lastA != nil {
		t.Fatalf("expected minimal shrunk value nil, got %d", *lastA)
	}

	// Case 2: failure requires non-nil and *p >= 10 -> shrinks to non-nil *p == 10.
	var lastB *int
	resB := homun.Run("ornil_shrink_inner", func(ht *homun.T) {
		p := ht.Draw("p", gen.OrNil(0.3, gen.IntRange(0, 100).Map(func(v int) *int { return &v })))
		if p != nil && *p >= 10 {
			lastB = p
			ht.Fatal("threshold")
		}
	}, homun.WithChecks(200), homun.WithSeed(2))
	if resB.Passed {
		t.Fatal("expected failure")
	}
	if lastB == nil || *lastB != 10 {
		t.Fatalf("expected minimal shrunk value 10, got %v", lastB)
	}
}

func TestOrNilPanicsOnInvalidArgs(t *testing.T) {
	validGen := gen.IntRange(1, 5).Map(func(v int) *int { return &v })
	var zeroGen homun.Gen[*int]

	cases := []struct {
		name string
		fn   func()
	}{
		{"zero gen", func() { _ = gen.OrNil(0.5, zeroGen) }},
		{"NaN", func() { _ = gen.OrNil(math.NaN(), validGen) }},
		{"negative", func() { _ = gen.OrNil(-0.01, validGen) }},
		{"above one", func() { _ = gen.OrNil(1.01, validGen) }},
		{"neg inf", func() { _ = gen.OrNil(math.Inf(-1), validGen) }},
		{"pos inf", func() { _ = gen.OrNil(math.Inf(1), validGen) }},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatalf("expected panic for %s", tc.name)
				}
				msg, ok := r.(string)
				if !ok || !strings.HasPrefix(msg, "gen.OrNil:") {
					t.Fatalf("expected panic with prefix 'gen.OrNil:', got %v", r)
				}
			}()
			tc.fn()
		})
	}
}
