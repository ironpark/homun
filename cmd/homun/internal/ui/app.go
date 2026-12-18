package ui

import (
	"fmt"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/ironpark/ggfx"
	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/icons"
	"github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/wdfx"
	"github.com/ironpark/ggui/widget"
	"github.com/ironpark/ggwd"
)

type model struct {
	doc                          *Document
	Split, EventOffset, OpOffset *ggui.StateValue[float64]

	Dark           *ggui.StateValue[bool]
	Tab            *ggui.StateValue[int]
	DSTFilter      *ggui.StateValue[string]
	SelectedEvent  *ggui.StateValue[int]
	SelectedOp     *ggui.StateValue[int]
	PrefixStep     *ggui.StateValue[int]
	PrefixSlider   *ggui.StateValue[float64]
	CorpusQuery    *ggui.StateValue[string]
	SelectedCorpus *ggui.StateValue[int]

	VisibleDSTIndices ggui.Source[[]int]
	VisibleCorpus     ggui.Source[[]CorpusEntry]
	Theme             ggui.Source[*theme.Theme]
}

func newModel(doc *Document) *model {
	if doc == nil {
		doc = DemoDocument()
	}
	initTab := 0
	if doc.DST == nil && doc.Linearize != nil {
		initTab = 1
	} else if doc.DST == nil && doc.Linearize == nil {
		initTab = 2
	}
	initPrefix := 0
	if doc.Linearize != nil {
		initPrefix = len(doc.Linearize.BestPrefix)
	}
	initOp := 0
	if doc.Linearize != nil && len(doc.Linearize.Operations) > 0 {
		initOp = doc.Linearize.Operations[0].Idx
	}
	if doc.Linearize != nil && len(doc.Linearize.Blocked) > 0 {
		initOp = doc.Linearize.Blocked[0].OpIdx
	}
	initEvent := 0
	if doc.DST != nil && len(doc.DST.Events) > 0 {
		initEvent = len(doc.DST.Events) - 1
	}
	initCorpus := 0
	if len(doc.Corpus) > 0 {
		initCorpus = doc.Corpus[0].ID
	}

	m := &model{
		doc:            doc,
		Split:          ggui.State(0.68),
		EventOffset:    ggui.State(float64(initEvent) * dstRowH),
		OpOffset:       ggui.State(0.0),
		Dark:           ggui.State(true),
		Tab:            ggui.State(initTab),
		DSTFilter:      ggui.State("All"),
		SelectedEvent:  ggui.State(initEvent),
		SelectedOp:     ggui.State(initOp),
		PrefixStep:     ggui.State(initPrefix),
		PrefixSlider:   ggui.State(float64(initPrefix)),
		CorpusQuery:    ggui.State(""),
		SelectedCorpus: ggui.State(initCorpus),
	}

	preset := theme.Preset{Base: theme.BaseZinc, Accent: theme.AccentIndigo}
	m.Theme = ggui.Map(m.Dark, func(dark bool) *theme.Theme {
		t := *preset.For(dark)
		if dark {
			t.Bg, t.Card, t.Muted, t.Border, t.MutedFg = rgb(0x101114), rgb(0x191b20), rgb(0x22252b), rgb(0x30333b), rgb(0xa6adbc)
		} else {
			t.Bg, t.Card, t.Muted, t.Border, t.MutedFg = rgb(0xffffff), rgb(0xf8f9fb), rgb(0xeff1f5), rgb(0xdde1e8), rgb(0x596375)
		}
		t.Secondary, t.Accent, t.Radius, t.IconSize = t.Muted, t.Muted, 6, 16
		_, _, _, t.Destructive, t.Primary, _ = palette(&t)
		return &t
	})

	m.VisibleDSTIndices = ggui.Map(m.DSTFilter, func(filter string) []int {
		if m.doc.DST == nil {
			return nil
		}
		out := make([]int, 0, len(m.doc.DST.Events))
		for i, ev := range m.doc.DST.Events {
			if matchesDSTFilter(ev.Kind, filter) {
				out = append(out, i)
			}
		}
		return out
	})

	m.VisibleCorpus = ggui.Map(m.CorpusQuery, func(q string) []CorpusEntry {
		q = strings.ToLower(strings.TrimSpace(q))
		if q == "" {
			return m.doc.Corpus
		}
		var out []CorpusEntry
		for _, c := range m.doc.Corpus {
			if strings.Contains(strings.ToLower(c.Property), q) ||
				strings.Contains(strings.ToLower(c.Token), q) ||
				strings.Contains(strings.ToLower(c.Path), q) {
				out = append(out, c)
			}
		}
		return out
	})
	return m
}

