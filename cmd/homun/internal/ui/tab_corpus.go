package ui

import (
	"fmt"
	"strings"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/widget"
)

// Keep a token from an external trace a single literal argument in shell snippets.
func shellToken(token string) string {
	if strings.Trim(token, "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789_:-+=") == "" {
		return token
	}
	return "'" + strings.ReplaceAll(token, "'", "'\\''") + "'"
}

func buildCorpusTab(m *model) ggui.Widget {
	search := ui.TextField(m.CorpusQuery).OnChange(func(string) {
		ggui.RunAction(func(u ggui.UI) {
			items := u.Peek(m.VisibleCorpus)
			if len(items) > 0 {
				u.Set(m.SelectedCorpus, items[0].ID)
			}
		})
	}).Name(m.tr("Search corpus")).Placeholder(m.tr("Filter by property name, token, or path..."))
	table := ui.Table(m.VisibleCorpus, func(c CorpusEntry) int { return c.ID },
		ui.TextCol(m.tr("Property"), func(c CorpusEntry) string { return c.Property }).Grow(2),
		ui.TextCol(m.tr("PropHash"), func(c CorpusEntry) string { return c.PropHash }),
		ui.TextCol(m.tr("Choices"), func(c CorpusEntry) string { return fmt.Sprintf("%d", c.Count) }),
		ui.TextCol(m.tr("SchemaHash"), func(c CorpusEntry) string { return c.SchemaHash }),
	).BindSelected(m.SelectedCorpus).RowName(func(c CorpusEntry) string { return c.Property }).RowHeight(48)

	selected := ggui.Combine(m.VisibleCorpus, m.SelectedCorpus, func(items []CorpusEntry, id int) CorpusEntry {
		for _, c := range items {
			if c.ID == id {
				return c
			}
		}
		if len(items) > 0 {
			return items[0]
		}
		return CorpusEntry{}
	})
	field := func(f func(CorpusEntry) string) ggui.Source[string] { return ggui.Map(selected, f) }
	payload := field(func(c CorpusEntry) string {
		p := strings.SplitN(c.Token, ":", 5)
		if len(p) == 5 {
			return p[4]
		}
		return ""
	})
	inspector := widget.Column(widget.Row(ui.Heading(m.tr("Token inspector")), widget.Spacer(), ui.Badge("v1").Radius(0).Secondary()).Align(widget.AlignCenter),
		widget.Column(ui.MonoOf(field(func(c CorpusEntry) string { return c.Property })),
			ui.CaptionOf(field(func(c CorpusEntry) string { return c.Path }))).Gap(4).Stretch(),
		ui.Divider(),
		kvRow(m.tr("PropHash"), field(func(c CorpusEntry) string { return c.PropHash })),
		kvRow(m.tr("Choices"), field(func(c CorpusEntry) string { return fmt.Sprint(c.Count) })),
		kvRow(m.tr("SchemaHash"), field(func(c CorpusEntry) string { return c.SchemaHash })),
		widget.Column(
			ui.CodeBlockOf(payload).Header(m.tr("Payload")).Small().Wrap(true).CopyButton(true).Height(106),
			ggui.View(selected, func(c CorpusEntry) ggui.Widget {
				return m.codePanel(listing{title: m.tr("Go replay"), lang: "go", code: fmt.Sprintf("homun.Replay(t, %q, property)", c.Token)})
			}),
			m.command(m.tr("Go test"), field(func(c CorpusEntry) string { return "HOMUN_REPLAY=" + shellToken(c.Token) + " go test ./..." })),
			m.command(m.tr("CLI replay"), field(func(c CorpusEntry) string { return "homun replay " + shellToken(c.Token) })),
		).Gap(12).Stretch(),
	).Gap(16).Stretch()
	toolbar := widget.Column(widget.Row(ui.Heading(m.tr("Replay Corpus (v1:)")), widget.Spacer(), ui.CaptionOf(ggui.Map(m.VisibleCorpus, func(c []CorpusEntry) string { return fmt.Sprintf(m.tr("%d tokens"), len(c)) }))).Align(widget.AlignCenter), search).Gap(8).Stretch()
	hasItems := ggui.Map(m.VisibleCorpus, func(c []CorpusEntry) bool { return len(c) > 0 })
	return workspace(m, toolbar, ggui.If(hasItems, func() ggui.Widget { return widget.Padding(table, 0, 8) }).Else(func() ggui.Widget {
		return ui.EmptyState(m.tr("No matching tokens"), m.tr("Check the search or run tests with HOMUN_SAVE_CORPUS=1."))
	}), ggui.If(hasItems, func() ggui.Widget { return inspector }).Else(func() ggui.Widget { return ui.Caption(m.tr("No token selected")) }))
}
