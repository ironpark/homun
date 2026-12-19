package gen_test

import (
	"bytes"
	"math"
	"math/big"
	"math/bits"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/tape"
)

// assertZeroTape verifies that shrinking an always-failing property using g reaches
// an all-zero Choice-Tape and produces wantZero.
func assertZeroTape[T any](t *testing.T, name string, g homun.Gen[T], check func(T) bool) {
	t.Helper()
	var got T
	res := homun.Run("zero_tape_"+name, func(ht *homun.T) {
		got = ht.Draw("v", g)
		ht.Fatalf("force shrink to zero tape")
	}, homun.WithChecks(8), homun.WithSeed(1), homun.WithNoCache(), homun.WithMaxShrinks(200))
	if res.Passed {
		t.Fatalf("%s: expected failure", name)
	}
	rd, err := tape.DecodeReplay(res.Replay, 10000)
	if err != nil {
		t.Fatalf("%s: DecodeReplay failed: %v", name, err)
	}
	for i, c := range rd.Values {
		if c != 0 {
			t.Fatalf("%s: expected all-zero tape, choice[%d] = %d (choices=%v)", name, i, c, rd.Values)
		}
	}
	// Replay the all-zero tape to capture the exact decoded zero-tape value.
	var replayed T
	homun.Replay(t, res.Replay, func(ht *homun.T) {
		replayed = ht.Draw("v", g)
	}, homun.WithIgnorePropHash())
	if !check(replayed) {
		t.Fatalf("%s: unexpected zero-tape value %#v (last shrunk=%#v)", name, replayed, got)
	}
}

func TestErgonomicsZeroTapeTermination(t *testing.T) {
	assertZeroTape(t, "BoolP", gen.BoolP(0.95), func(v bool) bool { return !v })
	assertZeroTape(t, "Chance", gen.Chance(9, 10), func(v bool) bool { return !v })
	assertZeroTape(t, "WeightVal", gen.Weighted(gen.WeightVal(1, "first"), gen.WeightVal(99, "second")), func(v string) bool { return v == "first" })
	assertZeroTape(t, "WithEdges", gen.WithEdges(gen.IntRange(10, 20), 99, 100), func(v int) bool { return v == 10 })
	assertZeroTape(t, "IntRangeEdges_zero", gen.IntRangeEdges(-10, 10, 5, -7), func(v int) bool { return v == 0 })
	assertZeroTape(t, "IntRangeEdges_pos", gen.IntRangeEdges(5, 10, 8), func(v int) bool { return v == 5 })
	assertZeroTape(t, "IntRangeEdges_neg", gen.IntRangeEdges(-10, -5, -8), func(v int) bool { return v == -5 })
	assertZeroTape(t, "NonZeroByte", gen.NonZeroByte(), func(v byte) bool { return v == 1 })

	assertZeroTape(t, "Excluding_signed_skip0", gen.Excluding(-10, 10, 0), func(v int) bool { return v == 1 })
	assertZeroTape(t, "Excluding_signed_skip_pos", gen.Excluding(-10, 10, 0, 1, 2), func(v int) bool { return v == -1 })
	assertZeroTape(t, "Excluding_signed_neg_only", gen.Excluding(-10, -5, -5), func(v int) bool { return v == -6 })
	assertZeroTape(t, "Excluding_signed_pos_only", gen.Excluding(5, 10, 5, 6), func(v int) bool { return v == 7 })
	assertZeroTape(t, "Excluding_int64_full_skip0", gen.Excluding[int64](math.MinInt64, math.MaxInt64, 0), func(v int64) bool { return v == 1 })
	assertZeroTape(t, "Excluding_int64_full_skip01m1", gen.Excluding[int64](math.MinInt64, math.MaxInt64, 0, 1, -1), func(v int64) bool { return v == 2 })
	assertZeroTape(t, "Excluding_int64_full_none", gen.Excluding[int64](math.MinInt64, math.MaxInt64), func(v int64) bool { return v == 0 })
	assertZeroTape(t, "Excluding_uint64_full_skip0", gen.Excluding[uint64](0, math.MaxUint64, 0), func(v uint64) bool { return v == 1 })
	assertZeroTape(t, "Excluding_uint64_full_skip_ends", gen.Excluding[uint64](0, math.MaxUint64, 0, 1, math.MaxUint64), func(v uint64) bool { return v == 2 })
	assertZeroTape(t, "Excluding_uint64_full_none", gen.Excluding[uint64](0, math.MaxUint64), func(v uint64) bool { return v == 0 })

	assertZeroTape(t, "DistinctIndexPair", gen.DistinctIndexPair(5), func(v [2]int) bool { return v == [2]int{0, 1} })
	assertZeroTape(t, "Pair", gen.Pair(gen.IntRange(3, 9), gen.BoolP(0.9)), func(v gen.Tuple2[int, bool]) bool { return v.First == 3 && !v.Second })
	assertZeroTape(t, "Map2", gen.Map2(gen.IntRange(3, 9), gen.IntRange(4, 10), func(a, b int) int { return a + b }), func(v int) bool { return v == 7 })
	assertZeroTape(t, "Sample", gen.Sample([]int{10, 20, 30, 40}, 2), func(v []int) bool { return slices.Equal(v, []int{10, 20}) })
	assertZeroTape(t, "Sample_zero", gen.Sample([]int{10, 20}, 0), func(v []int) bool { return v != nil && len(v) == 0 })

	assertZeroTape(t, "BytesN", gen.BytesN(4), func(v []byte) bool { return bytes.Equal(v, []byte{0, 0, 0, 0}) })
	assertZeroTape(t, "BytesN_zero", gen.BytesN(0), func(v []byte) bool { return v != nil && len(v) == 0 })
	assertZeroTape(t, "Bytes8", gen.Bytes8(), func(v [8]byte) bool { return v == [8]byte{} })
	assertZeroTape(t, "Bytes16", gen.Bytes16(), func(v [16]byte) bool { return v == [16]byte{} })
	assertZeroTape(t, "Bytes32", gen.Bytes32(), func(v [32]byte) bool { return v == [32]byte{} })
	assertZeroTape(t, "FlipBit", gen.FlipBit([]byte{0x00, 0xFF}), func(v []byte) bool { return bytes.Equal(v, []byte{0x01, 0xFF}) })
	assertZeroTape(t, "TamperBytes", gen.TamperBytes([]byte{0xAA, 0xBB, 0xCC}), func(v []byte) bool { return bytes.Equal(v, []byte{0xAB, 0xBB, 0xCC}) })

	assertZeroTape(t, "DurationStep_cross", gen.DurationStep(-10*time.Second, 10*time.Second, 3*time.Second), func(v time.Duration) bool { return v == 0 })
	assertZeroTape(t, "DurationStep_full_ns", gen.DurationStep(time.Duration(math.MinInt64), time.Duration(math.MaxInt64), 1), func(v time.Duration) bool { return v == 0 })
	assertZeroTape(t, "DurationStep_full_sec", gen.DurationStep(time.Duration(math.MinInt64), time.Duration(math.MaxInt64), time.Second), func(v time.Duration) bool { return v == 0 })
	assertZeroTape(t, "DurationStep_pos", gen.DurationStep(5*time.Second, 20*time.Second, 3*time.Second), func(v time.Duration) bool { return v == 5*time.Second })
	assertZeroTape(t, "DurationStep_neg", gen.DurationStep(-10*time.Second, -2*time.Second, 3*time.Second), func(v time.Duration) bool { return v == -4*time.Second })
	assertZeroTape(t, "DurationStep_minInt64_neg1", gen.DurationStep(time.Duration(math.MinInt64), -1, 1), func(v time.Duration) bool { return v == -1 })

	t1900 := time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	t2400 := time.Date(2400, 1, 1, 0, 0, 0, 0, time.UTC)
	t1500 := time.Date(1500, 1, 1, 0, 0, 0, 0, time.UTC)
	t2500 := time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC)
	assertZeroTape(t, "TimeStep_500y_ns", gen.TimeStep(t1900, t2400, time.Nanosecond), func(v time.Time) bool { return v.Equal(t1900) && v.Location() == time.UTC })
	assertZeroTape(t, "TimeStep_1000y_ns", gen.TimeStep(t1500, t2500, time.Nanosecond), func(v time.Time) bool { return v.Equal(t1500) && v.Location() == time.UTC })
	assertZeroTape(t, "TimeStep_small", gen.TimeStep(t1900, t1900.Add(500*time.Millisecond), time.Second), func(v time.Time) bool { return v.Equal(t1900) })

	assertZeroTape(t, "RuneOf", gen.RuneOf("xyz"), func(v rune) bool { return v == 'x' })
	assertZeroTape(t, "StringFrom", gen.StringFrom("xyz", 3, 8), func(v string) bool { return v == "xxx" })
	assertZeroTape(t, "Subset", gen.Subset([]int{1, 2, 3, 4}), func(v []int) bool { return v != nil && len(v) == 0 })
	assertZeroTape(t, "Subsequence", gen.Subsequence([]int{10, 20, 30, 40}, 2, 4), func(v []int) bool { return slices.Equal(v, []int{10, 20}) })
	assertZeroTape(t, "OneOfSlice", gen.OneOfSlice([]string{"a", "b"}, "c"), func(v string) bool { return v == "a" })
	assertZeroTape(t, "Index", gen.Index(5), func(v int) bool { return v == 0 })
	assertZeroTape(t, "ElementOf", gen.ElementOf([]string{"first", "second"}), func(v string) bool { return v == "first" })
	assertZeroTape(t, "Cases_uniform", gen.Cases(gen.Case("a", gen.Const(10)), gen.Case("b", gen.Const(20))), func(v int) bool { return v == 10 })
	assertZeroTape(t, "Cases_weighted", gen.Cases(gen.WeightedCase("a", 1, gen.Const(10)), gen.WeightedCase("b", 9, gen.Const(20))), func(v int) bool { return v == 10 })
	assertZeroTape(t, "Cases_zeroWeight", gen.Cases(gen.NamedGen[int]{Name: "default", Gen: gen.Const(7)}, gen.WeightedCase("heavy", 5, gen.Const(9))), func(v int) bool { return v == 7 })
}

