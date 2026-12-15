package kvexample

import (
	"sync"
	"time"
)

// KVStore is a simple thread-safe in-memory key-value store with optional TTL.
type KVStore struct {
	mu    sync.Mutex
	items map[string]entry
}

type entry struct {
	val       int
	expiresAt time.Time
}

// NewKVStore creates an empty KVStore.
func NewKVStore() *KVStore {
	return &KVStore{items: make(map[string]entry)}
}

// Put stores val under key without expiration.
func (s *KVStore) Put(key string, val int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items[key] = entry{val: val}
}

// PutWithTTL stores val under key that expires after ttl.
func (s *KVStore) PutWithTTL(key string, val int, ttl time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.items[key] = entry{val: val, expiresAt: time.Now().Add(ttl)}
}

// Get returns the value for key if present and not expired.
func (s *KVStore) Get(key string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.items[key]
	if !ok {
		return 0, false
	}
	if !e.expiresAt.IsZero() && !time.Now().Before(e.expiresAt) {
		delete(s.items, key)
		return 0, false
	}
	return e.val, true
}

// Delete removes key from the store.
func (s *KVStore) Delete(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.items, key)
}

// Snapshot returns a copy of all non-expired entries.
func (s *KVStore) Snapshot() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now()
	out := make(map[string]int, len(s.items))
	for k, e := range s.items {
		if !e.expiresAt.IsZero() && !now.Before(e.expiresAt) {
			delete(s.items, k)
			continue
		}
		out[k] = e.val
	}
	return out
}
