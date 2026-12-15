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
// When the interval contains 0, rank 0 maps to 0.0 and smaller ranks shrink magnitude toward 0.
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

	const maxSteps uint64 = (1 << 53) - 1
	return homun.Custom(func(s *homun.Source) F {
		u := s.DrawBiasedUint64(maxSteps, 0.15)
		var out float64
		if lo <= 0 && hi >= 0 {
			switch {
			case u == 0:
				return F(0)
			case hi > 0 && (u%2 == 1 || lo == 0):
				if lo == 0 {
					if u == maxSteps {
						return maxVal
					}
					out = (float64(u) / float64(maxSteps)) * hi
				} else {
					half := (maxSteps + 1) / 2
					idx := (u + 1) / 2
					if idx == half {
						return maxVal
					}
					out = (float64(idx) / float64(half)) * hi
				}
			default:
				if hi == 0 {
					if u == maxSteps {
						return minVal
					}
					out = (float64(u) / float64(maxSteps)) * lo
				} else {
					half := maxSteps / 2
					idx := u / 2
					if idx == half {
						return minVal
					}
					out = (float64(idx) / float64(half)) * lo
				}
			}
		} else if lo > 0 {
			if u == 0 {
				return minVal
			}
			if u == maxSteps {
				return maxVal
			}
			frac := float64(u) / float64(maxSteps)
			out = lo + frac*(hi-lo)
		} else {
			// hi < 0: shrink toward hi (closer to 0).
			if u == 0 {
				return maxVal
			}
			if u == maxSteps {
				return minVal
			}
			frac := float64(u) / float64(maxSteps)
			out = hi - frac*(hi-lo)
		}

		// Clamp strictly into [minVal, maxVal] to guard against IEEE-754 rounding overshoot.
		res := F(out)
		if res < minVal {
			res = minVal
		}
		if res > maxVal {
			res = maxVal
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