func TestSourcePrimitives(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		if ht.Draw("never", gen.BoolP(0)) {
			ht.Fatal("BoolP(0) drew true")
		}
		if !ht.Draw("always", gen.BoolP(1)) {
			ht.Fatal("BoolP(1) drew false")
		}
		b := ht.Draw("p75", gen.BoolP(0.75))
		ht.Cover("boolp_true", 50, b)
		ht.Cover("boolp_false", 10, !b)

		if ht.Draw("c0", gen.Chance(0, 5)) {
			ht.Fatal("Chance(0, 5) drew true")
		}
		if !ht.Draw("c1", gen.Chance(5, 5)) {
			ht.Fatal("Chance(5, 5) drew false")
		}
		c := ht.Draw("c1_4", gen.Chance(1, 4))
		ht.Cover("chance_true", 10, c)
		ht.Cover("chance_false", 50, !c)

		wv := ht.Draw("wv", gen.Weighted(
			gen.WeightVal(1, "rare"),
			gen.WeightVal(9, "common"),
		))
		if wv != "rare" && wv != "common" {
			ht.Fatalf("unexpected WeightVal %q", wv)
		}
		ht.Cover("wv_common", 60, wv == "common")
		ht.Cover("wv_rare", 2, wv == "rare")

		we := ht.Draw("we", gen.WithEdges(gen.IntRange(0, 10000), 4242, 7777))
		if we < 0 || we > 10000 {
			ht.Fatalf("WithEdges out of bounds: %d", we)
		}
		ht.Cover("we_edge", 10, we == 4242 || we == 7777)

		// Empty edges returns original generator behavior.
		weEmpty := ht.Draw("we_empty", gen.WithEdges(gen.IntRange(5, 8)))
		if weEmpty < 5 || weEmpty > 8 {
			ht.Fatalf("WithEdges(no edges) out of bounds: %d", weEmpty)
		}

		ire := ht.Draw("ire", gen.IntRangeEdges(-100000, 100000, 12345, -54321))
		if ire < -100000 || ire > 100000 {
			ht.Fatalf("IntRangeEdges out of bounds: %d", ire)
		}
		ht.Cover("ire_custom_edge", 5, ire == 12345 || ire == -54321)
	}, homun.WithChecks(300), homun.WithSeed(42), homun.WithNoCache())
}

func TestExcludingAndDistinctness(t *testing.T) {
	type mySigned int16
	type myUnsigned uint16

	homun.Check(t, func(ht *homun.T) {
		nz := ht.Draw("nz", gen.NonZeroByte())
		if nz == 0 {
			ht.Fatal("NonZeroByte drew 0")
		}

		// Signed excluding zero and multiple values including out-of-range and duplicates.
		s := ht.Draw("s", gen.Excluding[mySigned](-20, 20, -100, 0, 1, -1, 5, 5, 100))
		if s < -20 || s > 20 || s == 0 || s == 1 || s == -1 || s == 5 {
			ht.Fatalf("Excluding[mySigned] invalid value: %d", s)
		}

		// Unsigned excluding endpoints and interior values.
		u := ht.Draw("u", gen.Excluding[myUnsigned](10, 30, 5, 10, 15, 16, 30, 99))
		if u < 11 || u > 29 || u == 15 || u == 16 {
			ht.Fatalf("Excluding[myUnsigned] invalid value: %d", u)
		}

		// Full int64 bounds excluding endpoints and zero.
		s64 := ht.Draw("s64", gen.Excluding[int64](math.MinInt64, math.MaxInt64, math.MinInt64, 0, math.MaxInt64))
		if s64 == math.MinInt64 || s64 == 0 || s64 == math.MaxInt64 {
			ht.Fatalf("Excluding[int64] hit excluded value: %d", s64)
		}

		// Full uint64 bounds excluding 0 and MaxUint64.
		u64 := ht.Draw("u64", gen.Excluding[uint64](0, math.MaxUint64, 0, math.MaxUint64))
		if u64 == 0 || u64 == math.MaxUint64 {
			ht.Fatalf("Excluding[uint64] hit excluded value: %d", u64)
		}

		// Single remaining value in range.
		only := ht.Draw("only", gen.Excluding(5, 7, 5, 7))
		if only != 6 {
			ht.Fatalf("expected only allowed value 6, got %d", only)
		}

		// Different avoids specified value.
		diff := ht.Draw("diff", gen.Different(gen.OneOf("a", "b", "c"), "a"))
		if diff == "a" {
			ht.Fatal("Different drew avoided value")
		}

		// DistinctIndexPair.
		dip := ht.Draw("dip", gen.DistinctIndexPair(4))
		if dip[0] < 0 || dip[0] >= 4 || dip[1] < 0 || dip[1] >= 4 || dip[0] == dip[1] {
			ht.Fatalf("invalid DistinctIndexPair: %v", dip)
		}

		// Pair & Map2.
		p := ht.Draw("pair", gen.Pair(gen.IntRange(1, 5), gen.StringAlphaNum(1, 3)))
		if p.First < 1 || p.First > 5 || len(p.Second) < 1 || len(p.Second) > 3 {
			ht.Fatalf("invalid Pair: %+v", p)
		}
		sum := ht.Draw("sum", gen.Map2(gen.IntRange(1, 5), gen.IntRange(10, 20), func(a, b int) int { return a + b }))
		if sum < 11 || sum > 25 {
			ht.Fatalf("invalid Map2 sum: %d", sum)
		}

		// DistinctPair with non-comparable struct.
		type rec struct {
			ID   int
			Tags []string
		}
		recGen := gen.Map2(gen.IntRange(1, 10), gen.SliceOf(gen.Const("t"), 0, 2), func(id int, tags []string) rec {
			return rec{ID: id, Tags: tags}
		})
		dp := ht.Draw("dp", gen.DistinctPair(recGen, func(a, b rec) bool { return a.ID == b.ID }))
		if dp.First.ID == dp.Second.ID {
			ht.Fatalf("DistinctPair produced equal IDs: %+v", dp)
		}
	}, homun.WithChecks(200), homun.WithSeed(17), homun.WithNoCache())

	// DistinctIndexPair(3) must reach all 6 ordered distinct pairs.
	seenPairs := make(map[[2]int]bool)
	homun.Check(t, func(ht *homun.T) {
		p := ht.Draw("p", gen.DistinctIndexPair(3))
		seenPairs[p] = true
	}, homun.WithChecks(200), homun.WithSeed(3), homun.WithNoCache(), homun.WithWorkers(1))
	if len(seenPairs) != 6 {
		t.Fatalf("DistinctIndexPair(3) reached %d/6 pairs: %v", len(seenPairs), seenPairs)
	}

	// Sample preserves named slice type and draws distinct elements without replacement.
	type mySlice []int
	src := mySlice{10, 20, 30, 40, 50}
	seenSamples := make(map[[3]int]bool)
	homun.Check(t, func(ht *homun.T) {
		got := ht.Draw("s", gen.Sample(src, 3))
		if len(got) != 3 {
			ht.Fatalf("Sample len=%d want 3", len(got))
		}
		uniq := make(map[int]bool, 3)
		for _, v := range got {
			if !slices.Contains(src, v) {
				ht.Fatalf("Sample produced unknown element %d", v)
			}
			if uniq[v] {
				ht.Fatalf("Sample produced duplicate element %d in %v", v, got)
			}
			uniq[v] = true
		}
		seenSamples[[3]int{got[0], got[1], got[2]}] = true
	}, homun.WithChecks(150), homun.WithSeed(9), homun.WithNoCache(), homun.WithWorkers(1))
	if len(seenSamples) < 15 {
		t.Fatalf("Sample produced low diversity: %d unique 3-samples", len(seenSamples))
	}

	// Exhaustive boundary & edge-case checks for Excluding on int8, int64, uint64.
	homun.Check(t, func(ht *homun.T) {
		v8 := ht.Draw("v8", gen.Excluding[int8](math.MinInt8, math.MaxInt8, 0, math.MinInt8, math.MaxInt8))
		if v8 == 0 || v8 == math.MinInt8 || v8 == math.MaxInt8 {
			ht.Fatalf("Excluding[int8] hit excluded value %d", v8)
		}
		vMinOnly := ht.Draw("vMinOnly", gen.Excluding[int64](math.MinInt64, math.MinInt64+1, math.MinInt64+1))
		if vMinOnly != math.MinInt64 {
			ht.Fatalf("expected MinInt64, got %d", vMinOnly)
		}
		vNoMin := ht.Draw("vNoMin", gen.Excluding[int64](math.MinInt64, math.MaxInt64, math.MinInt64))
		if vNoMin == math.MinInt64 {
			ht.Fatal("Excluding[int64] hit MinInt64")
		}
		uNoMax := ht.Draw("uNoMax", gen.Excluding[uint64](0, math.MaxUint64, math.MaxUint64))
		if uNoMax == math.MaxUint64 {
			ht.Fatal("Excluding[uint64] hit MaxUint64")
		}
	}, homun.WithChecks(100), homun.WithSeed(19), homun.WithNoCache())

	// DistinctPair cleanly discards when underlying generator is constant (no infinite loop/panic).
	discardRes := homun.Run("distinct_pair_discard", func(ht *homun.T) {
		_ = ht.Draw("dp", gen.DistinctPair(gen.Const(1), func(a, b int) bool { return a == b }))
	}, homun.WithChecks(5), homun.WithSeed(1), homun.WithNoCache())
	if discardRes.Discards == 0 {
		t.Fatalf("expected DistinctPair(Const(1)) to discard, got discards=%d", discardRes.Discards)
	}
}

