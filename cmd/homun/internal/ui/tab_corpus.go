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
	}).Name("Search corpus").Placeholder("Filter by property name, token, or path...")
	table := ui.Table(m.VisibleCorpus, func(c CorpusEntry) int { return c.ID },
		ui.TextCol("Property", func(c CorpusEntry) string { return c.Property }).Grow(2),
		ui.TextCol("PropHash", func(c CorpusEntry) string { return c.PropHash }),
		ui.TextCol("Choices", func(c CorpusEntry) string { return fmt.Sprintf("%d", c.Count) }),
		ui.TextCol("SchemaHash", func(c CorpusEntry) string { return c.SchemaHash }),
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
	block := func(title string, f func(CorpusEntry) string) ggui.Widget {
		return ui.CodeBlockOf(field(f)).Header(title).Small().Wrap(true).CopyButton(true).Height(106)
	}
	inspector := widget.Column(widget.Row(ui.Heading("Token inspector"), widget.Spacer(), ui.Badge("v1").Secondary()).Align(widget.AlignCenter),
		widget.Column(ui.MonoOf(field(func(c CorpusEntry) string { return c.Property })),
			ui.CaptionOf(field(func(c CorpusEntry) string { return c.Path }))).Gap(4).Stretch(),
		ui.Divider(),
		kvRow("PropHash", field(func(c CorpusEntry) string { return c.PropHash })),
		kvRow("Choices", field(func(c CorpusEntry) string { return fmt.Sprint(c.Count) })),
		kvRow("SchemaHash", field(func(c CorpusEntry) string { return c.SchemaHash })),
		widget.Column(block("Payload", func(c CorpusEntry) string {
			p := strings.SplitN(c.Token, ":", 5)
			if len(p) == 5 {
				return p[4]
			}
			return ""
		}),
			block("Go test", func(c CorpusEntry) string { return "HOMUN_REPLAY=" + shellToken(c.Token) + " go test ./..." }),
			block("CLI replay", func(c CorpusEntry) string { return "homun replay " + shellToken(c.Token) })).Gap(12).Stretch(),
	).Gap(16).Stretch()
	toolbar := widget.Column(widget.Row(ui.Heading("Replay Corpus (v1:)"), widget.Spacer(), ui.CaptionOf(ggui.Map(m.VisibleCorpus, func(c []CorpusEntry) string { return fmt.Sprintf("%d tokens", len(c)) }))).Align(widget.AlignCenter), search).Gap(8).Stretch()
	hasItems := ggui.Map(m.VisibleCorpus, func(c []CorpusEntry) bool { return len(c) > 0 })
	return workspace(m, toolbar, ggui.If(hasItems, func() ggui.Widget { return widget.Padding(table, 0, 8) }).Else(func() ggui.Widget {
		return ui.EmptyState("No matching tokens", "Check the search or run tests with HOMUN_SAVE_CORPUS=1.")
	}), ggui.If(hasItems, func() ggui.Widget { return inspector }).Else(func() ggui.Widget { return ui.Caption("No token selected") }))
}
