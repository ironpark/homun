package ui

import (
	"fmt"
	"image/color"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"
)

func buildDSTTab(m *model) ggui.Widget {
	if m.doc.DST == nil {
		return ui.Card(ui.EmptyState("No DST trace loaded", "Pass a sim.Network JSON trace file or run `homun ui -demo`.")).Pad(24)
	}
	dst := m.doc.DST

	filters := ui.ToggleGroup(m.DSTFilter).Options([]string{"All", "Messages", "Faults", "Lifecycle"}).Name("DST event filter").OnChange(func(string) {
		ggui.RunAction(func(u ggui.UI) { m.moveEvent(u, 0) })
	})
	controls := widget.Row(filters, widget.Spacer(),
		ui.Button("Prev", func(u ggui.UI) { m.moveEvent(u, -1) }).Outline().Shortcut("up"),
		ui.Button("Next", func(u ggui.UI) { m.moveEvent(u, 1) }).Outline().Shortcut("down")).Gap(8).Align(widget.AlignCenter)
	var status ggui.Widget = ui.Badge("Trace").Secondary()
	if dst.Failure != "" && len(dst.Events) == 0 {
		status = ui.Badge("Failure").Destructive()
	} else if dst.Failure != "" {
		status = ui.Badge(fmt.Sprintf("Failure · last #%02d", len(dst.Events)-1)).Destructive()
		controls = widget.Row(widget.Expanded(controls), ui.Button("Jump to Failure", func(u ggui.UI) {
			u.Set(m.DSTFilter, "All")
			u.Set(m.SelectedEvent, len(dst.Events)-1)
			u.Set(m.EventOffset, float64(len(dst.Events))*dstRowH)
		}).Secondary()).Gap(8)
	}
	title := dst.Title
	if dst.OmittedEvents > 0 {
		title += fmt.Sprintf(" · %d omitted", dst.OmittedEvents)
	}
	toolbar := widget.Column(
		widget.Row(status, ui.Heading(title)).Gap(12).Align(widget.AlignCenter),
		controls,
		ggui.If(ggui.Map(m.HighlightRange, func(hl timeWindow) bool { return hl.Active }), func() ggui.Widget {
			return ggui.View(m.HighlightRange, func(hl timeWindow) ggui.Widget {
				label := fmt.Sprintf("Linearize window: %s (+%s .. +%s)", hl.Label, hl.Start, hl.End)
				return widget.Row(
					ui.Badge(label).Secondary(),
					ui.Button("Clear window", func(u ggui.UI) {
						u.Set(m.HighlightRange, timeWindow{})
					}).Outline().Pad(4, 10),
				).Gap(8).Align(widget.AlignCenter)
			})
		}),
	).Gap(8).Stretch()
	canvas := widget.Scroll(newDSTCanvas(m)).BindOffset(m.EventOffset)
	// Structured reactive Event Inspector.
	stepBadge := ggui.Map(m.SelectedEvent, func(idx int) string {
		if idx < 0 || idx >= len(dst.Events) {
			return "—"
		}
		return fmt.Sprintf("Step #%02d · +%s", idx, dst.Events[idx].At)
	})
	kindText := ggui.Map(m.SelectedEvent, func(idx int) string {
		if idx < 0 || idx >= len(dst.Events) {
			return "—"
		}
		return dst.Events[idx].Kind
	})
	envText := ggui.Map(m.SelectedEvent, func(idx int) string {
		if idx < 0 || idx >= len(dst.Events) {
			return "—"
		}
		ev := dst.Events[idx]
		if ev.ID == 0 {
			return "(control / immediate)"
		}
		if ev.DupOf > 0 {
			return fmt.Sprintf("#%d (dup of #%d)", ev.ID, ev.DupOf)
		}
		return fmt.Sprintf("#%d", ev.ID)
	})
	linkText := ggui.Map(m.SelectedEvent, func(idx int) string {
		if idx < 0 || idx >= len(dst.Events) {
			return "—"
		}
		ev := dst.Events[idx]
		if ev.From != "" && ev.To != "" {
			if ev.LinkSeq > 0 {
				return fmt.Sprintf("%s → %s (seq #%d)", ev.From, ev.To, ev.LinkSeq)
			}
			return fmt.Sprintf("%s → %s", ev.From, ev.To)
		}
		if ev.From != "" {
			return ev.From
		}
		return "cluster clock"
	})
	detailText := ggui.Map(m.SelectedEvent, func(idx int) string {
		if idx < 0 || idx >= len(dst.Events) || dst.Events[idx].Detail == "" {
			return "(no payload detail)"
		}
		return dst.Events[idx].Detail
	})
	reproCmd := "go test ./..."
	if dst.ReplayToken != "" {
		reproCmd = fmt.Sprintf("HOMUN_REPLAY=%s go test ./...", shellToken(dst.ReplayToken))
	}

	var crossLinkSection ggui.Widget = ggui.Empty()
	if m.canCrossLink() {
		crossLinkSection = ggui.View(m.SelectedEvent, func(idx int) ggui.Widget {
			if idx < 0 || idx >= len(dst.Events) {
				return nil
			}
			at := dst.Events[idx].At
			var pills []ggui.Widget
			for _, op := range m.doc.Linearize.Operations {
				if op.CallAt == nil || op.ReturnAt == nil {
					continue
				}
				if *op.CallAt <= at && at <= *op.ReturnAt {
					opIdx := op.Idx
					lbl := fmt.Sprintf("Op #%d · W%d", op.Idx, op.Worker)
					pills = append(pills, ui.Button(lbl, func(u ggui.UI) {
						m.jumpToLinearizeOp(u, opIdx)
					}).Outline().Pad(4, 10).Radius(6))
				}
			}
			if len(pills) == 0 {
				return widget.Column(
					ui.Divider(),
					ui.Heading("Coincident Linearize Ops"),
					ui.Caption("No linearize operations active at +"+at.String()),
				).Gap(6).Stretch()
			}
			return widget.Column(
				ui.Divider(),
				widget.Row(ui.Heading("Coincident Linearize Ops"), widget.Spacer(), ui.Caption("Virtual-time coincidence")).Align(widget.AlignCenter),
				widget.Wrap(pills...).Gap(8).RunGap(8),
			).Gap(8).Stretch()
		})
	}

	inspectorBody := widget.Column(
		widget.Row(
			ui.Heading("Event Inspector"),
			widget.Spacer(),
			ui.CaptionOf(stepBadge),
		).Align(widget.AlignCenter),
		ui.Divider(),
		kvRow("Kind", kindText),
		kvRow("Envelope", envText),
		kvRow("Route", linkText),

		ui.CodeBlockOf(detailText).Header("Payload").Small().Wrap(true).Height(86),
		crossLinkSection,
		ui.Divider(), widget.Row(ui.Heading("Network topology"), widget.Spacer(), ui.Caption("Click node for last event")).Align(widget.AlignCenter), newTopology(m),
		ggui.View(m.SelectedEvent, func(idx int) ggui.Widget {
			snap := TopologyAt(dst, idx)
			return ggui.View(appTheme(m), func(t *theme.Theme) ggui.Widget {
				_, _, amber, red, _, _ := palette(t)
				var tags []ggui.Widget
				add := func(label string, col color.Color) {
					tags = append(tags, widget.Box(ui.Caption(strings.ReplaceAll(label, "->", " → ")).Color(col)).Pad(4, 8).Fill(withAlpha(col, 24)).Radius(5))
				}
				for _, item := range snap.Crashed {
					add(item+" down", red)
				}
				for _, item := range snap.Cuts {
					add("Cut "+item, red)
				}
				for _, item := range snap.Delays {
					add("Delay "+item, amber)
				}
				if len(tags) == 0 {
					if dst.OmittedEvents > 0 {
						return ui.Caption("No faults in retained history")
					}
					return ui.Caption("No active cuts, delays or crashes")
				}
				return widget.Wrap(tags...).Gap(8).RunGap(8)
			})
		}),
		ui.CodeBlock(reproCmd).Header("Reproduce").Language("sh").Small().Wrap(true).Height(108),
	).Gap(12).Stretch()
	var inspector ggui.Widget = inspectorBody
	if dst.Failure != "" {
		inspector = widget.Column(ggui.View(appTheme(m), func(t *theme.Theme) ggui.Widget {
			red := t.Destructive
			body := widget.Column(ui.Heading("Failure").Size(13).Color(red), widget.Text(dst.Failure).Size(13)).Gap(4).Stretch()
			tint := widget.Box(body).Pad(12).Fill(withAlpha(red, 22))
			return widget.Box(widget.Box(tint).Fill(t.Bg)).Pad(0, 0, 0, 3).Fill(red).Radius(4).Clip()
		}), inspectorBody).Gap(16).Stretch()
	}
	return endpoints(workspace(m, toolbar, canvas, inspector), func(u ggui.UI) { m.moveEvent(u, -len(dst.Events)) }, func(u ggui.UI) { m.moveEvent(u, len(dst.Events)) })
}