func TestByteMutationAndFixedBytes(t *testing.T) {
	orig := []byte{0x12, 0x34, 0x56, 0x78}
	var sawBitFlip, sawByteXOR, sawTrunc bool

	homun.Check(t, func(ht *homun.T) {
		bn := ht.Draw("bn", gen.BytesN(12))
		if len(bn) != 12 {
			ht.Fatalf("BytesN(12) len=%d", len(bn))
		}
		b8 := ht.Draw("b8", gen.Bytes8())
		b16 := ht.Draw("b16", gen.Bytes16())
		b32 := ht.Draw("b32", gen.Bytes32())
		_, _, _ = b8, b16, b32

		fb := ht.Draw("fb", gen.FlipBit(orig))
		if len(fb) != len(orig) {
			ht.Fatalf("FlipBit changed length: %d != %d", len(fb), len(orig))
		}
		totalDiffBits := 0
		for i := range orig {
			totalDiffBits += bits.OnesCount8(fb[i] ^ orig[i])
		}
		if totalDiffBits != 1 {
			ht.Fatalf("FlipBit Hamming distance = %d, want 1 (orig=%x got=%x)", totalDiffBits, orig, fb)
		}

		tb := ht.Draw("tb", gen.TamperBytes(orig))
		if bytes.Equal(tb, orig) {
			ht.Fatalf("TamperBytes produced identical bytes: %x", tb)
		}
		if len(tb) < len(orig) {
			if !bytes.Equal(tb, orig[:len(tb)]) {
				ht.Fatalf("TamperBytes truncation modified prefix: %x vs %x", tb, orig)
			}
			sawTrunc = true
		} else if len(tb) == len(orig) {
			diffBytes := 0
			diffBits := 0
			for i := range orig {
				if tb[i] != orig[i] {
					diffBytes++
					diffBits += bits.OnesCount8(tb[i] ^ orig[i])
				}
			}
			if diffBytes != 1 {
				ht.Fatalf("TamperBytes modified %d bytes, want 1", diffBytes)
			}
			if diffBits == 1 {
				sawBitFlip = true
			} else {
				sawByteXOR = true
			}
		} else {
			ht.Fatalf("TamperBytes grew slice: len=%d > %d", len(tb), len(orig))
		}
	}, homun.WithChecks(200), homun.WithSeed(23), homun.WithNoCache(), homun.WithWorkers(1))

	if !sawBitFlip || !sawByteXOR || !sawTrunc {
		t.Fatalf("expected all TamperBytes modes, got bitFlip=%v byteXOR=%v trunc=%v", sawBitFlip, sawByteXOR, sawTrunc)
	}
}

func TestDurationStepAndTimeStep(t *testing.T) {
	kst := time.FixedZone("KST", 9*3600)
	loLocal := time.Date(2024, 6, 1, 9, 0, 0, 123, kst)
	hiLocal := time.Date(2024, 6, 2, 9, 0, 0, 123, kst)
	loUTC := loLocal.UTC()
	hiUTC := hiLocal.UTC()

	t1900 := time.Date(1900, 1, 1, 0, 0, 0, 0, time.UTC)
	t2400 := time.Date(2400, 1, 1, 0, 0, 0, 0, time.UTC)
	t1500 := time.Date(1500, 1, 1, 0, 0, 0, 0, time.UTC)
	t2500 := time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC)

	assertAligned := func(ht *homun.T, lo, hi, got time.Time, step time.Duration) {
		if got.Location() != time.UTC {
			ht.Fatalf("TimeStep not UTC: %v", got.Location())
		}
		if got.Before(lo) || got.After(hi) {
			ht.Fatalf("TimeStep %s outside [%s, %s]", got, lo, hi)
		}
		secDiff := new(big.Int).Sub(big.NewInt(got.Unix()), big.NewInt(lo.Unix()))
		diffNS := new(big.Int).Mul(secDiff, big.NewInt(int64(time.Second)))
		diffNS.Add(diffNS, big.NewInt(int64(got.Nanosecond()-lo.Nanosecond())))
		rem := new(big.Int).Rem(diffNS, big.NewInt(int64(step)))
		if rem.Sign() != 0 {
			ht.Fatalf("TimeStep %s not aligned to %s from %s (rem=%s)", got, step, lo, rem)
		}
	}

	homun.Check(t, func(ht *homun.T) {
		// Crossing zero: exact multiples of step.
		dCross := ht.Draw("dCross", gen.DurationStep(-10*time.Second, 15*time.Second, 3*time.Second))
		if dCross < -10*time.Second || dCross > 15*time.Second || dCross%(3*time.Second) != 0 {
			ht.Fatalf("DurationStep cross invalid: %s", dCross)
		}
		ht.Cover("dcross_neg", 15, dCross < 0)
		ht.Cover("dcross_pos", 15, dCross > 0)

		// Positive only.
		dPos := ht.Draw("dPos", gen.DurationStep(5*time.Second, 20*time.Second, 3*time.Second))
		if dPos < 5*time.Second || dPos > 20*time.Second || (dPos-5*time.Second)%(3*time.Second) != 0 {
			ht.Fatalf("DurationStep pos invalid: %s", dPos)
		}

		// Negative only.
		dNeg := ht.Draw("dNeg", gen.DurationStep(-10*time.Second, -2*time.Second, 3*time.Second))
		if dNeg < -10*time.Second || dNeg > -2*time.Second || (dNeg-(-10*time.Second))%(3*time.Second) != 0 {
			ht.Fatalf("DurationStep neg invalid: %s", dNeg)
		}

		// Full int64 Duration range with step=1 and step=2 and step=time.Second.
		dFull1 := ht.Draw("dFull1", gen.DurationStep(time.Duration(math.MinInt64), time.Duration(math.MaxInt64), 1))
		_ = dFull1
		dFull2 := ht.Draw("dFull2", gen.DurationStep(time.Duration(math.MinInt64), time.Duration(math.MaxInt64), 2))
		if dFull2%2 != 0 {
			ht.Fatalf("DurationStep full step=2 not even: %d", dFull2)
		}
		dFullSec := ht.Draw("dFullSec", gen.DurationStep(time.Duration(math.MinInt64), time.Duration(math.MaxInt64), time.Second))
		if dFullSec%time.Second != 0 {
			ht.Fatalf("DurationStep full step=1s not aligned: %s", dFullSec)
		}

		// TimeStep with non-UTC inputs.
		ts := ht.Draw("ts", gen.TimeStep(loLocal, hiLocal, 15*time.Minute))
		assertAligned(ht, loUTC, hiUTC, ts, 15*time.Minute)

		// 500-year span (fits in uint64 ns) with nanosecond and hour steps.
		ts500 := ht.Draw("ts500", gen.TimeStep(t1900, t2400, time.Hour))
		assertAligned(ht, t1900, t2400, ts500, time.Hour)
		ts500ns := ht.Draw("ts500ns", gen.TimeStep(t1900, t2400, time.Nanosecond))
		assertAligned(ht, t1900, t2400, ts500ns, time.Nanosecond)

		// 1000-year span (> MaxUint64 ns, exercises BigIntRange path).
		ts1000ns := ht.Draw("ts1000ns", gen.TimeStep(t1500, t2500, time.Nanosecond))
		assertAligned(ht, t1500, t2500, ts1000ns, time.Nanosecond)
		ht.Cover("ts1000_after2000", 15, ts1000ns.Year() >= 2000)

		// Nanosecond carry across second boundary.
		tCarryLo := time.Date(2025, 1, 1, 0, 0, 0, 700_000_000, time.UTC)
		tCarryHi := time.Date(2025, 1, 1, 0, 0, 3, 200_000_000, time.UTC)
		tsCarry := ht.Draw("tsCarry", gen.TimeStep(tCarryLo, tCarryHi, 500*time.Millisecond))
		assertAligned(ht, tCarryLo, tCarryHi, tsCarry, 500*time.Millisecond)

		// Negative-only DurationStep near MinInt64 without overflow.
		dNearMin := ht.Draw("dNearMin", gen.DurationStep(time.Duration(math.MinInt64), time.Duration(math.MinInt64)+10, 3))
		if dNearMin < time.Duration(math.MinInt64) || dNearMin > time.Duration(math.MinInt64)+10 {
			ht.Fatalf("dNearMin out of bounds: %d", dNearMin)
		}
		if (time.Duration(math.MinInt64)+9-dNearMin)%3 != 0 {
			ht.Fatalf("dNearMin %d not step-3 aligned to top %d", dNearMin, time.Duration(math.MinInt64)+9)
		}
	}, homun.WithChecks(200), homun.WithSeed(31), homun.WithNoCache())

	// Monotonic clock readings must be stripped consistently for both k==0 and k>0
	// (as well as single-point maxSteps==0 ranges) so == and reflect.DeepEqual hold.
	now := time.Now()
	res := homun.RunExhaust("timestep_monotonic_stripped", func(ht *homun.T) {
		v := ht.Draw("v", gen.TimeStep(now, now.Add(2*time.Second), time.Second))
		vConst := ht.Draw("vConst", gen.TimeStep(now, now, time.Second))
		for _, got := range []time.Time{v, vConst} {
			want := got.Round(0)
			if got != want || !reflect.DeepEqual(got, want) || strings.Contains(got.String(), "m=") {
				ht.Fatalf("TimeStep preserved monotonic clock: got=%q want=%q", got.String(), want.String())
			}
		}
	})
	if !res.Passed || !res.Exhausted || res.Cases != 3 {
		t.Fatalf("expected 3 exhausted TimeStep cases without monotonic clock, got %+v", res)
	}
}

