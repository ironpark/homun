package specdemo_test

import (
	"testing"

	"github.com/ironpark/homun"
	specdemo "github.com/ironpark/homun/examples/codegen_spec"
	"github.com/ironpark/homun/spec"
)

func _(li *specdemo.LineItem) {
	spec.Struct(li, spec.Name("ExtLineItem"))
	spec.Len(&li.SKU, 2, 8)
	spec.Range(&li.Quantity, 1, 10)
}

func _(o *specdemo.Order) {
	spec.Struct(o, spec.Name("ExtOrder"), spec.SkipUnexported())
	spec.Len(&o.ID, 4, 8)
	spec.Ignore(&o.Attachment)
	spec.Len(&o.Items, 0, 3)
}

func TestExternalPackageSpec(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		o := t.Draw("extOrder", DefaultExtOrderGens().Gen())
		if len(o.ID) < 4 || len(o.ID) > 8 || len(o.Items) > 3 {
			t.Fatalf("unexpected external order: %+v", o)
		}
	}, homun.WithChecks(30))
}
