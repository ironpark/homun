package gen_test

import (
	"math"
	"net/netip"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestV04FloatExponentTierDistributionAndShrinking(t *testing.T) {
	t.Run("Float64_reaches_tiny_and_subnormal", func(t *testing.T) {
		var sawTiny, sawSubnormal, sawLarge bool
		res := homun.Run("f64_exp", func(ht *homun.T) {
			v := ht.Draw("v", gen.Float64())
			if math.IsNaN(v) || math.IsInf(v, 0) || v < -1e12 || v > 1e12 {
				ht.Fatalf("out of bounds: %g", v)
			}
			av := math.Abs(v)
			if av > 0 && av < 1e-4 {
				sawTiny = true
			}
			if av > 0 && av < math.Ldexp(1, -1022) {
				sawSubnormal = true
			}
			if av > 1e6 {
				sawLarge = true
			}
		}, homun.WithChecks(500), homun.WithSeed(1))
		if !res.Passed {
			t.Fatalf("Float64 failed:\n%s", res.FailureReport)
		}
		if !sawTiny || !sawSubnormal || !sawLarge {
			t.Fatalf("Float64 missing magnitude coverage: tiny=%v subnormal=%v large=%v", sawTiny, sawSubnormal, sawLarge)
		}
	})

	t.Run("FloatRange_0_MaxFloat64_spans_all_exponents", func(t *testing.T) {
		var sawBelowOne, sawHuge bool
		res := homun.Run("f64_max", func(ht *homun.T) {
			v := ht.Draw("v", gen.FloatRange(0.0, math.MaxFloat64))
			if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
				ht.Fatalf("invalid float: %g", v)
			}
			if v > 0 && v < 1.0 {
				sawBelowOne = true
			}
			if v > 1e100 {
				sawHuge = true
			}
		}, homun.WithChecks(400), homun.WithSeed(2))
		if !res.Passed {
			t.Fatalf("FloatRange(0, MaxFloat64) failed:\n%s", res.FailureReport)
		}
		if !sawBelowOne || !sawHuge {
			t.Fatalf("FloatRange(0, MaxFloat64) coverage gap: belowOne=%v huge=%v", sawBelowOne, sawHuge)
		}
	})

	t.Run("FloatRange_float32_subnormals_and_bounds", func(t *testing.T) {
		var sawSubnormal bool
		res := homun.Run("f32_exp", func(ht *homun.T) {
			v := ht.Draw("v", gen.FloatRange[float32](-1e6, 1e6))
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) || v < -1e6 || v > 1e6 {
				ht.Fatalf("f32 out of bounds: %g", v)
			}
			av := math.Abs(float64(v))
			if av > 0 && av < math.Ldexp(1, -126) {
				sawSubnormal = true
			}
		}, homun.WithChecks(500), homun.WithSeed(3))
		if !res.Passed {
			t.Fatalf("FloatRange[float32] failed:\n%s", res.FailureReport)
		}
		if !sawSubnormal {
			t.Fatal("FloatRange[float32] never sampled a float32 subnormal")
		}
	})

	t.Run("tiny_float_bug_shrinks_to_SmallestNonzeroFloat64", func(t *testing.T) {
		var minV float64
		res := homun.Run("tiny_shrink", func(ht *homun.T) {
			v := ht.Draw("v", gen.FloatRange(0.0, 1e12))
			if v > 0 && v < 1e-4 {
				minV = v
				ht.Fatalf("tiny positive float: %g", v)
			}
		}, homun.WithChecks(300), homun.WithSeed(4))
		if res.Passed {
			t.Fatal("expected to find tiny positive float in [0, 1e12]")
		}
		if minV != math.SmallestNonzeroFloat64 {
			t.Fatalf("expected shrink to SmallestNonzeroFloat64 (%g), got %g (status=%s)",
				math.SmallestNonzeroFloat64, minV, res.ShrinkStatus)
		}
	})
}

