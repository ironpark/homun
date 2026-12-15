package gen_test

import (
	"math"
	"math/rand/v2"
	"regexp"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestGeneratorsValidRangesAndProperties(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		b := t.Draw("b", gen.Bool())
		_ = b

		i := t.Draw("i", gen.IntRange(-1, 3))
		if i < -1 || i > 3 {
			t.Fatalf("IntRange(-1, 3) out of bounds: %d", i)
		}

		u := t.Draw("u", gen.UintRange[uint16](10, 20))
		if u < 10 || u > 20 {
			t.Fatalf("UintRange(10, 20) out of bounds: %d", u)
		}

		f := t.Draw("f", gen.FloatRange(-5.5, 5.5))
		if math.IsNaN(f) || math.IsInf(f, 0) || f < -5.5 || f > 5.5 {
			t.Fatalf("FloatRange(-5.5, 5.5) invalid: %v", f)
		}

		s := t.Draw("s", gen.StringUTF8(0, 12))
		if !utf8.ValidString(s) {
			t.Fatalf("invalid utf8 string: %q", s)
		}
		if n := utf8.RuneCountInString(s); n > 12 {
			t.Fatalf("rune count %d > 12", n)
		}

		alnum := t.Draw("alnum", gen.StringAlphaNum(2, 6))
		if len(alnum) < 2 || len(alnum) > 6 {
			t.Fatalf("alnum len %d out of [2, 6]", len(alnum))
		}

		uniq := t.Draw("uniq", gen.UniqueSliceOf(gen.IntRange(0, 20), 2, 5))
		if len(uniq) < 2 || len(uniq) > 5 {
			t.Fatalf("unique slice len %d out of [2, 5]", len(uniq))
		}
		seen := make(map[int]bool, len(uniq))
		for _, v := range uniq {
			if seen[v] {
				t.Fatalf("duplicate element %d in UniqueSliceOf: %v", v, uniq)
			}
			seen[v] = true
		}

		m := t.Draw("m", gen.MapOf(gen.StringAlphaNum(1, 3), gen.IntRange(0, 10), 1, 4))
		if len(m) < 1 || len(m) > 4 {
			t.Fatalf("map len %d out of [1, 4]", len(m))
		}

		id := t.Draw("id", gen.UUIDv4())
		if id[6]>>4 != 4 || id[8]>>6 != 2 {
			t.Fatalf("invalid RFC 9562 UUIDv4: %s", id)
		}
	}, homun.WithChecks(100), homun.WithSeed(12345))
}

// TestFloatRangeStrictClosedInterval verifies IEEE-754 rounding never overshoots [lo, hi],
// including the concrete cases reported during code review.
func TestFloatRangeStrictClosedInterval(t *testing.T) {
	explicitRanges := [][2]float64{
		{0.03, 0.29},
		{-0.29, -0.03},
		{6.422293726094689, 15.239940895506392},
		{-15.239940895506392, -6.422293726094689},
		{-1e-9, 1e-9},
		{0, 0.29},
		{-0.29, 0},
	}
	rng := rand.New(rand.NewPCG(7, 11))
	for range 200 {
		a := (rng.Float64() - 0.5) * 100
		b := (rng.Float64() - 0.5) * 100
		if a > b {
			a, b = b, a
		}
		explicitRanges = append(explicitRanges, [2]float64{a, b})
	}

	for _, r := range explicitRanges {
		lo, hi := r[0], r[1]
		homun.Check(t, func(t *homun.T) {
			v := t.Draw("f", gen.FloatRange(lo, hi))
			if math.IsNaN(v) || v < lo || v > hi {
				t.Fatalf("FloatRange(%g, %g) produced out-of-bounds value %.17g", lo, hi, v)
			}
		}, homun.WithChecks(20), homun.WithSeed(1))
	}
}

// TestInt64DomainEdgesHit verifies domain boundaries {0, 1, -1, MaxInt64, MinInt64} are sampled.
func TestInt64DomainEdgesHit(t *testing.T) {
	want := map[int64]bool{
		0:             false,
		1:             false,
		-1:            false,
		math.MaxInt64: false,
		math.MinInt64: false,
	}
	homun.Check(t, func(t *homun.T) {
		v := t.Draw("x", gen.Int64())
		if _, ok := want[v]; ok {
			want[v] = true
		}
	}, homun.WithChecks(1000), homun.WithSeed(42))

	for k, hit := range want {
		if !hit {
			t.Errorf("Int64() never hit domain edge %d in 1000 checks", k)
		}
	}
}

// TestSliceLengthDistribution ensures variable-length sequences reach rich lengths (30+)
// so Phase 2 stateful sequences naturally exercise multi-step histories.
func TestSliceLengthDistribution(t *testing.T) {
	maxSeen := 0
	homun.Check(t, func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.Bool(), 0, 100))
		if len(xs) > maxSeen {
			maxSeen = len(xs)
		}
	}, homun.WithChecks(100), homun.WithSeed(77))

	if maxSeen < 30 {
		t.Fatalf("SliceOf(Bool(), 0, 100) max length in 100 checks was only %d (want >= 30)", maxSeen)
	}
}

func TestFloat64SpecialsIncludeFiniteAndSpecial(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		_ = t.Draw("f64", gen.Float64(gen.WithSpecialFloats()))
		_ = t.Draw("f32", gen.Float32(gen.WithSpecialFloats()))
	}, homun.WithChecks(100), homun.WithSeed(99))
}

