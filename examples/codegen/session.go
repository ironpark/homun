package shop

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

//go:generate homun gen -stateful=SessionStore -bundle=Sessions:Get.id,Touch.id,Revoke.id -out=session_homun_test.go

// SessionID is an opaque handle allocated by SessionStore.Create.
type SessionID string

// ErrSessionNotFound is returned when Touch or Revoke targets an unknown or already-revoked session.
var ErrSessionNotFound = errors.New("session not found")

// SessionStore is a stateful session registry targeted by
// `homun gen -stateful=SessionStore -bundle=Sessions:Get.id,Touch.id,Revoke.id`.
type SessionStore interface {
	Create(user string) (SessionID, error)
	Get(id SessionID) (string, bool, error)
	Touch(id SessionID, ttl time.Duration) error
	Revoke(id SessionID) error
}

type sessionEntry struct {
	user string
	ttl  time.Duration
}

// MemSessionStore is a thread-safe in-memory implementation of SessionStore.
// Each Create allocates a globally unique monotonic SessionID so RunParallel retries
// exercise automatic bundle handle rebinding across fresh SUT instances.
type MemSessionStore struct {
	mu       sync.Mutex
	sessions map[SessionID]sessionEntry
}

var nextGlobalSessionID atomic.Uint64

// NewMemSessionStore constructs an empty MemSessionStore.
func NewMemSessionStore() *MemSessionStore {
	return &MemSessionStore{sessions: make(map[SessionID]sessionEntry)}
}

func (s *MemSessionStore) Create(user string) (SessionID, error) {
	id := SessionID(fmt.Sprintf("sess-%d", nextGlobalSessionID.Add(1)))
	s.mu.Lock()
	s.sessions[id] = sessionEntry{user: user, ttl: time.Minute}
	s.mu.Unlock()
	return id, nil
}

func (s *MemSessionStore) Get(id SessionID) (string, bool, error) {
	s.mu.Lock()
	ent, ok := s.sessions[id]
	s.mu.Unlock()
	if !ok {
		return "", false, nil
	}
	return ent.user, true, nil
}

func (s *MemSessionStore) Touch(id SessionID, ttl time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	ent, ok := s.sessions[id]
	if !ok {
		return ErrSessionNotFound
	}
	ent.ttl = ttl
	s.sessions[id] = ent
	return nil
}

func (s *MemSessionStore) Revoke(id SessionID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[id]; !ok {
		return ErrSessionNotFound
	}
	delete(s.sessions, id)
	return nil
}