func TestStringCollectionAndNamedCases(t *testing.T) {
	type myWords []string
	words := myWords{"alpha", "beta", "gamma", "delta"}

	homun.Check(t, func(ht *homun.T) {
		alphabet := "αβ🚀한"
		r := ht.Draw("r", gen.RuneOf(alphabet))
		if !slices.Contains([]rune(alphabet), r) {
			ht.Fatalf("RuneOf produced %q not in %q", r, alphabet)
		}

		s := ht.Draw("s", gen.StringFrom(alphabet, 2, 6))
		if !utf8.ValidString(s) {
			ht.Fatalf("invalid UTF-8: %q", s)
		}
		rc := utf8.RuneCountInString(s)
		if rc < 2 || rc > 6 {
			ht.Fatalf("StringFrom rune count %d out of [2, 6]", rc)
		}
		for _, ch := range s {
			if !slices.Contains([]rune(alphabet), ch) {
				ht.Fatalf("StringFrom rune %q not in %q", ch, alphabet)
			}
		}

		// Subset preserves relative order and named slice type.
		sub := ht.Draw("sub", gen.Subset(words))
		pos := 0
		for _, w := range sub {
			for pos < len(words) && words[pos] != w {
				pos++
			}
			if pos >= len(words) {
				ht.Fatalf("Subset %v did not preserve order of %v", sub, words)
			}
			pos++
		}
		ht.Cover("subset_empty", 2, len(sub) == 0)
		ht.Cover("subset_full", 2, len(sub) == len(words))

		// Subsequence preserves relative order, length in [minLen, maxLen].
		seq := ht.Draw("seq", gen.Subsequence(words, 1, 3))
		if len(seq) < 1 || len(seq) > 3 {
			ht.Fatalf("Subsequence len=%d out of [1, 3]", len(seq))
		}
		pos = 0
		for _, w := range seq {
			for pos < len(words) && words[pos] != w {
				pos++
			}
			if pos >= len(words) {
				ht.Fatalf("Subsequence %v did not preserve order of %v", seq, words)
			}
			pos++
		}

		// Full-length subsequence.
		fullSeq := ht.Draw("fullSeq", gen.Subsequence(words, len(words), len(words)))
		if !slices.Equal(fullSeq, words) {
			ht.Fatalf("full Subsequence = %v, want %v", fullSeq, words)
		}

		// OneOfSlice, Index, ElementOf.
		os := ht.Draw("os", gen.OneOfSlice([]int{1, 2}, 3, 4))
		if os < 1 || os > 4 {
			ht.Fatalf("OneOfSlice out of set: %d", os)
		}
		idx := ht.Draw("idx", gen.Index(len(words)))
		if idx < 0 || idx >= len(words) {
			ht.Fatalf("Index out of range: %d", idx)
		}
		el := ht.Draw("el", gen.ElementOf(words))
		if !slices.Contains(words, el) {
			ht.Fatalf("ElementOf produced %q", el)
		}

		// Cases: uniform and weighted (including Weight==0 treated as 1).
		cu := ht.Draw("cu", gen.Cases(
			gen.Case("one", gen.Const(1)),
			gen.NamedGen[int]{Name: "two", Gen: gen.Const(2)},
		))
		if cu != 1 && cu != 2 {
			ht.Fatalf("uniform Cases produced %d", cu)
		}
		cw := ht.Draw("cw", gen.Cases(
			gen.Case("rare", gen.Const("rare")),
			gen.WeightedCase("common", 9, gen.Const("common")),
		))
		if cw != "rare" && cw != "common" {
			ht.Fatalf("weighted Cases produced %q", cw)
		}
		ht.Cover("cases_common", 60, cw == "common")
		ht.Cover("cases_rare", 2, cw == "rare")
	}, homun.WithChecks(200), homun.WithSeed(55), homun.WithNoCache())
}

func TestErgonomicsShrinkingDirections(t *testing.T) {
	// 1. BoolP / Chance shrink toward false.
	t.Run("BoolP_Chance_to_false", func(t *testing.T) {
		var b1, b2 bool
		res := homun.Run("shrink_boolp", func(ht *homun.T) {
			b1 = ht.Draw("b1", gen.BoolP(0.99))
			b2 = ht.Draw("b2", gen.Chance(99, 100))
			ht.Fatal("always fail")
		}, homun.WithChecks(16), homun.WithSeed(1), homun.WithNoCache())
		if res.Passed {
			t.Fatal("expected failure")
		}
		if b1 || b2 {
			t.Fatalf("expected BoolP & Chance to shrink to false, got b1=%v b2=%v", b1, b2)
		}
	})

	// 2. TamperBytes shrinks to 1-bit flip at byte 0 bit 0 on unconditional fail,
	//    and to byte 2 bit 0 when failure requires byte 2 changed.
	t.Run("TamperBytes_minimal", func(t *testing.T) {
		orig := []byte{0x10, 0x20, 0x30, 0x40}
		var got []byte
		res := homun.Run("shrink_tamper_min", func(ht *homun.T) {
			got = ht.Draw("tb", gen.TamperBytes(orig))
			ht.Fatal("always fail")
		}, homun.WithChecks(16), homun.WithSeed(2), homun.WithNoCache())
		if res.Passed {
			t.Fatal("expected failure")
		}
		if !bytes.Equal(got, []byte{0x11, 0x20, 0x30, 0x40}) {
			t.Fatalf("expected TamperBytes to shrink to byte0 bit0 flip [11 20 30 40], got %x", got)
		}

		var gotByte2 []byte
		res2 := homun.Run("shrink_tamper_byte2", func(ht *homun.T) {
			tb := ht.Draw("tb", gen.TamperBytes(orig))
			if len(tb) == len(orig) && tb[2] != orig[2] {
				gotByte2 = tb
				ht.Fatal("byte 2 tampered")
			}
		}, homun.WithChecks(200), homun.WithSeed(3), homun.WithNoCache())
		if res2.Passed {
			t.Fatal("expected failure")
		}
		if !bytes.Equal(gotByte2, []byte{0x10, 0x20, 0x31, 0x40}) {
			t.Fatalf("expected TamperBytes byte2 failure to shrink to [10 20 31 40], got %x", gotByte2)
		}
	})

	// 3. Subset shrinks toward empty slice (and minimal subset meeting predicate).
	t.Run("Subset_to_minimal", func(t *testing.T) {
		base := []int{1, 2, 3, 4, 5, 6}
		var got []int
		res := homun.Run("shrink_subset_empty", func(ht *homun.T) {
			got = ht.Draw("s", gen.Subset(base))
			ht.Fatal("always fail")
		}, homun.WithChecks(16), homun.WithSeed(4), homun.WithNoCache())
		if res.Passed || len(got) != 0 {
			t.Fatalf("expected Subset to shrink to empty, passed=%v got=%v", res.Passed, got)
		}

		var gotTwo []int
		res2 := homun.Run("shrink_subset_len2", func(ht *homun.T) {
			s := ht.Draw("s", gen.Subset(base))
			if len(s) >= 2 {
				gotTwo = s
				ht.Fatal("len >= 2")
			}
		}, homun.WithChecks(50), homun.WithSeed(5), homun.WithNoCache())
		if res2.Passed || len(gotTwo) != 2 {
			t.Fatalf("expected Subset len>=2 to shrink to len 2, passed=%v got=%v", res2.Passed, gotTwo)
		}
	})

	// 4. Excluding shrinks monotonically toward 0 (signed) and lo (unsigned).
	t.Run("Excluding_toward_zero", func(t *testing.T) {
		var gotPos int
		res := homun.Run("shrink_excl_ge10", func(ht *homun.T) {
			v := ht.Draw("v", gen.Excluding(-100, 100, 0, 5, 10))
			if v >= 10 {
				gotPos = v
				ht.Fatal("v >= 10")
			}
		}, homun.WithChecks(200), homun.WithSeed(6), homun.WithNoCache())
		if res.Passed || gotPos != 11 {
			t.Fatalf("expected Excluding(-100,100,0,5,10) with v>=10 to shrink to 11, passed=%v got=%d", res.Passed, gotPos)
		}

		var gotNeg int
		resNeg := homun.Run("shrink_excl_le_neg5", func(ht *homun.T) {
			v := ht.Draw("v", gen.Excluding(-100, 100, 0, -5))
			if v <= -5 {
				gotNeg = v
				ht.Fatal("v <= -5")
			}
		}, homun.WithChecks(200), homun.WithSeed(7), homun.WithNoCache())
		if resNeg.Passed || gotNeg != -6 {
			t.Fatalf("expected Excluding(-100,100,0,-5) with v<=-5 to shrink to -6, passed=%v got=%d", resNeg.Passed, gotNeg)
		}

		var gotUnsigned uint64
		resU := homun.Run("shrink_excl_u", func(ht *homun.T) {
			v := ht.Draw("v", gen.Excluding[uint64](0, 1000, 0, 1, 2, 10))
			if v >= 10 {
				gotUnsigned = v
				ht.Fatal("v >= 10")
			}
		}, homun.WithChecks(200), homun.WithSeed(8), homun.WithNoCache())
		if resU.Passed || gotUnsigned != 11 {
			t.Fatalf("expected unsigned Excluding with v>=10 to shrink to 11, passed=%v got=%d", resU.Passed, gotUnsigned)
		}
	})
}

