// Package rand is a stdlib-shaped shim used by `homun test -inject=rand` overlays to route
// top-level math/rand calls to a bound *sim.Rand (via sim.WithNode or sim.BindRand),
// with transparent fallback to Go's real stdlib math/rand package when unbound.
package rand

import (
	stdrand "math/rand"

	"github.com/ironpark/homun/internal/injectrt"
	"github.com/ironpark/homun/sim"
)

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

type v1Source struct {
	r *sim.Rand
}

func (s v1Source) Int63() int64   { return int64(s.r.Uint64() & (1<<63 - 1)) }
func (s v1Source) Uint64() uint64 { return s.r.Uint64() }
func (s v1Source) Seed(int64)     {}

var _ stdrand.Source64 = v1Source{}

func ExpFloat64() float64 {
	if r := currentRand(); r != nil {
		return stdrand.New(v1Source{r}).ExpFloat64()
	}
	return stdrand.ExpFloat64()
}

func Float32() float32 {
	if r := currentRand(); r != nil {
		return stdrand.New(v1Source{r}).Float32()
	}
	return stdrand.Float32()
}

func Float64() float64 {
	if r := currentRand(); r != nil {
		return stdrand.New(v1Source{r}).Float64()
	}
	return stdrand.Float64()
}

func Int() int {
	if r := currentRand(); r != nil {
		return stdrand.New(v1Source{r}).Int()
	}
	return stdrand.Int()
}

func Int31() int32 {
	if r := currentRand(); r != nil {
		return stdrand.New(v1Source{r}).Int31()
	}
	return stdrand.Int31()
}

func Int31n(n int32) int32 {
	if r := currentRand(); r != nil {
		return stdrand.New(v1Source{r}).Int31n(n)
	}
	return stdrand.Int31n(n)
}

func Int63() int64 {
	if r := currentRand(); r != nil {
		return stdrand.New(v1Source{r}).Int63()
	}
	return stdrand.Int63()
}

func Int63n(n int64) int64 {
	if r := currentRand(); r != nil {
		return stdrand.New(v1Source{r}).Int63n(n)
	}
	return stdrand.Int63n(n)
}

func Intn(n int) int {
	if r := currentRand(); r != nil {
		return stdrand.New(v1Source{r}).Intn(n)
	}
	return stdrand.Intn(n)
}

func NormFloat64() float64 {
	if r := currentRand(); r != nil {
		return stdrand.New(v1Source{r}).NormFloat64()
	}
	return stdrand.NormFloat64()
}

func Perm(n int) []int {
	if r := currentRand(); r != nil {
		return stdrand.New(v1Source{r}).Perm(n)
	}
	return stdrand.Perm(n)
}

func Read(p []byte) (n int, err error) {
	if r := currentRand(); r != nil {
		return r.Read(p)
	}
	return stdrand.Read(p)
}

func Seed(seed int64) {
	if currentRand() != nil {
		// No-op when bound to a deterministic *sim.Rand so legacy rand.Seed(...) calls
		// inside production code cannot reseed or break replay determinism.
		return
	}
	stdrand.Seed(seed)
}

func Shuffle(n int, swap func(i, j int)) {
	if r := currentRand(); r != nil {
		stdrand.New(v1Source{r}).Shuffle(n, swap)
		return
	}
	stdrand.Shuffle(n, swap)
}

func Uint32() uint32 {
	if r := currentRand(); r != nil {
		return stdrand.New(v1Source{r}).Uint32()
	}
	return stdrand.Uint32()
}

func Uint64() uint64 {
	if r := currentRand(); r != nil {
		return stdrand.New(v1Source{r}).Uint64()
	}
	return stdrand.Uint64()
}
