package shop

//go:generate homun gen

import (
	"time"

	"github.com/ironpark/homun/spec"
)

func _(li *LineItem) {
	spec.Struct(li)
	spec.Len(&li.SKU, 3, 12)
	spec.Range(&li.Quantity, 1, 99)
	spec.Range(&li.PriceKRW, 100, 1_000_000)
}

func _(o *Order) {
	spec.Struct(o)
	spec.Len(&o.ID, 4, 16)
	spec.Regex(&o.Email, `^[a-z]{3,10}@[a-z]{3,8}\.(com|io)$`)
	spec.OneOf(&o.Tier, "FREE", "PRO", "ENTERPRISE")
	spec.Custom(&o.CouponCode, genCouponCode)
	spec.Len(&o.Items, 1, 5)
	spec.Range(&o.Timeout, time.Second, 30*time.Second)
	spec.Ignore(&o.internalID)
}

func _[T any](p *Page[T]) {
	spec.Struct(p)
	spec.Len(&p.Items, 0, 5)
	spec.Range(&p.Total, 0, 100)
}

func _(e *Event) {
	spec.Struct(e)
	spec.TimeRange(&e.CreatedAt, "2025-01-01", "2025-12-31")
}

func _(c Cache) {
	spec.Stateful(c)
}

func _[K comparable, V any](r Repository[K, V]) {
	spec.Stateful(r)
}

func _(b BlobStore) {
	spec.Stateful(b)
	spec.Skip(b.Close)
	spec.CustomArgs(b.Put)
}

func _(s SessionStore) {
	spec.Stateful(s)
	sessions := spec.Bundle("Sessions")
	sessions.Bind(s.Get, "id")
	sessions.Bind(s.Touch, "id")
	sessions.Bind(s.Revoke, "id")
}