func TestErgonomicsNonAliasing(t *testing.T) {
	// Mutating caller slices after generator construction must not affect draws,
	// and mutating returned slices must not affect subsequent draws.
	bInput := []byte{0xAA, 0xBB, 0xCC}
	fbGen := gen.FlipBit(bInput)
	tbGen := gen.TamperBytes(bInput)
	bInput[0], bInput[1], bInput[2] = 0x00, 0x00, 0x00

	intInput := []int{10, 20, 30, 40}
	sampGen := gen.Sample(intInput, 2)
	subGen := gen.Subset(intInput)
	seqGen := gen.Subsequence(intInput, 2, 3)
	oosGen := gen.OneOfSlice(intInput, 50)
	elGen := gen.ElementOf(intInput)
	edgeSlice := []int{77, 88}
	weGen := gen.WithEdges(gen.Const(1), edgeSlice...)
	casesSlice := []gen.NamedGen[int]{gen.Case("a", gen.Const(100)), gen.Case("b", gen.Const(200))}
	casesGen := gen.Cases(casesSlice...)

	// Clobber all caller-owned input slices.
	for i := range intInput {
		intInput[i] = -999
	}
	edgeSlice[0], edgeSlice[1] = -888, -777
	casesSlice[0] = gen.Case("clobbered", gen.Const(-1))
	casesSlice[1] = gen.Case("clobbered", gen.Const(-2))

	expectedBytes := []byte{0xAA, 0xBB, 0xCC}
	homun.Check(t, func(ht *homun.T) {
		fb := ht.Draw("fb", fbGen)
		diffBits := 0
		for i := range expectedBytes {
			diffBits += bits.OnesCount8(fb[i] ^ expectedBytes[i])
		}
		if diffBits != 1 {
			ht.Fatalf("FlipBit observed mutated input: %x", fb)
		}
		fb[0] ^= 0xFF // mutate returned slice

		tb := ht.Draw("tb", tbGen)
		if bytes.Equal(tb, expectedBytes) {
			ht.Fatal("TamperBytes matched original")
		}
		if len(tb) > 0 {
			tb[0] ^= 0xFF // mutate returned slice
		}

		samp := ht.Draw("samp", sampGen)
		for _, v := range samp {
			if v != 10 && v != 20 && v != 30 && v != 40 {
				ht.Fatalf("Sample observed mutated input: %v", samp)
			}
		}
		samp[0] = -1

		sub := ht.Draw("sub", subGen)
		for _, v := range sub {
			if v != 10 && v != 20 && v != 30 && v != 40 {
				ht.Fatalf("Subset observed mutated input: %v", sub)
			}
		}
		if len(sub) > 0 {
			sub[0] = -1
		}

		seq := ht.Draw("seq", seqGen)
		for _, v := range seq {
			if v != 10 && v != 20 && v != 30 && v != 40 {
				ht.Fatalf("Subsequence observed mutated input: %v", seq)
			}
		}
		seq[0] = -1

		oos := ht.Draw("oos", oosGen)
		if oos != 10 && oos != 20 && oos != 30 && oos != 40 && oos != 50 {
			ht.Fatalf("OneOfSlice observed mutated input: %d", oos)
		}

		el := ht.Draw("el", elGen)
		if el != 10 && el != 20 && el != 30 && el != 40 {
			ht.Fatalf("ElementOf observed mutated input: %d", el)
		}

		we := ht.Draw("we", weGen)
		if we != 1 && we != 77 && we != 88 {
			ht.Fatalf("WithEdges observed mutated input: %d", we)
		}

		cv := ht.Draw("cv", casesGen)
		if cv != 100 && cv != 200 {
			ht.Fatalf("Cases observed mutated input: %d", cv)
		}
	}, homun.WithChecks(100), homun.WithSeed(13), homun.WithNoCache())
}

