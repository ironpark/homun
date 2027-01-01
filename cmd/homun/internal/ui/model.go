package ui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

type timeWindow struct {
	Active bool
	Start  time.Duration
	End    time.Duration
	Label  string
}

type model struct {
	locale
	linear                                                              *linearLayout
	Language                                                            *ggui.StateValue[locale]
	doc                                                                 *Document
	Split, EventOffset, OpOffset, DiskOffset, SchedOffset, SchedHOffset *ggui.StateValue[float64]

	Dark               *ggui.StateValue[bool]
	Tab                *ggui.StateValue[int]
	DocVersion         *ggui.StateValue[int]
	DSTFilter          *ggui.StateValue[string]
	SelectedEvent      *ggui.StateValue[int]
	HighlightRange     *ggui.StateValue[timeWindow]
	SelectedOp         *ggui.StateValue[int]
	PrefixStep         *ggui.StateValue[int]
	CorpusQuery        *ggui.StateValue[string]
	SelectedCorpus     *ggui.StateValue[int]
	SelectedDisk       *ggui.StateValue[int]
	DiskFilter         *ggui.StateValue[string]
	SelectedDiskEvent  *ggui.StateValue[int]
	SchedFilter        *ggui.StateValue[string]
	SelectedSchedEvent *ggui.StateValue[int]
	ExploreFilter      *ggui.StateValue[string]
	ExploreQuery       *ggui.StateValue[string]
	SelectedFinding    *ggui.StateValue[string]
	ExportStatus       *ggui.StateValue[string]

	VisibleDSTIndices   ggui.Source[[]int]
	VisibleCorpus       ggui.Source[[]CorpusEntry]
	VisibleDiskIndices  ggui.Source[[]int]
	VisibleSchedIndices ggui.Source[[]int]
	VisibleFindings     ggui.Source[[]ExploreFinding]
	Theme               ggui.Source[*theme.Theme]
}

