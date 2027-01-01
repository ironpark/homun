package tape

import (
	"math"
	"math/rand/v2"
	"testing"
)

func TestMutateCmpLog_IntegerEncodings(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))

	t.Run("direct_unsigned_exact", func(t *testing.T) {
		parent := NewTargetTape(
			[]Choice{{Value: 123, Max: math.MaxUint32}},
			[]uint64{123},
			nil,
		)
		out, ok := MutateCmpLog(parent, []CmpEntry{
			{SiteID: 1, Kind: CmpUnsigned, Op: CmpOpEq, A: 123, B: 0x51a7beef},
		}, rng, 100)
		if !ok || len(out) != 1 || out[0] != 0x51a7beef {
			t.Fatalf("got (%v, %v), want [0x51a7beef]", out, ok)
		}
	})

	t.Run("zigzag_signed_exact", func(t *testing.T) {
		obs := int64(-37)
		tgt := int64(-123456)
		parent := NewTargetTape(
			[]Choice{{Value: zigzagSigned(obs), Max: math.MaxUint64}},
			[]uint64{zigzagSigned(obs)},
			nil,
		)
		out, ok := MutateCmpLog(parent, []CmpEntry{
			{SiteID: 2, Kind: CmpSigned, Op: CmpOpEq, A: uint64(obs), B: uint64(tgt)},
		}, rng, 100)
		want := zigzagSigned(tgt)
		if !ok || len(out) != 1 || out[0] != want {
			t.Fatalf("got (%v, %v), want [%d]", out, ok, want)
		}
	})

	t.Run("positive_offset_int_range", func(t *testing.T) {
		// Simulates gen.IntRange(1000, 1_000_000): raw=500 -> v=1500, target=777777 -> raw'=776777
		parent := NewTargetTape(
			[]Choice{{Value: 500, Max: 999_000}},
			[]uint64{500},
			nil,
		)
		cracked := false
		for range 20 {
			out, ok := MutateCmpLog(parent, []CmpEntry{
				{SiteID: 3, Kind: CmpSigned, Op: CmpOpEq, A: 1500, B: 777777},
			}, rng, 100)
			if ok && len(out) == 1 && out[0] == 776777 {
				cracked = true
				break
			}
		}
		if !cracked {
			t.Fatal("failed to crack positive-offset IntRange delta")
		}
	})

	t.Run("negative_offset_int_range", func(t *testing.T) {
		// Simulates gen.IntRange(-1_000_000, -1000): raw=500 -> v=-1500, target=-777777 -> raw'=776777
		parent := NewTargetTape(
			[]Choice{{Value: 500, Max: 999_000}},
			[]uint64{500},
			nil,
		)
		obsNeg := int64(-1500)
		tgtNeg := int64(-777777)
		cracked := false
		for range 20 {
			out, ok := MutateCmpLog(parent, []CmpEntry{
				{SiteID: 4, Kind: CmpSigned, Op: CmpOpEq, A: uint64(obsNeg), B: uint64(tgtNeg)},
			}, rng, 100)
			if ok && len(out) == 1 && out[0] == 776777 {
				cracked = true
				break
			}
		}
		if !cracked {
			t.Fatal("failed to crack negative-offset IntRange delta")
		}
	})

	t.Run("inequality_guard_crack", func(t *testing.T) {
		parent := NewTargetTape(
			[]Choice{{Value: 9, Max: 10_000_000}},
			[]uint64{9},
			nil,
		)
		out, ok := MutateCmpLog(parent, []CmpEntry{
			{SiteID: 5, Kind: CmpUnsigned, Op: CmpOpNe, A: 9, B: 9_876_543},
		}, rng, 100)
		if !ok || len(out) != 1 || out[0] != 9_876_543 {
			t.Fatalf("expected CmpOpNe guard to target exact value, got (%v, %v)", out, ok)
		}
	})
}

