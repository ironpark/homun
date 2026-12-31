package gen_test

import (
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestTimeEqualBoundsStripsMonotonic(t *testing.T) {
	now := time.Now()
	g := gen.Time(now, now)
	got := g.Example(1)
	if got != now.UTC().Round(0) {
		t.Fatalf("got %v, want %v", got, now.UTC().Round(0))
	}
}

func TestTimeStepFastPathAndTimeZoneReuse(t *testing.T) {
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	end := base.Add(48 * time.Hour)
	homun.Check(t, func(ht *homun.T) {
		v := ht.Draw("t", gen.TimeStep(base, end, time.Minute))
		if v.Before(base) || v.After(end) || v.Sub(base)%time.Minute != 0 {
			ht.Fatalf("invalid TimeStep value: %v", v)
		}
	}, homun.WithChecks(50), homun.WithSeed(1))

	tz := gen.TimeZone()
	if tz.Example(0) != time.UTC {
		t.Fatalf("zero tape TimeZone should be UTC")
	}
}

func TestStringRegexExpansionBudget(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic on excessive nested repeat expansion")
		}
	}()
	_ = gen.StringRegex(`(a{1000}){1000}`)
}
