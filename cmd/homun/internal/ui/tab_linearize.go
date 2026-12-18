package ui

import (
	"fmt"
	"math"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
)

func buildLinearizeTab(m *model) ggui.Widget {
	if m.doc.Linearize == nil {
		return ui.Card(ui.EmptyState("No Linearize history loaded", "Pass a linearize JSON trace or run `homun ui -demo`.")).Pad(24)
	}
	lin := m.doc.Linearize
	maxStep := len(lin.BestPrefix)

	var status ggui.Widget = ui.Badge(lin.Verdict).Secondary()
	if lin.Verdict != "linearizable" {
		status = ui.Badge(lin.Verdict).Destructive()
	}
	stepLabel := ggui.Map(m.PrefixStep, func(step int) string {
		return fmt.Sprintf("BestPrefix: %d / %d ops", step, maxStep)
	})

	btnGroup := ui.ButtonGroup(
		ui.Button("Prev", func(u ggui.UI) {
			m.setPrefixStep(u, u.Peek(m.PrefixStep)-1)
		}).Outline().Shortcut("left"),
		ui.Button("Next", func(u ggui.UI) {
			m.setPrefixStep(u, u.Peek(m.PrefixStep)+1)
		}).Outline().Shortcut("right"),
		ui.Button("All", func(u ggui.UI) {
			m.setPrefixStep(u, maxStep)
		}).Outline(),
	)

	var scrubber ggui.Widget = widget.Spacer()
	if maxStep > 0 {
		scrubber = widget.Expanded(
			ui.Slider(m.PrefixSlider, 0, float64(maxStep)).
				Step(1).
				Name("BestPrefix playback").
				OnChange(func(v float64) {
					ggui.RunAction(func(u ggui.UI) {
						u.Set(m.PrefixStep, int(math.Round(v)))
					})
				}),
		)
	}

	controls := widget.Column(widget.Row(status, ui.Heading(lin.Title)).Gap(12).Align(widget.AlignCenter), widget.Row(btnGroup, scrubber, ui.MonoOf(stepLabel)).Gap(16).Align(widget.AlignCenter)).Gap(8).Stretch()
	canvas := widget.Scroll(newLinCanvas(m)).BindOffset(m.OpOffset)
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
	opHeaderMeta := selectedField(func(op LinearizeOp) string { return fmt.Sprintf("Op #%d · W%d", op.Idx, op.Worker) })
	opInterval := selectedField(func(op LinearizeOp) string {
		return fmt.Sprintf("+%s .. +%s (%s)", op.Call, op.Return, op.Return-op.Call)
	})
	opStatus := selectedField(func(op LinearizeOp) string {
		if step, ok := prefixStepByOp[op.Idx]; ok {
			return fmt.Sprintf("BestPrefix step #%d [ok]", step)
		}
		if _, ok := blockedByOp[op.Idx]; ok {
			return "BLOCKED (model Step failed)"
		}
		if op.Incomplete {
			return "Incomplete (indeterminate)"
		}
		return "Unexecuted after prefix"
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
		jumps = append(jumps, ui.Button(fmt.Sprintf("Blocked #%d", b.OpIdx), func(u ggui.UI) {
			for _, op := range lin.Operations {
				if op.Idx == b.OpIdx {
					u.Set(m.SelectedOp, b.OpIdx)
					m.setPrefixStep(u, maxStep)
					u.Set(m.OpOffset, max(0, float64(op.Worker-1)*linLaneH))
					break
				}
			}
		}).Pad(6, 12).Radius(6).BindVariant(ggui.Map(m.SelectedOp, func(id int) *ui.ButtonVariant {
			if id == b.OpIdx {
				return ui.ButtonDestructive
			}
			return ui.ButtonOutline
		})))
	}
	frontier := fmt.Sprintf("Conflict frontier   ·   %d blocked", len(lin.Blocked))
	if len(lin.Blocked) == 0 {
		frontier = "Model diagnostic"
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
			note := fmt.Sprintf("Virtual time +%s .. +%s · %d retained DST event(s)", start, end, matches)
			if m.doc.DST.OmittedEvents > 0 {
				note += fmt.Sprintf(" (%d earlier DST events omitted)", m.doc.DST.OmittedEvents)
			}
			selectedOp := op
			return widget.Column(
				ui.Divider(),
				ui.Heading("DST Virtual-Time Window"),
				ui.Caption(note),
				ui.Button("Inspect DST Window", func(u ggui.UI) {
					m.jumpToDSTWindow(u, selectedOp)
				}).Secondary(),
			).Gap(8).Stretch()
		})
	}

	inspectorBody := widget.Column(
		widget.Row(
			ui.Heading("Operation Inspector"),
			widget.Spacer(),
			ui.CaptionOf(opHeaderMeta),
		).Align(widget.AlignCenter),
		ui.Divider(),
		kvRow("Interval", opInterval),
		kvRow("Status", opStatus),
		ui.Caption("Call & Observation"),
		ui.CodeBlockOf(opLabelCode).Small().Wrap(true).Height(62),
		dstWindowSection,
		ui.Divider(),
		ui.Heading(frontier), widget.Wrap(jumps...).Gap(8).RunGap(8), ui.Caption(linSummary),
		ggui.If(ggui.Map(opBlockedErr, func(s string) bool { return s != "" }), func() ggui.Widget { return ui.CodeBlockOf(opBlockedErr).Destructive().Small().Wrap(true).Height(114) }),
		ui.Divider(),
		ui.CodeBlock(reproCmd).Header("Reproduce").Language("sh").Small().Wrap(true).Height(108),
	).Gap(12).Stretch()
	return endpoints(workspace(m, controls, canvas, inspectorBody), func(u ggui.UI) { m.setPrefixStep(u, 0) }, func(u ggui.UI) { m.setPrefixStep(u, maxStep) })
}