func TestErgonomicsInvalidArgPanics(t *testing.T) {
	mustPanic := func(name string, fn func()) {
		t.Helper()
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatalf("%s: expected panic, did not panic", name)
				}
			}()
			fn()
		})
	}

	var zeroInt homun.Gen[int]
	t1 := time.Date(2025, 1, 2, 0, 0, 0, 0, time.UTC)
	t0 := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)

	mustPanic("BoolP_NaN", func() { gen.BoolP(math.NaN()) })
	mustPanic("BoolP_neg", func() { gen.BoolP(-0.1) })
	mustPanic("BoolP_gt1", func() { gen.BoolP(1.1) })
	mustPanic("BoolP_inf", func() { gen.BoolP(math.Inf(1)) })
	mustPanic("Chance_denom0", func() { gen.Chance(0, 0) })
	mustPanic("Chance_denomNeg", func() { gen.Chance(1, -2) })
	mustPanic("Chance_numNeg", func() { gen.Chance(-1, 2) })
	mustPanic("Chance_numGtDenom", func() { gen.Chance(3, 2) })
	mustPanic("WeightVal_zero", func() { gen.WeightVal(0, "a") })
	mustPanic("WeightVal_neg", func() { gen.WeightVal(-1, "a") })
	mustPanic("WithEdges_zeroGen", func() { gen.WithEdges(zeroInt, 1) })
	mustPanic("IntRangeEdges_inverted", func() { gen.IntRangeEdges(10, 5) })
	mustPanic("IntRangeEdges_edgeLo", func() { gen.IntRangeEdges(5, 10, 4) })
	mustPanic("IntRangeEdges_edgeHi", func() { gen.IntRangeEdges(5, 10, 11) })
	mustPanic("Excluding_inverted_signed", func() { gen.Excluding(10, 5) })
	mustPanic("Excluding_inverted_unsigned", func() { gen.Excluding[uint](10, 5) })
	mustPanic("Excluding_empty_signed", func() { gen.Excluding(5, 7, 5, 6, 7) })
	mustPanic("Excluding_empty_unsigned", func() { gen.Excluding[uint](0, 1, 0, 1) })
	mustPanic("Excluding_single_excluded", func() { gen.Excluding(0, 0, 0) })
	mustPanic("Different_zeroGen", func() { gen.Different(zeroInt, 0) })
	mustPanic("DistinctIndexPair_1", func() { gen.DistinctIndexPair(1) })
	mustPanic("DistinctIndexPair_0", func() { gen.DistinctIndexPair(0) })
	mustPanic("DistinctIndexPair_neg", func() { gen.DistinctIndexPair(-3) })
	mustPanic("Pair_zeroA", func() { gen.Pair(zeroInt, gen.Const(1)) })
	mustPanic("Pair_zeroB", func() { gen.Pair(gen.Const(1), zeroInt) })
	mustPanic("Map2_zeroA", func() { gen.Map2(zeroInt, gen.Const(1), func(a, b int) int { return a + b }) })
	mustPanic("Map2_zeroB", func() { gen.Map2(gen.Const(1), zeroInt, func(a, b int) int { return a + b }) })
	mustPanic("Map2_nilFn", func() { gen.Map2[int, int, int](gen.Const(1), gen.Const(2), nil) })
	mustPanic("DistinctPair_zeroGen", func() { gen.DistinctPair(zeroInt, func(a, b int) bool { return a == b }) })
	mustPanic("DistinctPair_nilEq", func() { gen.DistinctPair(gen.Const(1), nil) })
	mustPanic("Sample_negK", func() { gen.Sample([]int{1, 2}, -1) })
	mustPanic("Sample_kGtLen", func() { gen.Sample([]int{1, 2}, 3) })
	mustPanic("BytesN_neg", func() { gen.BytesN(-1) })
	mustPanic("FlipBit_nil", func() { gen.FlipBit(nil) })
	mustPanic("FlipBit_empty", func() { gen.FlipBit([]byte{}) })
	mustPanic("TamperBytes_nil", func() { gen.TamperBytes(nil) })
	mustPanic("TamperBytes_empty", func() { gen.TamperBytes([]byte{}) })
	mustPanic("DurationStep_step0", func() { gen.DurationStep(0, time.Second, 0) })
	mustPanic("DurationStep_stepNeg", func() { gen.DurationStep(0, time.Second, -time.Second) })
	mustPanic("DurationStep_inverted", func() { gen.DurationStep(time.Second, 0, time.Millisecond) })
	mustPanic("TimeStep_step0", func() { gen.TimeStep(t0, t1, 0) })
	mustPanic("TimeStep_stepNeg", func() { gen.TimeStep(t0, t1, -time.Second) })
	mustPanic("TimeStep_inverted", func() { gen.TimeStep(t1, t0, time.Second) })
	mustPanic("RuneOf_empty", func() { gen.RuneOf("") })
	mustPanic("StringFrom_empty", func() { gen.StringFrom("", 0, 5) })
	mustPanic("StringFrom_negMin", func() { gen.StringFrom("ab", -1, 5) })
	mustPanic("StringFrom_inverted", func() { gen.StringFrom("ab", 5, 2) })
	mustPanic("Subsequence_negMin", func() { gen.Subsequence([]int{1, 2}, -1, 1) })
	mustPanic("Subsequence_inverted", func() { gen.Subsequence([]int{1, 2}, 2, 1) })
	mustPanic("Subsequence_gtLen", func() { gen.Subsequence([]int{1, 2}, 0, 3) })
	mustPanic("OneOfSlice_empty", func() { gen.OneOfSlice[int](nil) })
	mustPanic("Index_zero", func() { gen.Index(0) })
	mustPanic("Index_neg", func() { gen.Index(-4) })
	mustPanic("ElementOf_nil", func() { gen.ElementOf([]int(nil)) })
	mustPanic("ElementOf_empty", func() { gen.ElementOf([]int{}) })
	mustPanic("Case_zeroGen", func() { gen.Case("bad", zeroInt) })
	mustPanic("WeightedCase_zeroWeight", func() { gen.WeightedCase("bad", 0, gen.Const(1)) })
	mustPanic("WeightedCase_negWeight", func() { gen.WeightedCase("bad", -1, gen.Const(1)) })
	mustPanic("WeightedCase_zeroGen", func() { gen.WeightedCase("bad", 1, zeroInt) })
	mustPanic("Cases_empty", func() { gen.Cases[int]() })
	mustPanic("Cases_zeroGen", func() { gen.Cases(gen.NamedGen[int]{Name: "bad"}) })
	mustPanic("Cases_negWeight", func() { gen.Cases(gen.NamedGen[int]{Name: "bad", Weight: -1, Gen: gen.Const(1)}) })
}

func TestErgonomicsStrictReplayRoundtrip(t *testing.T) {
	type snapshot struct {
		b1    bool
		b2    bool
		wv    int
		we    int
		ire   int
		nz    byte
		exS   int
		exU   uint64
		diff  int
		dip   [2]int
		pair  gen.Tuple2[int, string]
		m2    int
		dp    gen.Tuple2[int, int]
		samp  []int
		bn    []byte
		b8    [8]byte
		b16   [16]byte
		b32   [32]byte
		fb    []byte
		tb    []byte
		dur   time.Duration
		ts    time.Time
		rn    rune
		sf    string
		sub   []int
		seq   []int
		oos   string
		idx   int
		el    string
		caseV int
	}

	t0 := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	t1 := time.Date(2600, 1, 1, 0, 0, 0, 0, time.UTC)
	seedBytes := []byte{1, 2, 3, 4}
	nums := []int{10, 20, 30, 40}
	strs := []string{"x", "y", "z"}

	var (
		shouldFail = true
		recorded   snapshot
		replayed   snapshot
	)

	prop := func(ht *homun.T) {
		snap := snapshot{
			b1:    ht.Draw("b1", gen.BoolP(0.6)),
			b2:    ht.Draw("b2", gen.Chance(2, 5)),
			wv:    ht.Draw("wv", gen.Weighted(gen.WeightVal(1, 1), gen.WeightVal(3, 2))),
			we:    ht.Draw("we", gen.WithEdges(gen.IntRange(0, 100), 42, 99)),
			ire:   ht.Draw("ire", gen.IntRangeEdges(-50, 50, 17)),
			nz:    ht.Draw("nz", gen.NonZeroByte()),
			exS:   ht.Draw("exS", gen.Excluding(-20, 20, 0, 1)),
			exU:   ht.Draw("exU", gen.Excluding[uint64](0, 100, 0, 50)),
			diff:  ht.Draw("diff", gen.Different(gen.IntRange(0, 5), 0)),
			dip:   ht.Draw("dip", gen.DistinctIndexPair(5)),
			pair:  ht.Draw("pair", gen.Pair(gen.IntRange(0, 10), gen.StringFrom("abc", 1, 3))),
			m2:    ht.Draw("m2", gen.Map2(gen.IntRange(1, 5), gen.IntRange(1, 5), func(a, b int) int { return a * b })),
			dp:    ht.Draw("dp", gen.DistinctPair(gen.IntRange(1, 10), func(a, b int) bool { return a == b })),
			samp:  ht.Draw("samp", gen.Sample(nums, 2)),
			bn:    ht.Draw("bn", gen.BytesN(3)),
			b8:    ht.Draw("b8", gen.Bytes8()),
			b16:   ht.Draw("b16", gen.Bytes16()),
			b32:   ht.Draw("b32", gen.Bytes32()),
			fb:    ht.Draw("fb", gen.FlipBit(seedBytes)),
			tb:    ht.Draw("tb", gen.TamperBytes(seedBytes)),
			dur:   ht.Draw("dur", gen.DurationStep(-time.Minute, time.Minute, 5*time.Second)),
			ts:    ht.Draw("ts", gen.TimeStep(t0, t1, time.Nanosecond)),
			rn:    ht.Draw("rn", gen.RuneOf("abcdef")),
			sf:    ht.Draw("sf", gen.StringFrom("0123", 1, 4)),
			sub:   ht.Draw("sub", gen.Subset(nums)),
			seq:   ht.Draw("seq", gen.Subsequence(nums, 1, 3)),
			oos:   ht.Draw("oos", gen.OneOfSlice(strs, "w")),
			idx:   ht.Draw("idx", gen.Index(len(strs))),
			el:    ht.Draw("el", gen.ElementOf(strs)),
			caseV: ht.Draw("caseV", gen.Cases(gen.Case("a", gen.IntRange(0, 10)), gen.WeightedCase("b", 3, gen.IntRange(10, 20)))),
		}
		if shouldFail {
			if snap.b1 && snap.caseV >= 5 {
				recorded = snap
				ht.Fatal("trigger replay capture")
			}
			return
		}
		replayed = snap
	}

	res := homun.Run(t.Name(), prop, homun.WithChecks(200), homun.WithSeed(99), homun.WithNoCache(), homun.WithMaxShrinks(200))
	if res.Passed {
		t.Fatal("expected failure to capture replay token")
	}

	// Flip shouldFail to false so strict Replay passes only if PropHash, choice count,
	// and SchemaHash all match exactly, and yields the exact same values.
	shouldFail = false
	homun.Replay(t, res.Replay, prop)

	if recorded.b1 != replayed.b1 ||
		recorded.b2 != replayed.b2 ||
		recorded.wv != replayed.wv ||
		recorded.we != replayed.we ||
		recorded.ire != replayed.ire ||
		recorded.nz != replayed.nz ||
		recorded.exS != replayed.exS ||
		recorded.exU != replayed.exU ||
		recorded.diff != replayed.diff ||
		recorded.dip != replayed.dip ||
		recorded.pair != replayed.pair ||
		recorded.m2 != replayed.m2 ||
		recorded.dp != replayed.dp ||
		!slices.Equal(recorded.samp, replayed.samp) ||
		!bytes.Equal(recorded.bn, replayed.bn) ||
		recorded.b8 != replayed.b8 ||
		recorded.b16 != replayed.b16 ||
		recorded.b32 != replayed.b32 ||
		!bytes.Equal(recorded.fb, replayed.fb) ||
		!bytes.Equal(recorded.tb, replayed.tb) ||
		recorded.dur != replayed.dur ||
		!recorded.ts.Equal(replayed.ts) ||
		recorded.rn != replayed.rn ||
		recorded.sf != replayed.sf ||
		!slices.Equal(recorded.sub, replayed.sub) ||
		!slices.Equal(recorded.seq, replayed.seq) ||
		recorded.oos != replayed.oos ||
		recorded.idx != replayed.idx ||
		recorded.el != replayed.el ||
		recorded.caseV != replayed.caseV {
		t.Fatalf("strict Replay mismatch:\nrecorded: %+v\nreplayed: %+v", recorded, replayed)
	}
}