func (m *model) setPrefixStep(u ggui.UI, step int) {
	if m.doc.Linearize == nil {
		return
	}
	step = max(0, min(step, len(m.doc.Linearize.BestPrefix)))
	u.Set(m.PrefixStep, step)
	u.Set(m.PrefixSlider, float64(step))
}

func matchesDSTFilter(kind, filter string) bool {
	switch filter {
	case "Messages":
		return kind == "SEND" || kind == "DELIVER" || kind == "DUP"
	case "Faults":
		return strings.HasPrefix(kind, "DROP") || kind == "CUT" || kind == "HEAL" || kind == "DELAY"
	case "Lifecycle":
		return kind == "CRASH" || kind == "RESTART" || kind == "ADVANCE"
	default:
		return true
	}
}

func appTheme(m *model) ggui.Source[*theme.Theme] {
	return m.Theme
}

var activeTab = ui.NewVariant("active-tab", func(t *theme.Theme) ui.ButtonStyle {
	return ui.ButtonStyle{Fill: t.Muted, Hover: t.Muted, Border: t.Border, Label: t.Fg, HoverLabel: t.Fg}
})

func buildView(m *model) ggui.Widget {
	header := []ggui.Widget{ui.Title("homun").Size(20)}
	for i, name := range []string{"DST Sequence", "Linearize Timeline", "Corpus Explorer"} {
		variant := ggui.Map(m.Tab, func(tab int) *ui.ButtonVariant {
			if tab == i {
				return activeTab
			}
			return ui.ButtonGhost
		})
		header = append(header, ui.Button(name, func(u ggui.UI) { u.Set(m.Tab, i) }).BindVariant(variant).Shortcut(fmt.Sprintf("ctrl+%d", i+1)))
	}
	header = append(header, widget.Spacer(), ggui.View(m.Dark, func(dark bool) ggui.Widget {
		role, hint := icons.Moon, "Switch to dark mode"
		if dark {
			role, hint = icons.Sun, "Switch to light mode"
		}
		button := ui.Button("", func(u ggui.UI) { u.Set(m.Dark, !dark) }).Icon(icons.RoleSpec(role).Size(16)).Size(ui.ButtonIcon).Outline().Name(hint)
		return ui.Tooltip(button, hint)
	}))
	content := ggui.If(ggui.Map(m.Tab, func(i int) bool { return i == 0 }), func() ggui.Widget { return buildDSTTab(m) }).Else(func() ggui.Widget {
		return ggui.If(ggui.Map(m.Tab, func(i int) bool { return i == 1 }), func() ggui.Widget { return buildLinearizeTab(m) }).Else(func() ggui.Widget { return buildCorpusTab(m) })
	})
	hint := func(key, action string) ggui.Widget {
		return widget.Row(ui.Kbd(key), ui.Caption(action)).Gap(6).Align(widget.AlignCenter)
	}
	footer := widget.Row(ui.Caption(m.doc.Source), widget.Spacer(), hint("Ctrl 1/2/3", "Switch view"), hint("↑ ↓", "Events"), hint("← →", "Prefix"), hint("Home / End", "First / last")).Gap(16).Align(widget.AlignCenter)
	return widget.Column(widget.Padding(widget.Row(header...).Gap(8).Align(widget.AlignCenter), 8, 16), ui.Divider(), widget.Expanded(content), ui.Divider(), widget.Padding(footer, 8, 16)).Stretch()
}

func workspace(m *model, toolbar, canvas, inspector ggui.Widget) ggui.Widget {
	split := ui.Resizable(m.Split, canvas, widget.Scroll(widget.Padding(inspector, 16))).WithHandle().MinSizes(450, 350).Responsive(820).Name("Inspector width")
	return widget.Column(widget.Padding(toolbar, 12, 16), ui.Divider(), widget.Expanded(split)).Stretch()
}

