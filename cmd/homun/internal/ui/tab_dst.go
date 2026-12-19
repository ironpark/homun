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
		return ui.Card(ui.EmptyState(m.tr("No DST trace loaded"), m.tr("Pass a sim.Network JSON trace file or run `homun ui -demo`."))).Pad(24)
	}
	dst := m.doc.DST

	filters := ui.ToggleGroup(m.DSTFilter).Options([]string{"All", "Messages", "Faults", "Lifecycle"}).Format(m.tr).Name(m.tr("DST event filter")).OnChange(func(string) {
		ggui.RunAction(func(u ggui.UI) { m.moveEvent(u, 0) })
	})
	controls := widget.Row(filters, widget.Spacer()).Align(widget.AlignCenter)
	var status ggui.Widget = ui.Badge(m.tr("Trace")).Radius(0).Secondary()
	if dst.Failure != "" && len(dst.Events) == 0 {
		status = ui.Badge(m.tr("Failure")).Radius(0).Destructive()
	} else if dst.Failure != "" {
		status = ui.Badge(fmt.Sprintf(m.tr("Failure · last #%02d"), len(dst.Events)-1)).Radius(0).Destructive()
		controls = widget.Row(widget.Expanded(controls), ui.Button(m.tr("Jump to Failure"), func(u ggui.UI) {
			u.Set(m.DSTFilter, "All")
			u.Set(m.SelectedEvent, len(dst.Events)-1)
			u.Set(m.EventOffset, float64(len(dst.Events))*dstRowH)
		}).Secondary()).Gap(8)
	}
	title := dst.Title
	if dst.OmittedEvents > 0 {
		title += fmt.Sprintf(m.tr(" · %d omitted"), dst.OmittedEvents)
	}
	toolbar := widget.Column(
		widget.Row(status, ui.Heading(title)).Gap(12).Align(widget.AlignCenter),
		controls,
		ggui.If(ggui.Map(m.HighlightRange, func(hl timeWindow) bool { return hl.Active }), func() ggui.Widget {
			return ggui.View(m.HighlightRange, func(hl timeWindow) ggui.Widget {
				label := fmt.Sprintf(m.tr("Linearize window: %s (+%s .. +%s)"), hl.Label, hl.Start, hl.End)
				return widget.Row(
					ui.Badge(label).Radius(0).Secondary(),
					ui.Button(m.tr("Clear window"), func(u ggui.UI) {
						u.Set(m.HighlightRange, timeWindow{})
					}).Outline().Pad(4, 10),
				).Gap(8).Align(widget.AlignCenter)
			})
		}),
	).Gap(8).Stretch()
	anim := newReveal(m.locale)
	snapshot := ggui.Map(m.SelectedEvent, func(i int) TopologySnapshot { return TopologyAt(dst, i) })
	canvas := widget.Scroll(newDSTCanvas(m, anim)).BindOffset(m.EventOffset)
	// Structured reactive Event Inspector.
	stepBadge := ggui.Map(m.SelectedEvent, func(idx int) string {
		if idx < 0 || idx >= len(dst.Events) {
			return "—"
		}
		return fmt.Sprintf(m.tr("Step #%02d · +%s"), idx, dst.Events[idx].At)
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
			return m.tr("(control / immediate)")
		}
		if ev.DupOf > 0 {
			return fmt.Sprintf(m.tr("#%d (dup of #%d)"), ev.ID, ev.DupOf)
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
				return fmt.Sprintf(m.tr("%s → %s (seq #%d)"), ev.From, ev.To, ev.LinkSeq)
			}
			return fmt.Sprintf("%s → %s", ev.From, ev.To)
		}
		if ev.From != "" {
			return ev.From
		}
		return m.tr("cluster clock")
	})
	detailText := ggui.Map(m.SelectedEvent, func(idx int) string {
		if idx < 0 || idx >= len(dst.Events) || dst.Events[idx].Detail == "" {
			return m.tr("(no payload detail)")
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
					lbl := fmt.Sprintf(m.tr("Op #%d · W%d"), op.Idx, op.Worker)
					pills = append(pills, ui.Button(lbl, func(u ggui.UI) {
						m.jumpToLinearizeOp(u, opIdx)
					}).Outline().Pad(4, 10))
				}
			}
			if len(pills) == 0 {
				return widget.Column(
					ui.Divider(),
					ui.Heading(m.tr("Coincident Linearize Ops")),
					ui.Caption(m.tr("No linearize operations active at +")+at.String()),
				).Gap(6).Stretch()
			}
			return widget.Column(
				ui.Divider(),
				widget.Row(ui.Heading(m.tr("Coincident Linearize Ops")), widget.Spacer(), ui.Caption(m.tr("Virtual-time coincidence"))).Align(widget.AlignCenter),
				widget.Wrap(pills...).Gap(8).RunGap(8),
			).Gap(8).Stretch()
		})
	}

	inspectorBody := widget.Column(
		widget.Row(
			ui.Heading(m.tr("Event Inspector")),
			widget.Spacer(),
			ui.CaptionOf(stepBadge),
		).Align(widget.AlignCenter),
		ui.Divider(),
		kvRow(m.tr("Kind"), kindText),
		kvRow(m.tr("Envelope"), envText),
		kvRow(m.tr("Route"), linkText),

		ui.CodeBlockOf(detailText).Header(m.tr("Payload")).Small().Wrap(true).Height(86),
		m.goPanel(ggui.Map(m.SelectedEvent, func(i int) snippet {
			if i < 0 || i >= len(dst.Events) {
				return snippet{}
			}
			e := dst.Events[i]
			return snippet{e.Location, networkExample(e)}
		})),
		crossLinkSection,
		ui.Divider(), widget.Row(ui.Heading(m.tr("Network topology")), widget.Spacer(), ui.Caption(m.tr("Click node for last event"))).Align(widget.AlignCenter), newTopology(m, anim, snapshot),
		ggui.View(snapshot, func(snap TopologySnapshot) ggui.Widget {
			return ggui.View(appTheme(m), func(t *theme.Theme) ggui.Widget {
				_, _, amber, red, _, _ := palette(t)
				var tags []ggui.Widget
				add := func(label string, col color.Color) {
					tags = append(tags, widget.Box(ui.Caption(strings.ReplaceAll(label, "->", " → ")).Color(col)).Pad(4, 8).Fill(withAlpha(col, 24)))
				}
				for _, item := range snap.Crashed {
					add(item+m.tr(" down"), red)
				}
				for _, item := range snap.Cuts {
					add(m.tr("Cut ")+item, red)
				}
				for _, item := range snap.Delays {
					add(m.tr("Delay ")+item, amber)
				}
				if len(tags) == 0 {
					if dst.OmittedEvents > 0 {
						return ui.Caption(m.tr("No faults in retained history"))
					}
					return ui.Caption(m.tr("No active cuts, delays or crashes"))
				}
				return widget.Wrap(tags...).Gap(8).RunGap(8)
			})
		}),
		m.command(m.tr("Reproduce"), ggui.Const(reproCmd)),
	).Gap(12).Stretch()
	var inspector ggui.Widget = inspectorBody
	if dst.Failure != "" {
		inspector = widget.Column(ggui.View(appTheme(m), func(t *theme.Theme) ggui.Widget {
			red := t.Destructive
			body := widget.Column(ui.Heading(m.tr("Failure")).Size(13).Color(red), widget.Text(dst.Failure).Size(13)).Gap(4).Stretch()
			tint := widget.Box(body).Pad(12).Fill(withAlpha(red, 22))
			return widget.Box(widget.Box(tint).Fill(t.Bg)).Pad(0, 0, 0, 3).Fill(red).Clip()
		}), inspectorBody).Gap(16).Stretch()
	}
	return endpoints(withPlayer(workspace(m, toolbar, canvas, inspector), anim.eventPlayer(m.VisibleDSTIndices, m.SelectedEvent, m.EventOffset, dstRowH)), func(u ggui.UI) { m.moveEvent(u, -len(dst.Events)) }, func(u ggui.UI) { m.moveEvent(u, len(dst.Events)) })
}
