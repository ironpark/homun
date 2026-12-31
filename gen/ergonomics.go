package gen

import (
	"fmt"
	"math"
	"math/big"
	"math/bits"
	"slices"
	"sort"
	"time"

	"github.com/ironpark/homun"
)

// Integer constrains all signed and unsigned integer types.
type Integer interface {
	Signed | Unsigned
}

// Tuple2 holds an ordered pair of values.
type Tuple2[A, B any] struct {
	First  A
	Second B
}

// NamedGen pairs a descriptive case name and optional weight with a generator for Cases.
// A zero Weight is treated as 1.
type NamedGen[T any] struct {
	Name   string
	Weight int
	Gen    homun.Gen[T]
}

// BoolP generates booleans with probability trueProb of drawing true in Check mode.
// Rank 0 is false, so an all-zero tape produces false and shrinking always prefers false.
// Panics if trueProb is NaN or outside [0, 1].
func BoolP(trueProb float64) homun.Gen[bool] {
	if math.IsNaN(trueProb) || trueProb < 0 || trueProb > 1 {
		panic(fmt.Sprintf("gen.BoolP: trueProb (%g) must be in [0, 1]", trueProb))
	}
	return homun.Custom(func(s *homun.Source) bool {
		return s.DrawBool(trueProb)
	})
}

// Chance generates booleans with probability num/denom of drawing true in Check mode.
// Rank 0 is false, so an all-zero tape produces false and shrinking always prefers false.
// Panics if denom <= 0 or num is outside [0, denom].
func Chance(num, denom int) homun.Gen[bool] {
	if denom <= 0 || num < 0 || num > denom {
		panic(fmt.Sprintf("gen.Chance: invalid fraction %d/%d", num, denom))
	}
	return BoolP(float64(num) / float64(denom))
}

// WeightVal constructs a WeightedGen entry that always produces v.
func WeightVal[T any](w int, v T) WeightedGen[T] {
	return Weight(w, Const(v))
}

// WithEdges wraps g so Check mode picks one of edges with 25% probability and draws from g
// otherwise. Choice 0 selects g, so an all-zero tape delegates directly to g and shrinking
// prefers g (or earlier edges when an edge is required).
// If no edges are provided, g is returned unchanged.
func WithEdges[T any](g homun.Gen[T], edges ...T) homun.Gen[T] {
	requireNonZeroGen("gen.WithEdges", g)
	if len(edges) == 0 {
		return g
	}
	copied := slices.Clone(edges)
	maxIdx := uint64(len(copied) - 1)
	return homun.Custom(func(s *homun.Source) T {
		if !s.DrawBool(0.25) {
			return s.Draw(g)
		}
		return copied[s.DrawUint64(maxIdx)]
	})
}

// IntRangeEdges generates signed integers in the closed interval [minVal, maxVal] using the
// same shrink ordering as IntRange while adding explicit Check-mode edge bias (25%) for
// standard domain boundaries plus the caller-provided edges.
// Panics if minVal > maxVal or if any edge lies outside [minVal, maxVal].
func IntRangeEdges[N Signed](minVal, maxVal N, edges ...N) homun.Gen[N] {
	lo := int64(minVal)
	hi := int64(maxVal)
	if lo > hi {
		panic(fmt.Sprintf("gen.IntRangeEdges: min (%d) > max (%d)", lo, hi))
	}
	span := uint64(hi) - uint64(lo)
	edgeRanks := signedEdgeRanks(lo, hi)
	for _, e := range edges {
		v := int64(e)
		if v < lo || v > hi {
			panic(fmt.Sprintf("gen.IntRangeEdges: edge (%d) outside [%d, %d]", v, lo, hi))
		}
		edgeRanks = append(edgeRanks, encodeSignedRank(lo, hi, v))
	}
	slices.Sort(edgeRanks)
	edgeRanks = slices.Compact(edgeRanks)

	return homun.Custom(func(s *homun.Source) N {
		rank := s.DrawBiasedEdges(span, 0.25, edgeRanks)
		return N(decodeSignedRank(lo, hi, rank))
	})
}

