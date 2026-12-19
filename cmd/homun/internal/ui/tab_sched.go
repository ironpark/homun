package ui

import (
	"fmt"
	"slices"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"
)

func buildSchedTab(m *model) ggui.Widget {
	if m.doc.Sched == nil {
		return ui.Card(ui.EmptyState(m.tr("No Concurrency trace loaded"), m.tr("Run a sched.Run test with HOMUN_TRACE_JSON or run `homun ui -demo`."))).Pad(24)
	}
	tr := m.doc.Sched

	filters := ui.ToggleGroup(m.SchedFilter).
		Options([]string{"All", "Preemptions", "Locks", "Blocked", "Deadlock"}).
		Format(m.tr).Name(m.tr("Schedule event filter")).
		OnChange(func(string) {
			ggui.RunAction(func(u ggui.UI) {
				rows := u.Peek(m.VisibleSchedIndices)
				if len(rows) == 0 {
					u.Set(m.SelectedSchedEvent, -1)
					u.Set(m.SchedOffset, 0)
					return
				}
				cur := u.Peek(m.SelectedSchedEvent)
				if pos := slices.Index(rows, cur); pos >= 0 {
					u.Set(m.SchedOffset, max(0, float64(pos-5)*schedRowH))
					return
				}
				u.Set(m.SelectedSchedEvent, rows[0])
				u.Set(m.SchedOffset, 0)
			})
		})

	legend := ggui.View(m.Theme, func(t *theme.Theme) ggui.Widget {
		green, _, amber, _, _, _ := palette(t)
		return widget.Row(ui.Caption("▌"+m.tr("Waiting")).Color(amber), ui.Caption("▌"+m.tr("Held")).Color(green)).Gap(12)
	})
	controls := widget.Row(filters, widget.Spacer(), legend).Gap(8).Align(widget.AlignCenter)

	if tr.Deadlock && len(tr.Events) > 0 {
		controls = widget.Row(
			widget.Expanded(controls),
			ui.Button(m.tr("Jump to Deadlock"), func(u ggui.UI) {
				u.Set(m.SchedFilter, "All")
				target := len(tr.Events) - 1
				for i, v := range slices.Backward(tr.Events) {
					if strings.EqualFold(v.Kind, "deadlock") {
						target = i
						break
					}
				}
				u.Set(m.SelectedSchedEvent, target)
				u.Set(m.SchedOffset, max(0, float64(target-5)*schedRowH))
			}).Secondary(),
		).Gap(18).Align(widget.AlignCenter)
	}

	var status ggui.Widget = ui.Badge(m.tr("Sched")).Radius(0).Secondary()
	if tr.Deadlock {
		status = ui.Badge(m.tr("Deadlock")).Radius(0).Destructive()
	} else if tr.Failure != "" {
		status = ui.Badge(m.tr("Failure")).Radius(0).Destructive()
	}

	pctLabel := fmt.Sprintf("PCT d=%d", tr.PCTDepth)
	if tr.PCTDepth <= 0 {
		pctLabel = m.tr("PCT off")
	}
	metrics := []ggui.Widget{
		ui.Badge(fmt.Sprintf(m.tr("Steps %d"), tr.Steps)).Radius(0).Secondary(),
		ui.Badge(fmt.Sprintf(m.tr("Preemptions %d"), tr.Preemptions)).Radius(0).Secondary(),
		ui.Badge(fmt.Sprintf(m.tr("Goroutines %d"), tr.Goroutines)).Radius(0).Secondary(),
		ui.Badge(pctLabel).Radius(0).Secondary(),
	}
	if len(tr.LockOrderWarnings) > 0 {
		metrics = append(metrics, ui.Badge(fmt.Sprintf(m.tr("Warnings %d"), len(tr.LockOrderWarnings))).Radius(0).Destructive())
	}
	if tr.OmittedEvents > 0 {
		metrics = append(metrics, ui.Badge(fmt.Sprintf(m.tr("Omitted %d"), tr.OmittedEvents)).Radius(0).Secondary())
	}

	title := tr.Title
	if title == "" {
		title = m.tr("Concurrency Schedule")
	}
	heading := widget.Row(status, widget.Expanded(ui.Heading(title).MaxLines(1).Ellipsis())).Gap(12).Align(widget.AlignCenter)
	stats := widget.Wrap(metrics...).Gap(6).RunGap(4)
	toolbar := widget.Column(
		widget.Responsive(930, widget.Row(widget.Expanded(heading), stats).Gap(12).Align(widget.AlignCenter), widget.Column(heading, stats).Stretch().Gap(6)),
		controls,
	).Gap(8).Stretch()

	anim := newReveal(m.locale)
	canvas := widget.Scroll(
		widget.Scroll(newSchedCanvas(m, anim)).Horizontal().BindOffset(m.SchedHOffset),
	).BindOffset(m.SchedOffset)

	// Selected event reactive bindings.
	eventField := func(fn func(int, SchedEvent) string) ggui.Source[string] {
		return ggui.Map(m.SelectedSchedEvent, func(idx int) string {
			if idx < 0 || idx >= len(tr.Events) {
				return "—"
			}
			return fn(idx, tr.Events[idx])
		})
	}

	stepBadge := eventField(func(idx int, ev SchedEvent) string {
		return fmt.Sprintf(m.tr("Step %d · Event #%02d"), ev.Step, idx)
	})
	workerText := eventField(func(_ int, ev SchedEvent) string {
		if ev.Worker == "" {
			return "—"
		}
		if ev.PrevWorker != "" && ev.PrevWorker != ev.Worker {
			return ev.PrevWorker + " → " + ev.Worker
		}
		return ev.Worker
	})
	kindText := eventField(func(_ int, ev SchedEvent) string {
		s := ev.Kind
		if ev.LockID != "" {
			s += "   ·   " + ev.LockID
		}
		if ev.Preempted {
			s += "   ·   " + m.tr("Preempted")
		}
		return s
	})
	detailText := eventField(func(_ int, ev SchedEvent) string {
		if ev.Detail == "" {
			return m.tr("(no detail)")
		}
		return ev.Detail
	})

	reproCmd := "go test ./..."
	if tr.ReplayToken != "" {
		reproCmd = fmt.Sprintf("HOMUN_REPLAY=%s go test ./...", shellToken(tr.ReplayToken))
	}

	// Deadlock cycle panel (shown when Deadlock == true).
	var deadlockSection ggui.Widget = ggui.Empty()
	if tr.Deadlock {
		cycleBody := m.tr("No lock wait-for cycle captured; check blocked worker states below.")
		if len(tr.DeadlockCycle) > 0 {
			cycleBody = strings.Join(tr.DeadlockCycle, " -> ")
		} else {
			var blocked []string
			for _, w := range tr.Workers {
				if strings.HasPrefix(strings.ToLower(w.State), "block") || strings.EqualFold(w.State, "wait") {
					entry := w.Path
					if w.WaitingOn != "" {
						entry += " (" + w.WaitingOn + ")"
					}
					blocked = append(blocked, entry)
				}
			}
			if len(blocked) > 0 {
				cycleBody = m.tr("Blocked workers (no lock cycle): ") + strings.Join(blocked, ", ")
			}
		}
		deadlockSection = widget.Column(
			ui.Divider(),
			ui.Heading(m.tr("Deadlock Cycle")),
			ui.CodeBlock(cycleBody).Destructive().Small().Wrap(true).Height(68),
		).Gap(8).Stretch()
	}

	// Lock-Order Inversion Warnings panel (Goodlock).
	var warningsSection ggui.Widget = ggui.Empty()
	if len(tr.LockOrderWarnings) > 0 {
		warnCards := make([]ggui.Widget, 0, len(tr.LockOrderWarnings))
		for _, w := range tr.LockOrderWarnings {
			warn := w
			warnCards = append(warnCards, ggui.View(appTheme(m), func(t *theme.Theme) ggui.Widget {
				_, _, amber, _, _, _ := palette(t)
				body := widget.Column(
					ui.Heading(fmt.Sprintf("%s <-> %s", warn.LockA, warn.LockB)).Size(12).Color(amber),
					ui.Mono(fmt.Sprintf("W %s @ %s", warn.Worker1, warn.Site1)),
					ui.Mono(fmt.Sprintf("W %s @ %s", warn.Worker2, warn.Site2)),
				).Gap(3).Stretch()
				tint := widget.Box(body).Pad(8, 10).Fill(withAlpha(amber, 20))
				return widget.Box(widget.Box(tint).Fill(t.Bg)).Pad(0, 0, 0, 3).Fill(amber).Clip()
			}))
		}
		warningsSection = widget.Column(
			ui.Divider(),
			ui.Heading(fmt.Sprintf(m.tr("Lock-Order Warnings (%d)"), len(tr.LockOrderWarnings))),
			widget.Column(warnCards...).Gap(8).Stretch(),
		).Gap(8).Stretch()
	}

	// Worker table (Path, State, WaitingOn, Priority, Location).
	lanes, _ := deriveSchedLanes(tr)
	workerRows := make([]ggui.Widget, 0, len(lanes)+1)
	workerRows = append(workerRows, widget.Row(
		widget.Box(ui.Caption(m.tr("Path"))).Width(48),
		widget.Box(ui.Caption(m.tr("State"))).Width(88),
		widget.Box(ui.Caption(m.tr("Wait"))).Width(48),
		widget.Box(ui.Caption(m.tr("Prio"))).Width(36),
		widget.Expanded(ui.Caption(m.tr("Location"))),
	).Gap(6).Align(widget.AlignCenter))
	for _, lane := range lanes {
		w := lane.Info
		state := w.State
		if state == "" {
			state = "—"
		}
		wait := w.WaitingOn
		if wait == "" {
			wait = "—"
		}
		prio := "—"
		if lane.HasInfo {
			prio = fmt.Sprintf("%d", w.Priority)
		}
		loc := w.Location
		if loc == "" {
			loc = "—"
		}
		workerRows = append(workerRows, widget.Row(
			widget.Box(ui.Mono(w.Path)).Width(48),
			widget.Box(ui.Mono(state)).Width(88),
			widget.Box(ui.Mono(wait)).Width(48),
			widget.Box(ui.Mono(prio)).Width(36),
			widget.Expanded(ui.Mono(loc)),
		).Gap(6).Align(widget.AlignCenter))
	}
	var workerSection ggui.Widget = ggui.Empty()
	if len(lanes) > 0 {
		workerSection = widget.Column(
			ui.Divider(),
			widget.Row(
				ui.Heading(m.tr("Workers")),
				widget.Spacer(),
				ui.Caption(fmt.Sprintf(m.tr("%d lanes"), len(lanes))),
			).Align(widget.AlignCenter),
			widget.Column(workerRows...).Gap(5).Stretch(),
		).Gap(8).Stretch()
	}

	inspectorBody := widget.Column(
		widget.Row(
			ui.Heading(m.tr("Schedule Inspector")),
			widget.Spacer(),
			ui.CaptionOf(stepBadge),
		).Align(widget.AlignCenter),
		ui.Divider(),
		kvRow(m.tr("Worker"), workerText),
		kvRow(m.tr("Event"), kindText),
		m.goPanel(ggui.Map(m.SelectedSchedEvent, func(i int) snippet {
			if i < 0 || i >= len(tr.Events) {
				return snippet{}
			}
			s := snippet{location: tr.Events[i].Location}
			if m.doc.demo {
				s.example = transferExample(s.location)
			}
			return s
		})),
		ui.CodeBlockOf(detailText).Header(m.tr("Detail")).Small().Wrap(true).Height(74),
		deadlockSection,
		warningsSection,
		workerSection,
		ui.Divider(),
		m.command(m.tr("Reproduce"), ggui.Const(reproCmd)),
	).Gap(10).Stretch()

	var inspector ggui.Widget = inspectorBody
	failureMsg := tr.Failure
	if failureMsg == "" && tr.Deadlock {
		failureMsg = m.tr("Deadlock detected in deterministic schedule.")
	}
	if failureMsg != "" {
		inspector = widget.Column(ggui.View(appTheme(m), func(t *theme.Theme) ggui.Widget {
			red := t.Destructive
			body := widget.Column(ui.Heading(m.tr("Failure")).Size(13).Color(red), widget.Text(failureMsg).Size(13)).Gap(4).Stretch()
			tint := widget.Box(body).Pad(12).Fill(withAlpha(red, 22))
			return widget.Box(widget.Box(tint).Fill(t.Bg)).Pad(0, 0, 0, 3).Fill(red).Clip()
		}), inspectorBody).Gap(14).Stretch()
	}

	return endpoints(
		withPlayer(workspace(m, toolbar, canvas, inspector), anim.eventPlayer(m.VisibleSchedIndices, m.SelectedSchedEvent, m.SchedOffset, schedRowH)),
		func(u ggui.UI) { m.moveSchedEventToEdge(u, true) },
		func(u ggui.UI) { m.moveSchedEventToEdge(u, false) },
	)
}
