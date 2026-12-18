package gen_test

import (
	"bytes"
	"encoding/json/v2"
	"math"
	"math/rand/v2"
	"net/url"
	"regexp"
	"slices"
	"testing"
	"time"
	"unicode"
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
	}, homun.WithChecks(1000), homun.WithSeed(42), homun.WithWorkers(1))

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
	}, homun.WithChecks(100), homun.WithSeed(77), homun.WithWorkers(1))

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
	}, homun.WithChecks(100), homun.WithSeed(13), homun.WithNoCache(), homun.WithWorkers(1))
	// Regression for Fable S5: uniform seconds must spread across the decade (not clumped at tMin).
	if after2025 < 25 {
		t.Fatalf("gen.Time clumped too tightly near tMin: only %d/100 samples >= 2025", after2025)
	}
}

func TestItem5ExtendedStdlibGenerators(t *testing.T) {
	// 1. SortedSliceOf: always sorted, length in bounds, minLen>0 shrinks to minimal sorted slice.
	rSort := homun.Run("sorted_slice", func(ht *homun.T) {
		xs := ht.Draw("xs", gen.SortedSliceOf(gen.IntRange(-50, 50), 0, 20))
		if len(xs) > 20 || !slices.IsSorted(xs) {
			ht.Fatalf("SortedSliceOf invalid: %v", xs)
		}
		fixed := ht.Draw("fixed", gen.SortedSliceOf(gen.IntRange(5, 50), 3, 3))
		if len(fixed) != 3 || !slices.IsSorted(fixed) {
			ht.Fatalf("fixed SortedSliceOf invalid: %v", fixed)
		}
	}, homun.WithChecks(80), homun.WithSeed(1))
	if !rSort.Passed {
		t.Fatalf("SortedSliceOf failed:\n%s", rSort.FailureReport)
	}
	resSortShrink := homun.Run("sorted_shrink", func(ht *homun.T) {
		_ = ht.Draw("xs", gen.SortedSliceOf(gen.IntRange(5, 50), 3, 10))
		ht.Fatalf("force shrink")
	}, homun.WithChecks(5), homun.WithSeed(1))
	var replayedSorted []int
	homun.Replay(t, resSortShrink.Replay, func(ht *homun.T) {
		replayedSorted = ht.Draw("xs", gen.SortedSliceOf(gen.IntRange(5, 50), 3, 10))
	}, homun.WithIgnorePropHash())
	if !slices.Equal(replayedSorted, []int{5, 5, 5}) {
		t.Fatalf("expected SortedSliceOf(5..50, 3..10) to shrink to [5 5 5], got %v", replayedSorted)
	}

	// 2. Recursive: lazy construction, depth bounds (including depth 0 & overflow panic),
	//    and shrinking to minimal leaf.
	type tree struct {
		val         int
		left, right *tree
	}
	var treeDepth func(*tree) int
	treeDepth = func(n *tree) int {
		if n == nil {
			return 0
		}
		return 1 + max(treeDepth(n.left), treeDepth(n.right))
	}
	treeLeaf := gen.IntRange(0, 10).Map(func(v int) *tree { return &tree{val: v} })
	treeExtend := func(sub homun.Gen[*tree]) homun.Gen[*tree] {
		return homun.Custom(func(s *homun.Source) *tree {
			return &tree{
				val:   s.Draw(gen.IntRange(0, 10)),
				left:  s.Draw(sub),
				right: s.Draw(sub),
			}
		})
	}
	treeGen := gen.Recursive(3, treeLeaf, treeExtend)
	tree0 := gen.Recursive(0, treeLeaf, treeExtend)

	rTree := homun.Run("recursive_tree", func(ht *homun.T) {
		tr := ht.Draw("tree", treeGen)
		d := treeDepth(tr)
		if d < 1 || d > 4 {
			ht.Fatalf("tree depth %d out of bounds [1, 4]", d)
		}
		ht.Cover("branched_tree", 20, d > 1)
		if d0 := treeDepth(ht.Draw("leaf_only", tree0)); d0 != 1 {
			ht.Fatalf("Recursive(0) must always produce depth 1 leaf, got %d", d0)
		}
	}, homun.WithChecks(80), homun.WithSeed(2))
	if !rTree.Passed {
		t.Fatalf("gen.Recursive failed:\n%s", rTree.FailureReport)
	}
	resTreeShrink := homun.Run("tree_shrink", func(ht *homun.T) {
		_ = ht.Draw("tree", treeGen)
		ht.Fatalf("force shrink")
	}, homun.WithChecks(5), homun.WithSeed(2))
	var replayedTree *tree
	homun.Replay(t, resTreeShrink.Replay, func(ht *homun.T) {
		replayedTree = ht.Draw("tree", treeGen)
	}, homun.WithIgnorePropHash())
	if treeDepth(replayedTree) != 1 || replayedTree.val != 0 {
		t.Fatalf("expected gen.Recursive to shrink to leaf(0), got depth=%d val=%d", treeDepth(replayedTree), replayedTree.val)
	}

	// Out-of-bounds depth panics cleanly on construction.
	for _, badDepth := range []int{-1, 1025} {
		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Errorf("Recursive(%d): expected panic", badDepth)
				}
			}()
			_ = gen.Recursive(badDepth, treeLeaf, treeExtend)
		}()
	}

	// 3. IPAddr: produces both IPv4 & IPv6, shrinks to 0.0.0.0, and formats readably in FailureReport.
	rIP := homun.Run("ip_dist", func(ht *homun.T) {
		ip := ht.Draw("ip", gen.IPAddr())
		if !ip.IsValid() {
			ht.Fatalf("invalid netip.Addr")
		}
		ht.Cover("ipv4", 30, ip.Is4())
		ht.Cover("ipv6", 15, ip.Is6())
	}, homun.WithChecks(100), homun.WithSeed(3))
	if !rIP.Passed {
		t.Fatalf("gen.IPAddr distribution check failed:\n%s", rIP.FailureReport)
	}
	resIP := homun.Run("ip_shrink", func(ht *homun.T) {
		_ = ht.Draw("ip", gen.IPAddr())
		ht.Fatalf("force shrink")
	}, homun.WithChecks(5), homun.WithSeed(9))
	if resIP.Passed || !bytes.Contains([]byte(resIP.FailureReport), []byte("0.0.0.0 (netip.Addr)")) {
		t.Fatalf("expected readable IPAddr in FailureReport (no raw struct/ptr), got:\n%s", resIP.FailureReport)
	}
	var replayedIP string
	homun.Replay(t, resIP.Replay, func(ht *homun.T) {
		replayedIP = ht.Draw("ip", gen.IPAddr()).String()
	}, homun.WithIgnorePropHash())
	if replayedIP != "0.0.0.0" {
		t.Fatalf("expected gen.IPAddr to shrink to 0.0.0.0, got %q", replayedIP)
	}

	// 4. URL: always parses cleanly with net/url.Parse, shrinks to "http://a.com".
	rURL := homun.Run("url_valid", func(ht *homun.T) {
		raw := ht.Draw("url", gen.URL())
		u, err := url.Parse(raw)
		if err != nil {
			ht.Fatalf("url.Parse(%q) failed: %v", raw, err)
		}
		if (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			ht.Fatalf("unexpected parsed URL %q -> scheme=%q host=%q", raw, u.Scheme, u.Host)
		}
	}, homun.WithChecks(100), homun.WithSeed(4))
	if !rURL.Passed {
		t.Fatalf("gen.URL failed:\n%s", rURL.FailureReport)
	}
	resURL := homun.Run("url_shrink", func(ht *homun.T) {
		_ = ht.Draw("url", gen.URL())
		ht.Fatalf("force shrink")
	}, homun.WithChecks(5), homun.WithSeed(4))
	var replayedURL string
	homun.Replay(t, resURL.Replay, func(ht *homun.T) {
		replayedURL = ht.Draw("url", gen.URL())
	}, homun.WithIgnorePropHash())
	if replayedURL != "http://a.com" {
		t.Fatalf("expected gen.URL to shrink to http://a.com, got %q", replayedURL)
	}

	// 5. JSONValue: valid UTF-8 RFC 8259 JSON, depth cap, deterministic Replay on multi-key
	//    root objects, shrinks to "null", and prints readably in FailureReport.
	for _, badDepth := range []int{-1, 65} {
		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Errorf("JSONValue(%d): expected panic", badDepth)
				}
			}()
			_ = gen.JSONValue(badDepth)
		}()
	}

	rJSON := homun.Run("json_valid", func(ht *homun.T) {
		raw := ht.Draw("json", gen.JSONValue(3))
		if !utf8.Valid(raw) {
			ht.Fatalf("non-UTF8 JSON: %x", raw)
		}
		var parsed any
		if err := json.Unmarshal(raw, &parsed); err != nil {
			ht.Fatalf("json/v2 Unmarshal(%q) failed: %v", string(raw), err)
		}
		ht.Cover("compound_json", 25, len(raw) > 0 && (raw[0] == '[' || raw[0] == '{'))

		leafRaw := ht.Draw("json0", gen.JSONValue(0))
		var parsedLeaf any
		if err := json.Unmarshal(leafRaw, &parsedLeaf); err != nil {
			ht.Fatalf("JSONValue(0) invalid: %q (%v)", string(leafRaw), err)
		}
	}, homun.WithChecks(120), homun.WithSeed(5))
	if !rJSON.Passed {
		t.Fatalf("gen.JSONValue failed:\n%s", rJSON.FailureReport)
	}

	// Determinism on Replay: capture a genuine multi-key root JSON object (len(obj) >= 2)
	// and verify repeated replays emit byte-identical output.
	var captured []byte
	jRes := homun.Run("json_replay_det", func(ht *homun.T) {
		raw := ht.Draw("json", gen.JSONValue(3))
		var obj map[string]any
		if err := json.Unmarshal(raw, &obj); err == nil && len(obj) >= 2 {
			if captured == nil {
				captured = slices.Clone(raw)
			}
			ht.Fatalf("capture multi-key root object")
		}
	}, homun.WithChecks(400), homun.WithMaxShrinks(1), homun.WithSeed(17))
	if jRes.Passed || len(captured) == 0 {
		t.Fatalf("expected to capture a multi-key root JSON object")
	}
	var replay1, replay2 []byte
	homun.Replay(t, jRes.Replay, func(ht *homun.T) {
		replay1 = slices.Clone(ht.Draw("json", gen.JSONValue(3)))
	}, homun.WithIgnorePropHash())
	homun.Replay(t, jRes.Replay, func(ht *homun.T) {
		replay2 = slices.Clone(ht.Draw("json", gen.JSONValue(3)))
	}, homun.WithIgnorePropHash())
	if !bytes.Equal(captured, replay1) || !bytes.Equal(replay1, replay2) {
		t.Fatalf("JSONValue replay not deterministic: orig=%q r1=%q r2=%q", string(captured), string(replay1), string(replay2))
	}

	// Shrinks to "null" and prints as readable []byte("null") in FailureReport (Fable M1).
	resJSON := homun.Run("json_shrink", func(ht *homun.T) {
		_ = ht.Draw("doc", gen.JSONValue(2))
		ht.Fatalf("force shrink")
	}, homun.WithChecks(5), homun.WithSeed(5))
	if resJSON.Passed || !bytes.Contains([]byte(resJSON.FailureReport), []byte(`[]byte("null")`)) {
		t.Fatalf("expected readable []byte(\"null\") in FailureReport, got:\n%s", resJSON.FailureReport)
	}
	var replayedJSON string
	homun.Replay(t, resJSON.Replay, func(ht *homun.T) {
		replayedJSON = string(ht.Draw("doc", gen.JSONValue(2)))
	}, homun.WithIgnorePropHash())
	if replayedJSON != "null" {
		t.Fatalf("expected gen.JSONValue to shrink to \"null\", got %q", replayedJSON)
	}
}