// NonZeroByte generates non-zero bytes in [1, 255], shrinking toward 1.
func NonZeroByte() homun.Gen[byte] {
	return UintRange[byte](1, math.MaxUint8)
}

type uintInterval struct {
	lo     uint64
	hi     uint64
	cumEnd uint64
}

type intInterval struct {
	lo int64
	hi int64
}

type signedBand struct {
	dLo    uint64
	dHi    uint64
	mode   uint8 // 1 = +d only, 2 = -d only, 3 = both (+d then -d)
	cumEnd uint64
}

// Excluding generates integer values in [lo, hi] while excluding all values in excluded
// without rejection sampling.
//
// For signed integer types, allowed values are ordered by ascending distance from 0
// (+d before -d on ties) so an all-zero tape yields the allowed value closest to 0 and
// shrinking moves monotonically toward 0. For unsigned integer types, allowed values are
// ordered linearly from the smallest allowed value upward.
//
// Panics if lo > hi or if all values in [lo, hi] are excluded.
func Excluding[N Integer](lo, hi N, excluded ...N) homun.Gen[N] {
	if lo > hi {
		panic(fmt.Sprintf("gen.Excluding: min (%v) > max (%v)", lo, hi))
	}
	var zero N
	if ^zero < zero {
		return excludingSigned(lo, hi, excluded)
	}
	return excludingUnsigned(lo, hi, excluded)
}

func excludingUnsigned[N Integer](lo, hi N, excluded []N) homun.Gen[N] {
	uLo := uint64(lo)
	uHi := uint64(hi)

	ex := make([]uint64, 0, len(excluded))
	for _, e := range excluded {
		v := uint64(e)
		if v >= uLo && v <= uHi {
			ex = append(ex, v)
		}
	}
	slices.Sort(ex)
	ex = slices.Compact(ex)

	if len(ex) == 0 {
		span := uHi - uLo
		return homun.Custom(func(s *homun.Source) N {
			return N(uLo + s.DrawBiasedUint64(span, 0.15))
		})
	}

	intervals := make([]uintInterval, 0, len(ex)+1)
	cur := uLo
	done := false
	for _, e := range ex {
		if cur < e {
			intervals = append(intervals, uintInterval{lo: cur, hi: e - 1})
		}
		if e == uHi {
			done = true
			break
		}
		cur = e + 1
	}
	if !done && cur <= uHi {
		intervals = append(intervals, uintInterval{lo: cur, hi: uHi})
	}
	if len(intervals) == 0 {
		panic(fmt.Sprintf("gen.Excluding: no allowed values remain in [%d, %d]", uLo, uHi))
	}

	// At least one value was excluded from [0, MaxUint64], so total <= MaxUint64.
	var total uint64
	for i := range intervals {
		total += intervals[i].hi - intervals[i].lo + 1
		intervals[i].cumEnd = total
	}
	maxRank := total - 1

	return homun.Custom(func(s *homun.Source) N {
		rank := s.DrawBiasedUint64(maxRank, 0.15)
		idx := sort.Search(len(intervals), func(k int) bool {
			return rank < intervals[k].cumEnd
		})
		var prev uint64
		if idx > 0 {
			prev = intervals[idx-1].cumEnd
		}
		return N(intervals[idx].lo + (rank - prev))
	})
}

