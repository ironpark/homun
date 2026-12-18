// Package gen provides zero-reflection standard generators for github.com/ironpark/homun.
package gen

import (
	"fmt"
	"math"
	"unsafe"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/tape"
)

// Signed constrains signed integer types.
type Signed interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64
}

// Unsigned constrains unsigned integer types.
type Unsigned interface {
	~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr
}

// Float constrains floating-point types.
type Float interface {
	~float32 | ~float64
}

// Complex constrains complex floating-point types.
type Complex interface {
	~complex64 | ~complex128
}

// Bool generates booleans (0 -> false, 1 -> true).
func Bool() homun.Gen[bool] {
	return homun.Custom(func(s *homun.Source) bool {
		return s.DrawBool(0.5)
	})
}

// IntRange generates signed integers in the closed interval [minVal, maxVal].
// When the interval contains 0, choices use generalized asymmetric ZigZag encoding
// (e.g. [-1, 3] -> 0, 1, -1, 2, 3) so shrinking toward 0 shrinks toward 0.
// Domain boundaries {0, 1, -1, min, min+1, max-1, max} are explicitly biased in Check mode.
func IntRange[N Signed](minVal, maxVal N) homun.Gen[N] {
	lo := int64(minVal)
	hi := int64(maxVal)
	if lo > hi {
		panic(fmt.Sprintf("gen.IntRange: min (%d) > max (%d)", lo, hi))
	}
	span := uint64(hi) - uint64(lo)
	edges := signedEdgeRanks(lo, hi)

	return homun.Custom(func(s *homun.Source) N {
		rank := s.DrawBiasedEdges(span, 0.15, edges)
		return N(decodeSignedRank(lo, hi, rank))
	})
}

func encodeSignedRank(lo, hi, v int64) uint64 {
	if lo > 0 {
		return uint64(v) - uint64(lo)
	}
	if hi < 0 {
		return uint64(hi) - uint64(v)
	}
	if v == 0 {
		return 0
	}
	posMax := uint64(hi)
	negMax := uint64(0) - uint64(lo)
	m := min(posMax, negMax)
	if v > 0 {
		u := uint64(v)
		if u <= m {
			return 2*u - 1
		}
		return 2*m + (u - m)
	}
	u := uint64(0) - uint64(v)
	if u <= m {
		return 2 * u
	}
	return 2*m + (u - m)
}

func signedEdgeRanks(lo, hi int64) []uint64 {
	candidates := []int64{lo, hi}
	if lo < hi {
		candidates = append(candidates, lo+1, hi-1)
	}
	if lo <= 0 && hi >= 0 {
		candidates = append(candidates, 0)
	}
	if lo <= 1 && hi >= 1 {
		candidates = append(candidates, 1)
	}
	if lo <= -1 && hi >= -1 {
		candidates = append(candidates, -1)
	}
	seen := make(map[uint64]struct{}, len(candidates))
	out := make([]uint64, 0, len(candidates))
	for _, v := range candidates {
		r := encodeSignedRank(lo, hi, v)
		if _, dup := seen[r]; !dup {
			seen[r] = struct{}{}
			out = append(out, r)
		}
	}
	return out
}

func decodeSignedRank(lo, hi int64, rank uint64) int64 {
	if lo > 0 {
		return int64(uint64(lo) + rank)
	}
	if hi < 0 {
		return int64(uint64(hi) - rank)
	}
	if rank == 0 {
		return 0
	}
	posMax := uint64(hi)
	negMax := uint64(0) - uint64(lo)
	m := min(posMax, negMax)
	twoM := 2 * m
	if rank <= twoM {
		if rank%2 == 1 {
			return int64((rank + 1) / 2)
		}
		return -int64(rank / 2)
	}
	rem := rank - twoM
	if posMax > negMax {
		return int64(m + rem)
	}
	mag := m + rem
	return int64(uint64(0) - mag)
}

func signedBounds[N Signed]() (minVal, maxVal N) {
	bits := int(unsafe.Sizeof(minVal)) * 8
	maxU := ^uint64(0) >> (64 - bits)
	hi := int64(maxU >> 1)
	lo := -hi - 1
	return N(lo), N(hi)
}

