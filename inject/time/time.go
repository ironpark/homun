// Package time is a stdlib-shaped shim used by `homun test -inject=time` overlays to route
// clock and timer operations to a bound *sim.NodeClock (with transparent fallback to Go's
// real stdlib time package when unbound).
//
// Its exported type and function names intentionally match Go's standard time package so
// overlay instrumentation requires only a qualifier swap (preserving embedded field names
// such as `struct{ *time.Timer }` and exact line numbers).
package time

import (
	stdtime "time"

	"github.com/ironpark/homun/internal/injectrt"
	"github.com/ironpark/homun/sched"
	"github.com/ironpark/homun/sim"
)

func currentClock() *sim.NodeClock {
	hooks := injectrt.GetClockHooks()
	if hooks == nil || hooks.CurrentClock == nil {
		return nil
	}
	c := hooks.CurrentClock()
	if c == nil {
		return nil
	}
	return c.(*sim.NodeClock)
}

// Timer is a drop-in replacement for *time.Timer used by `homun test -inject=time` overlays.
// Its exported C channel matches *time.Timer's field layout so `<-t.C` compiles unmodified.
type Timer struct {
	C      <-chan stdtime.Time
	simTmr *sim.Timer
	stdTmr *stdtime.Timer
}

// Stop prevents the timer from firing and drains any unread tick.
// Panics if t is nil or uninitialized (matching Go 1.27 time.Timer.Stop).
func (t *Timer) Stop() bool {
	if t == nil {
		panic("time: Stop called on nil Timer")
	}
	if t.simTmr != nil {
		return t.simTmr.Stop()
	}
	if t.stdTmr != nil {
		return t.stdTmr.Stop()
	}
	panic("time: Stop called on uninitialized Timer")
}

// Reset changes the timer to expire after duration d.
// Panics if t is nil or uninitialized (matching Go 1.27 time.Timer.Reset).
func (t *Timer) Reset(d stdtime.Duration) bool {
	if t == nil {
		panic("time: Reset called on nil Timer")
	}
	if t.simTmr != nil {
		return t.simTmr.Reset(d)
	}
	if t.stdTmr != nil {
		return t.stdTmr.Reset(d)
	}
	panic("time: Reset called on uninitialized Timer")
}

// Now routes time.Now to the bound *sim.NodeClock or falls back to real time.Now.
func Now() stdtime.Time {
	if nc := currentClock(); nc != nil {
		return nc.Now()
	}
	return stdtime.Now()
}

// Since routes time.Since to the bound *sim.NodeClock (wall-clock delta) or falls back to real time.Since.
func Since(t stdtime.Time) stdtime.Duration {
	if nc := currentClock(); nc != nil {
		return nc.Now().Sub(t)
	}
	return stdtime.Since(t)
}

// Until routes time.Until to the bound *sim.NodeClock (wall-clock delta) or falls back to real time.Until.
func Until(t stdtime.Time) stdtime.Duration {
	if nc := currentClock(); nc != nil {
		return t.Sub(nc.Now())
	}
	return stdtime.Until(t)
}

// Sleep routes time.Sleep to the bound *sim.NodeClock or falls back to real time.Sleep.
func Sleep(d stdtime.Duration) {
	if nc := currentClock(); nc != nil {
		nc.Sleep(d)
		return
	}
	stdtime.Sleep(d)
}

// After routes time.After to the bound *sim.NodeClock or falls back to real time.After.
func After(d stdtime.Duration) <-chan stdtime.Time {
	if nc := currentClock(); nc != nil {
		return nc.After(d)
	}
	return stdtime.After(d)
}

// NewTimer routes time.NewTimer to the bound *sim.NodeClock or falls back to real time.NewTimer.
func NewTimer(d stdtime.Duration) *Timer {
	if nc := currentClock(); nc != nil {
		tm := nc.NewTimer(d)
		return &Timer{C: tm.C(), simTmr: tm}
	}
	tm := stdtime.NewTimer(d)
	return &Timer{C: tm.C, stdTmr: tm}
}

// AfterFunc routes time.AfterFunc to the bound *sim.NodeClock or falls back to real time.AfterFunc.
// Non-nil callbacks are wrapped with sched.Tracked (which also preserves sim.NodeEnv inheritance)
// so callbacks run deterministically inside active sched.Run bubbles and NodeEnv contexts.
func AfterFunc(d stdtime.Duration, f func()) *Timer {
	wrapped := f
	if f != nil {
		wrapped = sched.Tracked(f)
	}
	if nc := currentClock(); nc != nil {
		tm := nc.AfterFunc(d, wrapped)
		return &Timer{C: nil, simTmr: tm}
	}
	tm := stdtime.AfterFunc(d, wrapped)
	return &Timer{C: nil, stdTmr: tm}
}

// Ticker is a drop-in replacement for *time.Ticker used by `homun test -inject=time` overlays.
type Ticker struct {
	C      <-chan stdtime.Time
	simTkr *sim.Ticker
	stdTkr *stdtime.Ticker
}

// Stop turns off the ticker without closing C. Safe on non-nil zero/stopped Tickers
// (matching Go 1.27 time.Ticker.Stop / issue 21874); panics on a nil Ticker.
func (t *Ticker) Stop() {
	if t == nil {
		panic("time: Stop called on nil Ticker")
	}
	if t.simTkr != nil {
		t.simTkr.Stop()
		return
	}
	if t.stdTkr != nil {
		t.stdTkr.Stop()
	}
}

// Reset stops the ticker and resets its period to d (> 0).
// Checks d <= 0 before checking receiver initialization (matching Go 1.27 time.Ticker.Reset).
func (t *Ticker) Reset(d stdtime.Duration) {
	if d <= 0 {
		panic("non-positive interval for Ticker.Reset")
	}
	if t == nil {
		panic("time: Reset called on nil Ticker")
	}
	if t.simTkr != nil {
		t.simTkr.Reset(d)
		return
	}
	if t.stdTkr != nil {
		t.stdTkr.Reset(d)
		return
	}
	panic("time: Reset called on uninitialized Ticker")
}

// NewTicker routes time.NewTicker to the bound *sim.NodeClock or falls back to real time.NewTicker.
func NewTicker(d stdtime.Duration) *Ticker {
	if nc := currentClock(); nc != nil {
		tk := nc.NewTicker(d)
		return &Ticker{C: tk.C(), simTkr: tk}
	}
	tk := stdtime.NewTicker(d)
	return &Ticker{C: tk.C, stdTkr: tk}
}

// Tick routes time.Tick to NewTicker(d).C (returning nil if d <= 0, matching stdlib time.Tick).
func Tick(d stdtime.Duration) <-chan stdtime.Time {
	if d <= 0 {
		return nil
	}
	return NewTicker(d).C
}