func excludingSigned[N Integer](lo, hi N, excluded []N) homun.Gen[N] {
	sLo := int64(lo)
	sHi := int64(hi)

	ex := make([]int64, 0, len(excluded))
	for _, e := range excluded {
		v := int64(e)
		if v >= sLo && v <= sHi {
			ex = append(ex, v)
		}
	}
	slices.Sort(ex)
	ex = slices.Compact(ex)

	if len(ex) == 0 {
		span := uint64(sHi) - uint64(sLo)
		edges := signedEdgeRanks(sLo, sHi)
		return homun.Custom(func(s *homun.Source) N {
			rank := s.DrawBiasedEdges(span, 0.15, edges)
			return N(decodeSignedRank(sLo, sHi, rank))
		})
	}

	intervals := make([]intInterval, 0, len(ex)+1)
	cur := sLo
	done := false
	for _, e := range ex {
		if cur < e {
			intervals = append(intervals, intInterval{lo: cur, hi: e - 1})
		}
		if e == sHi {
			done = true
			break
		}
		cur = e + 1
	}
	if !done && cur <= sHi {
		intervals = append(intervals, intInterval{lo: cur, hi: sHi})
	}
	if len(intervals) == 0 {
		panic(fmt.Sprintf("gen.Excluding: no allowed values remain in [%d, %d]", sLo, sHi))
	}

	// Partition allowed intervals into non-negative distances [0, MaxInt64] and
	// negative distances [1, 1<<63], each sorted by ascending distance from 0.
	var posDist []uintInterval
	var negRaw []intInterval
	for _, iv := range intervals {
		switch {
		case iv.lo >= 0:
			posDist = append(posDist, uintInterval{lo: uint64(iv.lo), hi: uint64(iv.hi)})
		case iv.hi < 0:
			negRaw = append(negRaw, iv)
		default:
			negRaw = append(negRaw, intInterval{lo: iv.lo, hi: -1})
			posDist = append(posDist, uintInterval{lo: 0, hi: uint64(iv.hi)})
		}
	}
	negDist := make([]uintInterval, len(negRaw))
	for i := range negRaw {
		iv := negRaw[len(negRaw)-1-i]
		negDist[i] = uintInterval{
			lo: uint64(0) - uint64(iv.hi),
			hi: uint64(0) - uint64(iv.lo),
		}
	}

	// Sweep posDist and negDist into disjoint distance bands ordered strictly by |v|.
	bands := make([]signedBand, 0, len(posDist)+len(negDist))
	i, j := 0, 0
	var pCur, nCur uint64
	if len(posDist) > 0 {
		pCur = posDist[0].lo
	}
	if len(negDist) > 0 {
		nCur = negDist[0].lo
	}
	for i < len(posDist) || j < len(negDist) {
		switch {
		case j >= len(negDist):
			bands = append(bands, signedBand{dLo: pCur, dHi: posDist[i].hi, mode: 1})
			i++
			if i < len(posDist) {
				pCur = posDist[i].lo
			}
		case i >= len(posDist):
			bands = append(bands, signedBand{dLo: nCur, dHi: negDist[j].hi, mode: 2})
			j++
			if j < len(negDist) {
				nCur = negDist[j].lo
			}
		case pCur < nCur:
			end := min(posDist[i].hi, nCur-1)
			bands = append(bands, signedBand{dLo: pCur, dHi: end, mode: 1})
			if end == posDist[i].hi {
				i++
				if i < len(posDist) {
					pCur = posDist[i].lo
				}
			} else {
				pCur = end + 1
			}
		case nCur < pCur:
			end := min(negDist[j].hi, pCur-1)
			bands = append(bands, signedBand{dLo: nCur, dHi: end, mode: 2})
			if end == negDist[j].hi {
				j++
				if j < len(negDist) {
					nCur = negDist[j].lo
				}
			} else {
				nCur = end + 1
			}
		default:
			end := min(posDist[i].hi, negDist[j].hi)
			bands = append(bands, signedBand{dLo: pCur, dHi: end, mode: 3})
			if end == posDist[i].hi {
				i++
				if i < len(posDist) {
					pCur = posDist[i].lo
				}
			} else {
				pCur = end + 1
			}
			if end == negDist[j].hi {
				j++
				if j < len(negDist) {
					nCur = negDist[j].lo
				}
			} else {
				nCur = end + 1
			}
		}
	}

	// At least one value was excluded from [MinInt64, MaxInt64], so total <= MaxUint64.
	var total uint64
	var (
		hasMaxPos  bool
		maxPosRank uint64
		hasMinNeg  bool
		minNegRank uint64
	)
	for idx := range bands {
		count := bands[idx].dHi - bands[idx].dLo + 1
		if bands[idx].mode == 3 {
			count *= 2
		}
		total += count
		bands[idx].cumEnd = total
		switch bands[idx].mode {
		case 1:
			hasMaxPos = true
			maxPosRank = total - 1
		case 2:
			hasMinNeg = true
			minNegRank = total - 1
		case 3:
			hasMaxPos = true
			maxPosRank = total - 2
			hasMinNeg = true
			minNegRank = total - 1
		}
	}
	maxRank := total - 1
	edgeRanks := make([]uint64, 0, 5)
	edgeRanks = append(edgeRanks, 0, maxRank)
	if maxRank >= 1 {
		edgeRanks = append(edgeRanks, 1)
	}
	if hasMaxPos {
		edgeRanks = append(edgeRanks, maxPosRank)
	}
	if hasMinNeg {
		edgeRanks = append(edgeRanks, minNegRank)
	}
	slices.Sort(edgeRanks)
	edgeRanks = slices.Compact(edgeRanks)

	return homun.Custom(func(s *homun.Source) N {
		rank := s.DrawBiasedEdges(maxRank, 0.15, edgeRanks)
		idx := sort.Search(len(bands), func(k int) bool {
			return rank < bands[k].cumEnd
		})
		var prev uint64
		if idx > 0 {
			prev = bands[idx-1].cumEnd
		}
		off := rank - prev
		b := bands[idx]
		switch b.mode {
		case 1:
			return N(int64(b.dLo + off))
		case 2:
			return N(int64(uint64(0) - (b.dLo + off)))
		default:
			d := b.dLo + off/2
			if off%2 == 0 {
				return N(int64(d))
			}
			return N(int64(uint64(0) - d))
		}
	})
}

