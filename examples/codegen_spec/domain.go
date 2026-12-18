// Package specdemo demonstrates zero-production-edit codegen with `github.com/ironpark/homun/spec`.
// Notice that this production file contains ZERO homun imports, ZERO `homun:"..."` struct tags,
// and ZERO `//go:generate` directives — all specs live in `*_test.go`.
package specdemo

import (
	"fmt"
	"io"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"
)

// Tier represents a customer membership tier.
type Tier string

// LineItem is a single item inside an Order.
type LineItem struct {
	SKU      string
	Quantity int
	PriceKRW int64
}

// Order is a domain aggregate containing both domain fields and an ungeneratable io.Reader.
type Order struct {
	ID         string
	Email      string
	Tier       Tier
	CouponCode string
	ClientIP   netip.Addr
	Items      []LineItem
	Timeout    time.Duration
	CreatedAt  time.Time
	Attachment io.Reader
	internalID int
}

// Page is a generic pagination wrapper.
type Page[T any] struct {
	Items []T
	Total int
}

// SessionID is an opaque handle allocated by SessionStore.Create.
type SessionID string

// SessionStore is a stateful interface whose spec is declared in domain_test.go.
type SessionStore interface {
	Create(user string) (SessionID, error)
	Get(id SessionID) (string, bool, error)
	Touch(id SessionID, ttl time.Duration) error
	Revoke(id SessionID) error
	Close() error
}

// MemSessionStore is a thread-safe in-memory implementation of SessionStore.
type MemSessionStore struct {
	mu       sync.Mutex
	sessions map[SessionID]string
}

var nextSessID atomic.Uint64

// NewMemSessionStore creates a new MemSessionStore.
func NewMemSessionStore() *MemSessionStore {
	return &MemSessionStore{sessions: make(map[SessionID]string)}
}

func (s *MemSessionStore) Create(user string) (SessionID, error) {
	id := SessionID(fmt.Sprintf("s-%d", nextSessID.Add(1)))
	s.mu.Lock()
	s.sessions[id] = user
	s.mu.Unlock()
	return id, nil
}

func (s *MemSessionStore) Get(id SessionID) (string, bool, error) {
	s.mu.Lock()
	u, ok := s.sessions[id]
	s.mu.Unlock()
	return u, ok, nil
}

func (s *MemSessionStore) Touch(id SessionID, _ time.Duration) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[id]; !ok {
		return fmt.Errorf("session %q not found", id)
	}
	return nil
}

func (s *MemSessionStore) Revoke(id SessionID) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sessions[id]; !ok {
		return fmt.Errorf("session %q not found", id)
	}
	delete(s.sessions, id)
	return nil
}

func (s *MemSessionStore) Close() error { return nil }