func (m *model) moveEvent(u ggui.UI, delta int) {
	rows := u.Peek(m.VisibleDSTIndices)
	if len(rows) == 0 {
		return
	}
	pos := slices.Index(rows, u.Peek(m.SelectedEvent))
	pos = max(0, min(len(rows)-1, pos+delta))
	u.Set(m.SelectedEvent, rows[pos])
	u.Set(m.EventOffset, max(0, float64(pos-5)*dstRowH))
}

func endpoints(view ggui.Widget, first, last ggui.Action) ggui.Widget {
	return widget.Shortcut(view, ggui.MustChord("home"), func() { ggui.RunAction(first) }).Add(ggui.MustChord("end"), func() { ggui.RunAction(last) })
}

func kvRow(label string, value ggui.Readable[string]) ggui.Widget {
	return widget.Row(
		widget.Box(ui.Caption(label)).Width(88),
		widget.Expanded(ui.MonoOf(value)),
	).Gap(8).Align(widget.AlignCenter)
}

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
	toolbar := widget.Column(widget.Row(status, ui.Heading(title)).Gap(12).Align(widget.AlignCenter), controls).Gap(8).Stretch()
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
		ui.Divider(),
		ui.Heading(frontier), widget.Wrap(jumps...).Gap(8).RunGap(8), ui.Caption(linSummary),
		ggui.If(ggui.Map(opBlockedErr, func(s string) bool { return s != "" }), func() ggui.Widget { return ui.CodeBlockOf(opBlockedErr).Destructive().Small().Wrap(true).Height(114) }),
		ui.Divider(),
		ui.CodeBlock(reproCmd).Header("Reproduce").Language("sh").Small().Wrap(true).Height(108),
	).Gap(12).Stretch()
	return endpoints(workspace(m, controls, canvas, inspectorBody), func(u ggui.UI) { m.setPrefixStep(u, 0) }, func(u ggui.UI) { m.setPrefixStep(u, maxStep) })
}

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

// Run launches the interactive GPU-accelerated homun visual inspector window.
func Run(doc *Document) error {
	return ggui.Run(ggui.Config{
		Title:     "homun ui — Visual Trace Inspector",
		Width:     1280,
		Height:    880,
		Resizable: true,
		Inspector: "f1",
	}, ggui.WithHost(func(h ggui.Host) ggui.Widget {
		m := newModel(doc)
		return theme.Provide(appTheme(m), buildView(m))
	}))
}

// RenderPNG renders each tab of doc offscreen into dir as PNG files (useful for visual review & CI).
func RenderPNG(doc *Document, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	renderFrame := func() error {
		var m *model
		var activeTheme ggui.Source[*theme.Theme]
		p := ggui.ProbeBuilder(func() ggui.Widget {
			m = newModel(doc)
			activeTheme = appTheme(m)
			return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(activeTheme, buildView(m)))
		}, ggui.Sz(1280, 900))
		defer p.Close()

		p.Frame()
		img := ggfx.NewImage(1280, 900)
		defer img.Deallocate()

		shots := []struct {
			tab  int
			dark bool
			name string
		}{
			{0, true, "dst-sequence.png"},
			{0, false, "dst-sequence-light.png"},
			{1, true, "linearize-timeline.png"},
			{1, false, "linearize-timeline-light.png"}, {2, false, "corpus-explorer-light.png"}, {2, true, "corpus-explorer.png"},
		}
		for _, shot := range shots {
			p.Set(m.Dark, shot.dark)
			p.Set(m.Tab, shot.tab)
			p.Frame()
			img.Fill(p.Read(activeTheme).Bg)
			p.Draw(img)
			f, err := os.Create(filepath.Join(dir, shot.name))
			if err != nil {
				return err
			}
			encErr := png.Encode(f, img)
			closeErr := f.Close()
			if encErr != nil {
				return encErr
			}
			if closeErr != nil {
				return closeErr
			}
		}
		return nil
	}

	return wdfx.Run(ggwd.HandlerFunc(func(ev ggwd.Event) error {
		switch ev.(type) {
		case ggwd.StartEvent:
			_, err := ggwd.NewWindow(&ggwd.WindowOptions{Title: "homun ui render", Width: 64, Height: 64, Hidden: true})
			return err
		case ggwd.FrameEvent:
			if err := renderFrame(); err != nil {
				return err
			}
			return ggwd.Termination
		}
		return nil
	}), nil, nil)
}