// Different generates values from g that are not equal to avoid using Filter.
// Note: because Different uses rejection filtering, callers working with integers or bytes
// who require guaranteed all-zero tape termination should prefer Excluding or NonZeroByte.
func Different[T comparable](g homun.Gen[T], avoid T) homun.Gen[T] {
	requireNonZeroGen("gen.Different", g)
	return g.Filter(func(v T) bool { return v != avoid })
}

// DistinctIndexPair generates uniformly distributed ordered pairs of distinct indices
// [i, j] with 0 <= i, j < n and i != j without rejection sampling.
// An all-zero tape produces [0, 1]. Panics if n < 2.
func DistinctIndexPair(n int) homun.Gen[[2]int] {
	if n < 2 {
		panic(fmt.Sprintf("gen.DistinctIndexPair: n (%d) must be >= 2", n))
	}
	maxI := uint64(n - 1)
	maxJ := uint64(n - 2)
	return homun.Custom(func(s *homun.Source) [2]int {
		i := int(s.DrawUint64(maxI))
		j := int(s.DrawUint64(maxJ))
		if j >= i {
			j++
		}
		return [2]int{i, j}
	})
}

// Pair combines two independent generators into a Tuple2[A, B].
func Pair[A, B any](a homun.Gen[A], b homun.Gen[B]) homun.Gen[Tuple2[A, B]] {
	requireNonZeroGen("gen.Pair", a)
	requireNonZeroGen("gen.Pair", b)
	return homun.Custom(func(s *homun.Source) Tuple2[A, B] {
		return Tuple2[A, B]{
			First:  s.Draw(a),
			Second: s.Draw(b),
		}
	})
}

// Map2 draws independently from a and b and combines them using fn.
func Map2[A, B, R any](a homun.Gen[A], b homun.Gen[B], fn func(A, B) R) homun.Gen[R] {
	requireNonZeroGen("gen.Map2", a)
	requireNonZeroGen("gen.Map2", b)
	if fn == nil {
		panic("gen.Map2: fn must not be nil")
	}
	return homun.Custom(func(s *homun.Source) R {
		return fn(s.Draw(a), s.Draw(b))
	})
}

