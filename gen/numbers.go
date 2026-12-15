// Package gen provides zero-reflection standard generators for github.com/ironpark/homun.
package gen

import (
	"fmt"
	"math"

	"github.com/ironpark/homun"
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

func Int() homun.Gen[int]     { return IntRange[int](math.MinInt, math.MaxInt) }
func Int8() homun.Gen[int8]   { return IntRange[int8](math.MinInt8, math.MaxInt8) }
func Int16() homun.Gen[int16] { return IntRange[int16](math.MinInt16, math.MaxInt16) }
func Int32() homun.Gen[int32] { return IntRange[int32](math.MinInt32, math.MaxInt32) }
func Int64() homun.Gen[int64] { return IntRange[int64](math.MinInt64, math.MaxInt64) }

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

func Uint() homun.Gen[uint]     { return UintRange[uint](0, math.MaxUint) }
func Uint8() homun.Gen[uint8]   { return UintRange[uint8](0, math.MaxUint8) }
func Uint16() homun.Gen[uint16] { return UintRange[uint16](0, math.MaxUint16) }
func Uint32() homun.Gen[uint32] { return UintRange[uint32](0, math.MaxUint32) }
func Uint64() homun.Gen[uint64] { return UintRange[uint64](0, math.MaxUint64) }
func Byte() homun.Gen[byte]     { return UintRange[byte](0, math.MaxUint8) }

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
//   - tier: selects rounding granularity (integer, tenths, hundredths, or full 53-bit precision).
//     Simpler tiers are enabled only when the interval contains >= 2 distinct grid points within
//     exact representable range for F (float32 or float64).
//   - sign: separates non-negative [0, hi] (0) from negative [lo, 0] (1) when the interval crosses 0,
//     so binary search over mag is strictly monotonic without sign flips.
//   - mag: normalized position in [0, 2^53-1] shared across ALL tiers, so dropping tier during
//     shrinking rounds the current value in place (e.g. 500.0000002 -> 500, 0.5538 -> 0.55 -> 0.51).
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

	// Active rounding scales in ascending complexity order: 1 (int), 10 (tenths), 100 (hundredths), 0 (full).
	var scales []float64
	for _, sc := range []float64{1, 10, 100} {
		if maxAbs > safeLimit/sc {
			continue
		}
		loG := math.Ceil(lo * sc)
		hiG := math.Floor(hi * sc)
		if !math.IsNaN(loG) && !math.IsNaN(hiG) && !math.IsInf(loG, 0) && !math.IsInf(hiG, 0) && hiG-loG >= 1 {
			// Verify at least 2 distinct grid points actually round back inside [minVal, maxVal].
			g0 := F(loG / sc)
			g1 := F(hiG / sc)
			if g0 >= minVal && g0 <= maxVal && g1 >= minVal && g1 <= maxVal && g0 != g1 {
				scales = append(scales, sc)
			}
		}
	}
	scales = append(scales, 0) // Full 53-bit continuum is always available as the highest tier.

	// Check-mode weights: ~55% full continuum, remaining ~45% split across simpler rounding tiers.
	tierWeights := make([]int, len(scales))
	if len(scales) == 1 {
		tierWeights[0] = 1
	} else {
		simpleCount := len(scales) - 1
		simpleWeight := 45 / simpleCount
		for i := range simpleCount {
			tierWeights[i] = simpleWeight
		}
		tierWeights[len(scales)-1] = 100 - simpleWeight*simpleCount
	}

	crossesZero := lo < 0 && hi > 0
	const maxSteps uint64 = (1 << 53) - 1

	return homun.Custom(func(s *homun.Source) F {
		// Choice 0: rounding tier (0 = simplest active grid, last = full 53-bit).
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

		// Choice 2: monotonic magnitude u in [0, 2^53-1] shared across ALL tiers.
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
		if sc > 0 {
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

// Float64 generates finite float64 values in [-1e12, 1e12] by default
// (pass WithSpecialFloats to also include -0.0, +Inf, -Inf, and NaN).
func Float64(opts ...FloatOption) homun.Gen[float64] {
	var cfg floatCfg
	for _, o := range opts {
		if o != nil {
			o(&cfg)
		}
	}
	base := FloatRange[float64](-1e12, 1e12)
	if !cfg.special {
		return base
	}
	return homun.Custom(func(s *homun.Source) float64 {
		kind := s.DrawWeighted([]int{85, 5, 4, 3, 3})
		switch kind {
		case 0:
			return s.Draw(base)
		case 1:
			return math.Copysign(0, -1)
		case 2:
			return math.Inf(1)
		case 3:
			return math.Inf(-1)
		default:
			return math.NaN()
		}
	})
}

// Float32 generates finite float32 values by default (pass WithSpecialFloats for NaN/Inf/-0.0).
func Float32(opts ...FloatOption) homun.Gen[float32] {
	return Float64(opts...).Map(func(v float64) float32 {
		return float32(v)
	})
}
