// Package rand is a stdlib-shaped shim used by `homun test -inject=rand` overlays to route
// top-level math/rand/v2 calls to a bound *sim.Rand (via sim.WithNode or sim.BindRand),
// with transparent fallback to Go's real stdlib math/rand/v2 package when unbound.
package rand

import (
	stdrand "math/rand/v2"

	"github.com/ironpark/homun/internal/injectrt"
	"github.com/ironpark/homun/sim"
)

type intType interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr
}

func currentRand() *sim.Rand {
	hooks := injectrt.GetRandHooks()
	if hooks == nil || hooks.CurrentRand == nil {
		return nil
	}
	v := hooks.CurrentRand()
	if v == nil {
		return nil
	}
	return v.(*sim.Rand)
}

func ExpFloat64() float64 {
	if r := currentRand(); r != nil {
		return stdrand.New(r).ExpFloat64()
	}
	return stdrand.ExpFloat64()
}

func Float32() float32 {
	if r := currentRand(); r != nil {
		return stdrand.New(r).Float32()
	}
	return stdrand.Float32()
}

func Float64() float64 {
	if r := currentRand(); r != nil {
		return stdrand.New(r).Float64()
	}
	return stdrand.Float64()
}

func Int() int {
	if r := currentRand(); r != nil {
		return stdrand.New(r).Int()
	}
	return stdrand.Int()
}

func Int32() int32 {
	if r := currentRand(); r != nil {
		return stdrand.New(r).Int32()
	}
	return stdrand.Int32()
}

func Int32N(n int32) int32 {
	if r := currentRand(); r != nil {
		return stdrand.New(r).Int32N(n)
	}
	return stdrand.Int32N(n)
}

func Int64() int64 {
	if r := currentRand(); r != nil {
		return stdrand.New(r).Int64()
	}
	return stdrand.Int64()
}

func Int64N(n int64) int64 {
	if r := currentRand(); r != nil {
		return stdrand.New(r).Int64N(n)
	}
	return stdrand.Int64N(n)
}

func IntN(n int) int {
	if r := currentRand(); r != nil {
		return stdrand.New(r).IntN(n)
	}
	return stdrand.IntN(n)
}

func N[Int intType](n Int) Int {
	if r := currentRand(); r != nil {
		return stdrand.New(r).N(n)
	}
	return stdrand.N(n)
}

func NormFloat64() float64 {
	if r := currentRand(); r != nil {
		return stdrand.New(r).NormFloat64()
	}
	return stdrand.NormFloat64()
}

func Perm(n int) []int {
	if r := currentRand(); r != nil {
		return stdrand.New(r).Perm(n)
	}
	return stdrand.Perm(n)
}

func Shuffle(n int, swap func(i, j int)) {
	if r := currentRand(); r != nil {
		stdrand.New(r).Shuffle(n, swap)
		return
	}
	stdrand.Shuffle(n, swap)
}

func Uint() uint {
	if r := currentRand(); r != nil {
		return stdrand.New(r).Uint()
	}
	return stdrand.Uint()
}

func Uint32() uint32 {
	if r := currentRand(); r != nil {
		return stdrand.New(r).Uint32()
	}
	return stdrand.Uint32()
}

func Uint32N(n uint32) uint32 {
	if r := currentRand(); r != nil {
		return stdrand.New(r).Uint32N(n)
	}
	return stdrand.Uint32N(n)
}

func Uint64() uint64 {
	if r := currentRand(); r != nil {
		return stdrand.New(r).Uint64()
	}
	return stdrand.Uint64()
}

func Uint64N(n uint64) uint64 {
	if r := currentRand(); r != nil {
		return stdrand.New(r).Uint64N(n)
	}
	return stdrand.Uint64N(n)
}

func UintN(n uint) uint {
	if r := currentRand(); r != nil {
		return stdrand.New(r).UintN(n)
	}
	return stdrand.UintN(n)
}
