package ui

import (
	"fmt"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"
)

var badgeWarningVariant = ui.NewVariant("homun-warning", func(t *theme.Theme) ui.BadgeStyle {
	_, _, amber, _, _, _ := palette(t)
	return ui.BadgeStyle{
		Fill:   withAlpha(amber, 38),
		Label:  amber,
		Border: withAlpha(amber, 140),
	}
})

func buildLinearizeTab(m *model) ggui.Widget {
	if m.doc.Linearize == nil {
		return ui.Card(ui.EmptyState(m.tr("No Linearize history loaded"), m.tr("Pass a linearize JSON trace or run `homun ui -demo`."))).Pad(24)
	}
	lin := m.doc.Linearize

	var status ggui.Widget
	switch lin.Verdict {
	case "linearizable":
		status = ui.Badge(m.tr(lin.Verdict)).Radius(0).Secondary()
	case "unknown":
		status = ui.Badge(m.tr(lin.Verdict)).Radius(0).Variant(badgeWarningVariant)
	default:
		status = ui.Badge(m.tr(lin.Verdict)).Radius(0).Destructive()
	}
	clock := newLinearClock(m)
	playback := clock.controls()
	controls := widget.Row(status, ui.Heading(lin.Title)).Gap(12).Align(widget.AlignCenter)
	canvas := widget.Scroll(newLinCanvas(m, clock)).BindOffset(m.OpOffset)
	blockedByOp := make(map[int]string, len(lin.Blocked))
	for _, b := range lin.Blocked {
		blockedByOp[b.OpIdx] = b.Err
	}
	prefixStepByOp := make(map[int]int, len(lin.BestPrefix))
	for i, opIdx := range lin.BestPrefix {
		prefixStepByOp[opIdx] = i
	}

	ops := make(map[int]LinearizeOp, len(lin.Operations))
	for _, op := range lin.Operations {
		ops[op.Idx] = op
	}
	selectedField := func(f func(LinearizeOp) string) ggui.Source[string] {
		return ggui.Map(m.SelectedOp, func(id int) string {
			if op, ok := ops[id]; ok {
				return f(op)
			}
			return "—"
		})
	}
	opHeaderMeta := selectedField(func(op LinearizeOp) string { return fmt.Sprintf(m.tr("Op #%d · W%d"), op.Idx, op.Worker) })
	opInterval := selectedField(func(op LinearizeOp) string {
		return fmt.Sprintf("+%s .. +%s (%s)", op.Call, op.Return, op.Return-op.Call)
	})
	opStatus := selectedField(func(op LinearizeOp) string {
		if step, ok := prefixStepByOp[op.Idx]; ok {
			return fmt.Sprintf(m.tr("BestPrefix step #%d [ok]"), step)
		}
		if _, ok := blockedByOp[op.Idx]; ok {
			return m.tr("BLOCKED (model Step failed)")
		}
		if op.Incomplete {
			return m.tr("Incomplete (indeterminate)")
		}
		return m.tr("Unexecuted after prefix")
	})
	opLabelCode := selectedField(func(op LinearizeOp) string { return op.Label })
	opBlockedErr := ggui.Map(m.SelectedOp, func(idx int) string {
		if errMsg, ok := blockedByOp[idx]; ok {
			return errMsg
		}
		return ""
	})
	jumps := []ggui.Widget{}
	for _, b := range lin.Blocked {
		jumps = append(jumps, ui.Button(fmt.Sprintf(m.tr("Blocked #%d"), b.OpIdx), func(u ggui.UI) {
			clock.seek(u, 1)
			m.jumpToLinearizeOp(u, b.OpIdx)
		}).Pad(6, 12).BindVariant(ggui.Map(m.SelectedOp, func(id int) *ui.ButtonVariant {
			if id == b.OpIdx {
				return ui.ButtonDestructive
			}
			return ui.ButtonOutline
		})))
	}
	frontier := fmt.Sprintf(m.tr("Conflict frontier   ·   %d blocked"), len(lin.Blocked))
	if len(lin.Blocked) == 0 {
		frontier = m.tr("Model diagnostic")
	}
	reproCmd := "go test ./..."
	if lin.ReplayToken != "" {
		reproCmd = fmt.Sprintf("HOMUN_REPLAY=%s go test ./...", shellToken(lin.ReplayToken))
	}

	linSummary := lin.Reason
	if lin.Failure != "" && lin.Failure != lin.Reason {
		if linSummary != "" {
			linSummary = lin.Failure + " — " + linSummary
		} else {
			linSummary = lin.Failure
		}
	}

	var dstWindowSection ggui.Widget = ggui.Empty()
	if m.canCrossLink() {
		dstWindowSection = ggui.View(m.SelectedOp, func(id int) ggui.Widget {
			op, ok := ops[id]
			if !ok || op.CallAt == nil || op.ReturnAt == nil {
				return nil
			}
			start, end := *op.CallAt, *op.ReturnAt
			matches := 0
			for _, ev := range m.doc.DST.Events {
				if ev.At >= start && ev.At <= end {
					matches++
				}
			}
			note := fmt.Sprintf(m.tr("Virtual time +%s .. +%s · %d retained DST event(s)"), start, end, matches)
			if m.doc.DST.OmittedEvents > 0 {
				note += fmt.Sprintf(m.tr(" (%d earlier DST events omitted)"), m.doc.DST.OmittedEvents)
			}
			selectedOp := op
			return widget.Column(
				ui.Divider(),
				ui.Heading(m.tr("DST Virtual-Time Window")),
				ui.Caption(note),
				ui.Button(m.tr("Inspect DST Window"), func(u ggui.UI) {
					m.jumpToDSTWindow(u, selectedOp)
				}).Secondary(),
			).Gap(8).Stretch()
		})
	}

	inspectorBody := widget.Column(
		widget.Row(
			ui.Heading(m.tr("Operation Inspector")),
			widget.Spacer(),
			ui.CaptionOf(opHeaderMeta),
		).Align(widget.AlignCenter),
		ui.Divider(),
		kvRow(m.tr("Interval"), opInterval),
		kvRow(m.tr("Status"), opStatus),
		ui.Caption(m.tr("Call & Observation")),
		ui.CodeBlockOf(opLabelCode).Small().Wrap(true).Height(62),
		m.goPanel(ggui.Map(m.SelectedOp, func(id int) snippet {
			if op, ok := ops[id]; ok {
				code := fmt.Sprintf("id := history.Call(%d, %q, nil)", op.Worker, op.Label)
				if !op.Incomplete {
					code += "\nhistory.Return(id, observation)"
				}
				return snippet{op.Location, code}
			}
			return snippet{}
		})),
		dstWindowSection,
		ui.Divider(),
		ui.Heading(frontier), widget.Wrap(jumps...).Gap(8).RunGap(8), ui.Caption(linSummary),
		ggui.If(ggui.Map(opBlockedErr, func(s string) bool { return s != "" }), func() ggui.Widget { return ui.CodeBlockOf(opBlockedErr).Destructive().Small().Wrap(true).Height(114) }),
		ui.Divider(),
		m.command(m.tr("Reproduce"), ggui.Const(reproCmd)),
	).Gap(12).Stretch()
	return endpoints(withPlayer(workspace(m, controls, canvas, inspectorBody), playback), func(u ggui.UI) { clock.seek(u, 0) }, func(u ggui.UI) { clock.seek(u, 1) })
}
