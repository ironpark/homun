package shop

import (
	"context"
	"net/netip"
	"sync"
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

// Order is a domain aggregate. Note that this production file contains zero homun
// imports, zero struct tags, and zero //go:generate directives — all specs live in *_test.go.
type Order struct {
	ID         string
	Email      string
	Tier       Tier
	CouponCode string
	ClientIP   netip.Addr
	Items      []LineItem
	Timeout    time.Duration
	internalID int
}

// TotalKRW computes the sum of Quantity * PriceKRW across all line items.
func (o Order) TotalKRW() int64 {
	var total int64
	for _, it := range o.Items {
		total += int64(it.Quantity) * it.PriceKRW
	}
	return total
}

// Cache is a simple key-value interface targeted by `spec.Stateful` in homun_spec_test.go.
type Cache interface {
	Set(ctx context.Context, key string, val int) error
	Get(ctx context.Context, key string) (int, bool)
	Delete(ctx context.Context, key string)
}

// MemCache is a thread-safe in-memory implementation of Cache.
type MemCache struct {
	mu   sync.Mutex
	data map[string]int
}

// NewMemCache creates a new MemCache.
func NewMemCache() *MemCache {
	return &MemCache{data: make(map[string]int)}
}

func (c *MemCache) Set(_ context.Context, key string, val int) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data[key] = val
	return nil
}

func (c *MemCache) Get(_ context.Context, key string) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.data[key]
	return v, ok
}

func (c *MemCache) Delete(_ context.Context, key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.data, key)
}