func TestMutateCmpLog_StringAndBytesEncodings(t *testing.T) {
	rng := rand.New(rand.NewPCG(7, 11))

	t.Run("utf8_string_preserves_trailing_choices", func(t *testing.T) {
		// Represents gen.String() producing "ab" followed by a trailing uint32 choice 42.
		// 'a' -> idx 0, 'b' -> idx 1; each UTF8 elem is [1, 0, asciiIdx], plus stop 0, plus trailing 42.
		choices := []Choice{
			{Value: 1, Max: 1}, {Value: 0, Max: 1}, {Value: 0, Max: 96},
			{Value: 1, Max: 1}, {Value: 0, Max: 1}, {Value: 1, Max: 96},
			{Value: 0, Max: 1},          // OptionalStopIdx = 6
			{Value: 42, Max: 1_000_000}, // trailing draw
		}
		raw := []uint64{1, 0, 0, 1, 0, 1, 0, 42}
		rm := RepeatMeta{
			MinLen:          0,
			MaxLen:          64,
			Elems:           []RepeatElem{{Start: 0, End: 3}, {Start: 3, End: 6}},
			OptionalStopIdx: 6,
		}
		parent := NewTargetTape(choices, raw, []RepeatMeta{rm})

		out, ok := MutateCmpLog(parent, []CmpEntry{
			{SiteID: 10, Kind: CmpString, Op: CmpOpEq, StrA: "ab", StrB: "HOMUN_MAGIC"},
		}, rng, 200)
		if !ok {
			t.Fatal("MutateCmpLog failed for UTF8 string")
		}
		// 11 chars * 3 + 1 stop + 1 trailing = 35 choices, trailing value must remain 42!
		if len(out) != 35 || out[len(out)-1] != 42 || out[len(out)-2] != 0 {
			t.Fatalf("unexpected tape length=%d tail=%v", len(out), out[max(0, len(out)-3):])
		}
	})

	t.Run("bytes_alphanum_ascii", func(t *testing.T) {
		// ASCII "a" -> "OK!"
		asciiParent := NewTargetTape(
			[]Choice{{Value: 1, Max: 1}, {Value: 0, Max: 96}, {Value: 0, Max: 1}},
			[]uint64{1, 0, 0},
			[]RepeatMeta{{MinLen: 0, MaxLen: 16, Elems: []RepeatElem{{Start: 0, End: 2}}, OptionalStopIdx: 2}},
		)
		out, ok := MutateCmpLog(asciiParent, []CmpEntry{
			{SiteID: 11, Kind: CmpString, Op: CmpOpEq, StrA: "a", StrB: "OK!"},
		}, rng, 100)
		if !ok || len(out) != 3*2+1 || out[len(out)-1] != 0 {
			t.Fatalf("ASCII string rewrite failed: %v %v", out, ok)
		}

		// AlphaNum "a" -> "Z9"
		anParent := NewTargetTape(
			[]Choice{{Value: 1, Max: 1}, {Value: 0, Max: 61}, {Value: 0, Max: 1}},
			[]uint64{1, 0, 0},
			[]RepeatMeta{{MinLen: 0, MaxLen: 16, Elems: []RepeatElem{{Start: 0, End: 2}}, OptionalStopIdx: 2}},
		)
		out, ok = MutateCmpLog(anParent, []CmpEntry{
			{SiteID: 12, Kind: CmpString, Op: CmpOpEq, StrA: "a", StrB: "Z9"},
		}, rng, 100)
		if !ok || len(out) != 2*2+1 || out[len(out)-1] != 0 {
			t.Fatalf("AlphaNum string rewrite failed: %v %v", out, ok)
		}

		// Bytes "\x01" -> "AB"
		bParent := NewTargetTape(
			[]Choice{{Value: 1, Max: 1}, {Value: 1, Max: 255}, {Value: 0, Max: 1}},
			[]uint64{1, 1, 0},
			[]RepeatMeta{{MinLen: 0, MaxLen: 16, Elems: []RepeatElem{{Start: 0, End: 2}}, OptionalStopIdx: 2}},
		)
		out, ok = MutateCmpLog(bParent, []CmpEntry{
			{SiteID: 13, Kind: CmpString, Op: CmpOpEq, StrA: "\x01", StrB: "AB"},
		}, rng, 100)
		if !ok || len(out) != 5 || out[1] != 'A' || out[3] != 'B' || out[4] != 0 {
			t.Fatalf("Bytes rewrite failed: %v %v", out, ok)
		}
	})
}
