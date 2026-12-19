package rand_test

import (
	"bytes"
	"slices"
	"sync"
	"testing"

	injectrand "github.com/ironpark/homun/inject/math/rand"
	"github.com/ironpark/homun/sim"
)

func TestUnboundPassthroughAllFuncs(t *testing.T) {
	if sim.BoundRand() != nil || sim.CurrentNode() != nil {
		t.Fatalf("expected unbound initial state")
	}
	injectrand.Seed(12345)
	_ = injectrand.ExpFloat64()
	if f := injectrand.Float32(); f < 0 || f >= 1 {
		t.Fatalf("Float32 = %v", f)
	}
	if f := injectrand.Float64(); f < 0 || f >= 1 {
		t.Fatalf("Float64 = %v", f)
	}
	_ = injectrand.Int()
	_ = injectrand.Int31()
	if v := injectrand.Int31n(10); v < 0 || v >= 10 {
		t.Fatalf("Int31n = %d", v)
	}
	_ = injectrand.Int63()
	if v := injectrand.Int63n(10); v < 0 || v >= 10 {
		t.Fatalf("Int63n = %d", v)
	}
	if v := injectrand.Intn(10); v < 0 || v >= 10 {
		t.Fatalf("Intn = %d", v)
	}
	_ = injectrand.NormFloat64()
	if p := injectrand.Perm(5); len(p) != 5 {
		t.Fatalf("Perm len = %d", len(p))
	}
	var buf [13]byte
	if n, err := injectrand.Read(buf[:]); n != len(buf) || err != nil {
		t.Fatalf("Read = (%d, %v)", n, err)
	}
	s := []int{0, 1, 2, 3}
	injectrand.Shuffle(len(s), func(i, j int) { s[i], s[j] = s[j], s[i] })
	_ = injectrand.Uint32()
	_ = injectrand.Uint64()
}

func TestBoundDeterministicAllFuncsSeedNoopAndReentrancy(t *testing.T) {
	runSeq := func(seed uint64) ([]uint64, []byte) {
		unbind := sim.BindRand(sim.NewRand(seed))
		defer unbind()

		// Seed() MUST be a no-op when bound so legacy callers cannot reset determinism.
		injectrand.Seed(999999)

		var out []uint64
		out = append(out, uint64(injectrand.Int()))
		out = append(out, uint64(injectrand.Int31()))
		out = append(out, uint64(injectrand.Int31n(1000)))
		out = append(out, uint64(injectrand.Int63()))
		out = append(out, uint64(injectrand.Int63n(1000)))
		out = append(out, uint64(injectrand.Intn(1000)))
		out = append(out, uint64(injectrand.Uint32()))
		out = append(out, injectrand.Uint64())
		out = append(out, uint64(injectrand.Float32()*1e6))
		out = append(out, uint64(injectrand.Float64()*1e9))
		out = append(out, uint64(injectrand.ExpFloat64()*1e6))
		out = append(out, uint64((injectrand.NormFloat64()+10)*1e6))
		for _, p := range injectrand.Perm(8) {
			out = append(out, uint64(p))
		}

		// Calling Seed again mid-stream still has zero effect.
		injectrand.Seed(1)

		// Re-entrant Shuffle: swap calls injectrand.Intn — must never deadlock.
		arr := []int{0, 1, 2, 3, 4, 5}
		injectrand.Shuffle(len(arr), func(i, j int) {
			out = append(out, uint64(injectrand.Intn(100)))
			arr[i], arr[j] = arr[j], arr[i]
		})
		for _, v := range arr {
			out = append(out, uint64(v))
		}

		raw := make([]byte, 29)
		if n, err := injectrand.Read(raw); n != len(raw) || err != nil {
			t.Fatalf("Read = (%d, %v)", n, err)
		}
		return out, raw
	}

	seqA, rawA := runSeq(0)
	seqB, rawB := runSeq(0)
	seqC, rawC := runSeq(1)
	if !slices.Equal(seqA, seqB) || !bytes.Equal(rawA, rawB) {
		t.Fatalf("seed 0 replay diverged")
	}
	if slices.Equal(seqA, seqC) || bytes.Equal(rawA, rawC) {
		t.Fatalf("seed 0 and seed 1 unexpectedly identical")
	}
}

func TestConcurrentReadAndDrawsRaceSafe(t *testing.T) {
	shared := sim.NewRand(77)
	unbind := sim.BindRand(shared)
	defer unbind()

	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			if id%2 == 0 {
				var buf [31]byte
				for range 64 {
					if n, err := injectrand.Read(buf[:]); n != len(buf) || err != nil {
						t.Errorf("Read = (%d, %v)", n, err)
						return
					}
					_ = injectrand.Intn(50)
					_ = injectrand.Float64()
					s := []int{1, 2, 3, 4}
					injectrand.Shuffle(len(s), func(i, j int) {
						_ = injectrand.Int31n(10)
						s[i], s[j] = s[j], s[i]
					})
				}
				return
			}
			env := &sim.NodeEnv{ID: sim.NodeID("n"), Rand: sim.NewRand(uint64(id + 100))}
			sim.WithNode(env, func() {
				want := sim.NewRand(uint64(id + 100))
				wantBuf := make([]byte, 23)
				gotBuf := make([]byte, 23)
				_, _ = want.Read(wantBuf)
				_, _ = injectrand.Read(gotBuf)
				if !bytes.Equal(gotBuf, wantBuf) {
					t.Errorf("node %d Read diverged", id)
				}
			})
		}(g)
	}
	wg.Wait()
}