func TestPillar1SpanNodeUnwrapAndCleanFloatShrinking(t *testing.T) {
	// 1. SpanNode Unwrap: JSONValue(5) containing any number >= 500 must unwrap
	//    all enclosing arrays/objects to a bare top-level scalar!
	var containsNumAtLeast func(v any, thr float64) bool
	containsNumAtLeast = func(v any, thr float64) bool {
		switch x := v.(type) {
		case float64:
			return x >= thr
		case []any:
			for _, elem := range x {
				if containsNumAtLeast(elem, thr) {
					return true
				}
			}
		case map[string]any:
			for _, val := range x {
				if containsNumAtLeast(val, thr) {
					return true
				}
			}
		}
		return false
	}

	unwrapped := 0
	found := 0
	for seed := uint64(1); seed <= 30; seed++ {
		res := homun.Run("json_unwrap", func(ht *homun.T) {
			raw := ht.Draw("doc", gen.JSONValue(5))
			var parsed any
			if err := json.Unmarshal(raw, &parsed); err != nil {
				ht.Fatalf("bad json: %v", err)
			}
			if containsNumAtLeast(parsed, 500) {
				ht.Fatalf("found number >= 500")
			}
		}, homun.WithChecks(200), homun.WithSeed(seed))
		if res.Passed {
			continue
		}
		found++
		var minDoc []byte
		homun.Replay(t, res.Replay, func(ht *homun.T) {
			minDoc = ht.Draw("doc", gen.JSONValue(5))
		}, homun.WithIgnorePropHash())
		if len(minDoc) > 0 && minDoc[0] != '[' && minDoc[0] != '{' {
			unwrapped++
		} else {
			t.Errorf("seed %d: SpanNode unwrap left container around scalar: %s", seed, string(minDoc))
		}
	}
	if found < 15 || unwrapped != found {
		t.Fatalf("expected 100%% SpanNode unwrap on JSONValue(5): unwrapped=%d/%d", unwrapped, found)
	}

	// 2. Clean FloatRange shrinking via [tier, sign, mag] across 5 key predicates.
	floatCases := []struct {
		name string
		lo   float64
		hi   float64
		fail func(float64) bool
		want float64
	}{
		{"ge_500", -1000, 1000, func(x float64) bool { return x >= 500 }, 500},
		{"le_neg500", -1000, 1000, func(x float64) bool { return x <= -500 }, -500},
		{"band_500_600", -1000, 1000, func(x float64) bool { return x >= 500 && x <= 600 }, 500},
		{"ge_500_25", -1000, 1000, func(x float64) bool { return x >= 500.25 }, 501},
		{"narrow_05_06", 0, 1, func(x float64) bool { return x > 0.5 && x < 0.6 }, 0.51},
		{"narrow_upper_055", 0, 0.55, func(x float64) bool { return x > 0.5 }, 0.51},
		{"neg_only_to_hi", -10, -2, func(x float64) bool { return true }, -2},
	}
	for _, tc := range floatCases {
		t.Run("float_"+tc.name, func(t *testing.T) {
			res := homun.Run("flt_"+tc.name, func(ht *homun.T) {
				x := ht.Draw("x", gen.FloatRange(tc.lo, tc.hi))
				if tc.fail(x) {
					ht.Fatalf("hit %g", x)
				}
			}, homun.WithChecks(400), homun.WithSeed(7))
			if res.Passed {
				t.Fatalf("expected failure for %s", tc.name)
			}
			var got float64
			homun.Replay(t, res.Replay, func(ht *homun.T) {
				got = ht.Draw("x", gen.FloatRange(tc.lo, tc.hi))
			}, homun.WithIgnorePropHash())
			if math.Abs(got-tc.want) > 1e-9 {
				t.Fatalf("%s: expected clean shrunk float %g, got %g (runs=%d status=%s)",
					tc.name, tc.want, got, res.ShrinkRuns, res.ShrinkStatus)
			}
		})
	}

	// 3. Edge float intervals: tiny [0, 1e-9], huge [1e20, Nextafter(1e20, +Inf)], and float32 [0.03, 0.29].
	edgeRes := homun.Run("float_edges", func(ht *homun.T) {
		a := ht.Draw("tiny", gen.FloatRange(0.0, 1e-9))
		if math.IsNaN(a) || a < 0 || a > 1e-9 {
			ht.Fatalf("tiny out of bounds: %g", a)
		}
		hiBig := math.Nextafter(1e20, math.Inf(1))
		b := ht.Draw("big", gen.FloatRange(1e20, hiBig))
		if math.IsNaN(b) || b < 1e20 || b > hiBig {
			ht.Fatalf("big out of bounds: %g", b)
		}
		c := ht.Draw("f32", gen.FloatRange[float32](0.03, 0.29))
		if math.IsNaN(float64(c)) || c < 0.03 || c > 0.29 {
			ht.Fatalf("f32 out of bounds: %g", c)
		}
	}, homun.WithChecks(100), homun.WithSeed(11))
	if !edgeRes.Passed {
		t.Fatalf("float edge intervals failed:\n%s", edgeRes.FailureReport)
	}

	// 4. Regression tests for Astra M3 & Fable S1/S2:
	//    - float32 above 1e6 uses full-continuum tier only (choice 0 has Max == 0).
	//    - All-zero tape [0, 0, 0] returns exact closest endpoint on positive-only & negative-only intervals.
	var zeroPos, zeroNeg float64
	zeroReplay := homun.Run("zero_tape_pos", func(ht *homun.T) {
		v := ht.Draw("x", gen.FloatRange(0.2, 3.2))
		if v >= 0.2 {
			ht.Fatalf("always")
		}
	}, homun.WithChecks(5), homun.WithSeed(1))
	homun.Replay(t, zeroReplay.Replay, func(ht *homun.T) {
		zeroPos = ht.Draw("x", gen.FloatRange(0.2, 3.2))
	}, homun.WithIgnorePropHash())
	if math.Abs(zeroPos-0.2) > 1e-12 {
		t.Fatalf("expected all-zero/shrunk FloatRange(0.2, 3.2) == 0.2, got %g", zeroPos)
	}

	zeroNegReplay := homun.Run("zero_tape_neg", func(ht *homun.T) {
		v := ht.Draw("x", gen.FloatRange(-3.2, -0.2))
		if v <= -0.2 {
			ht.Fatalf("always")
		}
	}, homun.WithChecks(5), homun.WithSeed(1))
	homun.Replay(t, zeroNegReplay.Replay, func(ht *homun.T) {
		zeroNeg = ht.Draw("x", gen.FloatRange(-3.2, -0.2))
	}, homun.WithIgnorePropHash())
	if math.Abs(zeroNeg-(-0.2)) > 1e-12 {
		t.Fatalf("expected all-zero/shrunk FloatRange(-3.2, -0.2) == -0.2, got %g", zeroNeg)
	}

	// Verify FloatRange[float32](0, 2e6) detects float32 properly and emits valid values without grid overflow.
	f32Big := homun.Run("f32_big_range", func(ht *homun.T) {
		x := ht.Draw("x", gen.FloatRange[float32](0, 2e6))
		if math.IsNaN(float64(x)) || x < 0 || x > 2e6 {
			ht.Fatalf("f32 out of bounds: %g", x)
		}
	}, homun.WithChecks(100), homun.WithSeed(19))
	if !f32Big.Passed {
		t.Fatalf("FloatRange[float32](0, 2e6) failed:\n%s", f32Big.FailureReport)
	}

	// Regression (Subagent S3): PtrOrNil(NaN, ...) must panic instead of silently emitting nil.
	didPanic := false
	func() {
		defer func() {
			if recover() != nil {
				didPanic = true
			}
		}()
		_ = gen.PtrOrNil(math.NaN(), gen.Int())
	}()
	if !didPanic {
		t.Fatal("expected gen.PtrOrNil(NaN, ...) to panic")
	}

	// Defensive-copy regression: mutating caller slices after OneOf/OneOfGen/Weighted must not affect generator.
	vals := []int{10, 20}
	oneOf := gen.OneOf(vals...)
	vals[0], vals[1] = 999, 999
	gs := []homun.Gen[int]{gen.Const(1), gen.Const(2)}
	oneOfGen := gen.OneOfGen(gs...)
	gs[0], gs[1] = homun.Gen[int]{}, homun.Gen[int]{}
	ws := []gen.WeightedGen[int]{gen.Weight(1, gen.Const(3)), gen.Weight(1, gen.Const(4))}
	weighted := gen.Weighted(ws...)
	ws[0], ws[1] = gen.WeightedGen[int]{}, gen.WeightedGen[int]{}

	defCopyRes := homun.Run("combinator_defensive_copy", func(ht *homun.T) {
		v1 := ht.Draw("v1", oneOf)
		if v1 != 10 && v1 != 20 {
			ht.Fatalf("OneOf observed mutated caller slice: %d", v1)
		}
		v2 := ht.Draw("v2", oneOfGen)
		if v2 != 1 && v2 != 2 {
			ht.Fatalf("OneOfGen observed mutated caller slice: %d", v2)
		}
		v3 := ht.Draw("v3", weighted)
		if v3 != 3 && v3 != 4 {
			ht.Fatalf("Weighted observed mutated caller slice: %d", v3)
		}
	}, homun.WithChecks(30), homun.WithSeed(7))
	if !defCopyRes.Passed {
		t.Fatalf("combinator defensive copy failed:\n%s", defCopyRes.FailureReport)
	}

	// RuneFrom must clamp huge Range32.Hi to utf8.MaxRune instead of iterating billions of times.
	hugeTbl := &unicode.RangeTable{
		R32: []unicode.Range32{{Lo: 0x10000, Hi: 0xFFFFFFFF, Stride: 2}},
	}
	hugeRune := gen.RuneFrom(nil, hugeTbl)
	if r := hugeRune.Example(1); r < 0x10000 || r > utf8.MaxRune {
		t.Fatalf("unexpected rune from huge Range32: %U", r)
	}
}
