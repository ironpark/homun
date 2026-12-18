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
func (t *Timer) Stop() bool {
	if t == nil {
		return false
	}
	if t.simTmr != nil {
		return t.simTmr.Stop()
	}
	return t.stdTmr.Stop()
}

// Reset changes the timer to expire after duration d.
func (t *Timer) Reset(d stdtime.Duration) bool {
	if t == nil {
		return false
	}
	if t.simTmr != nil {
		return t.simTmr.Reset(d)
	}
	return t.stdTmr.Reset(d)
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