func newModel(doc *Document) *model {
	if doc == nil {
		doc = DemoDocument()
	}
	initTab := 0
	if doc.ExplorePrimary && doc.Explore != nil {
		initTab = 5
	} else if doc.DST == nil && doc.Linearize != nil {
		initTab = 1
	} else if doc.DST == nil && doc.Linearize == nil && len(doc.Disks) > 0 {
		initTab = 3
	} else if doc.DST == nil && doc.Linearize == nil && len(doc.Disks) == 0 && doc.Sched != nil {
		initTab = 4
	} else if doc.DST == nil && doc.Linearize == nil && doc.Explore != nil {
		initTab = 5
	} else if doc.DST == nil && doc.Linearize == nil {
		initTab = 2
	}
	initFinding := ""
	if doc.Explore != nil && len(doc.Explore.Findings) > 0 {
		initFinding = doc.Explore.Findings[0].ID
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
	initSchedEvent := -1
	initSchedOffset := 0.0
	if doc.Sched != nil && len(doc.Sched.Events) > 0 {
		initSchedEvent = len(doc.Sched.Events) - 1
		initSchedOffset = max(0, float64(initSchedEvent-5)*schedRowH)
	}

	lang := locale(doc.Language)
	if lang == "" {
		lang = "en"
	}
	m := &model{
		Language:           ggui.State(lang),
		doc:                doc,
		Split:              ggui.State(0.68),
		EventOffset:        ggui.State(float64(initEvent) * dstRowH),
		OpOffset:           ggui.State(0.0),
		DiskOffset:         ggui.State(0.0),
		SchedOffset:        ggui.State(initSchedOffset),
		SchedHOffset:       ggui.State(0.0),
		Dark:               ggui.State(true),
		Tab:                ggui.State(initTab),
		DocVersion:         ggui.State(0),
		DSTFilter:          ggui.State("All"),
		SelectedEvent:      ggui.State(initEvent),
		HighlightRange:     ggui.State(timeWindow{}),
		SelectedOp:         ggui.State(initOp),
		PrefixStep:         ggui.State(initPrefix),
		CorpusQuery:        ggui.State(""),
		SelectedCorpus:     ggui.State(initCorpus),
		SelectedDisk:       ggui.State(0),
		DiskFilter:         ggui.State("All"),
		SelectedDiskEvent:  ggui.State(0),
		SchedFilter:        ggui.State("All"),
		SelectedSchedEvent: ggui.State(initSchedEvent),
		ExploreFilter:      ggui.State("All"),
		ExploreQuery:       ggui.State(""),
		SelectedFinding:    ggui.State(initFinding),
		ExportStatus:       ggui.State(""),
	}

	if doc.Linearize != nil {
		m.linear = layoutLinear(doc.Linearize)
	}
	preset := theme.Preset{Base: theme.BaseZinc, Accent: theme.AccentIndigo}
	m.Theme = ggui.Map(m.Dark, func(dark bool) *theme.Theme {
		t := *preset.For(dark)
		if dark {
			t.Bg, t.Card, t.Muted, t.Border, t.MutedFg = rgb(0x101114), rgb(0x191b20), rgb(0x22252b), rgb(0x30333b), rgb(0xa6adbc)
		} else {
			t.Bg, t.Card, t.Muted, t.Border, t.MutedFg = rgb(0xffffff), rgb(0xf8f9fb), rgb(0xeff1f5), rgb(0xdde1e8), rgb(0x596375)
		}
		t.Secondary, t.Accent, t.IconSize = t.Muted, t.Muted, 16
		t.Radius, t.RadiusXs, t.RadiusSm, t.RadiusLg, t.RadiusXl = 0, 0, 0, 0, 0
		t.PrimaryFg = t.Bg
		_, _, _, t.Destructive, t.Primary, _ = palette(&t)
		return &t
	})

	m.VisibleDSTIndices = ggui.Combine(m.DocVersion, m.DSTFilter, func(_ int, filter string) []int {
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
	diskSelection := ggui.Combine(m.DocVersion, m.SelectedDisk, func(_ int, diskIdx int) int { return diskIdx })
	m.VisibleDiskIndices = ggui.Combine(diskSelection, m.DiskFilter, func(diskIdx int, filter string) []int {
		if diskIdx < 0 || diskIdx >= len(m.doc.Disks) {
			return nil
		}
		evs := m.doc.Disks[diskIdx].Events
		out := make([]int, 0, len(evs))
		for i, ev := range evs {
			if matchesDiskFilter(ev.Kind, filter) {
				out = append(out, i)
			}
		}
		return out
	})
	m.VisibleSchedIndices = ggui.Combine(m.DocVersion, m.SchedFilter, func(_ int, filter string) []int {
		if m.doc.Sched == nil {
			return nil
		}
		out := make([]int, 0, len(m.doc.Sched.Events))
		for i, ev := range m.doc.Sched.Events {
			if matchesSchedFilter(ev, filter) {
				out = append(out, i)
			}
		}
		return out
	})
	m.VisibleFindings = ggui.Combine(m.ExploreFilter, m.ExploreQuery, func(filter, q string) []ExploreFinding {
		if m.doc.Explore == nil {
			return nil
		}
		var out []ExploreFinding
		for _, f := range m.doc.Explore.Findings {
			if matchesExploreFilter(f, filter) && matchesExploreQuery(f, q) {
				out = append(out, f)
			}
		}
		return out
	})
	return m
}

func (m *model) openFindingTrace(u ggui.UI, f ExploreFinding) {
	if m.doc.demo && f.DemoTab >= 0 {
		u.Set(m.Tab, f.DemoTab)
		u.Set(m.ExportStatus, fmt.Sprintf(m.tr("Loaded %s"), f.PropID))
		return
	}
	tracePath, err := ResolveFindingTracePath(m.doc.Explore, f)
	if err != nil {
		u.Set(m.ExportStatus, fmt.Sprintf(m.tr("Trace load failed: %v"), err))
		return
	}
	if tracePath == "" {
		u.Set(m.ExportStatus, m.tr("No trace file attached to this finding"))
		return
	}
	loaded, err := LoadFile(tracePath)
	if err != nil {
		u.Set(m.ExportStatus, fmt.Sprintf(m.tr("Trace load failed: %v"), err))
		return
	}
	if m.doc.sourceRoot != "" {
		_ = loaded.LoadSources(m.doc.sourceRoot)
	}
	m.doc.DST = loaded.DST
	m.doc.Linearize = loaded.Linearize
	m.doc.Disks = loaded.Disks
	m.doc.Sched = loaded.Sched
	m.doc.sources = loaded.sources
	m.doc.Source = loaded.Source
	m.doc.SourcePath = loaded.SourcePath
	if loaded.Linearize != nil {
		m.linear = layoutLinear(loaded.Linearize)
	} else {
		m.linear = nil
	}

	initEvent := 0
	if loaded.DST != nil && len(loaded.DST.Events) > 0 {
		initEvent = len(loaded.DST.Events) - 1
	}
	initOp := 0
	initPrefix := 0
	if loaded.Linearize != nil {
		initPrefix = len(loaded.Linearize.BestPrefix)
		if len(loaded.Linearize.Operations) > 0 {
			initOp = loaded.Linearize.Operations[0].Idx
		}
		if len(loaded.Linearize.Blocked) > 0 {
			initOp = loaded.Linearize.Blocked[0].OpIdx
		}
	}
	initSchedEvent := -1
	initSchedOffset := 0.0
	if loaded.Sched != nil && len(loaded.Sched.Events) > 0 {
		initSchedEvent = len(loaded.Sched.Events) - 1
		initSchedOffset = max(0, float64(initSchedEvent-5)*schedRowH)
	}

	u.Set(m.DSTFilter, "All")
	u.Set(m.SelectedEvent, initEvent)
	u.Set(m.EventOffset, float64(initEvent)*dstRowH)
	u.Set(m.HighlightRange, timeWindow{})
	u.Set(m.SelectedOp, initOp)
	u.Set(m.PrefixStep, initPrefix)
	u.Set(m.OpOffset, 0.0)
	u.Set(m.SelectedDisk, 0)
	u.Set(m.DiskFilter, "All")
	u.Set(m.SelectedDiskEvent, 0)
	u.Set(m.DiskOffset, 0.0)
	u.Set(m.SchedFilter, "All")
	u.Set(m.SelectedSchedEvent, initSchedEvent)
	u.Set(m.SchedOffset, initSchedOffset)
	u.Set(m.SchedHOffset, 0.0)
	u.Set(m.DocVersion, u.Peek(m.DocVersion)+1)

	targetTab := 5
	switch {
	case loaded.DST != nil:
		targetTab = 0
	case loaded.Linearize != nil:
		targetTab = 1
	case len(loaded.Disks) > 0:
		targetTab = 3
	case loaded.Sched != nil:
		targetTab = 4
	}
	u.Set(m.ExportStatus, fmt.Sprintf(m.tr("Loaded %s"), f.TraceJSONFile))
	u.Set(m.Tab, targetTab)
}

func (m *model) canCrossLink() bool {
	return m.doc.DST != nil && m.doc.Linearize != nil && m.doc.Linearize.Clock == "virtual"
}

func (m *model) exportSVG(u ggui.UI) {
	theme := SVGThemeLight
	if u.Peek(m.Dark) {
		theme = SVGThemeDark
	}
	outPath := DefaultSVGExportPath(m.doc, "")
	if err := WriteSVG(outPath, m.doc, SVGOptions{Theme: theme, Section: SVGSectionAll}); err != nil {
		u.Set(m.ExportStatus, fmt.Sprintf(m.tr("SVG export failed: %v"), err))
		return
	}
	u.Set(m.ExportStatus, fmt.Sprintf(m.tr("Exported %s"), outPath))
}

func (m *model) jumpToDSTWindow(u ggui.UI, op LinearizeOp) {
	if !m.canCrossLink() || op.CallAt == nil || op.ReturnAt == nil {
		return
	}
	start, end := *op.CallAt, *op.ReturnAt
	u.Set(m.DSTFilter, "All")
	u.Set(m.HighlightRange, timeWindow{
		Active: true,
		Start:  start,
		End:    end,
		Label:  fmt.Sprintf("Op #%d · %s", op.Idx, op.Label),
	})
	evs := m.doc.DST.Events
	targetIdx := -1
	for i, ev := range evs {
		if ev.At >= start && ev.At <= end {
			targetIdx = i
			break
		}
	}
	if targetIdx >= 0 {
		u.Set(m.SelectedEvent, targetIdx)
		u.Set(m.EventOffset, max(0, float64(targetIdx-4)*dstRowH))
	}
	u.Set(m.Tab, 0)
}

func (m *model) jumpToLinearizeOp(u ggui.UI, opIdx int) {
	if m.doc.Linearize == nil {
		return
	}
	for _, op := range m.doc.Linearize.Operations {
		if op.Idx == opIdx {
			u.Set(m.SelectedOp, opIdx)
			u.Set(m.OpOffset, m.linear.offset(op))
			u.Set(m.Tab, 1)
			return
		}
	}
}

func matchesDiskFilter(kind, filter string) bool {
	switch filter {
	case "Writes":
		return kind == "CREATE" || kind == "MKDIR" || kind == "WRITE" || kind == "TRUNCATE" || kind == "REMOVE" || kind == "RENAME"
	case "Syncs":
		return kind == "SYNC" || kind == "DIRSYNC" || kind == "SYNCALL"
	case "PowerLoss":
		return kind == "POWERLOSS" || kind == "REBOOT"
	case "Faults":
		return kind == "FAULT" || kind == "ERROR" || kind == "CORRUPT"
	default:
		return true
	}
}

func (m *model) moveDiskEventToEdge(u ggui.UI, first bool) {
	rows := u.Peek(m.VisibleDiskIndices)
	if len(rows) == 0 {
		return
	}
	pos := 0
	if !first {
		pos = len(rows) - 1
	}
	u.Set(m.SelectedDiskEvent, rows[pos])
	u.Set(m.DiskOffset, max(0, float64(pos-5)*diskRowH))
}

func (m *model) setPrefixStep(u ggui.UI, step int) {
	if m.doc.Linearize == nil {
		return
	}
	step = max(0, min(step, len(m.doc.Linearize.BestPrefix)))
	u.Set(m.PrefixStep, step)
	if len(m.doc.Linearize.BestPrefix) > 0 {
		m.jumpToLinearizeOp(u, m.doc.Linearize.BestPrefix[max(0, step-1)])
	}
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

func matchesSchedFilter(ev SchedEvent, filter string) bool {
	kind := strings.ToLower(ev.Kind)
	switch filter {
	case "Preemptions":
		return ev.Preempted || strings.HasPrefix(kind, "preempt")
	case "Locks":
		if ev.LockID != "" && (strings.HasPrefix(ev.LockID, "M") || strings.HasPrefix(ev.LockID, "RW")) {
			return true
		}
		switch kind {
		case "lock", "lock_pre", "unlock", "unlock_post",
			"trylock", "trylock_pre",
			"rlock", "rlock_pre", "runlock", "runlock_post",
			"tryrlock", "rtrylock", "rtrylock_pre",
			"rwlock", "rwlock_pre", "rwunlock", "rwunlock_post",
			"rwtrylock", "rwtrylock_pre",
			"block_lock", "block_rwlock", "block_rlock":
			return true
		}
		return false
	case "Blocked":
		return strings.HasPrefix(kind, "block_") ||
			strings.HasSuffix(kind, "_pre") ||
			kind == "wait" ||
			kind == "blocked"
	case "Deadlock":
		return kind == "deadlock" || strings.HasPrefix(kind, "deadlock")
	default:
		return true
	}
}

func (m *model) moveSchedEvent(u ggui.UI, delta int) {
	rows := u.Peek(m.VisibleSchedIndices)
	if len(rows) == 0 {
		u.Set(m.SelectedSchedEvent, -1)
		return
	}
	pos := slices.Index(rows, u.Peek(m.SelectedSchedEvent))
	if pos < 0 {
		if delta < 0 {
			pos = len(rows) - 1
		} else {
			pos = 0
		}
	} else {
		pos = max(0, min(len(rows)-1, pos+delta))
	}
	u.Set(m.SelectedSchedEvent, rows[pos])
	u.Set(m.SchedOffset, max(0, float64(pos-5)*schedRowH))
}

func (m *model) moveSchedEventToEdge(u ggui.UI, first bool) {
	rows := u.Peek(m.VisibleSchedIndices)
	if len(rows) == 0 {
		u.Set(m.SelectedSchedEvent, -1)
		return
	}
	pos := 0
	if !first {
		pos = len(rows) - 1
	}
	u.Set(m.SelectedSchedEvent, rows[pos])
	u.Set(m.SchedOffset, max(0, float64(pos-5)*schedRowH))
}

func (m *model) moveEvent(u ggui.UI, delta int) {
	rows := u.Peek(m.VisibleDSTIndices)
	if len(rows) == 0 {
		u.Set(m.SelectedEvent, -1)
		u.Set(m.EventOffset, 0)
		return
	}
	pos := slices.Index(rows, u.Peek(m.SelectedEvent))
	if pos < 0 {
		if delta < 0 {
			pos = len(rows) - 1
		} else {
			pos = 0
		}
	} else {
		pos = max(0, min(len(rows)-1, pos+delta))
	}
	u.Set(m.SelectedEvent, rows[pos])
	u.Set(m.EventOffset, max(0, float64(pos-5)*dstRowH))
}
