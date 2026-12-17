package gen_test

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestPermutationInvariantsAndShrinking(t *testing.T) {
	orig := []int{10, 20, 30, 40}
	g := gen.Permutation(orig)
	// Mutating caller slice after generator construction must not affect generated values.
	orig[0] = 999

	seenOrders := make(map[string]bool)
	homun.Check(t, func(ht *homun.T) {
		p := ht.Draw("p", g)
		if len(p) != 4 {
			ht.Fatalf("len=%d want 4", len(p))
		}
		cp := slices.Clone(p)
		slices.Sort(cp)
		if !slices.Equal(cp, []int{10, 20, 30, 40}) {
			ht.Fatalf("not a permutation: %v", p)
		}
		seenOrders[strings.Trim(strings.ReplaceAll(strings.Join([]string{
			string(rune('0' + p[0]/10)),
			string(rune('0' + p[1]/10)),
			string(rune('0' + p[2]/10)),
			string(rune('0' + p[3]/10)),
		}, ""), " ", ""), "")] = true
		// Mutating returned slice must not corrupt next draw.
		p[0] = -1
	}, homun.WithChecks(60), homun.WithSeed(1), homun.WithNoCache(), homun.WithWorkers(1))
	if len(seenOrders) < 10 {
		t.Fatalf("expected diverse permutations, got only %d distinct orders", len(seenOrders))
	}

	// Shrinking an always-failing property converges to original identity order [10 20 30 40].
	res := homun.Run("perm_shrink_identity", func(ht *homun.T) {
		p := ht.Draw("p", g)
		ht.Fatalf("got %v", p)
	}, homun.WithChecks(5), homun.WithSeed(2), homun.WithMaxShrinks(200))
	if res.Passed || !strings.Contains(res.FailureReport, "got [10 20 30 40]") {
		t.Fatalf("expected Permutation to shrink to [10 20 30 40], got:\n%s", res.FailureReport)
	}

	// Empty and nil slices preserve nilness and consume 0 choices.
	nilPerm := gen.Permutation([]int(nil)).Example(1)
	if nilPerm != nil {
		t.Fatalf("expected nil permutation, got %#v", nilPerm)
	}
	emptyPerm := gen.Permutation([]int{}).Example(1)
	if emptyPerm == nil || len(emptyPerm) != 0 {
		t.Fatalf("expected non-nil empty permutation, got %#v", emptyPerm)
	}
}

func TestUniqueSliceByAndMapOfValuesNonComparable(t *testing.T) {
	type order struct {
		ID    int
		Items []string // makes order non-comparable
	}
	orderGen := homun.Custom(func(s *homun.Source) order {
		return order{
			ID:    s.Draw(gen.IntRange(0, 50)),
			Items: s.Draw(gen.SliceOf(gen.StringAlphaNum(1, 3), 0, 2)),
		}
	})

	homun.Check(t, func(ht *homun.T) {
		xs := ht.Draw("orders", gen.UniqueSliceBy(orderGen, 2, 8, func(o order) int { return o.ID }))
		if len(xs) < 2 || len(xs) > 8 {
			ht.Fatalf("len=%d out of [2, 8]", len(xs))
		}
		seen := make(map[int]bool, len(xs))
		for _, o := range xs {
			if seen[o.ID] {
				ht.Fatalf("duplicate order ID %d in %v", o.ID, xs)
			}
			seen[o.ID] = true
		}

		mp := ht.Draw("orderMap", gen.MapOfValues(orderGen, 1, 6, func(o order) int { return o.ID }))
		if len(mp) < 1 || len(mp) > 6 {
			ht.Fatalf("map len=%d out of [1, 6]", len(mp))
		}
		for k, v := range mp {
			if k != v.ID {
				ht.Fatalf("map key %d != value ID %d", k, v.ID)
			}
		}
	}, homun.WithChecks(40), homun.WithSeed(3), homun.WithNoCache())

	// Shrinking UniqueSliceBy collapses length cleanly.
	res := homun.Run("unique_slice_by_shrink", func(ht *homun.T) {
		xs := ht.Draw("orders", gen.UniqueSliceBy(orderGen, 0, 10, func(o order) int { return o.ID }))
		if len(xs) >= 3 {
			ht.Fatalf("len=%d", len(xs))
		}
	}, homun.WithChecks(80), homun.WithSeed(4), homun.WithMaxShrinks(400))
	if res.Passed || !strings.Contains(res.FailureReport, "len=3") {
		t.Fatalf("expected UniqueSliceBy to shrink to len=3, got:\n%s", res.FailureReport)
	}
}

