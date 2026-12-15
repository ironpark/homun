package shop

import (
	"bytes"
	"io"
	"slices"
	"sync"
	"time"
)

//go:generate homun gen -type=Page,Event -stateful=Repository,BlobStore -skip-methods=BlobStore.Close -custom-args=BlobStore.Put -out=repo_homun_test.go

// Digest is a fixed-length 16-byte content hash generated automatically by homun gen.
type Digest [16]byte

// Page is a generic pagination wrapper supported directly by homun gen.
type Page[T any] struct {
	Items []T `homun:"min_len=0,max_len=5"`
	Total int `homun:"min=0,max=100"`
}

// Event demonstrates fixed-length arrays and RFC3339/date-bounded time.Time tags.
type Event struct {
	Hash      Digest
	CreatedAt time.Time `homun:"min=2025-01-01,max=2025-12-31"`
}

// Repository is a generic stateful interface targeted by `homun gen -stateful=Repository`.
type Repository[K comparable, V any] interface {
	Put(k K, v V) error
	Get(k K) (V, bool)
	Delete(k K)
}

// MemRepository is a thread-safe in-memory Repository[K, V].
type MemRepository[K comparable, V any] struct {
	mu sync.Mutex
	m  map[K]V
}

// NewMemRepository constructs an empty MemRepository.
func NewMemRepository[K comparable, V any]() *MemRepository[K, V] {
	return &MemRepository[K, V]{m: make(map[K]V)}
}

func (r *MemRepository[K, V]) Put(k K, v V) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b, ok := any(v).([]byte); ok {
		r.m[k] = any(slices.Clone(b)).(V)
		return nil
	}
	r.m[k] = v
	return nil
}

func (r *MemRepository[K, V]) Get(k K) (V, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.m[k]
	return v, ok
}

func (r *MemRepository[K, V]) Delete(k K) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.m, k)
}

// BlobStore demonstrates -skip-methods=Close and -custom-args=Put for io.Reader parameters.
type BlobStore interface {
	Put(key string, body io.Reader) error
	Get(key string) ([]byte, bool)
	Close() error
}

// MemBlobStore is a thread-safe in-memory BlobStore.
type MemBlobStore struct {
	mu sync.Mutex
	m  map[string][]byte
}

// NewMemBlobStore constructs an empty MemBlobStore.
func NewMemBlobStore() *MemBlobStore {
	return &MemBlobStore{m: make(map[string][]byte)}
}

func (s *MemBlobStore) Put(key string, body io.Reader) error {
	data, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.m[key] = bytes.Clone(data)
	s.mu.Unlock()
	return nil
}

func (s *MemBlobStore) Get(key string) ([]byte, bool) {
	s.mu.Lock()
	v, ok := s.m[key]
	s.mu.Unlock()
	return bytes.Clone(v), ok
}

func (s *MemBlobStore) Close() error { return nil }
