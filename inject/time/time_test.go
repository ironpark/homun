package time_test

import (
	"testing"
	"testing/synctest"
	stdtime "time"

	injecttime "github.com/ironpark/homun/inject/time"
	"github.com/ironpark/homun/sim"
)

func TestInjectTimeBoundAndUnbound(t *testing.T) {
	// Unbound fallback sanity check.
	start := injecttime.Now()
	if injecttime.Since(start) < 0 {
		t.Fatalf("Since should be >= 0")
	}
	if injecttime.Until(start.Add(stdtime.Second)) <= 0 {
		t.Fatalf("Until future should be > 0")
	}
	tm := injecttime.NewTimer(stdtime.Hour)
	if !tm.Stop() {
		t.Fatalf("expected unbound timer Stop() == true")
	}
	var nilTimer *injecttime.Timer
	if nilTimer.Stop() || nilTimer.Reset(stdtime.Second) {
		t.Fatalf("nil Timer Stop/Reset must return false")
	}

	// Bound sim.NodeClock inside synctest bubble.
	synctest.Test(t, func(t *testing.T) {
		clk := sim.NewClock(sim.ClockConfig{Nodes: []sim.NodeID{"n0"}})
		defer clk.Close()
		nc := clk.Node("n0")
		defer sim.BindClock(nc)()

		clk.SetRate("n0", 0.5)
		trueStart := stdtime.Now()
		localStart := injecttime.Now()
		injecttime.Sleep(100 * stdtime.Millisecond)

		if got := stdtime.Since(trueStart); got != 200*stdtime.Millisecond {
			t.Fatalf("trueElapsed = %v, want 200ms", got)
		}
		if got := injecttime.Since(localStart); got != 100*stdtime.Millisecond {
			t.Fatalf("localElapsed = %v, want 100ms", got)
		}

		clk.JumpWall("n0", -500*stdtime.Millisecond)
		afterJump := injecttime.Now()
		if got := afterJump.Sub(localStart); got != -400*stdtime.Millisecond {
			t.Fatalf("afterJump - localStart = %v, want -400ms", got)
		}
		if got := injecttime.Until(afterJump.Add(250 * stdtime.Millisecond)); got != 250*stdtime.Millisecond {
			t.Fatalf("Until = %v, want 250ms", got)
		}

		simT := injecttime.NewTimer(50 * stdtime.Millisecond)
		if !simT.Reset(40 * stdtime.Millisecond) {
			t.Fatalf("expected Reset on active timer == true")
		}
		select {
		case <-simT.C:
		case <-injecttime.After(200 * stdtime.Millisecond):
			t.Fatalf("Timer did not fire before After")
		}
		if simT.Stop() {
			t.Fatalf("expected Stop on fired timer == false")
		}
	})
}