// DistinctPair generates a pair of values from g such that eq(a, b) is false,
// retrying the second draw up to maxUniqueRetries times before discarding.
//
// Caveat: because DistinctPair uses rejection sampling on the second draw, an all-zero tape
// draws the same minimal value twice and discards (unlike constructive generators). For
// integer ranges or finite domains where rejection-free generation and all-zero-tape
// termination are desired, prefer Excluding (with FlatMap) or DistinctIndexPair / Sample.
func DistinctPair[T any](g homun.Gen[T], eq func(a, b T) bool) homun.Gen[Tuple2[T, T]] {
	requireNonZeroGen("gen.DistinctPair", g)
	if eq == nil {
		panic("gen.DistinctPair: eq must not be nil")
	}
	return homun.Custom(func(s *homun.Source) Tuple2[T, T] {
		a := s.Draw(g)
		for range maxUniqueRetries {
			b := s.Draw(g)
			if !eq(a, b) {
				return Tuple2[T, T]{First: a, Second: b}
			}
		}
		s.Assume(false)
		return Tuple2[T, T]{}
	})
}

// Sample draws k elements without replacement from xs using partial Fisher-Yates on a
// defensive copy. An all-zero tape returns a fresh copy of xs[:k], and no rejection is used.
// Panics if k < 0 or k > len(xs).
func Sample[S ~[]E, E any](xs S, k int) homun.Gen[S] {
	if k < 0 || k > len(xs) {
		panic(fmt.Sprintf("gen.Sample: k (%d) out of range [0, %d]", k, len(xs)))
	}
	base := slices.Clone(xs)
	n := len(base)
	return homun.Custom(func(s *homun.Source) S {
		if k == 0 {
			return make(S, 0)
		}
		pool := slices.Clone(base)
		for i := range k {
			j := i + int(s.DrawUint64(uint64(n-1-i)))
			if j != i {
				pool[i], pool[j] = pool[j], pool[i]
			}
		}
		out := make(S, k)
		copy(out, pool[:k])
		return out
	})
}

// BytesN generates byte slices of exact length n. Panics if n < 0.
func BytesN(n int) homun.Gen[[]byte] {
	if n < 0 {
		panic(fmt.Sprintf("gen.BytesN: length (%d) must be >= 0", n))
	}
	return Bytes(n, n)
}

// Bytes8 generates fixed-length 8-byte arrays, shrinking each byte toward 0.
func Bytes8() homun.Gen[[8]byte] {
	return homun.Custom(func(s *homun.Source) [8]byte {
		var b [8]byte
		for i := range b {
			b[i] = byte(s.DrawUint64(255))
		}
		return b
	})
}

// Bytes16 generates fixed-length 16-byte arrays, shrinking each byte toward 0.
func Bytes16() homun.Gen[[16]byte] {
	return homun.Custom(func(s *homun.Source) [16]byte {
		var b [16]byte
		for i := range b {
			b[i] = byte(s.DrawUint64(255))
		}
		return b
	})
}

// Bytes32 generates fixed-length 32-byte arrays, shrinking each byte toward 0.
func Bytes32() homun.Gen[[32]byte] {
	return homun.Custom(func(s *homun.Source) [32]byte {
		var b [32]byte
		for i := range b {
			b[i] = byte(s.DrawUint64(255))
		}
		return b
	})
}

// FlipBit returns a fresh copy of b with exactly one bit flipped.
// An all-zero tape flips bit 0 of byte 0. Panics if len(b) == 0.
func FlipBit(b []byte) homun.Gen[[]byte] {
	if len(b) == 0 {
		panic("gen.FlipBit: input slice must not be empty")
	}
	base := slices.Clone(b)
	maxIdx := uint64(len(base) - 1)
	return homun.Custom(func(s *homun.Source) []byte {
		idx := int(s.DrawUint64(maxIdx))
		bit := uint(s.DrawUint64(7))
		out := slices.Clone(base)
		out[idx] ^= 1 << bit
		return out
	})
}