func TestRuneFromStringOfAndBytesRegex(t *testing.T) {
	// RuneFrom with explicit runes + table (deduplicating overlap and keeping explicit[0] as rank 0).
	rg := gen.RuneFrom([]rune{'z', '0', 0xD800}, unicode.Digit)
	homun.Check(t, func(ht *homun.T) {
		r := ht.Draw("r", rg)
		if !utf8.ValidRune(r) {
			ht.Fatalf("invalid rune %U", r)
		}
		if r != 'z' && !unicode.IsDigit(r) {
			ht.Fatalf("unexpected rune %q (%U)", r, r)
		}
	}, homun.WithChecks(80), homun.WithSeed(1), homun.WithNoCache())

	// Rank 0 shrinks to 'z' (first valid explicit rune).
	res := homun.Run("runefrom_shrink", func(ht *homun.T) {
		r := ht.Draw("r", rg)
		ht.Fatalf("rune=%q", r)
	}, homun.WithChecks(5), homun.WithSeed(5), homun.WithMaxShrinks(200))
	if res.Passed || !strings.Contains(res.FailureReport, "rune='z'") {
		t.Fatalf("expected RuneFrom to shrink to 'z', got:\n%s", res.FailureReport)
	}

	// StringOf with Hangul range table.
	hangulStr := gen.StringOf(gen.RuneFrom(nil, unicode.Hangul), 2, 8)
	homun.Check(t, func(ht *homun.T) {
		s := ht.Draw("s", hangulStr)
		if !utf8.ValidString(s) {
			ht.Fatalf("invalid UTF-8 %x", s)
		}
		cnt := utf8.RuneCountInString(s)
		if cnt < 2 || cnt > 8 {
			ht.Fatalf("rune count %d out of [2, 8]", cnt)
		}
		for _, r := range s {
			if !unicode.Is(unicode.Hangul, r) {
				ht.Fatalf("non-Hangul rune %U in %q", r, s)
			}
		}
	}, homun.WithChecks(40), homun.WithSeed(2), homun.WithNoCache())

	// BytesRegex matches pattern.
	re := regexp.MustCompile(`\A(?:[a-z]{2,4}-[0-9]{1,3})\z`)
	bg := gen.BytesRegex(`[a-z]{2,4}-[0-9]{1,3}`)
	homun.Check(t, func(ht *homun.T) {
		b := ht.Draw("b", bg)
		if !re.Match(b) {
			ht.Fatalf("BytesRegex produced non-matching %q", string(b))
		}
	}, homun.WithChecks(40), homun.WithSeed(3), homun.WithNoCache())

	// Empty RuneFrom panics.
	mustPanicGen(t, "empty RuneFrom", func() {
		_ = gen.RuneFrom([]rune{0xD800, -1})
	})
}

func TestHalfOpenIntAndUintHelpers(t *testing.T) {
	type customInt int16
	type customUint uint16

	homun.Check(t, func(ht *homun.T) {
		if v := ht.Draw("imin", gen.IntMin[int8](10)); v < 10 {
			ht.Fatalf("IntMin(10) = %d", v)
		}
		if v := ht.Draw("imax", gen.IntMax[int8](-10)); v > -10 {
			ht.Fatalf("IntMax(-10) = %d", v)
		}
		if v := ht.Draw("cimin", gen.IntMin[customInt](-5)); v < -5 {
			ht.Fatalf("IntMin[customInt](-5) = %d", v)
		}
		if v := ht.Draw("umin", gen.UintMin[uint8](200)); v < 200 {
			ht.Fatalf("UintMin(200) = %d", v)
		}
		if v := ht.Draw("umax", gen.UintMax[customUint](42)); v > 42 {
			ht.Fatalf("UintMax(42) = %d", v)
		}
		_ = ht.Draw("uptr", gen.Uintptr())
	}, homun.WithChecks(60), homun.WithSeed(9), homun.WithNoCache())

	// IntMin(10) shrinks to 10; IntMin(-10) shrinks to 0; IntMax(-10) shrinks to -10.
	resPos := homun.Run("intmin_pos", func(ht *homun.T) {
		v := ht.Draw("v", gen.IntMin[int64](10))
		ht.Fatalf("v=%d", v)
	}, homun.WithChecks(5), homun.WithSeed(1), homun.WithMaxShrinks(200))
	if resPos.Passed || !strings.Contains(resPos.FailureReport, "v=10") {
		t.Fatalf("expected IntMin(10) to shrink to 10, got:\n%s", resPos.FailureReport)
	}
	resNeg := homun.Run("intmax_neg", func(ht *homun.T) {
		v := ht.Draw("v", gen.IntMax[int64](-10))
		ht.Fatalf("v=%d", v)
	}, homun.WithChecks(5), homun.WithSeed(1), homun.WithMaxShrinks(200))
	if resNeg.Passed || !strings.Contains(resNeg.FailureReport, "v=-10") {
		t.Fatalf("expected IntMax(-10) to shrink to -10, got:\n%s", resNeg.FailureReport)
	}
}

