package spec_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
)

type sampleTier string

type sampleStruct struct {
	ID      string
	Email   string
	Tier    sampleTier
	Count   int
	Ratio   float64
	Wave    complex128
	OptQty  *int
	NullQty sql.Null[int]
	Timeout time.Duration
	Created time.Time
	Items   []int
	Custom  string
	Ignored int
}

type sampleGeneric[T any] struct {
	Items []T
}

type sampleIface interface {
	Put(id string, v int) error
	Get(id string) (int, bool)
	Close() error
}

func genSampleCustom() homun.Gen[string] {
	return gen.StringAlphaNum(2, 4)
}

func _(s *sampleStruct) {
	spec.Struct(s, spec.Name("Sample"), spec.SkipUnexported())
	spec.Len(&s.ID, 1, 8)
	spec.MinLen(&s.Items, 0)
	spec.MaxLen(&s.Items, 4)
	spec.Regex(&s.Email, `^[a-z]+@example\.com$`)
	spec.OneOf(&s.Tier, "A", "B")
	spec.Range(&s.Count, 1, 10)
	spec.Min(&s.Ratio, 0.0)
	spec.Max(&s.Ratio, 1.0)
	spec.ComplexRange(&s.Wave, -1, 1, -2, 2)
	spec.Range(spec.Elem(&s.OptQty), 1, 10)
	spec.Range(spec.NullElem(&s.NullQty), 0, 100)
	spec.Range(&s.Timeout, time.Second, time.Minute)
	spec.TimeRange(&s.Created, "2025-01-01", "2025-12-31")
	spec.Custom(&s.Custom, genSampleCustom)
	spec.Ignore(&s.Ignored)
}

func _[T any](g *sampleGeneric[T]) {
	spec.Struct(g)
	spec.Len(&g.Items, 0, 5)
}

func _(g *sampleGeneric[int]) {
	spec.PtrStruct(g, spec.Name("SampleIntGenericPtr"), spec.SkipUnexported())
	spec.Len(&g.Items, 0, 3)
}

func _(i sampleIface) {
	spec.Stateful(i, spec.Name("SampleIface"))
	spec.Skip(i.Close)
	spec.CustomArgs(i.Put)
	pool := spec.Bundle("IDs")
	pool.Bind(i.Get, "id")
	pool.BindMixed(i.Get, "id")
}

func TestSpecStubsAreNoOps(t *testing.T) {
	var s sampleStruct
	spec.Struct(&s)
	spec.PtrStruct(&s, spec.Name("SamplePtr"), spec.SkipUnexported())
	spec.Ignore(&s.Ignored)
	spec.Range(&s.Count, 1, 2)
	spec.Min(&s.Count, 1)
	spec.Max(&s.Count, 2)
	spec.ComplexRange(&s.Wave, -1, 1, -2, 2)
	_ = spec.Elem(&s.OptQty)
	_ = spec.NullElem(&s.NullQty)
	spec.TimeRange(&s.Created, "2025-01-01", "2025-12-31")
	spec.TimeMin(&s.Created, "2025-01-01")
	spec.TimeMax(&s.Created, "2025-12-31")
	spec.Len(&s.ID, 1, 4)
	spec.MinLen(&s.ID, 1)
	spec.MaxLen(&s.ID, 4)
	spec.Regex(&s.Email, `^a$`)
	spec.OneOf(&s.Tier, "A")
	spec.Custom(&s.Custom, genSampleCustom)
	var i sampleIface
	spec.Stateful(i)
	spec.Skip(nil)
	spec.CustomArgs(nil)
	b := spec.Bundle("P")
	b.Bind(nil, "id")
	b.BindMixed(nil, "id")
}
