package rand_test

import (
	"slices"
	"sync"
	"testing"

	injectrand "github.com/ironpark/homun/inject/math/rand/v2"
	"github.com/ironpark/homun/sim"
)

func TestUnboundPassthroughAllFuncs(t *testing.T) {
	if sim.BoundRand() != nil || sim.CurrentNode() != nil {
		t.Fatalf("expected unbound initial state")
	}
	_ = injectrand.ExpFloat64()
	if f := injectrand.Float32(); f < 0 || f >= 1 {
		t.Fatalf("Float32 = %v", f)
	}
	if f := injectrand.Float64(); f < 0 || f >= 1 {
		t.Fatalf("Float64 = %v", f)
	}
	_ = injectrand.Int()
	_ = injectrand.Int32()
	if v := injectrand.Int32N(10); v < 0 || v >= 10 {
		t.Fatalf("Int32N = %d", v)
	}
	_ = injectrand.Int64()
	if v := injectrand.Int64N(10); v < 0 || v >= 10 {
		t.Fatalf("Int64N = %d", v)
	}
	if v := injectrand.IntN(10); v < 0 || v >= 10 {
		t.Fatalf("IntN = %d", v)
	}
	if v := injectrand.N[uint16](10); v >= 10 {
		t.Fatalf("N[uint16] = %d", v)
	}
	_ = injectrand.NormFloat64()
	if p := injectrand.Perm(5); len(p) != 5 {
		t.Fatalf("Perm len = %d", len(p))
	}
	s := []int{0, 1, 2, 3}
	injectrand.Shuffle(len(s), func(i, j int) { s[i], s[j] = s[j], s[i] })
	_ = injectrand.Uint()
	_ = injectrand.Uint32()
	if v := injectrand.Uint32N(10); v >= 10 {
		t.Fatalf("Uint32N = %d", v)
	}
	_ = injectrand.Uint64()
	if v := injectrand.Uint64N(10); v >= 10 {
		t.Fatalf("Uint64N = %d", v)
	}
	if v := injectrand.UintN(10); v >= 10 {
		t.Fatalf("UintN = %d", v)
	}
}

func TestBoundDeterministicAllFuncsAndReentrancy(t *testing.T) {
	runSeq := func(seed uint64) []uint64 {
		unbind := sim.BindRand(sim.NewRand(seed))
		defer unbind()

		var out []uint64
		out = append(out, uint64(injectrand.Int()))
		out = append(out, uint64(injectrand.Int32()))
		out = append(out, uint64(injectrand.Int32N(1000)))
		out = append(out, uint64(injectrand.Int64()))
		out = append(out, uint64(injectrand.Int64N(1000)))
		out = append(out, uint64(injectrand.IntN(1000)))
		out = append(out, uint64(injectrand.N[int16](500)))
		out = append(out, uint64(injectrand.N[uint8](200)))
		out = append(out, uint64(injectrand.Uint()))
		out = append(out, uint64(injectrand.Uint32()))
		out = append(out, uint64(injectrand.Uint32N(1000)))
		out = append(out, injectrand.Uint64())
		out = append(out, injectrand.Uint64N(1000))
		out = append(out, uint64(injectrand.UintN(1000)))
		out = append(out, uint64(injectrand.Float32()*1e6))
		out = append(out, uint64(injectrand.Float64()*1e9))
		out = append(out, uint64(injectrand.ExpFloat64()*1e6))
		out = append(out, uint64((injectrand.NormFloat64()+10)*1e6))
		for _, p := range injectrand.Perm(8) {
			out = append(out, uint64(p))
		}
		// Re-entrant Shuffle: swap calls injectrand.IntN — must never deadlock.
		arr := []int{0, 1, 2, 3, 4, 5}
		injectrand.Shuffle(len(arr), func(i, j int) {
			out = append(out, uint64(injectrand.IntN(100)))
			arr[i], arr[j] = arr[j], arr[i]
		})
		for _, v := range arr {
			out = append(out, uint64(v))
		}
		return out
	}

	seqA := runSeq(0) // seed 0 must be valid deterministic seed
	seqB := runSeq(0)
	seqC := runSeq(1)
	if !slices.Equal(seqA, seqB) {
		t.Fatalf("seed 0 replay diverged:\nA=%v\nB=%v", seqA, seqB)
	}
	if slices.Equal(seqA, seqC) {
		t.Fatalf("seed 0 and seed 1 unexpectedly produced identical output")
	}
}

func TestConcurrentRaceSafety(t *testing.T) {
	shared := sim.NewRand(42)
	unbind := sim.BindRand(shared)
	defer unbind()

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if id%2 == 0 {
				// Use shared BindRand.
				for range 64 {
					_ = injectrand.IntN(100)
					_ = injectrand.N[uint32](50)
					_ = injectrand.Float64()
					s := []int{0, 1, 2, 3}
					injectrand.Shuffle(len(s), func(i, j int) {
						_ = injectrand.Uint64()
						s[i], s[j] = s[j], s[i]
					})
				}
				return
			}
			// Override with per-goroutine NodeEnv.Rand.
			env := &sim.NodeEnv{ID: sim.NodeID("n"), Rand: sim.NewRand(uint64(id))}
			sim.WithNode(env, func() {
				want := sim.NewRand(uint64(id))
				for range 32 {
					if got, exp := injectrand.Uint64(), want.Uint64(); got != exp {
						t.Errorf("node %d diverged: got %d want %d", id, got, exp)
						return
					}
				}
			})
		}(g)
	}
	wg.Wait()
}