// IntMin generates signed integers in [minVal, max(N)].
func IntMin[N Signed](minVal N) homun.Gen[N] {
	_, hi := signedBounds[N]()
	return IntRange(minVal, hi)
}

// IntMax generates signed integers in [min(N), maxVal].
func IntMax[N Signed](maxVal N) homun.Gen[N] {
	lo, _ := signedBounds[N]()
	return IntRange(lo, maxVal)
}

// Int generates signed integers across [math.MinInt, math.MaxInt], shrinking toward 0.
func Int() homun.Gen[int] { return IntRange[int](math.MinInt, math.MaxInt) }

// Int8 generates signed 8-bit integers across [math.MinInt8, math.MaxInt8], shrinking toward 0.
func Int8() homun.Gen[int8] { return IntRange[int8](math.MinInt8, math.MaxInt8) }

// Int16 generates signed 16-bit integers across [math.MinInt16, math.MaxInt16], shrinking toward 0.
func Int16() homun.Gen[int16] { return IntRange[int16](math.MinInt16, math.MaxInt16) }

// Int32 generates signed 32-bit integers across [math.MinInt32, math.MaxInt32], shrinking toward 0.
func Int32() homun.Gen[int32] { return IntRange[int32](math.MinInt32, math.MaxInt32) }

// Int64 generates signed 64-bit integers across [math.MinInt64, math.MaxInt64], shrinking toward 0.
func Int64() homun.Gen[int64] { return IntRange[int64](math.MinInt64, math.MaxInt64) }

// UintMin generates unsigned integers in [minVal, max(N)].
func UintMin[N Unsigned](minVal N) homun.Gen[N] {
	return UintRange(minVal, ^N(0))
}

// UintMax generates unsigned integers in [0, maxVal].
func UintMax[N Unsigned](maxVal N) homun.Gen[N] {
	return UintRange(N(0), maxVal)
}

// UintRange generates unsigned integers in the closed interval [minVal, maxVal].
func UintRange[N Unsigned](minVal, maxVal N) homun.Gen[N] {
	lo := uint64(minVal)
	hi := uint64(maxVal)
	if lo > hi {
		panic(fmt.Sprintf("gen.UintRange: min (%d) > max (%d)", lo, hi))
	}
	span := hi - lo
	return homun.Custom(func(s *homun.Source) N {
		rank := s.DrawBiasedUint64(span, 0.15)
		return N(lo + rank)
	})
}

// Uint generates unsigned integers across [0, math.MaxUint], shrinking toward 0.
func Uint() homun.Gen[uint] { return UintRange[uint](0, math.MaxUint) }

// Uint8 generates unsigned 8-bit integers across [0, math.MaxUint8], shrinking toward 0.
func Uint8() homun.Gen[uint8] { return UintRange[uint8](0, math.MaxUint8) }

// Uint16 generates unsigned 16-bit integers across [0, math.MaxUint16], shrinking toward 0.
func Uint16() homun.Gen[uint16] { return UintRange[uint16](0, math.MaxUint16) }

// Uint32 generates unsigned 32-bit integers across [0, math.MaxUint32], shrinking toward 0.
func Uint32() homun.Gen[uint32] { return UintRange[uint32](0, math.MaxUint32) }

// Uint64 generates unsigned 64-bit integers across [0, math.MaxUint64], shrinking toward 0.
func Uint64() homun.Gen[uint64] { return UintRange[uint64](0, math.MaxUint64) }

// Uintptr generates unsigned pointer-width integers across [0, ^uintptr(0)], shrinking toward 0.
func Uintptr() homun.Gen[uintptr] { return UintRange[uintptr](0, ^uintptr(0)) }

// Byte generates bytes across [0, 255], shrinking toward 0.
func Byte() homun.Gen[byte] { return UintRange[byte](0, math.MaxUint8) }

// FloatOption customizes Float64 / Float32 generators.
type FloatOption func(*floatCfg)

type floatCfg struct {
	special bool
}

