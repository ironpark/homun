package ui

import (
	"fmt"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
)

func buildExploreTab(m *model) ggui.Widget {
	if m.doc.Explore == nil {
		return ui.Card(ui.EmptyState(
			m.tr("No explore report loaded"),
			m.tr("Open a homun explore report with `homun ui -explore=artifacts/report.json` or run `homun ui -demo`."),
		)).Pad(24)
	}
	rep := m.doc.Explore

	filterOpts := []string{"All", "New", "Existing", "Known", "Verified"}
	if rep.Baseline != nil && len(rep.Baseline.Resolved) > 0 {
		filterOpts = append(filterOpts, "Resolved")
	}

	filters := ui.ToggleGroup(m.ExploreFilter).Options(filterOpts).Format(m.tr).Name(m.tr("Explore findings filter")).OnChange(func(string) {
		ggui.RunAction(func(u ggui.UI) {
			items := u.Peek(m.VisibleFindings)
			if len(items) > 0 {
				u.Set(m.SelectedFinding, items[0].ID)
			}
		})
	})

	search := ui.TextField(m.ExploreQuery).OnChange(func(string) {
		ggui.RunAction(func(u ggui.UI) {
			items := u.Peek(m.VisibleFindings)
			if len(items) > 0 {
				u.Set(m.SelectedFinding, items[0].ID)
			}
		})
	}).Name(m.tr("Search findings")).Placeholder(m.tr("Filter by package, property, signature, or summary..."))

	// Top summary badges (mode, rounds/checks, findings, baseline, coverage/adaptive telemetry).
	badges := []ggui.Widget{
		ui.Heading(m.tr("Explore Report")),
		ui.Badge(fmt.Sprintf("%s · %d/%d", rep.Mode, rep.RoundsCompleted, rep.TotalChecks)).Radius(0).Secondary(),
	}
	if rep.UniqueFindings > 0 {
		badges = append(badges, ui.Badge(fmt.Sprintf(m.tr("%d unique (%d new)"), rep.UniqueFindings, rep.NewFindings)).Radius(0).Destructive())
	} else {
		badges = append(badges, ui.Badge(m.tr("0 findings")).Radius(0).Secondary())
	}
	if rep.Baseline != nil {
		badges = append(badges, ui.Badge(fmt.Sprintf(m.tr("Baseline +%d new · %d existing · %d resolved"),
			rep.Baseline.NewFindings, rep.Baseline.ExistingFindings, rep.Baseline.ResolvedFindings)).Radius(0).Outline())
	}

	toolbarRows := []ggui.Widget{
		widget.Row(append(badges, widget.Spacer())...).Gap(8).Align(widget.AlignCenter),
	}
	if rep.Coverage != nil {
		covLine := fmt.Sprintf("cov: hits=+%d edges=+%d buckets=+%d cmp=+%d novelty=+%d corpus=%d",
			rep.Coverage.CovHits, rep.Coverage.CovEdges, rep.Coverage.CovBuckets,
			rep.Coverage.CmpProgress, rep.Coverage.NoveltyHits, rep.Coverage.PeakCorpusSize)
		if len(rep.Coverage.StrategyStats) > 0 {
			var parts []string
			for _, st := range rep.Coverage.StrategyStats {
				parts = append(parts, fmt.Sprintf("%s=%dr(%.1f)", st.Mode, st.Rounds, st.TotalReward))
			}
			covLine += "  ·  " + strings.Join(parts, " ")
		}
		toolbarRows = append(toolbarRows, ui.Caption(covLine))
	}
	toolbarRows = append(toolbarRows,
		widget.Row(filters, widget.Spacer()).Gap(8).Align(widget.AlignCenter),
		search,
	)
	toolbar := widget.Column(toolbarRows...).Gap(8).Stretch()

	isResolvedView := ggui.Map(m.ExploreFilter, func(f string) bool { return f == "Resolved" })

	findingsTable := ui.Table(m.VisibleFindings, func(f ExploreFinding) string { return f.ID },
		ui.TextCol(m.tr("Status"), func(f ExploreFinding) string { return findingStatusLabel(f) }),
		ui.TextCol(m.tr("Kind"), func(f ExploreFinding) string { return f.Kind }),
		ui.TextCol(m.tr("Property"), func(f ExploreFinding) string { return f.PropID }).Grow(2),
		ui.TextCol(m.tr("Signature"), func(f ExploreFinding) string { return f.FailureSig }).Grow(2),
		ui.TextCol(m.tr("Choices"), func(f ExploreFinding) string {
			if f.MinChoices > 0 {
				return fmt.Sprintf("%d", f.MinChoices)
			}
			return "-"
		}),
		ui.TextCol(m.tr("Hits"), func(f ExploreFinding) string { return fmt.Sprintf("%d", f.Occurrences) }),
	).BindSelected(m.SelectedFinding).RowName(func(f ExploreFinding) string { return f.PropID }).RowHeight(48)

	selected := ggui.Combine(m.VisibleFindings, m.SelectedFinding, func(items []ExploreFinding, id string) ExploreFinding {
		for _, f := range items {
			if f.ID == id {
				return f
			}
		}
		if len(items) > 0 {
			return items[0]
		}
		return ExploreFinding{}
	})
	field := func(fn func(ExploreFinding) string) ggui.Source[string] { return ggui.Map(selected, fn) }

	inspector := ggui.View(selected, func(f ExploreFinding) ggui.Widget {
		if f.ID == "" {
			return ui.Caption(m.tr("No finding selected"))
		}
		hasTrace := f.TraceJSONFile != "" || (m.doc.demo && f.DemoTab >= 0)
		emitCmd := FormatEmitGoCmd(rep, f)
		choicesStr := "-"
		if f.OrigChoices > 0 || f.MinChoices > 0 {
			choicesStr = fmt.Sprintf("%d -> %d", f.OrigChoices, f.MinChoices)
		}
		discoveryStr := fmt.Sprintf("r%d · %s · %s · %dx", f.BestRound, f.BestMode, f.BestSeedHex, f.Occurrences)

		headerRow := []ggui.Widget{
			ui.Heading(m.tr("Finding inspector")),
			widget.Spacer(),
			ui.Badge(findingStatusLabel(f)).Radius(0).Secondary(),
		}
		if f.Verified {
			headerRow = append(headerRow, ui.Badge(m.tr("Verified")).Radius(0).Outline())
		}
		if f.Flaky {
			headerRow = append(headerRow, ui.Badge("flaky").Radius(0).Destructive())
		}

		items := []ggui.Widget{
			widget.Row(headerRow...).Gap(6).Align(widget.AlignCenter),
			widget.Column(
				ui.Mono(f.PropID),
				ui.Caption(f.Package),
			).Gap(4).Stretch(),
		}
		if hasTrace {
			items = append(items, ui.Button(m.tr("Open Trace"), func(u ggui.UI) {
				m.openFindingTrace(u, f)
			}).Pad(8, 14))
		}
		items = append(items,
			ui.Divider(),
			kvRow(m.tr("Signature"), field(func(x ExploreFinding) string { return x.FailureSig })),
			kvRow(m.tr("Discovery"), field(func(x ExploreFinding) string { return discoveryStr })),
			kvRow(m.tr("Choices"), field(func(x ExploreFinding) string { return choicesStr })),
		)
		if f.Summary != "" {
			items = append(items, ui.CodeBlock(f.Summary).Header(m.tr("Summary")).Small().Wrap(true).Height(72))
		}
		var cmds []ggui.Widget
		if f.ReproduceCmd != "" {
			cmds = append(cmds, m.command(m.tr("Reproduce"), ggui.Const(f.ReproduceCmd)))
		}
		if emitCmd != "" {
			cmds = append(cmds, m.command(m.tr("Standalone Go test (-emit-go)"), ggui.Const(emitCmd)))
		}
		if strings.HasPrefix(f.ReplayToken, "v1:") {
			cmds = append(cmds, m.codePanel(listing{
				title: m.tr("Go replay"),
				lang:  "go",
				code:  fmt.Sprintf("homun.Replay(t, %q, property)", f.ReplayToken),
			}))
		}
		if len(cmds) > 0 {
			items = append(items, widget.Column(cmds...).Gap(12).Stretch())
		}
		return widget.Column(items...).Gap(14).Stretch()
	})

	var resolvedTable ggui.Widget
	if rep.Baseline != nil && len(rep.Baseline.Resolved) > 0 {
		resolvedSrc := ggui.Map(m.ExploreQuery, func(q string) []ExploreBaselineRef {
			q = strings.ToLower(strings.TrimSpace(q))
			if q == "" {
				return rep.Baseline.Resolved
			}
			var out []ExploreBaselineRef
			for _, r := range rep.Baseline.Resolved {
				if strings.Contains(strings.ToLower(r.Package), q) ||
					strings.Contains(strings.ToLower(r.PropID), q) ||
					strings.Contains(strings.ToLower(r.FailureSig), q) ||
					strings.Contains(strings.ToLower(r.Summary), q) {
					out = append(out, r)
				}
			}
			return out
		})
		resolvedTable = widget.Padding(ui.Table(resolvedSrc, func(r ExploreBaselineRef) string { return r.ID },
			ui.TextCol(m.tr("Kind"), func(r ExploreBaselineRef) string { return r.Kind }),
			ui.TextCol(m.tr("Property"), func(r ExploreBaselineRef) string { return r.PropID }).Grow(2),
			ui.TextCol(m.tr("Signature"), func(r ExploreBaselineRef) string { return r.FailureSig }).Grow(2),
			ui.TextCol(m.tr("Summary"), func(r ExploreBaselineRef) string { return r.Summary }).Grow(3),
		).RowName(func(r ExploreBaselineRef) string { return r.PropID }).RowHeight(48), 0, 8)
	} else {
		resolvedTable = ui.EmptyState(m.tr("No resolved findings"), m.tr("Compare against a -baseline report to track resolved regressions."))
	}

	hasFindings := ggui.Map(m.VisibleFindings, func(fs []ExploreFinding) bool { return len(fs) > 0 })
	mainPane := ggui.If(isResolvedView, func() ggui.Widget {
		return resolvedTable
	}).Else(func() ggui.Widget {
		return ggui.If(hasFindings, func() ggui.Widget {
			return widget.Padding(findingsTable, 0, 8)
		}).Else(func() ggui.Widget {
			return ui.EmptyState(m.tr("No matching findings"), m.tr("Adjust the filter or search query."))
		})
	})

	rightPane := ggui.If(isResolvedView, func() ggui.Widget {
		return widget.Column(
			ui.Heading(m.tr("Resolved since baseline")),
			ui.Caption(m.tr("Findings present in the baseline report that did not reproduce in this exploration run.")),
		).Gap(8).Stretch()
	}).Else(func() ggui.Widget {
		return inspector
	})

	return workspace(m, toolbar, mainPane, rightPane)
}
