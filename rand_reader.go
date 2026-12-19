package homun

import (
	"encoding/binary"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"sync"

	"github.com/ironpark/homun/internal/tape"
)

type lockedChaCha8Reader struct {
	mu  sync.Mutex
	rng *rand.ChaCha8
}

func (r *lockedChaCha8Reader) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.rng.Read(p)
}

func (s *Source) drawRandSeed() [32]byte {
	var seed [32]byte
	for i := range 4 {
		binary.LittleEndian.PutUint64(seed[i*8:(i+1)*8], s.DrawUint64(math.MaxUint64))
	}
	return seed
}

// RandReader returns a deterministic, concurrency-safe io.Reader backed by ChaCha8
// seeded from 4 Choice-Tape uint64 draws (32 bytes, little-endian).
//
// Suitable for deterministic crypto key generation, nonces, UUIDs, and streaming byte
// payloads that must replay identically under HOMUN_REPLAY while keeping the Choice-Tape
// compact (4 choices total). An all-zero tape deterministically produces an all-zero
// 32-byte seed.
func (s *Source) RandReader() io.Reader {
	seed := s.drawRandSeed()
	return &lockedChaCha8Reader{rng: rand.NewChaCha8(seed)}
}

// RandReader returns a deterministic, concurrency-safe io.Reader backed by ChaCha8
// seeded from 4 Choice-Tape uint64 draws (32 bytes, little-endian) and records a
// compact draw log entry for counterexample reporting.
func (t *T) RandReader() io.Reader {
	id := t.src.inner.BeginSpan(tape.SpanLabel, "rand_reader")
	seed := t.src.drawRandSeed()
	t.src.inner.EndSpan(id)

	t.mu.Lock()
	t.drawn = append(t.drawn, drawnEntry{
		label: "rand_reader",
		val:   fmt.Sprintf("chacha8(%x)", seed[:8]),
	})
	t.mu.Unlock()
	return &lockedChaCha8Reader{rng: rand.NewChaCha8(seed)}
}