// WithSpecialFloats allows NaN, +Inf, -Inf, and -0.0 in Float64/Float32 generators.
func WithSpecialFloats() FloatOption {
	return func(c *floatCfg) {
		c.special = true
	}
}

// FloatRange generates finite floating-point numbers strictly within the closed interval [minVal, maxVal].
//
// Choice-Tape encoding ([tier, sign, mag] — 3 choices):
//   - tier: selects rounding/sampling granularity in ascending complexity order:
//     integer (1), tenths (10), hundredths (100), linear full precision (0), and
//     IEEE-754 exponent-ordered bit-space (-1, enabled when the range touches 0 or spans
//     multiple binary exponents so subnormals, tiny values < 1e-4, and huge magnitudes up
//     to MaxFloat64/MaxFloat32 are all reachable).
//   - sign: separates non-negative [0, hi] (0) from negative [lo, 0] (1) when the interval crosses 0,
//     so binary search over mag is strictly monotonic without sign flips.
//   - mag: monotonic magnitude shared across decimal/linear tiers [0, 2^53-1], or IEEE-754 ordered
//     bit offset for the exponent-ordered tier (monotonic away from 0).
//
// All-zero tape [0, 0, 0] produces the point closest to 0 (0.0 when 0 is in [minVal, maxVal]).
func FloatRange[F Float](minVal, maxVal F) homun.Gen[F] {
	lo := float64(minVal)
	hi := float64(maxVal)
	if math.IsNaN(lo) || math.IsNaN(hi) || math.IsInf(lo, 0) || math.IsInf(hi, 0) {
		panic("gen.FloatRange: bounds must be finite non-NaN floats")
	}
	if lo > hi {
		panic(fmt.Sprintf("gen.FloatRange: min (%g) > max (%g)", lo, hi))
	}
	if lo == hi {
		if minVal == 0 {
			minVal = 0 // normalize -0.0 -> +0.0
		}
		return homun.Custom(func(_ *homun.Source) F {
			return minVal
		})
	}

	// Determine precision-safe ceiling for decimal grid rounding based on F (float32 vs float64).
	// IEEE-754 float32 has a 24-bit significand so 2^24 + 1 == 2^24 (works for named float32 types too).
	isF32 := F(1<<24)+F(1) == F(1<<24)
	safeLimit := 1e15
	if isF32 {
		safeLimit = 1e6
	}
	maxAbs := max(math.Abs(lo), math.Abs(hi))

	const maxSteps uint64 = (1 << 53) - 1

	// Active tiers in ascending complexity order:
	//   sc > 0: decimal grid (1=int, 10=tenths, 100=hundredths)
	//   sc == 0: linear 53-bit continuum
	//   sc < 0: IEEE-754 exponent-ordered bit-space continuum (subnormals & wide exponents)
	// A decimal tier sc is enabled whenever [lo, hi] intersects the precision-safe window
	// [-safeLimit/sc, safeLimit/sc] with at least 2 distinct grid points AND linear resolution
	// (maxAbs / maxSteps) is finer than 1/sc (so e.g. Float32()'s [-1e12, 1e12] keeps clean
	// integer/tenths/hundredths shrinking for values inside [-1e6, 1e6] while [0, MaxFloat64]
	// does not add unreachable grids).
	var scales []float64
	for _, sc := range []float64{1, 10, 100} {
		gridBound := safeLimit / sc
		if maxAbs/float64(maxSteps) >= 1.0/sc {
			continue
		}
		effLo := max(lo, -gridBound)
		effHi := min(hi, gridBound)
		if effLo >= effHi {
			continue
		}
		loG := math.Ceil(effLo * sc)
		hiG := math.Floor(effHi * sc)
		if !math.IsNaN(loG) && !math.IsNaN(hiG) && !math.IsInf(loG, 0) && !math.IsInf(hiG, 0) && hiG-loG >= 1 {
			// Verify at least 2 distinct grid points actually round back inside [minVal, maxVal].
			g0 := F(loG / sc)
			g1 := F(hiG / sc)
			if g0 >= minVal && g0 <= maxVal && g1 >= minVal && g1 <= maxVal && g0 != g1 {
				scales = append(scales, sc)
			}
		}
	}
	scales = append(scales, 0) // Linear full continuum is always available.

	crossesZero := lo < 0 && hi > 0
	enableExpTier := false
	if crossesZero || lo == 0 || hi == 0 {
		enableExpTier = true
	} else {
		absLo := min(math.Abs(lo), math.Abs(hi))
		absHi := max(math.Abs(lo), math.Abs(hi))
		_, expLo := math.Frexp(absLo)
		_, expHi := math.Frexp(absHi)
		if expHi-expLo >= 2 {
			enableExpTier = true
		}
	}
	if enableExpTier {
		scales = append(scales, -1)
	}

	// Check-mode weights:
	//   - Decimal grids share ~30% (when present)
	//   - Linear full gets 50% (60% without decimals, or ~55% without exp tier)
	//   - IEEE exponent-log tier gets 20% (40% when no decimal grids are active)
	tierWeights := make([]int, len(scales))
	if len(scales) == 1 {
		tierWeights[0] = 1
	} else if enableExpTier {
		simpleCount := len(scales) - 2
		expWeight := 20
		if simpleCount == 0 {
			tierWeights[0] = 60
			tierWeights[1] = 40
		} else {
			simpleWeight := 30 / simpleCount
			for i := range simpleCount {
				tierWeights[i] = simpleWeight
			}
			tierWeights[len(scales)-2] = 100 - expWeight - simpleWeight*simpleCount
			tierWeights[len(scales)-1] = expWeight
		}
	} else {
		simpleCount := len(scales) - 1
		simpleWeight := 45 / simpleCount
		for i := range simpleCount {
			tierWeights[i] = simpleWeight
		}
		tierWeights[len(scales)-1] = 100 - simpleWeight*simpleCount
	}

	drawIEEEExp := func(s *homun.Source, absLo, absHi float64, negate bool) F {
		if absLo == 0 {
			absLo = 0 // normalize -0.0 -> +0.0
		}
		if absHi == 0 {
			absHi = 0
		}
		var loBits, hiBits, minNormalBits uint64
		if isF32 {
			loBits = uint64(math.Float32bits(float32(absLo)))
			hiBits = uint64(math.Float32bits(float32(absHi)))
			minNormalBits = 1 << 23
		} else {
			loBits = math.Float64bits(absLo)
			hiBits = math.Float64bits(absHi)
			minNormalBits = 1 << 52
		}
		if hiBits < loBits {
			hiBits = loBits
		}
		span := hiBits - loBits
		var u uint64
		if span > 0 {
			var edgeBuf [4]uint64
			edgeBuf[0] = 0
			edgeBuf[1] = 1
			edgeBuf[2] = span
			edgeN := 3
			if loBits == 0 && minNormalBits <= span {
				edgeBuf[3] = minNormalBits
				edgeN = 4
			}
			u = s.DrawUniformEdges(span, 0.20, edgeBuf[:edgeN])
		} else {
			_ = s.DrawUint64(0)
		}
		bits := loBits + u
		var val float64
		if isF32 {
			val = float64(math.Float32frombits(uint32(bits)))
		} else {
			val = math.Float64frombits(bits)
		}
		if negate && val != 0 {
			val = -val
		}
		res := F(val)
		if res < minVal {
			res = minVal
		}
		if res > maxVal {
			res = maxVal
		}
		if res == 0 {
			res = 0
		}
		return res
	}

	return homun.Custom(func(s *homun.Source) F {
		// Choice 0: rounding/sampling tier (0 = simplest active grid, last = widest/finest).
		var tierIdx int
		if len(scales) == 1 {
			_ = s.DrawUint64(0)
		} else {
			tierIdx = s.DrawWeighted(tierWeights)
		}
		sc := scales[tierIdx]

		// Choice 1: sign (0 = non-negative, 1 = negative) when range crosses 0.
		neg := false
		if crossesZero {
			neg = s.DrawBool(0.5)
		} else {
			_ = s.DrawUint64(0)
		}

		// Choice 2: IEEE-754 exponent-ordered bit-space continuum.
		if sc < 0 {
			var res F
			switch {
			case crossesZero:
				if !neg {
					res = drawIEEEExp(s, 0, hi, false)
				} else {
					res = drawIEEEExp(s, 0, -lo, true)
				}
			case lo >= 0:
				res = drawIEEEExp(s, lo, hi, false)
			default:
				res = drawIEEEExp(s, -hi, -lo, true)
			}
			// During shrinking, suggest converting this IEEE-tier value directly into
			// equivalent linear/decimal-tier choices [t, negBit, uLinear] so tier reduction
			// does not clamp a huge IEEE bit offset to maxSteps (and lose interior decimals
			// like 0.5000000000000001 -> 0.51). No-op outside ModeShrink.
			if ts := unwrapTapeSource(s); ts != nil && ts.Mode() == tape.ModeShrink && tierIdx > 0 {
				val := float64(res)
				var frac float64
				switch {
				case crossesZero:
					if !neg {
						frac = val / hi
					} else {
						frac = (-val) / (-lo)
					}
				case lo >= 0:
					frac = (val - lo) / (hi - lo)
				default:
					frac = (hi - val) / (hi - lo)
				}
				if !math.IsNaN(frac) && !math.IsInf(frac, 0) {
					if frac < 0 {
						frac = 0
					} else if frac > 1 {
						frac = 1
					}
					scaled := frac * float64(maxSteps)
					uFloor := uint64(math.Floor(scaled))
					uCeil := uint64(math.Ceil(scaled))
					if uFloor > maxSteps {
						uFloor = maxSteps
					}
					if uCeil > maxSteps {
						uCeil = maxSteps
					}
					var negBit uint64
					if crossesZero && neg {
						negBit = 1
					}
					for t := 0; t < tierIdx; t++ {
						ts.AddShrinkHint(3, []uint64{uint64(t), negBit, uCeil})
						if uFloor != uCeil {
							ts.AddShrinkHint(3, []uint64{uint64(t), negBit, uFloor})
						}
					}
				}
			}
			return res
		}

		// Choice 2: monotonic magnitude u in [0, 2^53-1] shared across decimal/linear tiers.
		u := s.DrawBiasedUint64(maxSteps, 0.15)

		var raw float64
		switch {
		case crossesZero:
			if u == 0 {
				return F(0)
			}
			if !neg {
				if u == maxSteps {
					raw = hi
				} else {
					raw = (float64(u) / float64(maxSteps)) * hi
				}
			} else {
				if u == maxSteps {
					raw = lo
				} else {
					raw = (float64(u) / float64(maxSteps)) * lo
				}
			}
		case lo >= 0:
			if u == 0 {
				// All-zero tape [0, 0, 0] always produces the endpoint closest to 0.
				if minVal == 0 {
					return F(0)
				}
				return minVal
			} else if u == maxSteps {
				raw = hi
			} else {
				raw = lo + (float64(u)/float64(maxSteps))*(hi-lo)
			}
		default:
			// hi <= 0: rank 0 maps to hi (closest to 0), maxSteps maps to lo.
			if u == 0 {
				if maxVal == 0 {
					return F(0)
				}
				return maxVal
			} else if u == maxSteps {
				raw = lo
			} else {
				raw = hi - (float64(u)/float64(maxSteps))*(hi-lo)
			}
		}

		val := raw
		if sc > 0 && math.Abs(raw) <= safeLimit/sc {
			// Round away from zero so values just above a lower boundary (e.g. 0.50001 > 0.5
			// or 500.01 >= 500.25) snap onto the grid point that preserves the failure condition;
			// if that exceeds [minVal, maxVal], snap back toward zero so narrow bounds (like
			// FloatRange(0, 0.55) with x > 0.5) stay on the grid instead of locking an ugly raw float.
			var away, toward float64
			if raw >= 0 {
				away = math.Ceil(raw*sc) / sc
				toward = math.Floor(raw*sc) / sc
			} else {
				away = math.Floor(raw*sc) / sc
				toward = math.Ceil(raw*sc) / sc
			}
			for _, candidate := range [2]float64{away, toward} {
				if candidate == 0 {
					candidate = 0 // normalize -0.0 to +0.0
				}
				if !math.IsNaN(candidate) && !math.IsInf(candidate, 0) {
					rf := F(candidate)
					if rf >= minVal && rf <= maxVal {
						return rf
					}
				}
			}
		}

		res := F(val)
		if res < minVal {
			res = minVal
		}
		if res > maxVal {
			res = maxVal
		}
		if res == 0 {
			res = 0
		}
		return res
	})
}

