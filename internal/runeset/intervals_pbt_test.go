package runeset_test

import (
	"testing"
	"unicode/utf8"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/runeset"
)

func TestRuneSet_PBT_SurrogateFreeAndExactRankLookup(t *testing.T) {
	type rawRange struct {
		Lo rune
		Hi rune
	}
	// Mix ASCII, surrogate-adjacent, and out-of-bounds boundaries so surrogate splitting is heavily exercised.
	boundGen := gen.OneOfGen(
		gen.IntRange(-8, 128).Map(func(v int) rune { return rune(v) }),
		gen.IntRange(0xD7F0, 0xE010).Map(func(v int) rune { return rune(v) }),
		gen.IntRange(0x10FFF0, 0x110010).Map(func(v int) rune { return rune(v) }),
	)
	rangeGen := homun.Custom(func(s *homun.Source) rawRange {
		a := s.Draw(boundGen)
		b := s.Draw(boundGen)
		return rawRange{Lo: a, Hi: b}
	})

	homun.Check(t, func(ht *homun.T) {
		ranges := ht.Draw("ranges", gen.SliceOf(rangeGen, 1, 8))

		var ivs []runeset.Interval
		var ref []rune
		for _, rg := range ranges {
			ivs = runeset.AppendValidRange(ivs, rg.Lo, rg.Hi)
			if rg.Lo <= rg.Hi {
				lo := max(rg.Lo, 0)
				hi := min(rg.Hi, utf8.MaxRune)
				// Keep reference expansion bounded for huge cross-plane ranges.
				if hi-lo <= 4096 {
					for r := lo; r <= hi; r++ {
						if runeset.IsValidScalar(r) {
							ref = append(ref, r)
						}
					}
				} else {
					ref = nil
				}
			}
		}

		total := runeset.BuildCumulative(ivs)
		if total == 0 {
			if len(ivs) != 0 {
				ht.Fatalf("total=0 but len(ivs)=%d", len(ivs))
			}
			return
		}

		// Verify all intervals are strictly valid and surrogate-free.
		for _, iv := range ivs {
			if iv.Lo > iv.Hi || !runeset.IsValidScalar(iv.Lo) || !runeset.IsValidScalar(iv.Hi) {
				ht.Fatalf("invalid interval %+v", iv)
			}
			if iv.Lo <= 0xDFFF && iv.Hi >= 0xD800 {
				ht.Fatalf("interval overlaps surrogates: %+v", iv)
			}
		}

		// Check boundary ranks and a drawn sample rank.
		sample := uint64(ht.Draw("rank", gen.IntRange(0, int(total-1))))
		for _, idx := range []uint64{0, sample, total - 1} {
			r := runeset.At(ivs, idx)
			if !utf8.ValidRune(r) || !runeset.IsValidScalar(r) {
				ht.Fatalf("At(%d) returned invalid rune %#x", idx, r)
			}
			if ref != nil && uint64(len(ref)) == total && r != ref[idx] {
				ht.Fatalf("At(%d) = %#x, want %#x", idx, r, ref[idx])
			}
		}
	}, homun.WithChecks(100), homun.WithSeed(104), homun.WithNoCache())
}
