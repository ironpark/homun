package ui

import (
	"fmt"
	"sort"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
)

// Operation times and the playhead share one scale. BestPrefix describes a
// valid serialization, whose calls and returns need not be in time order.
type linearClock struct {
	m    *model
	head *ggui.TweenValue[float64]
	*linearLayout
	stops     []float64
	following bool
}

func newLinearClock(m *model) *linearClock {
	lin := m.doc.Linearize
	c := &linearClock{m: m, linearLayout: m.linear, head: ggui.Tween(1, 0).Easing(ggui.EaseLinear)}
	returns := make(map[int]time.Duration, len(lin.Operations))
	for _, op := range lin.Operations {
		returns[op.Idx] = max(op.Call, op.Return)
	}
	// Seek to the earliest time by which the entire requested prefix
	// has returned. Nested calls can share a stop.
	c.stops = []float64{0}
	for _, id := range lin.BestPrefix {
		c.stops = append(c.stops, max(c.stops[len(c.stops)-1], c.fraction(returns[id])))
	}
	return c
}

func (c *linearClock) stepAt(pos float64) int {
	if pos <= 0 {
		return 0
	}
	return sort.Search(len(c.stops), func(i int) bool { return c.stops[i] > pos }) - 1
}

func (c *linearClock) pauseAt(pos float64) {
	c.following = false
	c.head.Jump(pos)
}

func (c *linearClock) seek(u ggui.UI, pos float64) {
	pos = min(1, max(0, pos))
	c.pauseAt(pos)
	c.m.setPrefixStep(u, c.stepAt(pos))
}

func (c *linearClock) step(u ggui.UI, delta int) {
	if len(c.stops) == 1 {
		c.seek(u, u.Peek(c.head)+float64(delta)/float64(max(1, len(c.m.doc.Linearize.Operations))))
		return
	}
	i := u.Peek(c.m.PrefixStep) + delta
	if i < 0 || i >= len(c.stops) {
		c.seek(u, float64(max(0, delta)))
		return
	}
	c.pauseAt(c.stops[i])
	c.m.setPrefixStep(u, i)
}

func (c *linearClock) controls() ggui.Widget {
	m := c.m
	if len(m.doc.Linearize.Operations) == 0 {
		return ui.Caption(m.tr("No matching events"))
	}
	return ggui.Component(func(b ggui.Build) ggui.Widget {
		speed := ggui.State("1×")
		steps := len(c.stops) - 1
		periods := steps
		if periods == 0 {
			periods = len(m.doc.Linearize.Operations)
		}
		// A single linear tween traverses calls, idle gaps and overlapping
		// operations. Speed changes preserve the exact time already reached.
		run := func(u ggui.UI, rate string) {
			pos := u.Peek(c.head)
			c.head.Jump(pos)
			duration := time.Duration(float64(stepDuration(rate)) * float64(periods) * (1 - pos))
			c.head.Duration(duration)
			c.following = true
			u.Set(c.head, 1.0)
			// Reduced motion can finish without emitting an intermediate frame.
			if !c.head.Running() {
				c.seek(u, 1)
			}
		}
		toggle := func(u ggui.UI) {
			if c.head.Running() {
				c.pauseAt(u.Peek(c.head))
				return
			}
			if u.Peek(c.head) >= 1 {
				c.seek(u, 0)
			}
			run(u, u.Peek(speed))
		}
		b.Watch(speed, func(u ggui.UI, rate string) ggui.Cleanup {
			if c.head.Running() {
				run(u, rate)
			}
			return nil
		})
		completed := ggui.Map(c.head, c.stepAt)
		b.Watch(completed, func(u ggui.UI, i int) ggui.Cleanup {
			// Explicit step selection takes precedence at tied return times.
			if c.following && i != u.Peek(m.PrefixStep) {
				// Keep the lanes still during playback. Manual steps scroll
				// to the selected worker.
				u.Set(m.PrefixStep, i)
				if i > 0 {
					u.Set(m.SelectedOp, m.doc.Linearize.BestPrefix[i-1])
				}
			}
			return nil
		})
		binding := ggui.Bind(func(r ggui.Read) float64 { return r.Get(c.head) }, c.seek)
		count := ggui.Map(m.PrefixStep, func(i int) string { return fmt.Sprintf(m.tr("BestPrefix %d / %d"), i, steps) })
		if steps == 0 {
			count = ggui.Map(c.head, func(pos float64) string { return fmt.Sprintf("%.0f%%", pos*100) })
		}
		return m.playBar(playerBar{
			playing: c.head.RunningSource(), speed: speed, toggle: toggle,
			prev: func(u ggui.UI) { c.step(u, -1) }, next: func(u ggui.UI) { c.step(u, 1) },
			prevKey: "left", nextKey: "right",
			showAll: func(u ggui.UI) { c.seek(u, 1) },
			full:    ggui.Map(c.head, func(x float64) bool { return x >= 1 }),
			slider:  ui.Slider(binding, 0, 1).Step(0).Name(m.tr("BestPrefix playback")),
			count:   count,
		})
	})
}