func TestExcludingBijectionAndShrinkOrderPBT(t *testing.T) {
	absU64 := func(v int64) uint64 {
		if v >= 0 {
			return uint64(v)
		}
		return uint64(0) - uint64(v)
	}

	t.Run("signed_small_ranges_bijection_and_order", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			lo := ht.Draw("lo", gen.IntRange[int64](-25, 25))
			hi := ht.Draw("hi", gen.IntRange[int64](lo, lo+25))
			ex := ht.Draw("excluded", gen.SliceOf(gen.IntRange[int64](lo-5, hi+5), 0, 12))

			exSet := make(map[int64]bool, len(ex))
			for _, e := range ex {
				exSet[e] = true
			}
			var want []int64
			for v := lo; v <= hi; v++ {
				if !exSet[v] {
					want = append(want, v)
				}
			}
			ht.Assume(len(want) > 0)

			slices.SortFunc(want, func(a, b int64) int {
				da, db := absU64(a), absU64(b)
				if da != db {
					if da < db {
						return -1
					}
					return 1
				}
				// On equal distance (+d vs -d), positive comes first (false < true).
				if a == b {
					return 0
				}
				if a > b {
					return -1
				}
				return 1
			})

			g := gen.Excluding(lo, hi, ex...)
			var got []int64
			exRes := homun.RunExhaust("excluding_signed_bijection", func(et *homun.T) {
				got = append(got, et.Draw("v", g))
			}, homun.WithChecks(64))
			if !exRes.Passed || !exRes.Exhausted {
				ht.Fatalf("RunExhaust failed: %+v", exRes)
			}
			if !slices.Equal(got, want) {
				ht.Fatalf("Excluding[%d..%d] (ex=%v) emitted %v, want exact shrink order %v", lo, hi, ex, got, want)
			}
		}, homun.WithChecks(100), homun.WithSeed(42), homun.WithNoCache())
	})

	t.Run("unsigned_small_ranges_bijection_and_order", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			lo := ht.Draw("lo", gen.UintRange[uint64](0, 50))
			hi := ht.Draw("hi", gen.UintRange[uint64](lo, lo+25))
			ex := ht.Draw("excluded", gen.SliceOf(gen.UintRange[uint64](0, hi+5), 0, 12))

			exSet := make(map[uint64]bool, len(ex))
			for _, e := range ex {
				exSet[e] = true
			}
			var want []uint64
			for v := lo; v <= hi; v++ {
				if !exSet[v] {
					want = append(want, v)
				}
			}
			ht.Assume(len(want) > 0)

			g := gen.Excluding(lo, hi, ex...)
			var got []uint64
			exRes := homun.RunExhaust("excluding_unsigned_bijection", func(et *homun.T) {
				got = append(got, et.Draw("v", g))
			}, homun.WithChecks(64))
			if !exRes.Passed || !exRes.Exhausted {
				ht.Fatalf("RunExhaust failed: %+v", exRes)
			}
			if !slices.Equal(got, want) {
				ht.Fatalf("Excluding[%d..%d] (ex=%v) emitted %v, want ascending %v", lo, hi, ex, got, want)
			}
		}, homun.WithChecks(100), homun.WithSeed(43), homun.WithNoCache())
	})

	t.Run("64bit_boundary_windows", func(t *testing.T) {
		// Near MinInt64: closest to 0 is the largest (least negative) value first.
		minWin := gen.Excluding[int64](math.MinInt64, math.MinInt64+5, math.MinInt64+2, math.MinInt64+5)
		var gotMin []int64
		resMin := homun.RunExhaust("excl_min_int64_win", func(et *homun.T) {
			gotMin = append(gotMin, et.Draw("v", minWin))
		})
		wantMin := []int64{math.MinInt64 + 4, math.MinInt64 + 3, math.MinInt64 + 1, math.MinInt64}
		if !resMin.Passed || !resMin.Exhausted || !slices.Equal(gotMin, wantMin) {
			t.Fatalf("MinInt64 window: res=%+v got=%v want=%v", resMin, gotMin, wantMin)
		}

		// Near MaxInt64: ascending from smallest positive value upward.
		maxWin := gen.Excluding[int64](math.MaxInt64-5, math.MaxInt64, math.MaxInt64-5, math.MaxInt64-2)
		var gotMax []int64
		resMax := homun.RunExhaust("excl_max_int64_win", func(et *homun.T) {
			gotMax = append(gotMax, et.Draw("v", maxWin))
		})
		wantMax := []int64{math.MaxInt64 - 4, math.MaxInt64 - 3, math.MaxInt64 - 1, math.MaxInt64}
		if !resMax.Passed || !resMax.Exhausted || !slices.Equal(gotMax, wantMax) {
			t.Fatalf("MaxInt64 window: res=%+v got=%v want=%v", resMax, gotMax, wantMax)
		}

		// Near MaxUint64: ascending without uint64 wraparound.
		maxUWin := gen.Excluding[uint64](math.MaxUint64-5, math.MaxUint64, math.MaxUint64-3, math.MaxUint64)
		var gotMaxU []uint64
		resMaxU := homun.RunExhaust("excl_max_uint64_win", func(et *homun.T) {
			gotMaxU = append(gotMaxU, et.Draw("v", maxUWin))
		})
		wantMaxU := []uint64{math.MaxUint64 - 5, math.MaxUint64 - 4, math.MaxUint64 - 2, math.MaxUint64 - 1}
		if !resMaxU.Passed || !resMaxU.Exhausted || !slices.Equal(gotMaxU, wantMaxU) {
			t.Fatalf("MaxUint64 window: res=%+v got=%v want=%v", resMaxU, gotMaxU, wantMaxU)
		}
	})
}

func TestTimeStepPre1970SubSecondAndBigIntShrinking(t *testing.T) {
	// 1. Pre-1970 sub-second crossing Unix epoch (negative Unix seconds + positive Nanosecond offset).
	lo := time.Date(1969, 12, 31, 23, 59, 58, 700_000_000, time.UTC)
	hi := time.Date(1970, 1, 1, 0, 0, 1, 500_000_000, time.UTC)
	step := 400 * time.Millisecond

	var visited []time.Time
	exRes := homun.RunExhaust("timestep_pre1970_cross_epoch", func(et *homun.T) {
		visited = append(visited, et.Draw("ts", gen.TimeStep(lo, hi, step)))
	})
	if !exRes.Passed || !exRes.Exhausted {
		t.Fatalf("RunExhaust pre-1970 failed: %+v", exRes)
	}
	want := []time.Time{
		time.Date(1969, 12, 31, 23, 59, 58, 700_000_000, time.UTC),
		time.Date(1969, 12, 31, 23, 59, 59, 100_000_000, time.UTC),
		time.Date(1969, 12, 31, 23, 59, 59, 500_000_000, time.UTC),
		time.Date(1969, 12, 31, 23, 59, 59, 900_000_000, time.UTC),
		time.Date(1970, 1, 1, 0, 0, 0, 300_000_000, time.UTC),
		time.Date(1970, 1, 1, 0, 0, 0, 700_000_000, time.UTC),
		time.Date(1970, 1, 1, 0, 0, 1, 100_000_000, time.UTC),
		time.Date(1970, 1, 1, 0, 0, 1, 500_000_000, time.UTC),
	}
	if !slices.EqualFunc(visited, want, func(a, b time.Time) bool {
		return a.Equal(b) && a.Location() == time.UTC
	}) {
		t.Fatalf("pre-1970 TimeStep mismatch:\ngot:  %v\nwant: %v", visited, want)
	}

	// 2. Shrinking on >292-year big.Int TimeStep path: shrinks toward earliest failing timestamp.
	t1500 := time.Date(1500, 1, 1, 0, 0, 0, 0, time.UTC)
	t2500 := time.Date(2500, 1, 1, 0, 0, 0, 0, time.UTC)
	// t1500 + 2^64 ns (~584.55 years after 1500): exact 9-byte boundary [1,0,0,0,0,0,0,0,0]
	// in the multi-limb big.Int path.
	pow2_64 := new(big.Int).Lsh(big.NewInt(1), 64)
	secBig, remNS := new(big.Int).QuoRem(pow2_64, big.NewInt(int64(time.Second)), new(big.Int))
	threshold := time.Unix(t1500.Unix()+secBig.Int64(), remNS.Int64()).UTC()

	var shrunkUncond time.Time
	resUncond := homun.Run("timestep_bigint_shrink_min", func(ht *homun.T) {
		shrunkUncond = ht.Draw("ts", gen.TimeStep(t1500, t2500, time.Nanosecond))
		ht.Fatal("always fail")
	}, homun.WithChecks(16), homun.WithSeed(1), homun.WithNoCache())
	if resUncond.Passed || !shrunkUncond.Equal(t1500) {
		t.Fatalf("expected big.Int TimeStep unconditional fail to shrink to %s, got %s (passed=%v)", t1500, shrunkUncond, resUncond.Passed)
	}

	var shrunkThresh time.Time
	resThresh := homun.Run("timestep_bigint_shrink_thresh", func(ht *homun.T) {
		ts := ht.Draw("ts", gen.TimeStep(t1500, t2500, time.Nanosecond))
		// Exclude the exact upper boundary t2500 so BigIntRange's 2-choice boundary pick
		// does not shortlex-dominate interior multi-byte values.
		if !ts.Before(threshold) && ts.Before(t2500) {
			shrunkThresh = ts
			ht.Fatalf("ts %s in [%s, %s)", ts, threshold, t2500)
		}
	}, homun.WithChecks(200), homun.WithSeed(7), homun.WithNoCache(), homun.WithMaxShrinks(400))
	if resThresh.Passed {
		t.Fatal("expected failure for [threshold, 2500)")
	}
	if !shrunkThresh.Equal(threshold) {
		t.Fatalf("expected big.Int TimeStep in [%s, 2500) to shrink to %s, got %s", threshold, threshold, shrunkThresh)
	}
}