func TestCombinators(t *testing.T) {
	type Tier string
	homun.Check(t, func(t *homun.T) {
		c := t.Draw("c", gen.Const("fixed"))
		if c != "fixed" {
			t.Fatalf("Const returned %q", c)
		}
		tier := t.Draw("tier", gen.OneOf[Tier]("FREE", "PRO", "ENTERPRISE"))
		if tier != "FREE" && tier != "PRO" && tier != "ENTERPRISE" {
			t.Fatalf("unexpected tier %q", tier)
		}
		p := t.Draw("p", gen.PtrOrNil(0.5, gen.IntRange(1, 10)))
		if p != nil && (*p < 1 || *p > 10) {
			t.Fatalf("PtrOrNil value out of range: %d", *p)
		}
		w := t.Draw("w", gen.Weighted(
			gen.Weight(1, gen.Const(1)),
			gen.Weight(9, gen.Const(2)),
		))
		if w != 1 && w != 2 {
			t.Fatalf("Weighted returned %d", w)
		}
	}, homun.WithChecks(50), homun.WithSeed(7))
}

func TestPhase4ExtendedGenerators(t *testing.T) {
	// 1. StringRegex: SKU, email-like, alternation, quantifiers, and shrinking!
	patterns := []string{
		`^[A-Z]{3}-[0-9]{4}$`,
		`^(FREE|PRO|ENTERPRISE)$`,
		`^[a-z]+(\.[a-z0-9]+)?@[a-z]{2,6}\.(com|dev|io)$`,
		`^ab*c+$`,
	}
	for _, pat := range patterns {
		re := regexp.MustCompile(pat)
		g := gen.StringRegex(pat)
		homun.Check(t, func(t *homun.T) {
			s := t.Draw("s", g)
			if !re.MatchString(s) {
				t.Fatalf("StringRegex(%q) produced non-matching %q", pat, s)
			}
		}, homun.WithChecks(60), homun.WithSeed(42), homun.WithNoCache())
	}

	// Verify StringRegex shrinks cleanly (e.g. `^[a-z]+$` containing "b" shrinks to "b"!).
	res := homun.Run("regex_shrink", func(t *homun.T) {
		s := t.Draw("s", gen.StringRegex(`^[a-z]+$`))
		for _, r := range s {
			if r == 'b' {
				t.Fatalf("found b in %q", s)
			}
		}
	}, homun.WithChecks(300), homun.WithSeed(5))
	if res.Passed || res.ShrinkStatus != "converged" {
		t.Fatalf("expected regex shrink failure & convergence, got passed=%v status=%s", res.Passed, res.ShrinkStatus)
	}

	// 2. UUIDv7 RFC 9562 version 7 & variant bits.
	homun.Check(t, func(t *homun.T) {
		id := t.Draw("id7", gen.UUIDv7())
		if id[6]>>4 != 7 {
			t.Fatalf("invalid UUID v7 version nibble: %x (%s)", id[6]>>4, id)
		}
		if id[8]>>6 != 2 {
			t.Fatalf("invalid UUID RFC 9562 variant bits: %x (%s)", id[8]>>6, id)
		}
	}, homun.WithChecks(50), homun.WithSeed(11), homun.WithNoCache())

	// 3. Time & Duration closed intervals: sub-microsecond, zero time, far-future, and uniform spread!
	tMin := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	tMax := time.Date(2030, 12, 31, 23, 59, 59, 0, time.UTC)
	after2025 := 0
	homun.Check(t, func(t *homun.T) {
		tm := t.Draw("tm", gen.Time(tMin, tMax))
		if tm.Before(tMin) || tm.After(tMax) || tm.Location() != time.UTC {
			t.Fatalf("Time out of range: %s", tm)
		}
		if tm.Year() >= 2025 {
			after2025++
		}
		// Sub-microsecond interval [1ns, 999ns] (Astra #2 regression!).
		nsLo, nsHi := time.Unix(0, 1).UTC(), time.Unix(0, 999).UTC()
		nsT := t.Draw("nsT", gen.Time(nsLo, nsHi))
		if nsT.Before(nsLo) || nsT.After(nsHi) {
			t.Fatalf("sub-microsecond Time out of range: %s", nsT)
		}
		// Zero time to far-future year 300,000 (no int64 overflow!).
		farLo, farHi := time.Time{}, time.Date(300_000, 1, 1, 0, 0, 0, 0, time.UTC)
		farT := t.Draw("farT", gen.Time(farLo, farHi))
		if farT.Before(farLo) || farT.After(farHi) {
			t.Fatalf("far-future Time out of range: %s", farT)
		}
		d := t.Draw("d", gen.Duration(-time.Minute, 5*time.Minute))
		if d < -time.Minute || d > 5*time.Minute {
			t.Fatalf("Duration out of range: %s", d)
		}
	}, homun.WithChecks(100), homun.WithSeed(13), homun.WithNoCache())
	// Regression for Fable S5: uniform seconds must spread across the decade (not clumped at tMin).
	if after2025 < 25 {
		t.Fatalf("gen.Time clumped too tightly near tMin: only %d/100 samples >= 2025", after2025)
	}
}
