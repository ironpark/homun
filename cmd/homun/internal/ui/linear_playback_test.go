package ui

import (
	"math"
	"slices"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

func TestLinearClockNestedAndOverlappingCalls(t *testing.T) {
	lin := &LinearizeTrace{BestPrefix: []int{3, 1, 0}, Operations: []LinearizeOp{
		{Idx: 0, Call: 50, Return: 80},
		{Idx: 1, Call: 20, Return: 30},
		{Idx: 3, Call: 10, Return: 60},
		{Idx: 5, Call: 50, Return: 100, Incomplete: true},
	}}
	var c *linearClock
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m := newModel(&Document{Linearize: lin})
		c = newLinearClock(m)
		return theme.Provide(appTheme(m), c.controls())
	}, ggui.Sz(1100, 90))
	defer p.Close()
	p.Frame()
	if !slices.Equal(c.stops, []float64{0, .6, .6, .8}) || c.stepAt(.599) != 0 || c.stepAt(.6) != 2 {
		t.Fatalf("unexpected prefix boundaries %v", c.stops)
	}
	p.Key("left")
	p.Key("left")
	if p.Read(c.head) != .6 || p.Read(c.m.PrefixStep) != 1 {
		t.Fatal("step through tied returns")
	}
	p.Key("right")
	if p.Read(c.head) != .6 || p.Read(c.m.SelectedOp) != 1 {
		t.Fatal("next step with same return time")
	}
}

func TestLinearClockPlayAndPause(t *testing.T) {
	var c *linearClock
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m := newModel(DemoDocument())
		c = newLinearClock(m)
		return theme.Provide(appTheme(m), c.controls())
	}, ggui.Sz(1100, 90))
	defer p.Close()
	p.StrictDiagnostics(t)
	p.SetReducedMotion(false)
	p.Advance(0)
	p.Tap("Play")
	p.Advance(0)
	for i := 1; i <= 12; i++ {
		p.Advance(100 * time.Millisecond)
		if x := p.Read(c.head); math.Abs(x-float64(i)/32) > .005 {
			t.Fatalf("playhead at %d: %f", i, x)
		}
	}
	p.Tap("Pause")
	frozen := p.Read(c.head)
	p.Advance(400 * time.Millisecond)
	if p.Read(c.head) != frozen {
		t.Fatal("playhead moved on pause")
	}
	p.Tap("Play")
	p.Advance(0)
	p.Tap("2×")
	p.Advance(0)
	p.Advance(200 * time.Millisecond)
	if x := p.Read(c.head); math.Abs(x-frozen-.125) > .005 {
		t.Fatalf("speed change at %f: %f", frozen, x)
	}
	p.Advance(time.Second)
	if p.Read(c.head) != 1 || p.Read(c.m.PrefixStep) != 4 {
		t.Fatal("did not reach end of history")
	}
	p.SetReducedMotion(true)
	p.Tap("Play")
	p.Advance(0)
	if p.Read(c.head) != 1 || p.Read(c.m.PrefixStep) != 4 {
		t.Fatalf("reduced motion at %v, prefix %d", p.Read(c.head), p.Read(c.m.PrefixStep))
	}
}

func TestSchedEntrance(t *testing.T) {
	center := ggui.Pt(34, 52)
	for _, phase := range []float64{0, .2, .4, .5, 1} {
		opts := schedEntrance(ggui.Rect{}, center, phase)
		if opts.About != center || opts.Scale < .8 || opts.Scale > 1 || math.Abs(opts.Scale-(1-.2*opts.Fade)) > 1e-8 {
			t.Fatalf("phase %f: %+v", phase, opts)
		}
		if phase == 0 && opts.Fade != 1 || phase >= .5 && opts.Fade != 0 {
			t.Fatalf("fade at %f: %f", phase, opts.Fade)
		}
	}
}
