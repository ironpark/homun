package sim

import (
	"encoding/binary"
	randv2 "math/rand/v2"
	"sync"
	"sync/atomic"
)

type lockedPCGSource struct {
	mu  sync.Mutex
	pcg *randv2.PCG
}

func (s *lockedPCGSource) Uint64() uint64 {
	s.mu.Lock()
	v := s.pcg.Uint64()
	s.mu.Unlock()
	return v
}

func splitMix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

// Rand is a concurrency-safe, deterministic PRNG for simulated nodes and `-inject=rand` shims.
//
// Construct via NewRand(seed) — explicit pointer semantics ensure NewRand(0) is a valid
// deterministic seed 0 rather than an unset/unbound handle. All methods are safe for
// concurrent use by multiple goroutines, and Shuffle never holds its internal lock across
// swap callbacks (preventing re-entrancy deadlocks if swap calls rand.*).
type Rand struct {
	src lockedPCGSource
	r2  *randv2.Rand
}

var _ randv2.Source = (*Rand)(nil)

// NewRand constructs a deterministic *Rand seeded from seed (including seed == 0).
func NewRand(seed uint64) *Rand {
	s1 := splitMix64(seed)
	s2 := splitMix64(s1)
	r := &Rand{
		src: lockedPCGSource{
			pcg: randv2.NewPCG(s1, s2),
		},
	}
	r.r2 = randv2.New(&r.src)
	return r
}

// Uint64 returns a pseudo-random uint64, implementing math/rand/v2.Source.
func (r *Rand) Uint64() uint64 {
	return r.src.Uint64()
}

// Read fills p with deterministic pseudo-random bytes under the source lock and always
// returns len(p), nil. Safe for concurrent use alongside all other Rand methods.
func (r *Rand) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	r.src.mu.Lock()
	defer r.src.mu.Unlock()

	i := 0
	for ; i+8 <= len(p); i += 8 {
		binary.LittleEndian.PutUint64(p[i:i+8], r.src.pcg.Uint64())
	}
	if i < len(p) {
		var buf [8]byte
		binary.LittleEndian.PutUint64(buf[:], r.src.pcg.Uint64())
		copy(p[i:], buf[:])
	}
	return len(p), nil
}

// IntN returns a pseudo-random int in [0, n). Panics if n <= 0.
func (r *Rand) IntN(n int) int {
	return r.r2.IntN(n)
}

// Int64N returns a pseudo-random int64 in [0, n). Panics if n <= 0.
func (r *Rand) Int64N(n int64) int64 {
	return r.r2.Int64N(n)
}

// Float64 returns a pseudo-random float64 in [0.0, 1.0).
func (r *Rand) Float64() float64 {
	return r.r2.Float64()
}

// Perm returns a pseudo-random permutation of the integers in [0, n).
func (r *Rand) Perm(n int) []int {
	return r.r2.Perm(n)
}

// Shuffle pseudo-randomizes the order of n elements using swap.
// The internal lock is never held while invoking swap.
func (r *Rand) Shuffle(n int, swap func(i, j int)) {
	r.r2.Shuffle(n, swap)
}

type randBinding struct {
	id   uint64
	rand *Rand
}

var activeRand atomic.Pointer[randBinding]

// BindRand binds r as the process-wide fallback deterministic PRNG for code instrumented by
// `homun test -inject=rand` (used when the calling goroutine has no NodeEnv.Rand bound) and
// returns an idempotent unbind function (intended for `defer`).
//
// Panics if r is nil or if another *Rand is already bound (use sim.WithNode for multi-node
// or parallel tests).
func BindRand(r *Rand) (unbind func()) {
	if r == nil {
		panic("sim.BindRand: rand must not be nil")
	}
	injectMu.Lock()
	nextBindingID++
	b := &randBinding{id: nextBindingID, rand: r}
	if !activeRand.CompareAndSwap(nil, b) {
		injectMu.Unlock()
		panic("sim.BindRand: a Rand is already bound (unbind first or use sim.WithNode for multi-node/parallel tests)")
	}
	injectMu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			activeRand.CompareAndSwap(b, nil)
		})
	}
}

// BoundRand returns the currently bound fallback *Rand, or nil if unbound.
func BoundRand() *Rand {
	if b := activeRand.Load(); b != nil {
		return b.rand
	}
	return nil
}