func unwrapTapeSource(s *homun.Source) *tape.Source {
	if tape.UnwrapSource == nil {
		return nil
	}
	return tape.UnwrapSource(s)
}

var specialFloatWeights = []int{85, 5, 4, 3, 3}

func floatWithOpts[F Float](opts ...FloatOption) homun.Gen[F] {
	var cfg floatCfg
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	base := FloatRange[F](-1e12, 1e12)
	if !cfg.special {
		return base
	}
	return homun.Custom(func(s *homun.Source) F {
		kind := s.DrawWeighted(specialFloatWeights)
		switch kind {
		case 0:
			return s.Draw(base)
		case 1:
			return F(math.Copysign(0, -1))
		case 2:
			return F(math.Inf(1))
		case 3:
			return F(math.Inf(-1))
		default:
			return F(math.NaN())
		}
	})
}

// Float64 generates finite float64 values in [-1e12, 1e12] by default
// (pass WithSpecialFloats to also include -0.0, +Inf, -Inf, and NaN).
func Float64(opts ...FloatOption) homun.Gen[float64] {
	return floatWithOpts[float64](opts...)
}

// Float32 generates finite float32 values in [-1e12, 1e12] by default
// (pass WithSpecialFloats to also include -0.0, +Inf, -Inf, and NaN).
func Float32(opts ...FloatOption) homun.Gen[float32] {
	return floatWithOpts[float32](opts...)
}