func TestV04RecursiveDepthDecayLowDiscards(t *testing.T) {
	type binTree struct {
		Val   int
		Left  *binTree
		Right *binTree
	}
	treeGen := gen.Recursive(64,
		gen.IntRange(0, 10).Map(func(v int) *binTree { return &binTree{Val: v} }),
		func(sub homun.Gen[*binTree]) homun.Gen[*binTree] {
			return homun.Custom(func(s *homun.Source) *binTree {
				return &binTree{
					Left:  s.Draw(sub),
					Right: s.Draw(sub),
				}
			})
		},
	)

	var maxDepthSeen int
	var depthOf func(*binTree) int
	depthOf = func(n *binTree) int {
		if n == nil || (n.Left == nil && n.Right == nil) {
			return 0
		}
		return 1 + max(depthOf(n.Left), depthOf(n.Right))
	}

	resTree := homun.Run("rec_binary_64", func(ht *homun.T) {
		tr := ht.Draw("tree", treeGen)
		if d := depthOf(tr); d > maxDepthSeen {
			maxDepthSeen = d
		}
	}, homun.WithChecks(200), homun.WithSeed(1))
	if !resTree.Passed {
		t.Fatalf("Recursive(64, binary) failed: %s", resTree.FailureReport)
	}
	if resTree.Discards > 4 {
		t.Fatalf("Recursive(64, binary) had too many discards: %d/200 (want <= 4)", resTree.Discards)
	}
	if maxDepthSeen < 3 {
		t.Fatalf("Recursive(64, binary) depth decayed too aggressively: maxDepth=%d (want >= 3)", maxDepthSeen)
	}

	resJSON := homun.Run("json_depth_64", func(ht *homun.T) {
		raw := ht.Draw("doc", gen.JSONValue(64))
		if !utf8.Valid(raw) {
			ht.Fatalf("invalid UTF-8 JSON")
		}
	}, homun.WithChecks(200), homun.WithSeed(1))
	if !resJSON.Passed {
		t.Fatalf("JSONValue(64) failed: %s", resJSON.FailureReport)
	}
	if resJSON.Discards > 4 {
		t.Fatalf("JSONValue(64) had too many discards: %d/200 (want <= 4)", resJSON.Discards)
	}
}

