package ui

import (
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
)

// A negative cursor shows the complete trace. During playback the cursor
// indexes the filtered sequence, while phase advances only the current glyph.
type reveal struct {
	locale
	cursor *ggui.StateValue[int]
	phase  *ggui.TweenValue[float64]
}

func newReveal(lang locale) *reveal {
	return &reveal{lang, ggui.State(-1), ggui.Tween(1, 0).Easing(ggui.EaseLinear)}
}

func revealed[T any](rows []T, cursor int) []T {
	if cursor < 0 {
		return rows
	}
	return rows[:min(len(rows), cursor+1)]
}

func (a *reveal) rows(src ggui.Source[[]int]) ggui.Source[[]int] {
	return ggui.Combine(src, a.cursor, revealed[int])
}

// Finish the stroke early so the completed label has time to settle.
func (a *reveal) stroke(pc *ggui.Paint, row int) float64 {
	if pc.Get(a.cursor) != row {
		return 1
	}
	return ggui.EaseInOut(min(1, pc.Get(a.phase)/0.78))
}

// Rebuild the player when the visible sequence changes. Its timer belongs to
// the mounted sequence, so filtering or switching tabs stops playback.
func (a *reveal) eventPlayer(rows ggui.Source[[]int], selected *ggui.StateValue[int], offset *ggui.StateValue[float64], height float64) ggui.Widget {
	return ggui.View(rows, func(ids []int) ggui.Widget {
		if len(ids) == 0 {
			return ui.Caption(a.tr("No matching events"))
		}
		position := ggui.Map(selected, func(id int) int {
			i, ok := slices.BinarySearch(ids, id)
			if !ok {
				return -1
			}
			return i
		})
		return a.player(position, len(ids)-1, func(u ggui.UI, i int) {
			u.Set(selected, ids[i])
			u.Set(offset, max(0, float64(i-5)*height))
		})
	})
}

func withPlayer(view, controls ggui.Widget) ggui.Widget {
	return widget.Column(widget.Expanded(view), ui.Divider(), widget.Padding(controls, 8, 16)).Stretch()
}

func (a *reveal) player(position ggui.Source[int], last int, seek func(ggui.UI, int)) ggui.Widget {
	return ggui.Component(func(b ggui.Build) ggui.Widget {
		port := b.Port()
		// A selection made outside the player (e.g. clicking a row) pauses it.
		playing := ggui.State(false)
		speed := ggui.State("1×")

		type tick struct {
			pos     int
			running bool
			rate    string
		}
		clock := ggui.Combine3(position, playing, speed, func(i int, on bool, s string) tick { return tick{i, on, s} })
		showAll := func(u ggui.UI) {
			u.Set(playing, false)
			u.Set(a.cursor, -1)
			a.phase.Jump(1)
		}
		start := func(u ggui.UI, i int) {
			seek(u, i)
			a.phase.Jump(0)
			u.Set(a.cursor, i)
			u.Set(playing, true)
		}
		// A fresh filter can have the same position as the previous one.
		fresh := true
		b.Watch(clock, func(u ggui.UI, t tick) ggui.Cleanup {
			cursor := u.Peek(a.cursor)
			if fresh || (cursor >= 0 && cursor != t.pos) {
				fresh = false
				showAll(u)
				return nil
			}
			if !t.running {
				return nil
			}
			period := stepDuration(t.rate)
			fraction := u.Peek(a.phase)
			a.phase.Jump(fraction)
			delay := time.Duration(float64(period) * (1 - fraction))
			a.phase.Duration(delay)
			u.Set(a.phase, 1.0)
			cancelled := false
			timer := time.AfterFunc(delay, func() {
				port.Post(func(u ggui.UI) {
					if cancelled || u.Peek(clock) != t {
						return
					}
					if t.pos == last {
						showAll(u)
						return
					}
					start(u, t.pos+1)
				})
			})
			return func() {
				cancelled = true
				timer.Stop()
			}
		})
		toggle := func(u ggui.UI) {
			if u.Peek(playing) {
				a.phase.Jump(u.Peek(a.phase))
				u.Set(playing, false)
				return
			}
			i := u.Peek(position)
			if i >= 0 && u.Peek(a.cursor) == i && u.Peek(a.phase) < 1 {
				u.Set(playing, true)
				return
			}
			if i < 0 || i == last {
				i = 0
			}
			start(u, i)
		}
		manual := func(u ggui.UI, i int) {
			i = max(0, min(i, last))
			u.Set(playing, false)
			a.phase.Jump(1)
			if u.Peek(a.cursor) >= 0 {
				u.Set(a.cursor, i)
			}
			seek(u, i)
		}
		binding := ggui.Bind(func(r ggui.Read) float64 { return float64(max(0, r.Get(position))) }, func(u ggui.UI, v float64) { manual(u, int(math.Round(v))) })
		return a.playBar(playerBar{
			playing: playing, speed: speed, toggle: toggle, showAll: showAll,
			full: ggui.Map(a.cursor, func(i int) bool { return i < 0 }),
			prev: func(u ggui.UI) {
				i := u.Peek(position)
				if i < 0 {
					manual(u, last)
					return
				}
				manual(u, i-1)
			},
			next: func(u ggui.UI) {
				i := u.Peek(position)
				if i < 0 {
					manual(u, 0)
					return
				}
				manual(u, i+1)
			},
			prevKey: "up", nextKey: "down",
			slider: ui.Slider(binding, 0, float64(last)).Step(1).Name(a.tr("Event playback")),
			count: ggui.Map(position, func(i int) string {
				if i < 0 {
					return fmt.Sprintf("— / %d", last+1)
				}
				return fmt.Sprintf("%d / %d", i+1, last+1)
			}),
		})
	})
}

func stepDuration(rate string) time.Duration {
	return map[string]time.Duration{"0.5×": 1600, "1×": 800, "2×": 400, "4×": 200}[rate] * time.Millisecond
}

type playerBar struct {
	playing, full               ggui.Source[bool]
	speed                       *ggui.StateValue[string]
	toggle, prev, next, showAll ggui.Action
	prevKey, nextKey            string
	slider                      ggui.Widget
	count                       ggui.Source[string]
}

func (l locale) playBar(bar playerBar) ggui.Widget {
	controls := widget.Row(
		widget.Box(ggui.View(bar.playing, func(on bool) ggui.Widget {
			label := "Play"
			if on {
				label = "Pause"
			}
			return ui.Button(l.tr(label), bar.toggle).Shortcut("space")
		})).Width(78),
		ui.ButtonGroup(
			ui.Button(l.tr("Prev"), bar.prev).Outline().Shortcut(bar.prevKey),
			ui.Button(l.tr("Next"), bar.next).Outline().Shortcut(bar.nextKey),
		),
		ui.Button(l.tr("Show all"), bar.showAll).Outline().BindDisabled(bar.full),
		widget.Expanded(bar.slider),
		ui.MonoOf(bar.count),
		ui.ToggleGroup(bar.speed).Options([]string{"0.5×", "1×", "2×", "4×"}).Name(l.tr("Playback speed")),
	).Gap(12).Align(widget.AlignCenter)
	return widget.Shortcut(controls, ggui.MustChord("k"), func() { ggui.RunAction(bar.toggle) })
}
