package shop

import (
	"context"
	"net/netip"
	"sync"
	"time"
)

//go:generate homun gen -type=Order,LineItem -out=order_homun_test.go
//go:generate homun gen -stateful=Cache -out=cache_homun_test.go

// Tier represents a customer membership tier.
type Tier string

// LineItem is a single item inside an Order.
type LineItem struct {
	SKU      string `homun:"min_len=3,max_len=12"`
	Quantity int    `homun:"min=1,max=99"`
	PriceKRW int64  `homun:"min=100,max=1000000"`
}

// Order is a domain aggregate. Note that this production file imports zero
// homun packages — all generated generators live in order_homun_test.go.
type Order struct {
	ID         string `homun:"min_len=4,max_len=16"`
	Email      string `homun:"regex=^[a-z]{3,10}@[a-z]{3,8}\\.(com|io)$"`
	Tier       Tier   `homun:"oneof=FREE|PRO|ENTERPRISE"`
	CouponCode string `homun:"custom=genCouponCode"`
	ClientIP   netip.Addr
	Items      []LineItem    `homun:"min_len=1,max_len=5"`
	Timeout    time.Duration `homun:"min=1s,max=30s"`
	internalID int           `homun:"-"`
}

// TotalKRW computes the sum of Quantity * PriceKRW across all line items.
func (o Order) TotalKRW() int64 {
	var total int64
	for _, it := range o.Items {
		total += int64(it.Quantity) * it.PriceKRW
	}
	return total
}

// Cache is a simple key-value interface targeted by `homun gen -stateful=Cache`.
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