func TestRuneFromInvalidRangeTableAndZeroGenPanics(t *testing.T) {
	mustPanicWithPrefix(t, "RuneFrom R16 Stride=0", "gen.RuneFrom:", func() {
		_ = gen.RuneFrom(nil, &unicode.RangeTable{
			R16: []unicode.Range16{{Lo: 0xd800, Hi: 0xd801, Stride: 0}},
		})
	})
	mustPanicWithPrefix(t, "RuneFrom R32 Stride=0", "gen.RuneFrom:", func() {
		_ = gen.RuneFrom(nil, &unicode.RangeTable{
			R32: []unicode.Range32{{Lo: 'a', Hi: 'z', Stride: 0}},
		})
	})
	mustPanicWithPrefix(t, "RuneFrom R16 Lo>Hi", "gen.RuneFrom:", func() {
		_ = gen.RuneFrom(nil, &unicode.RangeTable{
			R16: []unicode.Range16{{Lo: 'z', Hi: 'a', Stride: 1}},
		})
	})

	var zeroRune homun.Gen[rune]
	mustPanicWithPrefix(t, "StringOf zero gen", "gen.StringOf:", func() {
		_ = gen.StringOf(zeroRune, 0, 4)
	})
	var zeroInt homun.Gen[int]
	mustPanicWithPrefix(t, "UniqueSliceOf zero gen", "gen.UniqueSliceOf:", func() {
		_ = gen.UniqueSliceOf(zeroInt, 0, 4)
	})
	mustPanicWithPrefix(t, "UniqueSliceBy zero gen", "gen.UniqueSliceBy:", func() {
		_ = gen.UniqueSliceBy(zeroInt, 0, 4, func(v int) int { return v })
	})
	mustPanicWithPrefix(t, "MapOfValues zero gen", "gen.MapOfValues:", func() {
		_ = gen.MapOfValues(zeroInt, 0, 4, func(v int) int { return v })
	})
	mustPanicWithPrefix(t, "SliceOf zero gen", "gen.SliceOf:", func() {
		_ = gen.SliceOf(zeroInt, 0, 4)
	})
	mustPanicWithPrefix(t, "SortedSliceOf zero gen", "gen.SortedSliceOf:", func() {
		_ = gen.SortedSliceOf(zeroInt, 0, 4)
	})
	mustPanicWithPrefix(t, "MapOf zero key gen", "gen.MapOf:", func() {
		_ = gen.MapOf(zeroInt, gen.Int(), 0, 4)
	})
	mustPanicWithPrefix(t, "MapOf zero val gen", "gen.MapOf:", func() {
		_ = gen.MapOf(gen.Int(), zeroInt, 0, 4)
	})
	mustPanicWithPrefix(t, "PtrOrNil zero gen", "gen.PtrOrNil:", func() {
		_ = gen.PtrOrNil(0.5, zeroInt)
	})
	mustPanicWithPrefix(t, "OneOfGen zero gen", "gen.OneOfGen:", func() {
		_ = gen.OneOfGen(gen.Int(), zeroInt)
	})
	mustPanicWithPrefix(t, "Weight zero gen", "gen.Weight:", func() {
		_ = gen.Weight(1, zeroInt)
	})
	mustPanicWithPrefix(t, "Recursive zero base", "gen.Recursive:", func() {
		_ = gen.Recursive(2, zeroInt, func(sub homun.Gen[int]) homun.Gen[int] { return sub })
	})
}

func mustPanicGen(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("%s: expected panic, got none", name)
		}
	}()
	fn()
}

func mustPanicWithPrefix(t *testing.T, name, prefix string, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("%s: expected panic with prefix %q, got none", name, prefix)
		}
		if got := fmt.Sprint(r); !strings.HasPrefix(got, prefix) {
			t.Fatalf("%s: panic = %q, want prefix %q", name, got, prefix)
		}
	}()
	fn()
}
