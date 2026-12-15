package basic_test

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

// TestSortProperties demonstrates core property-based testing with homun.Check,
// shadowed t *homun.T, and Go 1.27 generic Draw/combinator calls.
func TestSortProperties(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(-1000, 1000), 0, 64))

		sorted := slices.Clone(xs)
		slices.Sort(sorted)

		if len(sorted) != len(xs) {
			t.Fatalf("length changed: got %d, want %d", len(sorted), len(xs))
		}
		if !slices.IsSorted(sorted) {
			t.Fatalf("result is not sorted: %v", sorted)
		}

		// Idempotence: sorting twice produces the same slice.
		again := slices.Clone(sorted)
		slices.Sort(again)
		if !slices.Equal(sorted, again) {
			t.Fatalf("sort not idempotent: %v != %v", sorted, again)
		}
	})
}

// TestGeneratorsAndCombinators demonstrates standard generators (regex, UUIDv7,
// Time, Duration) and Go 1.27 method combinators (Map, FlatMap, Filter) plus Custom.
func TestGeneratorsAndCombinators(t *testing.T) {
	type TimeWindow struct {
		ID       string
		Email    string
		Start    time.Time
		Duration time.Duration
	}

	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	end := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)

	windowGen := homun.Custom(func(s *homun.Source) TimeWindow {
		id := s.Draw(gen.UUIDv7()).String()
		email := s.Draw(gen.StringRegex(`[a-z]{3,10}@[a-z]{3,8}\.(com|dev)`))
		start := s.Draw(gen.Time(base, end))
		dur := s.Draw(gen.Duration(time.Second, 24*time.Hour))
		return TimeWindow{
			ID:       id,
			Email:    email,
			Start:    start,
			Duration: dur,
		}
	})

	homun.Check(t, func(t *homun.T) {
		w := t.Draw("window", windowGen)
		if !strings.Contains(w.Email, "@") {
			t.Fatalf("invalid email %q", w.Email)
		}
		if w.Start.Before(base) || w.Start.After(end) {
			t.Fatalf("start %v out of bounds [%v, %v]", w.Start, base, end)
		}
		if w.Duration < time.Second || w.Duration > 24*time.Hour {
			t.Fatalf("duration %v out of bounds", w.Duration)
		}
	})
}

// TestDependentFlatMap demonstrates generating dependent values where one draw
// constrains a subsequent generator (e.g., picking a valid index into a slice).
func TestDependentFlatMap(t *testing.T) {
	type SliceAndIndex struct {
		Items []int
		Index int
	}

	pairGen := gen.SliceOf(gen.IntRange(0, 100), 1, 20).FlatMap(func(xs []int) homun.Gen[SliceAndIndex] {
		return gen.IntRange(0, len(xs)-1).Map(func(idx int) SliceAndIndex {
			return SliceAndIndex{Items: xs, Index: idx}
		})
	})

	homun.Check(t, func(t *homun.T) {
		p := t.Draw("pair", pairGen)
		if p.Index < 0 || p.Index >= len(p.Items) {
			t.Fatalf("index %d out of bounds for len %d", p.Index, len(p.Items))
		}
	})
}

// TestShrinkingDemo demonstrates homun's Choice-Tape shortlex shrinker using
// homun.Run so the example test itself passes while verifying the shrunk output.
func TestShrinkingDemo(t *testing.T) {
	var minBad []int
	res := homun.Run("sum_below_100", func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 200), 0, 30))
		sum := 0
		for _, v := range xs {
			sum += v
		}
		if sum >= 100 {
			minBad = slices.Clone(xs)
			t.Fatalf("sum %d >= 100 for %v", sum, xs)
		}
	}, homun.WithSeed(42), homun.WithChecks(200))

	if res.Passed {
		t.Fatal("expected planted bug to fail")
	}
	// Shortlex shrinking collapses any failing slice to the single element [100].
	if !slices.Equal(minBad, []int{100}) {
		t.Fatalf("expected minimal counterexample [100], got %v (status=%s)", minBad, res.ShrinkStatus)
	}
}

// FuzzReverseRoundTrip demonstrates bridging any homun property directly into
// Go's native coverage-guided testing.F fuzzer.
func FuzzReverseRoundTrip(f *testing.F) {
	homun.Fuzz(f, func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(-50, 50), 0, 32))
		cp := slices.Clone(xs)
		slices.Reverse(cp)
		slices.Reverse(cp)
		if !slices.Equal(xs, cp) {
			t.Fatalf("double reverse mismatch: %v != %v", cp, xs)
		}
	})
}
