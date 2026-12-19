package time_test

import (
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	stdtime "time"

	injecttime "github.com/ironpark/homun/inject/time"
	"github.com/ironpark/homun/sim"
)

func assertPanicsContains(t *testing.T, wantSub string, fn func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil {
			t.Fatalf("expected panic containing %q, got no panic", wantSub)
		}
		got := fmt.Sprint(r)
		if !strings.Contains(got, wantSub) {
			t.Fatalf("panic = %q, want substring %q", got, wantSub)
		}
	}()
	fn()
}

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

func TestInjectTimeTimerAndTickerPanicOrderParity(t *testing.T) {
	var nilTimer *injecttime.Timer
	var zeroTimer injecttime.Timer
	assertPanicsContains(t, "nil Timer", func() { nilTimer.Stop() })
	assertPanicsContains(t, "nil Timer", func() { nilTimer.Reset(stdtime.Second) })
	assertPanicsContains(t, "time: Stop called on uninitialized Timer", func() { zeroTimer.Stop() })
	assertPanicsContains(t, "time: Reset called on uninitialized Timer", func() { zeroTimer.Reset(stdtime.Second) })

	// Verify stdlib parity for uninitialized Timer.
	var stdZeroTimer stdtime.Timer
	assertPanicsContains(t, "time: Stop called on uninitialized Timer", func() { stdZeroTimer.Stop() })
	assertPanicsContains(t, "time: Reset called on uninitialized Timer", func() { stdZeroTimer.Reset(stdtime.Second) })

	var nilTicker *injecttime.Ticker
	var zeroTicker injecttime.Ticker
	assertPanicsContains(t, "nil Ticker", func() { nilTicker.Stop() })
	// Non-nil zero-value Ticker.Stop is a safe no-op (matching Go 1.27 src/time/tick.go, issue 21874).
	zeroTicker.Stop()

	// Ticker.Reset checks d <= 0 BEFORE checking nil or uninitialized receiver (matching Go 1.27 src/time/tick.go:66-72).
	assertPanicsContains(t, "non-positive interval", func() { nilTicker.Reset(0) })
	assertPanicsContains(t, "non-positive interval", func() { nilTicker.Reset(-stdtime.Millisecond) })
	assertPanicsContains(t, "non-positive interval", func() { zeroTicker.Reset(0) })
	assertPanicsContains(t, "non-positive interval", func() { zeroTicker.Reset(-stdtime.Millisecond) })
	assertPanicsContains(t, "nil Ticker", func() { nilTicker.Reset(stdtime.Second) })
	assertPanicsContains(t, "uninitialized", func() { zeroTicker.Reset(stdtime.Second) })

	// Verify stdlib parity for Ticker.
	var stdNilTicker *stdtime.Ticker
	var stdZeroTicker stdtime.Ticker
	stdZeroTicker.Stop()
	assertPanicsContains(t, "non-positive interval", func() { stdNilTicker.Reset(0) })
	assertPanicsContains(t, "non-positive interval", func() { stdZeroTicker.Reset(0) })
	assertPanicsContains(t, "uninitialized", func() { stdZeroTicker.Reset(stdtime.Second) })

	// Active unbound Ticker.Reset(<=0) also panics with non-positive interval.
	tk := injecttime.NewTicker(stdtime.Hour)
	defer tk.Stop()
	assertPanicsContains(t, "non-positive interval", func() { tk.Reset(0) })
	assertPanicsContains(t, "non-positive interval", func() { tk.Reset(-stdtime.Second) })
}