func TestV04IPPrefixAddrPortAndStringUTF8Edge(t *testing.T) {
	t.Run("IPPrefix_validity_and_shrink", func(t *testing.T) {
		var sawV4, sawV6 bool
		res := homun.Run("ip_prefix", func(ht *homun.T) {
			p := ht.Draw("p", gen.IPPrefix())
			if !p.IsValid() {
				ht.Fatalf("invalid prefix: %v", p)
			}
			if p.Addr().Is4() {
				sawV4 = true
			} else {
				sawV6 = true
			}
		}, homun.WithChecks(100), homun.WithSeed(1))
		if !res.Passed || !sawV4 || !sawV6 {
			t.Fatalf("IPPrefix check failed: passed=%v v4=%v v6=%v", res.Passed, sawV4, sawV6)
		}

		var shrunk netip.Prefix
		resShrink := homun.Run("ip_prefix_shrink", func(ht *homun.T) {
			shrunk = ht.Draw("p", gen.IPPrefix())
			ht.Fatalf("force shrink")
		}, homun.WithChecks(5), homun.WithSeed(1))
		if shrunk.String() != "0.0.0.0/0" {
			t.Fatalf("IPPrefix shrunk to %s, want 0.0.0.0/0", shrunk)
		}
		homun.Replay(t, resShrink.Replay, func(ht *homun.T) {
			if p := ht.Draw("p", gen.IPPrefix()); p.String() != "0.0.0.0/0" {
				ht.Fatalf("replay mismatch: %s", p)
			}
		}, homun.WithIgnorePropHash())
	})

	t.Run("AddrPort_validity_and_shrink", func(t *testing.T) {
		var sawV4, sawV6, sawPortEdge bool
		res := homun.Run("addr_port", func(ht *homun.T) {
			ap := ht.Draw("ap", gen.AddrPort())
			if !ap.IsValid() {
				ht.Fatalf("invalid AddrPort: %v", ap)
			}
			if ap.Addr().Is4() {
				sawV4 = true
			} else {
				sawV6 = true
			}
			if ap.Port() == 443 || ap.Port() == 80 || ap.Port() == 65535 {
				sawPortEdge = true
			}
		}, homun.WithChecks(120), homun.WithSeed(2))
		if !res.Passed || !sawV4 || !sawV6 || !sawPortEdge {
			t.Fatalf("AddrPort coverage failed: passed=%v v4=%v v6=%v portEdge=%v", res.Passed, sawV4, sawV6, sawPortEdge)
		}

		var shrunk netip.AddrPort
		_ = homun.Run("addr_port_shrink", func(ht *homun.T) {
			shrunk = ht.Draw("ap", gen.AddrPort())
			ht.Fatalf("force shrink")
		}, homun.WithChecks(5), homun.WithSeed(2))
		if shrunk.String() != "0.0.0.0:0" {
			t.Fatalf("AddrPort shrunk to %s, want 0.0.0.0:0", shrunk)
		}
	})

	t.Run("StringUTF8Edge_validity_coverage_and_shrink", func(t *testing.T) {
		var sawNUL, sawBOM, sawEmoji, sawRTL bool
		res := homun.Run("utf8_edge", func(ht *homun.T) {
			s := ht.Draw("s", gen.StringUTF8Edge(1, 16))
			if !utf8.ValidString(s) {
				ht.Fatalf("invalid UTF-8: %x", s)
			}
			rc := utf8.RuneCountInString(s)
			if rc < 1 || rc > 16 {
				ht.Fatalf("rune count %d out of [1, 16]", rc)
			}
			if strings.ContainsRune(s, 0) {
				sawNUL = true
			}
			if strings.ContainsRune(s, '\uFEFF') {
				sawBOM = true
			}
			if strings.ContainsRune(s, '🚀') {
				sawEmoji = true
			}
			if strings.ContainsRune(s, '\u202E') {
				sawRTL = true
			}
		}, homun.WithChecks(200), homun.WithSeed(5))
		if !res.Passed {
			t.Fatalf("StringUTF8Edge failed:\n%s", res.FailureReport)
		}
		if !sawNUL || !sawBOM || !sawEmoji || !sawRTL {
			t.Fatalf("StringUTF8Edge missing edge coverage: nul=%v bom=%v emoji=%v rtl=%v",
				sawNUL, sawBOM, sawEmoji, sawRTL)
		}

		var shrunk string
		_ = homun.Run("utf8_edge_shrink", func(ht *homun.T) {
			shrunk = ht.Draw("s", gen.StringUTF8Edge(3, 12))
			ht.Fatalf("force shrink")
		}, homun.WithChecks(5), homun.WithSeed(5))
		if shrunk != "aaa" {
			t.Fatalf("StringUTF8Edge(3, 12) shrunk to %q, want \"aaa\"", shrunk)
		}
	})

	t.Run("FloatRange_0_51_500_seeds_and_Float32_no_neg_zero", func(t *testing.T) {
		// Regression (Astra M3): FloatRange(0, 1) with 0.5 < x < 0.6 MUST shrink to 0.51
		// across ALL 500 seeds (including seeds 27, 111, 184 that draw in the IEEE tier).
		for seed := uint64(1); seed <= 500; seed++ {
			var got float64
			res := homun.Run("float_051_regression", func(ht *homun.T) {
				x := ht.Draw("x", gen.FloatRange[float64](0, 1))
				if x > 0.5 && x < 0.6 {
					got = x
					ht.Fatalf("interior float %g", x)
				}
			}, homun.WithChecks(400), homun.WithSeed(seed))
			if res.Passed {
				t.Fatalf("seed %d unexpectedly passed", seed)
			}
			if math.Abs(got-0.51) > 1e-12 {
				t.Fatalf("seed %d: shrunk to %v, want 0.51 (status=%s)", seed, got, res.ShrinkStatus)
			}
			// Re-verify exact value via strict replay on representative seeds (including Astra's 27, 111, 184).
			if seed <= 20 || seed == 27 || seed == 111 || seed == 184 {
				var replayed float64
				homun.Replay(t, res.Replay, func(ht *homun.T) {
					replayed = ht.Draw("x", gen.FloatRange[float64](0, 1))
				}, homun.WithIgnorePropHash())
				if math.Abs(replayed-0.51) > 1e-12 {
					t.Fatalf("seed %d: replayed %v, want 0.51", seed, replayed)
				}
			}
		}

		// Regression (Opus M2): Float32() without WithSpecialFloats must NEVER produce -0.0,
		// NaN, or Inf, and must hit float32 subnormals directly.
		var sawSubnormal bool
		res := homun.Run("float32_no_neg_zero", func(ht *homun.T) {
			v := ht.Draw("v", gen.Float32())
			if math.IsNaN(float64(v)) || math.IsInf(float64(v), 0) {
				ht.Fatalf("unexpected special float32: %v", v)
			}
			if v == 0 && math.Signbit(float64(v)) {
				ht.Fatalf("Float32() produced -0.0 without WithSpecialFloats")
			}
			av := math.Abs(float64(v))
			if av > 0 && av < 1.17549435e-38 {
				sawSubnormal = true
			}
		}, homun.WithChecks(2000), homun.WithSeed(1))
		if !res.Passed {
			t.Fatalf("Float32() failed:\n%s", res.FailureReport)
		}
		if !sawSubnormal {
			t.Fatal("expected Float32() to reach float32 subnormal values within 2000 checks")
		}

		// Regression (Astra M4): default gen.Float32() MUST preserve clean decimal shrinking
		// (0.5 < x < 0.6 -> float32(0.51), x >= 500 -> float32(500)).
		var f32Interior float32
		r1 := homun.Run("float32_shrink_051", func(ht *homun.T) {
			x := ht.Draw("x", gen.Float32())
			if x > 0.5 && x < 0.6 {
				f32Interior = x
				ht.Fatalf("interior float32 %g", x)
			}
		}, homun.WithChecks(5000), homun.WithSeed(7))
		if r1.Passed || r1.ShrinkStatus != "converged" || math.Abs(float64(f32Interior)-0.51) > 1e-5 {
			t.Fatalf("Float32() 0.5<x<0.6 shrunk to %g (status=%s passed=%v), want 0.51", f32Interior, r1.ShrinkStatus, r1.Passed)
		}

		var f32Ge500 float32
		r2 := homun.Run("float32_shrink_500", func(ht *homun.T) {
			x := ht.Draw("x", gen.Float32())
			if x >= 500 {
				f32Ge500 = x
				ht.Fatalf("large float32 %g", x)
			}
		}, homun.WithChecks(500), homun.WithSeed(7))
		if r2.Passed || r2.ShrinkStatus != "converged" || f32Ge500 != 500 {
			t.Fatalf("Float32() x>=500 shrunk to %g (status=%s passed=%v), want 500", f32Ge500, r2.ShrinkStatus, r2.Passed)
		}

		// Regression (Carbon SF-5): singleton FloatRange(-0.0, +0.0) normalizes to +0.0.
		rZero := homun.Run("float_singleton_neg_zero", func(ht *homun.T) {
			v := ht.Draw("v", gen.FloatRange[float64](math.Copysign(0, -1), 0.0))
			if math.Signbit(v) {
				ht.Fatalf("got -0.0 from singleton FloatRange(-0.0, 0.0)")
			}
		}, homun.WithChecks(5), homun.WithSeed(1))
		if !rZero.Passed {
			t.Fatalf("singleton FloatRange(-0.0, 0.0) failed:\n%s", rZero.FailureReport)
		}
	})
}
