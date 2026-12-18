package ui

import (
	"fmt"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui"
	"github.com/ironpark/ggui/ui/theme"
	"github.com/ironpark/ggui/widget"
)

const diskRowH = 36.0

type diskRow struct {
	Idx      int
	HasClock bool
	Event    DiskEvent
}

func buildDiskTab(m *model) ggui.Widget {
	if len(m.doc.Disks) == 0 {
		return ui.Card(ui.EmptyState("No Disk trace loaded", "Attach sim.Disk traces via disk.AttachTrace(t, node) or run `homun ui -demo`.")).Pad(24)
	}

	var nodeButtons []ggui.Widget
	for i, d := range m.doc.Disks {
		idx := i
		label := fmt.Sprintf("%s (%d)", d.Node, len(d.Events))
		variant := ggui.Map(m.SelectedDisk, func(sel int) *ui.ButtonVariant {
			if sel == idx {
				return activeTab
			}
			return ui.ButtonOutline
		})
		nodeButtons = append(nodeButtons, ui.Button(label, func(u ggui.UI) {
			u.Set(m.SelectedDisk, idx)
			rows := u.Peek(m.VisibleDiskIndices)
			if len(rows) > 0 {
				u.Set(m.SelectedDiskEvent, rows[0])
			} else {
				u.Set(m.SelectedDiskEvent, -1)
			}
			u.Set(m.DiskOffset, 0)
		}).BindVariant(variant).Pad(4, 10))
	}

	filters := ui.ToggleGroup(m.DiskFilter).Options([]string{"All", "Writes", "Syncs", "PowerLoss", "Faults"}).Name("Disk event filter").OnChange(func(string) {
		ggui.RunAction(func(u ggui.UI) {
			rows := u.Peek(m.VisibleDiskIndices)
			if len(rows) > 0 {
				u.Set(m.SelectedDiskEvent, rows[0])
			}
		})
	})

	diskHeading := ggui.Map(m.SelectedDisk, func(idx int) string {
		if idx < 0 || idx >= len(m.doc.Disks) {
			return "Disk Trace"
		}
		d := m.doc.Disks[idx]
		h := fmt.Sprintf("Disk %s · sector=%dB", d.Node, d.SectorSize)
		if d.OmittedEvents > 0 {
			h += fmt.Sprintf(" · %d omitted", d.OmittedEvents)
		}
		return h
	})

	controls := widget.Row(
		filters,
		widget.Spacer(),
		ui.Button("Prev", func(u ggui.UI) { m.moveDiskEvent(u, -1) }).Outline().Shortcut("up"),
		ui.Button("Next", func(u ggui.UI) { m.moveDiskEvent(u, 1) }).Outline().Shortcut("down"),
	).Gap(8).Align(widget.AlignCenter)

	headerRow := widget.Row(
		ui.Badge("Disk").Secondary(),
		ui.HeadingOf(diskHeading),
		widget.Spacer(),
		widget.Row(nodeButtons...).Gap(6).Align(widget.AlignCenter),
	).Gap(12).Align(widget.AlignCenter)

	toolbar := widget.Column(headerRow, controls).Gap(8).Stretch()

	rowsSrc := ggui.Combine(m.SelectedDisk, m.VisibleDiskIndices, func(diskIdx int, indices []int) []diskRow {
		if diskIdx < 0 || diskIdx >= len(m.doc.Disks) {
			return nil
		}
		d := m.doc.Disks[diskIdx]
		out := make([]diskRow, 0, len(indices))
		for _, idx := range indices {
			if idx >= 0 && idx < len(d.Events) {
				out = append(out, diskRow{Idx: idx, HasClock: d.HasClock, Event: d.Events[idx]})
			}
		}
		return out
	})

	table := ui.Table(rowsSrc, func(r diskRow) int { return r.Idx },
		ui.TextCol("Seq", func(r diskRow) string { return fmt.Sprintf("#%04d", r.Event.Seq) }),
		ui.TextCol("Boot", func(r diskRow) string { return fmt.Sprintf("b%d", r.Event.Boot) }),
		ui.TextCol("At", func(r diskRow) string {
			if !r.HasClock {
				return "—"
			}
			return "+" + r.Event.At.String()
		}),
		ui.TextCol("Kind", func(r diskRow) string { return r.Event.Kind }),
		ui.TextCol("Path", func(r diskRow) string { return r.Event.Path }).Grow(1),
		ui.TextCol("Detail", func(r diskRow) string { return r.Event.Detail }).Grow(2),
	).BindSelected(m.SelectedDiskEvent).RowName(func(r diskRow) string {
		return fmt.Sprintf("#%04d %s %s", r.Event.Seq, r.Event.Kind, r.Event.Path)
	}).RowHeight(diskRowH)

	selectedRow := ggui.Combine(rowsSrc, m.SelectedDiskEvent, func(rows []diskRow, idx int) diskRow {
		for _, r := range rows {
			if r.Idx == idx {
				return r
			}
		}
		if len(rows) > 0 {
			return rows[0]
		}
		return diskRow{Idx: -1}
	})

	rowField := func(fn func(diskRow) string) ggui.Source[string] {
		return ggui.Map(selectedRow, func(r diskRow) string {
			if r.Idx < 0 {
				return "—"
			}
			return fn(r)
		})
	}

	diskStatsSrc := ggui.Map(m.SelectedDisk, func(idx int) DiskTrace {
		if idx < 0 || idx >= len(m.doc.Disks) {
			return DiskTrace{}
		}
		return m.doc.Disks[idx]
	})
	statField := func(fn func(DiskTrace) string) ggui.Source[string] {
		return ggui.Map(diskStatsSrc, fn)
	}

	reproSrc := statField(func(d DiskTrace) string {
		if d.ReplayToken != "" {
			return fmt.Sprintf("HOMUN_REPLAY=%s go test ./...", shellToken(d.ReplayToken))
		}
		return "go test ./..."
	})

	inspectorBody := widget.Column(
		ggui.View(diskStatsSrc, func(d DiskTrace) ggui.Widget {
			if d.Title == "" {
				return nil
			}
			return ui.Caption(d.Title)
		}),
		widget.Row(
			ui.Heading("Disk Inspector"),
			widget.Spacer(),
			ui.CaptionOf(rowField(func(r diskRow) string { return fmt.Sprintf("Seq #%04d · boot %d", r.Event.Seq, r.Event.Boot) })),
		).Align(widget.AlignCenter),
		ui.Divider(),
		kvRow("Kind", rowField(func(r diskRow) string { return r.Event.Kind })),
		kvRow("Path", rowField(func(r diskRow) string { return r.Event.Path })),
		kvRow("Virtual At", rowField(func(r diskRow) string {
			if !r.HasClock {
				return "(no clock)"
			}
			return "+" + r.Event.At.String()
		})),
		ui.CodeBlockOf(rowField(func(r diskRow) string {
			if r.Event.Detail == "" {
				return "(no detail)"
			}
			return r.Event.Detail
		})).Header("Detail").Small().Wrap(true).Height(78),
		ui.Divider(),
		ui.Heading("Disk Stats"),
		kvRow("Writes / B", statField(func(d DiskTrace) string {
			return fmt.Sprintf("%d writes · %d B", d.Stats.Writes, d.Stats.BytesWritten)
		})),
		kvRow("Sync / Dir", statField(func(d DiskTrace) string { return fmt.Sprintf("%d file · %d dir", d.Stats.Syncs, d.Stats.DirSyncs) })),
		kvRow("PowerLoss", statField(func(d DiskTrace) string {
			return fmt.Sprintf("%d crashes · %d dropped · %d torn", d.Stats.PowerLosses, d.Stats.DroppedDirtyOps, d.Stats.TornWrites)
		})),
		kvRow("Faults", statField(func(d DiskTrace) string {
			return fmt.Sprintf("%d errors · %d bit-rot", d.Stats.InjectedErrors, d.Stats.Corruptions)
		})),
		ui.Divider(),
		ui.CodeBlockOf(reproSrc).Header("Reproduce").Language("sh").Small().Wrap(true).Height(96),
	).Gap(10).Stretch()

	inspector := widget.Column(
		ggui.View(diskStatsSrc, func(d DiskTrace) ggui.Widget {
			if d.Failure == "" {
				return nil
			}
			return ggui.View(appTheme(m), func(t *theme.Theme) ggui.Widget {
				red := t.Destructive
				body := widget.Column(ui.Heading("Failure").Size(13).Color(red), widget.Text(d.Failure).Size(13)).Gap(4).Stretch()
				tint := widget.Box(body).Pad(12).Fill(withAlpha(red, 22))
				return widget.Box(widget.Box(tint).Fill(t.Bg)).Pad(0, 0, 0, 3).Fill(red).Radius(4).Clip()
			})
		}),
		inspectorBody,
	).Gap(12).Stretch()

	hasRows := ggui.Map(rowsSrc, func(rows []diskRow) bool { return len(rows) > 0 })
	left := ggui.If(hasRows, func() ggui.Widget {
		return widget.Scroll(widget.Padding(table, 0, 8)).BindOffset(m.DiskOffset)
	}).Else(func() ggui.Widget {
		return ui.EmptyState("No matching disk events", "Try switching filter to All or selecting another node.")
	})
	return endpoints(workspace(m, toolbar, left, inspector), func(u ggui.UI) { m.moveDiskEventToEdge(u, true) }, func(u ggui.UI) { m.moveDiskEventToEdge(u, false) })
}