// TamperBytes returns a fresh byte slice strictly different from b by applying one of three
// tamper modes:
//   - mode 0: single-bit flip (minimal all-zero tape tamper: byte 0, bit 0)
//   - mode 1: non-zero byte XOR mask in [1, 255]
//   - mode 2: truncation to a strict prefix of length in [0, len(b)-1]
//
// Panics if len(b) == 0.
func TamperBytes(b []byte) homun.Gen[[]byte] {
	if len(b) == 0 {
		panic("gen.TamperBytes: input slice must not be empty")
	}
	base := slices.Clone(b)
	maxIdx := uint64(len(base) - 1)
	return homun.Custom(func(s *homun.Source) []byte {
		switch s.DrawUint64(2) {
		case 0:
			idx := int(s.DrawUint64(maxIdx))
			bit := uint(s.DrawUint64(7))
			out := slices.Clone(base)
			out[idx] ^= 1 << bit
			return out
		case 1:
			idx := int(s.DrawUint64(maxIdx))
			mask := byte(s.DrawUint64(254) + 1)
			out := slices.Clone(base)
			out[idx] ^= mask
			return out
		default:
			newLen := int(s.DrawUint64(maxIdx))
			out := make([]byte, newLen)
			copy(out, base[:newLen])
			return out
		}
	})
}

// DurationStep generates time.Duration values within [minDur, maxDur] aligned to step.
// When 0 is in [minDur, maxDur], generated values are exact multiples of step aligned to 0
// (rank 0 = 0). Otherwise values are anchored at minDur (when minDur > 0, rank 0 = minDur)
// or at the largest minDur + k*step <= maxDur (when maxDur < 0, rank 0 = closest to 0).
// Panics if step <= 0 or minDur > maxDur.
func DurationStep(minDur, maxDur, step time.Duration) homun.Gen[time.Duration] {
	if step <= 0 {
		panic(fmt.Sprintf("gen.DurationStep: step (%s) must be > 0", step))
	}
	if minDur > maxDur {
		panic(fmt.Sprintf("gen.DurationStep: min (%s) > max (%s)", minDur, maxDur))
	}
	uStep := uint64(step)
	if minDur <= 0 && maxDur >= 0 {
		negSteps := (uint64(0) - uint64(minDur)) / uStep
		posSteps := uint64(maxDur) / uStep
		loStep := int64(uint64(0) - negSteps)
		hiStep := int64(posSteps)
		stepGen := IntRange(loStep, hiStep)
		return homun.Custom(func(s *homun.Source) time.Duration {
			k := s.Draw(stepGen)
			return time.Duration(k) * step
		})
	}
	steps := (uint64(maxDur) - uint64(minDur)) / uStep
	stepGen := UintRange[uint64](0, steps)
	if minDur > 0 {
		return homun.Custom(func(s *homun.Source) time.Duration {
			k := s.Draw(stepGen)
			return minDur + time.Duration(k*uStep)
		})
	}
	top := minDur + time.Duration(steps*uStep)
	return homun.Custom(func(s *homun.Source) time.Duration {
		k := s.Draw(stepGen)
		return top - time.Duration(k*uStep)
	})
}

