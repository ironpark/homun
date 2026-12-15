package basic_test

import (
	"encoding/json/v2"
	"net/url"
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

// TestCoverageAndStats demonstrates t.Classify, Wilson-bounded t.Cover, and WithStats().
// Run `go test -v ./examples/basic -run TestCoverageAndStats` to view the distribution table.
func TestCoverageAndStats(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(-100, 100), 0, 20))
		t.Classify("empty", len(xs) == 0)
		t.Cover("non_empty", 50, len(xs) > 0)
		t.Cover("has_negative", 30, slices.ContainsFunc(xs, func(v int) bool { return v < 0 }))

		sorted := slices.Clone(xs)
		slices.Sort(sorted)
		if !slices.IsSorted(sorted) {
			t.Fatalf("not sorted: %v", sorted)
		}
	}, homun.WithChecks(100), homun.WithStats())
}

// TestExtendedStdlibGenerators demonstrates gen.SortedSliceOf, gen.Recursive (AST),
// gen.IPAddr, gen.URL, and Go 1.27 encoding/json/v2 gen.JSONValue.
func TestExtendedStdlibGenerators(t *testing.T) {
	// 1. Recursive arithmetic expression AST with depth bound.
	type expr struct {
		op          byte // 0 = literal, '+' or '-'
		val         int
		left, right *expr
	}
	var evalExpr func(*expr) int
	evalExpr = func(e *expr) int {
		switch e.op {
		case '+':
			return evalExpr(e.left) + evalExpr(e.right)
		case '-':
			return evalExpr(e.left) - evalExpr(e.right)
		default:
			return e.val
		}
	}
	exprGen := gen.Recursive(3,
		gen.IntRange(-10, 10).Map(func(v int) *expr { return &expr{val: v} }),
		func(sub homun.Gen[*expr]) homun.Gen[*expr] {
			return homun.Custom(func(s *homun.Source) *expr {
				op := s.Draw(gen.OneOf[byte]('+', '-'))
				return &expr{op: op, left: s.Draw(sub), right: s.Draw(sub)}
			})
		},
	)

	homun.Check(t, func(t *homun.T) {
		// SortedSliceOf binary search property.
		sorted := t.Draw("sorted", gen.SortedSliceOf(gen.IntRange(-50, 50), 1, 20))
		target := sorted[len(sorted)/2]
		if _, found := slices.BinarySearch(sorted, target); !found {
			t.Fatalf("BinarySearch failed to find %d in %v", target, sorted)
		}

		// Recursive AST: adding 0 is an identity.
		e := t.Draw("expr", exprGen)
		plusZero := &expr{op: '+', left: e, right: &expr{val: 0}}
		if evalExpr(plusZero) != evalExpr(e) {
			t.Fatalf("e + 0 != e")
		}

		// IPAddr + URL + JSONValue round-trip.
		ip := t.Draw("ip", gen.IPAddr())
		if !ip.IsValid() {
			t.Fatalf("invalid IP: %v", ip)
		}
		rawURL := t.Draw("url", gen.URL())
		if u, err := url.Parse(rawURL); err != nil || u.Host == "" {
			t.Fatalf("invalid URL %q: %v", rawURL, err)
		}
		doc := t.Draw("json", gen.JSONValue(3))
		var parsed any
		if err := json.Unmarshal(doc, &parsed); err != nil {
			t.Fatalf("invalid JSON %q: %v", string(doc), err)
		}
	}, homun.WithChecks(60))
}

// TestCleanFloatAndRecursiveUnwrapDemo demonstrates v0.2.0 clean decimal float shrinking
// (0.5 < x < 0.6 -> 0.51) and SpanNode recursive subtree unwrapping (nested JSON -> bare scalar).
func TestCleanFloatAndRecursiveUnwrapDemo(t *testing.T) {
	var minFloat float64
	fltRes := homun.Run("clean_float", func(t *homun.T) {
		x := t.Draw("x", gen.FloatRange(0.0, 1.0))
		if x > 0.5 && x < 0.6 {
			minFloat = x
			t.Fatalf("in band: %g", x)
		}
	}, homun.WithPropID("examples_basic_clean_float"), homun.WithSeed(7), homun.WithChecks(400))
	if fltRes.Passed || minFloat != 0.51 {
		t.Fatalf("expected clean decimal 0.51, got passed=%v val=%g", fltRes.Passed, minFloat)
	}

	var hasLargeNum func(any) bool
	hasLargeNum = func(v any) bool {
		switch x := v.(type) {
		case float64:
			return x >= 500
		case []any:
			return slices.ContainsFunc(x, hasLargeNum)
		case map[string]any:
			for _, elem := range x {
				if hasLargeNum(elem) {
					return true
				}
			}
		}
		return false
	}

	var unwrapped string
	jsonRes := homun.Run("unwrap_json", func(t *homun.T) {
		raw := t.Draw("doc", gen.JSONValue(4))
		var v any
		if err := json.Unmarshal(raw, &v); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		if hasLargeNum(v) {
			unwrapped = string(raw)
			t.Fatalf("found number >= 500 in %s", raw)
		}
	}, homun.WithPropID("examples_basic_unwrap_json"), homun.WithSeed(1), homun.WithChecks(400))
	if jsonRes.Passed || unwrapped != "500" {
		t.Fatalf("expected JSON tree to unwrap to bare scalar 500, got passed=%v doc=%q", jsonRes.Passed, unwrapped)
	}
}