// ComplexRange generates finite complex numbers whose real part lies in [minReal, maxReal]
// and imaginary part lies in [minImag, maxImag], shrinking each component toward 0 when
// 0 is in range. Supports both complex64/complex128 and named complex types.
func ComplexRange[C Complex](minReal, maxReal, minImag, maxImag float64) homun.Gen[C] {
	var zero C
	if unsafe.Sizeof(zero) == 8 { // complex64
		for name, v := range map[string]float64{
			"minReal": minReal, "maxReal": maxReal,
			"minImag": minImag, "maxImag": maxImag,
		} {
			if math.IsNaN(v) || math.IsInf(v, 0) || math.IsInf(float64(float32(v)), 0) {
				panic(fmt.Sprintf("gen.ComplexRange: %s (%v) must be finite float32", name, v))
			}
		}
		rGen := FloatRange(float32(minReal), float32(maxReal))
		iGen := FloatRange(float32(minImag), float32(maxImag))
		return homun.Custom(func(s *homun.Source) C {
			r := s.Draw(rGen)
			im := s.Draw(iGen)
			return C(complex(r, im))
		})
	}
	rGen := FloatRange(minReal, maxReal)
	iGen := FloatRange(minImag, maxImag)
	return homun.Custom(func(s *homun.Source) C {
		r := s.Draw(rGen)
		im := s.Draw(iGen)
		return C(complex(r, im))
	})
}

// Complex128 generates complex128 values with finite components in [-1e12, 1e12] by default
// (pass WithSpecialFloats to also include -0.0, +Inf, -Inf, and NaN components).
func Complex128(opts ...FloatOption) homun.Gen[complex128] {
	fGen := Float64(opts...)
	return homun.Custom(func(s *homun.Source) complex128 {
		return complex(s.Draw(fGen), s.Draw(fGen))
	})
}

// Complex64 generates complex64 values with finite components in [-1e12, 1e12] by default
// (pass WithSpecialFloats to also include -0.0, +Inf, -Inf, and NaN components).
func Complex64(opts ...FloatOption) homun.Gen[complex64] {
	fGen := Float32(opts...)
	return homun.Custom(func(s *homun.Source) complex64 {
		return complex(s.Draw(fGen), s.Draw(fGen))
	})
}