// TimeStep generates UTC time.Time values in [minTime, maxTime] aligned to step increments
// from minTime.UTC().Round(0), using arbitrary-precision nanosecond arithmetic so spans
// exceeding 292 years never overflow. Monotonic clock readings are stripped so generated
// values compare consistently under == and reflect.DeepEqual. An all-zero tape produces
// minTime.UTC().Round(0).
// Panics if step <= 0 or minTime.After(maxTime).
func TimeStep(minTime, maxTime time.Time, step time.Duration) homun.Gen[time.Time] {
	if step <= 0 {
		panic(fmt.Sprintf("gen.TimeStep: step (%s) must be > 0", step))
	}
	lo := minTime.UTC().Round(0)
	hi := maxTime.UTC().Round(0)
	if lo.After(hi) {
		panic(fmt.Sprintf("gen.TimeStep: min (%s) > max (%s)", lo, hi))
	}

	const nsPerSec = int64(time.Second)
	bigNSPerSec := big.NewInt(nsPerSec)
	bigStep := big.NewInt(int64(step))

	loSec := lo.Unix()
	loNS := int64(lo.Nanosecond())
	hiSec := hi.Unix()
	hiNS := int64(hi.Nanosecond())

	secDiff := new(big.Int).Sub(big.NewInt(hiSec), big.NewInt(loSec))
	totalNS := new(big.Int).Mul(secDiff, bigNSPerSec)
	totalNS.Add(totalNS, big.NewInt(hiNS-loNS))

	maxSteps := new(big.Int).Quo(totalNS, bigStep)
	if maxSteps.Sign() == 0 {
		return Const(lo)
	}

	loSecBig := big.NewInt(loSec)
	addSteps := func(k *big.Int) time.Time {
		if k.Sign() == 0 {
			return lo
		}
		deltaNS := new(big.Int).Mul(k, bigStep)
		deltaSec, remNS := new(big.Int).QuoRem(deltaNS, bigNSPerSec, new(big.Int))
		ns := loNS + remNS.Int64()
		secBig := new(big.Int).Add(loSecBig, deltaSec)
		if ns >= nsPerSec {
			ns -= nsPerSec
			secBig.Add(secBig, bigOne)
		}
		return time.Unix(secBig.Int64(), ns).UTC()
	}

	if maxSteps.IsUint64() {
		stepGen := UintRange[uint64](0, maxSteps.Uint64())
		stepU := uint64(step)
		return homun.Custom(func(s *homun.Source) time.Time {
			k := s.Draw(stepGen)
			if k == 0 {
				return lo
			}
			hi, rem := bits.Mul64(k, stepU)
			if hi < uint64(nsPerSec) {
				deltaSec, remNS := bits.Div64(hi, rem, uint64(nsPerSec))
				if deltaSec <= uint64(math.MaxInt64) && loSec <= math.MaxInt64-int64(deltaSec) {
					sec := loSec + int64(deltaSec)
					ns := loNS + int64(remNS)
					if ns >= nsPerSec {
						if sec == math.MaxInt64 {
							return addSteps(new(big.Int).SetUint64(k))
						}
						ns -= nsPerSec
						sec++
					}
					return time.Unix(sec, ns).UTC()
				}
			}
			return addSteps(new(big.Int).SetUint64(k))
		})
	}

	stepGen := BigIntRange(big.NewInt(0), maxSteps)
	return homun.Custom(func(s *homun.Source) time.Time {
		return addSteps(s.Draw(stepGen))
	})
}

// RuneOf generates valid Unicode runes drawn uniformly from alphabet.
// The first valid rune in alphabet has rank 0. Panics if alphabet contains no valid runes.
func RuneOf(alphabet string) homun.Gen[rune] {
	return RuneFrom([]rune(alphabet))
}

// StringFrom generates strings of rune length [minRunes, maxRunes] composed of runes from alphabet.
// Panics if alphabet contains no valid runes or if [minRunes, maxRunes] is invalid.
func StringFrom(alphabet string, minRunes, maxRunes int) homun.Gen[string] {
	return StringOf(RuneOf(alphabet), minRunes, maxRunes)
}

// Subset generates an order-preserving subset of xs by independently including each element
// with 50% probability in Check mode. An all-zero tape produces an empty slice and shrinking
// removes elements toward empty.
func Subset[S ~[]E, E any](xs S) homun.Gen[S] {
	base := slices.Clone(xs)
	preCap := min(len(base), maxPreallocCap)
	return homun.Custom(func(s *homun.Source) S {
		out := make(S, 0, preCap)
		for _, v := range base {
			if s.DrawBool(0.5) {
				out = append(out, v)
			}
		}
		return out
	})
}