func TestDurationStepShrinkingDirections(t *testing.T) {
	t.Run("crossing_zero_shrinks_to_zero_and_nearest_step", func(t *testing.T) {
		var shrunkZero time.Duration
		res := homun.Run("dur_cross_zero", func(ht *homun.T) {
			shrunkZero = ht.Draw("d", gen.DurationStep(-30*time.Second, 30*time.Second, 5*time.Second))
			ht.Fatal("always fail")
		}, homun.WithChecks(16), homun.WithSeed(1), homun.WithNoCache())
		if res.Passed || shrunkZero != 0 {
			t.Fatalf("expected crossing-0 DurationStep to shrink to 0, got %s (passed=%v)", shrunkZero, res.Passed)
		}

		var shrunkNonZero time.Duration
		resNZ := homun.Run("dur_cross_nonzero", func(ht *homun.T) {
			d := ht.Draw("d", gen.DurationStep(-30*time.Second, 30*time.Second, 5*time.Second))
			if d != 0 {
				shrunkNonZero = d
				ht.Fatalf("d=%s != 0", d)
			}
		}, homun.WithChecks(100), homun.WithSeed(2), homun.WithNoCache())
		if resNZ.Passed || shrunkNonZero != 5*time.Second {
			t.Fatalf("expected crossing-0 DurationStep != 0 to shrink to +5s, got %s (passed=%v)", shrunkNonZero, resNZ.Passed)
		}
	})

	t.Run("positive_only_shrinks_to_minDur", func(t *testing.T) {
		var shrunk time.Duration
		res := homun.Run("dur_pos_min", func(ht *homun.T) {
			shrunk = ht.Draw("d", gen.DurationStep(7*time.Second, 50*time.Second, 4*time.Second))
			ht.Fatal("always fail")
		}, homun.WithChecks(16), homun.WithSeed(3), homun.WithNoCache())
		if res.Passed || shrunk != 7*time.Second {
			t.Fatalf("expected positive DurationStep to shrink to minDur 7s, got %s (passed=%v)", shrunk, res.Passed)
		}

		var shrunkGt time.Duration
		resGt := homun.Run("dur_pos_gt15", func(ht *homun.T) {
			d := ht.Draw("d", gen.DurationStep(7*time.Second, 50*time.Second, 4*time.Second))
			if d > 15*time.Second {
				shrunkGt = d
				ht.Fatalf("d=%s > 15s", d)
			}
		}, homun.WithChecks(100), homun.WithSeed(4), homun.WithNoCache())
		// Aligned values: 7s, 11s, 15s, 19s, ...
		if resGt.Passed || shrunkGt != 19*time.Second {
			t.Fatalf("expected positive DurationStep >15s to shrink to 19s, got %s (passed=%v)", shrunkGt, resGt.Passed)
		}
	})

	t.Run("negative_only_shrinks_to_closest_aligned_to_zero", func(t *testing.T) {
		// [-20s, -2s] step 3s: anchored at -20s -> -20, -17, -14, -11, -8, -5, -2 -> top = -2s.
		var shrunk time.Duration
		res := homun.Run("dur_neg_closest", func(ht *homun.T) {
			shrunk = ht.Draw("d", gen.DurationStep(-20*time.Second, -3*time.Second, 3*time.Second))
			ht.Fatal("always fail")
		}, homun.WithChecks(16), homun.WithSeed(5), homun.WithNoCache())
		// -20 + 5*3 = -5s (closest aligned to 0 within [-20s, -3s]).
		if res.Passed || shrunk != -5*time.Second {
			t.Fatalf("expected negative DurationStep to shrink to -5s, got %s (passed=%v)", shrunk, res.Passed)
		}

		var shrunkLt time.Duration
		resLt := homun.Run("dur_neg_lt10", func(ht *homun.T) {
			d := ht.Draw("d", gen.DurationStep(-20*time.Second, -3*time.Second, 3*time.Second))
			if d < -10*time.Second {
				shrunkLt = d
				ht.Fatalf("d=%s < -10s", d)
			}
		}, homun.WithChecks(100), homun.WithSeed(6), homun.WithNoCache())
		if resLt.Passed || shrunkLt != -11*time.Second {
			t.Fatalf("expected negative DurationStep <-10s to shrink to -11s, got %s (passed=%v)", shrunkLt, resLt.Passed)
		}
	})
}

func TestSubsequenceEmptyInputAndShrinking(t *testing.T) {
	t.Run("empty_input_slice", func(t *testing.T) {
		var seen [][]int
		res := homun.RunExhaust("subseq_empty", func(et *homun.T) {
			seen = append(seen, et.Draw("s", gen.Subsequence([]int{}, 0, 0)))
		})
		if !res.Passed || !res.Exhausted || res.Cases != 1 || len(seen) != 1 || seen[0] == nil || len(seen[0]) != 0 {
			t.Fatalf("unexpected empty Subsequence result: res=%+v seen=%#v", res, seen)
		}
	})

	t.Run("shrinks_to_min_length_and_earliest_indices", func(t *testing.T) {
		base := []int{10, 20, 30, 40, 50}

		// Unconditional fail shrinks to xs[:minLen].
		var shrunkMin []int
		resMin := homun.Run("subseq_shrink_minlen", func(ht *homun.T) {
			shrunkMin = ht.Draw("s", gen.Subsequence(base, 2, 5))
			ht.Fatal("always fail")
		}, homun.WithChecks(20), homun.WithSeed(1), homun.WithNoCache())
		if resMin.Passed || !slices.Equal(shrunkMin, []int{10, 20}) {
			t.Fatalf("expected Subsequence(2,5) to shrink to [10 20], got %v (passed=%v)", shrunkMin, resMin.Passed)
		}

		// Conditional fail requiring len >= 2 (with maxLen < len(base) so k==n zero-draw shortcut
		// does not apply) shrinks to [10, 20] (min length + earliest indices).
		var shrunkLen2 []int
		resLen2 := homun.Run("subseq_shrink_len2", func(ht *homun.T) {
			s := ht.Draw("s", gen.Subsequence(base, 0, 4))
			if len(s) >= 2 {
				shrunkLen2 = s
				ht.Fatalf("len=%d >= 2 for %v", len(s), s)
			}
		}, homun.WithChecks(100), homun.WithSeed(9), homun.WithNoCache())
		if resLen2.Passed || !slices.Equal(shrunkLen2, []int{10, 20}) {
			t.Fatalf("expected Subsequence len>=2 to shrink to [10 20], got %v (passed=%v)", shrunkLen2, resLen2.Passed)
		}

		// Conditional fail requiring element 10 shrinks to single-element [10].
		var shrunkElem10 []int
		resElem10 := homun.Run("subseq_shrink_contains10", func(ht *homun.T) {
			s := ht.Draw("s", gen.Subsequence(base, 0, 4))
			if slices.Contains(s, 10) {
				shrunkElem10 = s
				ht.Fatalf("contains 10: %v", s)
			}
		}, homun.WithChecks(100), homun.WithSeed(11), homun.WithNoCache())
		if resElem10.Passed || !slices.Equal(shrunkElem10, []int{10}) {
			t.Fatalf("expected Subsequence containing 10 to shrink to [10], got %v (passed=%v)", shrunkElem10, resElem10.Passed)
		}

		// Conditional fail requiring len>=2 and element 40 shrinks to [10, 40].
		var shrunkElem40 []int
		resElem40 := homun.Run("subseq_shrink_len2_contains40", func(ht *homun.T) {
			s := ht.Draw("s", gen.Subsequence(base, 0, 4))
			if len(s) >= 2 && slices.Contains(s, 40) {
				shrunkElem40 = s
				ht.Fatalf("len>=2 contains 40: %v", s)
			}
		}, homun.WithChecks(100), homun.WithSeed(11), homun.WithNoCache())
		if resElem40.Passed || !slices.Equal(shrunkElem40, []int{10, 40}) {
			t.Fatalf("expected Subsequence len>=2 containing 40 to shrink to [10 40], got %v (passed=%v)", shrunkElem40, resElem40.Passed)
		}
	})
}