// Subsequence generates an order-preserving subsequence of xs with length in [minLen, maxLen].
// An all-zero tape returns a fresh copy of xs[:minLen], and no rejection is used.
// Panics if minLen < 0, maxLen < minLen, or maxLen > len(xs).
func Subsequence[S ~[]E, E any](xs S, minLen, maxLen int) homun.Gen[S] {
	if minLen < 0 || maxLen < minLen || maxLen > len(xs) {
		panic(fmt.Sprintf("gen.Subsequence: invalid length range [%d, %d] for len %d", minLen, maxLen, len(xs)))
	}
	base := slices.Clone(xs)
	n := len(base)
	lenGen := IntRange(minLen, maxLen)
	return homun.Custom(func(s *homun.Source) S {
		k := s.Draw(lenGen)
		if k == 0 {
			return make(S, 0)
		}
		if k == n {
			return slices.Clone(base)
		}
		idxs := make([]int, n)
		for i := range n {
			idxs[i] = i
		}
		for i := range k {
			j := i + int(s.DrawUint64(uint64(n-1-i)))
			if j != i {
				idxs[i], idxs[j] = idxs[j], idxs[i]
			}
		}
		chosen := idxs[:k]
		slices.Sort(chosen)
		out := make(S, k)
		for i, idx := range chosen {
			out[i] = base[idx]
		}
		return out
	})
}

// OneOfSlice selects uniformly from the concatenation of xs and extras, shrinking toward the
// first element. Panics if both xs and extras are empty.
func OneOfSlice[T any](xs []T, extras ...T) homun.Gen[T] {
	combined := make([]T, 0, len(xs)+len(extras))
	combined = append(combined, xs...)
	combined = append(combined, extras...)
	if len(combined) == 0 {
		panic("gen.OneOfSlice: requires at least one value")
	}
	return OneOf(combined...)
}

// Index generates valid slice indices in [0, n-1], shrinking toward 0.
// Panics if n <= 0.
func Index(n int) homun.Gen[int] {
	if n <= 0 {
		panic(fmt.Sprintf("gen.Index: n (%d) must be > 0", n))
	}
	return IntRange(0, n-1)
}

// ElementOf selects uniformly from xs, shrinking toward xs[0].
// Panics if xs is empty.
func ElementOf[S ~[]E, E any](xs S) homun.Gen[E] {
	if len(xs) == 0 {
		panic("gen.ElementOf: slice must not be empty")
	}
	cp := slices.Clone(xs)
	return OneOf[E](cp...)
}

// Case constructs a NamedGen with default weight 1.
func Case[T any](name string, g homun.Gen[T]) NamedGen[T] {
	requireNonZeroGen("gen.Case", g)
	return NamedGen[T]{Name: name, Weight: 1, Gen: g}
}

// WeightedCase constructs a NamedGen with an explicit positive weight.
func WeightedCase[T any](name string, weight int, g homun.Gen[T]) NamedGen[T] {
	if weight <= 0 {
		panic(fmt.Sprintf("gen.WeightedCase: weight (%d) must be positive", weight))
	}
	requireNonZeroGen("gen.WeightedCase", g)
	return NamedGen[T]{Name: name, Weight: weight, Gen: g}
}

// Cases selects among named generator cases. A zero Weight on any NamedGen is treated as 1;
// when all weights are equal, selection is uniform via DrawUint64, otherwise DrawWeighted is
// used. An all-zero tape selects case 0 and shrinking prefers earlier cases.
// Panics if cases is empty, any Gen is zero, or any Weight is negative.
func Cases[T any](cases ...NamedGen[T]) homun.Gen[T] {
	if len(cases) == 0 {
		panic("gen.Cases: requires at least one case")
	}
	gens := make([]homun.Gen[T], len(cases))
	weights := make([]int, len(cases))
	allEqual := true
	for i, c := range cases {
		if c.Gen.IsZero() {
			panic(fmt.Sprintf("gen.Cases: case %d (%q) generator must not be zero-value Gen", i, c.Name))
		}
		if c.Weight < 0 {
			panic(fmt.Sprintf("gen.Cases: case %d (%q) weight (%d) must not be negative", i, c.Name, c.Weight))
		}
		w := c.Weight
		if w == 0 {
			w = 1
		}
		gens[i] = c.Gen
		weights[i] = w
		if i > 0 && w != weights[0] {
			allEqual = false
		}
	}
	if allEqual {
		maxIdx := uint64(len(gens) - 1)
		return homun.Custom(func(s *homun.Source) T {
			return s.Draw(gens[s.DrawUint64(maxIdx)])
		})
	}
	return homun.Custom(func(s *homun.Source) T {
		return s.Draw(gens[s.DrawWeighted(weights)])
	})
}
