package ui

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

func TestTopologyAtTracksCutsDelaysAndCrashes(t *testing.T) {
	doc := DemoDocument()
	// At index 6, DELAY n1->n0 (800ms) and CUT n0->n1, n0->n2 are active.
	snap := TopologyAt(doc.DST, 6)
	if len(snap.Cuts) != 2 || snap.Cuts[0] != "n0->n1" || snap.Cuts[1] != "n0->n2" {
		t.Fatalf("unexpected cuts at idx 6: %v", snap.Cuts)
	}
	if len(snap.Delays) != 1 || snap.Delays[0] != "n1->n0 (800ms)" {
		t.Fatalf("unexpected delays at idx 6: %v", snap.Delays)
	}
	// At index 16, HEAL n0->n1 removed n0->n1 from active cuts.
	snapHeal := TopologyAt(doc.DST, 16)
	if len(snapHeal.Cuts) != 1 || snapHeal.Cuts[0] != "n0->n2" {
		t.Fatalf("unexpected cuts after heal at idx 16: %v", snapHeal.Cuts)
	}
}

func TestLoadFileDSTAndCorpusDir(t *testing.T) {
	tmp := t.TempDir()
	tracePath := filepath.Join(tmp, "dst.json")
	raw := `{
  "schema_version": 1,
  "kind": "dst",
  "title": "Sample DST",
  "nodes": ["n0", "n1"],
  "stats": {"Sent": 1, "Delivered": 1},
  "events": [
    {"At": 0, "Kind": "SEND", "ID": 1, "From": "n0", "To": "n1", "LinkSeq": 1, "Detail": "ping"}
  ]
}`
	if err := os.WriteFile(tracePath, []byte(raw), 0o644); err != nil {
		t.Fatal(err)
	}
	doc, err := LoadFile(tracePath)
	if err != nil {
		t.Fatalf("LoadFile failed: %v", err)
	}
	if doc.DST == nil || len(doc.DST.Nodes) != 2 || len(doc.DST.Events) != 1 {
		t.Fatalf("unexpected loaded DST: %+v", doc.DST)
	}

	corpDir := filepath.Join(tmp, "testdata", "homun", "TestProp")
	if err := os.MkdirAll(corpDir, 0o755); err != nil {
		t.Fatal(err)
	}
	tok := "v1:deadbeef:4:0123456789abcdef:01020304"
	if err := os.WriteFile(filepath.Join(corpDir, "case.replay"), []byte(tok+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	entries := LoadCorpusDir(filepath.Join(tmp, "testdata", "homun"))
	if len(entries) != 1 || entries[0].Property != "TestProp" || entries[0].Count != 4 {
		t.Fatalf("unexpected corpus entries: %+v", entries)
	}
}

func TestUIHeadlessProbeInteractions(t *testing.T) {
	doc := DemoDocument()
	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(doc)
		return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(m), buildView(m)))
	}, ggui.Sz(1240, 820))
	defer p.Close()

	p.Frame()

	// 1. DST tab mounts and filters reactively.
	if _, ok := p.Semantics().Find(ggui.RoleHeading, "Event Inspector"); !ok {
		if _, ok2 := p.Semantics().Find(ggui.RoleText, "Event Inspector"); !ok2 {
			t.Fatalf("expected Event Inspector heading on DST tab; tree:\n%s", p.Semantics())
		}
	}
	allCount := len(p.Read(m.VisibleDSTIndices))
	if allCount != len(doc.DST.Events) {
		t.Fatalf("expected %d events under All, got %d", len(doc.DST.Events), allCount)
	}
	p.Set(m.DSTFilter, "Faults")
	p.Frame()
	faultCount := len(p.Read(m.VisibleDSTIndices))
	if faultCount == 0 || faultCount >= allCount {
		t.Fatalf("expected Faults filter to narrow events, got %d of %d", faultCount, allCount)
	}

	// 2. Switch to Linearize tab and step BestPrefix playback.
	p.Set(m.Tab, 1)
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleHeading, "Operation Inspector"); !ok {
		if _, ok2 := p.Semantics().Find(ggui.RoleText, "Operation Inspector"); !ok2 {
			t.Fatalf("expected Operation Inspector heading on Linearize tab; tree:\n%s", p.Semantics())
		}
	}
	startStep := p.Read(m.PrefixStep)
	if startStep != len(doc.Linearize.BestPrefix) {
		t.Fatalf("expected initial PrefixStep=%d, got %d", len(doc.Linearize.BestPrefix), startStep)
	}
	p.Tap("Prev")
	if got := p.Read(m.PrefixStep); got != startStep-1 {
		t.Fatalf("expected Prev to decrement PrefixStep to %d, got %d", startStep-1, got)
	}
	p.Tap("Next")
	if got := p.Read(m.PrefixStep); got != startStep {
		t.Fatalf("expected Next to increment PrefixStep to %d, got %d", startStep, got)
	}

	// 3. Switch to Corpus tab and filter by property name.
	p.Set(m.Tab, 2)
	p.Frame()
	if _, ok := p.Semantics().Find(ggui.RoleHeading, "Replay Corpus (v1:)"); !ok {
		if _, ok2 := p.Semantics().Find(ggui.RoleText, "Replay Corpus (v1:)"); !ok2 {
			t.Fatalf("expected Replay Corpus heading on Corpus tab; tree:\n%s", p.Semantics())
		}
	}
	p.Set(m.CorpusQuery, "wallet")
	p.Frame()
	if got := len(p.Read(m.VisibleCorpus)); got != 1 {
		t.Fatalf("expected 1 matching corpus entry for 'wallet', got %d", got)
	}

	// 4. Toggle Light mode without error.
	p.Tap("Switch to light mode")
	p.Frame()
	if p.Read(m.Dark) {
		t.Fatal("expected light mode")
	}
	p.Tap("Switch to dark mode")
	p.Frame()
	if !p.Read(m.Dark) {
		t.Fatal("expected dark mode")
	}
}

func TestWorkbenchNavigation(t *testing.T) {
	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(DemoDocument())
		return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(m), buildView(m)))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.Frame()
	p.Key("home")
	if p.Read(m.SelectedEvent) != 0 {
		t.Fatal("home")
	}
	p.Key("down")
	if p.Read(m.SelectedEvent) != 1 {
		t.Fatal("down")
	}
	p.Tap("Jump to Failure")
	if p.Read(m.SelectedEvent) != 17 {
		t.Fatal("jump")
	}
	topology, ok := p.Find("Network topology map")
	if !ok {
		t.Fatal("missing topology")
	}
	p.Click(ggui.Pt(topology.Rect.Origin.X+60, topology.Rect.Origin.Y+120))
	if p.Read(m.SelectedEvent) != 15 {
		t.Fatalf("topology n2 selected %d", p.Read(m.SelectedEvent))
	}
	p.Key("home")
	diagram, ok := p.Find("DST Sequence Diagram")
	if !ok {
		t.Fatal("missing diagram")
	}
	p.Click(ggui.Pt(340, diagram.Rect.Origin.Y+dstTopH+4.5*dstRowH))
	if p.Read(m.SelectedEvent) != 4 {
		t.Fatal("click SEND")
	}
	p.Key("ctrl+2")
	if p.Read(m.Tab) != 1 {
		t.Fatal("tab")
	}
	p.Key("left")
	if p.Read(m.SelectedOp) != 2 || p.Read(m.PrefixStep) != 3 {
		t.Fatal("prefix selection sync")
	}
	p.Tap("Blocked #6")
	if p.Read(m.SelectedOp) != 6 || p.Read(m.PrefixStep) != 4 {
		t.Fatal("blocked jump")
	}
	timeline, ok := p.Find("Linearizability Timeline")
	if !ok {
		t.Fatal("missing timeline")
	}
	p.Click(ggui.Pt(460, timeline.Rect.Origin.Y+linTopH+3.5*(timeline.Rect.Size.H-linTopH-linSummaryH)/4))
	if p.Read(m.SelectedOp) != 4 {
		t.Fatal("bar")
	}
	p.Press(ggui.Pt(870, 500))
	p.Move(ggui.Pt(780, 500))
	p.Release(ggui.Pt(780, 500))
	if p.Read(m.Split) >= 0.68 {
		t.Fatal("resize")
	}
}

func TestCausalityAndConcurrency(t *testing.T) {
	events := []TraceEvent{{ID: 1}, {ID: 2, DupOf: 1}, {ID: 3, DupOf: 2}, {ID: 4}, {}}
	family := messageFamily(events, 2)
	if len(family) != 3 || !family[1] || !family[2] || !family[3] || len(messageFamily(events, 4)) != 0 {
		t.Fatal(family)
	}
	ops := DemoDocument().Linearize.Operations
	if !overlaps(ops[5], ops[6]) || overlaps(ops[5], ops[4]) {
		t.Fatal("incorrect overlap")
	}
}

func TestBundleDiskTabAndBidirectionalCrossLinking(t *testing.T) {
	// 1. Golden producer-compatible homun.trace.v1 kind="bundle" JSON with dst + linearize (clock="virtual") + disks.
	dir := t.TempDir()
	bundlePath := filepath.Join(dir, "bundle.json")
	golden := `{
  "schema_version": 1,
  "kind": "bundle",
  "title": "Replicated KV Bundle",
  "replay_token": "v1:deadbeef:4:0123456789abcdef:01020304",
  "failure": "stale read detected",
  "dst": {
    "schema_version": 1,
    "kind": "dst",
    "nodes": ["client", "n0", "n1"],
    "stats": {"Sent": 2, "Delivered": 2},
    "events": [
      {"At": 0, "Kind": "SEND", "ID": 1, "From": "client", "To": "n0", "LinkSeq": 1, "Detail": "Put(k1,1)"},
      {"At": 25000000, "Kind": "DELIVER", "ID": 1, "From": "client", "To": "n0", "LinkSeq": 1, "Detail": "Put(k1,1)"},
      {"At": 50000000, "Kind": "SEND", "ID": 2, "From": "client", "To": "n1", "LinkSeq": 1, "Detail": "Get(k1)"},
      {"At": 75000000, "Kind": "DELIVER", "ID": 2, "From": "client", "To": "n1", "LinkSeq": 1, "Detail": "Get(k1)->0"}
    ]
  },
  "linearize": {
    "schema_version": 1,
    "kind": "linearize",
    "clock": "virtual",
    "verdict": "non-linearizable",
    "reason": "stale read",
    "workers": 2,
    "operations": [
      {"idx": 0, "worker": 0, "call": 0, "return": 1000000, "call_at": 0, "return_at": 25000000, "label": "Put(k1,1) -> ok"},
      {"idx": 1, "worker": 1, "call": 2000000, "return": 3000000, "call_at": 50000000, "return_at": 75000000, "label": "Get(k1) -> 0"}
    ],
    "best_prefix": [0],
    "blocked": [{"op_idx": 1, "err": "stale read: got 0 want 1"}]
  },
  "disks": [
    {
      "node": "n0",
      "sector_size": 16,
      "has_clock": true,
      "stats": {"Writes": 2, "Syncs": 1, "DirSyncs": 1, "BytesWritten": 40, "PowerLosses": 1, "DroppedDirtyOps": 1},
      "events": [
        {"Seq": 1, "Boot": 1, "At": 25000000, "Kind": "WRITE", "Path": "wal.log", "Detail": "off=0 len=20 size=20"},
        {"Seq": 2, "Boot": 1, "At": 25000000, "Kind": "SYNC", "Path": "wal.log", "Detail": "ino=2 size=20"},
        {"Seq": 3, "Boot": 2, "At": 60000000, "Kind": "POWERLOSS", "Path": ".", "Detail": "drop-all-dirty"}
      ]
    },
    {
      "node": "n1",
      "sector_size": 16,
      "has_clock": true,
      "stats": {"Reads": 1},
      "events": [
        {"Seq": 1, "Boot": 1, "At": 75000000, "Kind": "CREATE", "Path": "wal.log", "Detail": "ino=2"}
      ]
    }
  ]
}`
	if err := os.WriteFile(bundlePath, []byte(golden), 0o644); err != nil {
		t.Fatal(err)
	}
	doc, err := LoadFile(bundlePath)
	if err != nil {
		t.Fatalf("LoadFile bundle: %v", err)
	}
	if doc.DST == nil || doc.Linearize == nil || len(doc.Disks) != 2 {
		t.Fatalf("expected dst + linearize + 2 disks, got dst=%v lin=%v disks=%d", doc.DST != nil, doc.Linearize != nil, len(doc.Disks))
	}
	// Verify envelope metadata propagated cleanly to inner traces.
	if doc.DST.ReplayToken != "v1:deadbeef:4:0123456789abcdef:01020304" || doc.Disks[0].ReplayToken != doc.DST.ReplayToken {
		t.Fatalf("expected envelope replay_token propagation, got dst=%q disk=%q", doc.DST.ReplayToken, doc.Disks[0].ReplayToken)
	}
	if doc.Linearize.Clock != "virtual" || doc.Linearize.Operations[1].CallAt == nil || doc.Disks[0].Events[2].Boot != 2 {
		t.Fatalf("unexpected parsed virtual clock or disk boot: lin=%+v disk0=%+v", doc.Linearize, doc.Disks[0])
	}

	// 2. Headless Probe: bidirectional cross-linking + Disk Trace tab (Ctrl+4).
	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(doc)
		return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(m), buildView(m)))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.Frame()

	// Set a restrictive DST filter first, switch to Linearize (Ctrl+2), and click "Inspect DST Window".
	p.Set(m.DSTFilter, "Faults")
	p.Key("ctrl+2")
	p.Frame()
	if p.Read(m.Tab) != 1 || p.Read(m.SelectedOp) != 1 {
		t.Fatalf("expected Tab=1 SelectedOp=1 (blocked), got tab=%d op=%d", p.Read(m.Tab), p.Read(m.SelectedOp))
	}
	p.Tap("Inspect DST Window")
	p.Frame()
	if p.Read(m.Tab) != 0 {
		t.Fatalf("expected jump to DST tab 0, got %d", p.Read(m.Tab))
	}
	if p.Read(m.DSTFilter) != "All" {
		t.Fatalf("expected DSTFilter reset to All on cross-link jump, got %q", p.Read(m.DSTFilter))
	}
	if !p.Read(m.HighlightRange).Active || p.Read(m.SelectedEvent) != 2 {
		t.Fatalf("expected HighlightRange active and SelectedEvent=2 (+50ms), got hl=%+v ev=%d", p.Read(m.HighlightRange), p.Read(m.SelectedEvent))
	}

	// Reverse cross-link: click coincident op pill "Op #1 · W1" in DST Event Inspector -> jumps back to Linearize tab!
	p.Tap("Op #1 · W1")
	p.Frame()
	if p.Read(m.Tab) != 1 || p.Read(m.SelectedOp) != 1 {
		t.Fatalf("expected reverse jump to Tab=1 Op=1, got tab=%d op=%d", p.Read(m.Tab), p.Read(m.SelectedOp))
	}

	// Switch to Disk Trace tab (Ctrl+4 -> index 3), verify Failure banner, node switching & filtered End navigation.
	p.Key("ctrl+4")
	p.Frame()
	if p.Read(m.Tab) != 3 {
		t.Fatalf("expected Disk Trace tab 3 on ctrl+4, got %d", p.Read(m.Tab))
	}
	if sem := p.Semantics().String(); !strings.Contains(sem, "Disk Inspector") || !strings.Contains(sem, "POWERLOSS") || !strings.Contains(sem, "stale read detected") {
		t.Fatalf("expected Disk Inspector, POWERLOSS, and Failure banner in Disk tab semantics:\n%s", sem)
	}
	p.Set(m.DiskFilter, "PowerLoss")
	p.Frame()
	if rows := p.Read(m.VisibleDiskIndices); len(rows) != 1 || rows[0] != 2 {
		t.Fatalf("expected PowerLoss filter to show only event #2, got %v", rows)
	}
	p.Tap("n1 (1)")
	p.Frame()
	if p.Read(m.SelectedDisk) != 1 || p.Read(m.SelectedDiskEvent) != -1 {
		t.Fatalf("expected SelectedDisk=1 SelectedDiskEvent=-1 (no PowerLoss on n1), got disk=%d ev=%d", p.Read(m.SelectedDisk), p.Read(m.SelectedDiskEvent))
	}
	// Switch back to n0 under PowerLoss filter -> SelectedDiskEvent must sync to matching row #2, not 0!
	p.Tap("n0 (3)")
	p.Frame()
	if p.Read(m.SelectedDisk) != 0 || p.Read(m.SelectedDiskEvent) != 2 {
		t.Fatalf("expected SelectedDisk=0 SelectedDiskEvent=2 under PowerLoss filter, got disk=%d ev=%d", p.Read(m.SelectedDisk), p.Read(m.SelectedDiskEvent))
	}
	// Switch filter to All and press End -> SelectedDiskEvent jumps to last event (2).
	p.Set(m.DiskFilter, "All")
	p.Frame()
	p.Key("end")
	p.Frame()
	if p.Read(m.SelectedDiskEvent) != 2 {
		t.Fatalf("expected End to select last disk event 2, got %d", p.Read(m.SelectedDiskEvent))
	}

	// 3. Disk-only bundle opens directly to Tab 3 (Disk Trace), and non-virtual traces disable cross-link.
	diskOnlyPath := filepath.Join(dir, "disk_only.json")
	if err := os.WriteFile(diskOnlyPath, []byte(`{"schema_version":1,"kind":"bundle","disks":[{"node":"solo","sector_size":16,"events":[]}]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	diskOnlyDoc, err := LoadFile(diskOnlyPath)
	if err != nil {
		t.Fatalf("LoadFile disk_only: %v", err)
	}
	diskOnlyModel := newModel(diskOnlyDoc)
	if diskOnlyModel.canCrossLink() {
		t.Fatal("disk-only bundle must not enable cross-link")
	}
	if DemoDocument().Linearize.Clock != "" {
		t.Fatal("expected non-virtual demo linearize trace to keep Clock empty")
	}
	if newModel(DemoDocument()).canCrossLink() {
		t.Fatal("legacy RunParallel demo without clock=virtual must not enable cross-link")
	}
}

func TestLoadBytesSchedAndBundle(t *testing.T) {
	// 1. Flat kind="sched" matching the locked homun.trace.v1 wire schema.
	flatJSON := `{
  "schema_version": 1,
  "kind": "sched",
  "title": "TestABBA",
  "replay_token": "v1:abcd1234:8:0123456789abcdef:0102030405060708",
  "failure": "lock wait-for cycle: 0.0 -> 0.1 -> 0.0",
  "steps": 14,
  "preemptions": 2,
  "goroutines": 3,
  "deadlock": true,
  "deadlock_cycle": ["0.0", "0.1", "0.0"],
  "pct_depth": 2,
  "change_steps": [4, 9],
  "workers": [
    {"path": "0", "priority": 12, "state": "blocked_wg", "waiting_on": "WG1", "location": "main_test.go:42"},
    {"path": "0.0", "priority": 4, "state": "blocked_lock", "waiting_on": "M2", "location": "main_test.go:50"},
    {"path": "0.1", "priority": 8, "state": "blocked_lock", "waiting_on": "M1", "location": "main_test.go:62"}
  ],
  "events": [
    {"step": 1, "worker": "0", "prev_worker": "", "kind": "switch", "preempted": false, "lock_id": "", "location": "main_test.go:20", "detail": ""},
    {"step": 4, "worker": "0.1", "prev_worker": "0.0", "kind": "switch", "preempted": true, "lock_id": "", "location": "main_test.go:58", "detail": "pct drop"},
    {"step": 5, "worker": "0.1", "kind": "lock", "lock_id": "M2", "location": "main_test.go:60"}
  ],
  "omitted_events": 17,
  "lock_order_warnings": [
    {"lock_a": "M1", "lock_b": "M2", "worker_1": "0.0", "site_1": "a.go:10 -> a.go:12", "worker_2": "0.1", "site_2": "a.go:20 -> a.go:22"}
  ]
}`
	doc, err := LoadBytes([]byte(flatJSON), "flat_sched.json")
	if err != nil {
		t.Fatalf("LoadBytes flat sched failed: %v", err)
	}
	if doc.Sched == nil || doc.DST != nil || doc.Linearize != nil || len(doc.Disks) != 0 {
		t.Fatalf("expected sched-only document, got %+v", doc)
	}
	s := doc.Sched
	if s.Title != "TestABBA" || s.Steps != 14 || s.Preemptions != 2 || s.Goroutines != 3 || !s.Deadlock || s.PCTDepth != 2 || s.OmittedEvents != 17 {
		t.Fatalf("unexpected sched metadata: %+v", s)
	}
	if len(s.DeadlockCycle) != 3 || len(s.ChangeSteps) != 2 || len(s.Workers) != 3 || len(s.Events) != 3 || len(s.LockOrderWarnings) != 1 {
		t.Fatalf("unexpected sched collections: %+v", s)
	}
	if !s.Events[1].Preempted || s.Events[1].PrevWorker != "0.0" || s.Events[2].LockID != "M2" {
		t.Fatalf("unexpected sched events: %+v", s.Events)
	}
	if s.LockOrderWarnings[0].LockA != "M1" || s.LockOrderWarnings[0].Site2 != "a.go:20 -> a.go:22" {
		t.Fatalf("unexpected lock order warning: %+v", s.LockOrderWarnings[0])
	}

	// 2. Bundle with "sched" inherits missing title, replay_token, failure from envelope.
	bundleJSON := `{
  "schema_version": 1,
  "kind": "bundle",
  "title": "Bundle Sched Title",
  "replay_token": "v1:beefcafe:4:1111222233334444:01020304",
  "failure": "bundle failure detail",
  "sched": {
    "steps": 5,
    "preemptions": 1,
    "goroutines": 2,
    "deadlock": false,
    "events": [
      {"step": 1, "worker": "0", "kind": "lock", "lock_id": "M1", "location": "x.go:10"}
    ]
  }
}`
	bdoc, err := LoadBytes([]byte(bundleJSON), "bundle_sched.json")
	if err != nil {
		t.Fatalf("LoadBytes bundle sched failed: %v", err)
	}
	if bdoc.Sched == nil {
		t.Fatal("expected bundle.Sched to be populated")
	}
	if bdoc.Sched.Title != "Bundle Sched Title" || bdoc.Sched.ReplayToken != "v1:beefcafe:4:1111222233334444:01020304" || bdoc.Sched.Failure != "bundle failure detail" {
		t.Fatalf("expected bundle envelope metadata inheritance, got %+v", bdoc.Sched)
	}

	// 3. LoadFile delegates to LoadBytes cleanly.
	dir := t.TempDir()
	p := filepath.Join(dir, "sched.json")
	if err := os.WriteFile(p, []byte(flatJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	fdoc, err := LoadFile(p)
	if err != nil || fdoc.Sched == nil || fdoc.Source != "sched.json" {
		t.Fatalf("LoadFile sched failed: doc=%+v err=%v", fdoc, err)
	}
}

func TestSchedTabAutoSelectNavigationFilteringAndSingleRowHeader(t *testing.T) {
	// 1. Auto-select tab rules: sched-only -> 4, disk-only -> 3, empty -> 2.
	schedDoc := &Document{
		Source: "sched-only.json",
		Sched: &SchedTrace{
			Title:         "Omitted & Filtered Sched",
			ReplayToken:   "v1:12345678:6:abcdef0123456789:010203040506",
			Steps:         8,
			Preemptions:   1,
			Goroutines:    3,
			Deadlock:      false,
			PCTDepth:      2,
			ChangeSteps:   []int{3},
			OmittedEvents: 42,
			Workers: []SchedWorkerInfo{
				{Path: "0", Priority: 10, State: "runnable", Location: "app.go:12"},
				{Path: "0.0", Priority: 8, State: "exited", Location: "app.go:24"},
				{Path: "0.1", Priority: 6, State: "runnable", Location: "app.go:36"},
			},
			Events: []SchedEvent{
				{Step: 1, Worker: "0", Kind: "switch", Location: "app.go:10"},
				{Step: 2, Worker: "0.0", Kind: "lock", LockID: "M1", Location: "app.go:20"},
				{Step: 3, Worker: "0.1", PrevWorker: "0.0", Kind: "switch", Preempted: true, Location: "app.go:30"},
				{Step: 3, Worker: "0.1", Kind: "block_lock", LockID: "M1", Location: "app.go:32"},
				{Step: 4, Worker: "0.0", Kind: "unlock", LockID: "M1", Location: "app.go:22"},
				{Step: 5, Worker: "0.1", Kind: "rlock", LockID: "RW1", Location: "app.go:34"},
				{Step: 6, Worker: "0.1", Kind: "recv_pre", Location: "app.go:36"},
			},
		},
	}

	// Verify wait intervals are derived BEFORE filtering.
	blockedAt := computeSchedBlockedAt(schedDoc.Sched.Events)
	if blockedAt[3]["0.1"] != "M1" || blockedAt[4]["0.1"] != "M1" || blockedAt[5]["0.1"] != "" {
		t.Fatalf("unexpected pre-filter blocked intervals: [3]=%v [4]=%v [5]=%v", blockedAt[3], blockedAt[4], blockedAt[5])
	}

	// Verify initTab precedence across document shapes.
	probeInitTab := func(doc *Document) int {
		var pm *model
		pr := ggui.ProbeBuilder(func() ggui.Widget {
			pm = newModel(doc)
			return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(pm), buildView(pm)))
		}, ggui.Sz(1240, 820))
		defer pr.Close()
		pr.Frame()
		return pr.Read(pm.Tab)
	}
	if got := probeInitTab(schedDoc); got != 4 {
		t.Fatalf("expected sched-only doc to auto-select tab 4, got %d", got)
	}
	if got := probeInitTab(&Document{Disks: []DiskTrace{{Node: "n0"}}}); got != 3 {
		t.Fatalf("expected disk-only doc to auto-select tab 3, got %d", got)
	}
	if got := probeInitTab(&Document{}); got != 2 {
		t.Fatalf("expected empty doc to fall back to corpus tab 2, got %d", got)
	}

	// 2. Verify header stays strictly single-row at both 1240 and 1280 widths.
	for _, width := range []float64{1240, 1280} {
		var hm *model
		hp := ggui.ProbeBuilder(func() ggui.Widget {
			hm = newModel(DemoDocument())
			return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(hm), buildView(hm)))
		}, ggui.Sz(width, 820))
		hp.Frame()
		tabs := []string{"DST Sequence", "Linearize Timeline", "Corpus Explorer", "Disk Trace", "Concurrency"}
		var firstY float64
		for i, lbl := range tabs {
			found, ok := hp.Find(lbl)
			if !ok {
				hp.Close()
				t.Fatalf("width=%.0f: missing tab button %q", width, lbl)
			}
			if i == 0 {
				firstY = found.Rect.Origin.Y
			} else if found.Rect.Origin.Y != firstY {
				hp.Close()
				t.Fatalf("width=%.0f: tab %q wrapped to Y=%.1f (expected single-row Y=%.1f)", width, lbl, found.Rect.Origin.Y, firstY)
			}
		}
		hp.Close()
	}

	// 3. Headless Probe on sched-only doc: Ctrl+4 / Ctrl+5, OmittedEvents, filters & keyboard navigation.
	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(schedDoc)
		return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(m), buildView(m)))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.Frame()

	if p.Read(m.Tab) != 4 {
		t.Fatalf("expected initial tab 4, got %d", p.Read(m.Tab))
	}
	if sem := p.Semantics().String(); !strings.Contains(sem, "Schedule Inspector") || !strings.Contains(sem, "Omitted 42") {
		t.Fatalf("expected Schedule Inspector and Omitted 42 badge in semantics:\n%s", sem)
	}

	// Ctrl+4 -> tab 3 (Disk Trace), Ctrl+5 -> tab 4 (Concurrency).
	p.Key("ctrl+4")
	p.Frame()
	if p.Read(m.Tab) != 3 {
		t.Fatalf("expected ctrl+4 -> tab 3, got %d", p.Read(m.Tab))
	}
	p.Key("ctrl+5")
	p.Frame()
	if p.Read(m.Tab) != 4 {
		t.Fatalf("expected ctrl+5 -> tab 4, got %d", p.Read(m.Tab))
	}

	// Home / Down / End / Up navigation under All filter.
	p.Key("home")
	p.Frame()
	if p.Read(m.SelectedSchedEvent) != 0 {
		t.Fatalf("expected Home -> 0, got %d", p.Read(m.SelectedSchedEvent))
	}
	p.Key("down")
	p.Frame()
	if p.Read(m.SelectedSchedEvent) != 1 {
		t.Fatalf("expected Down -> 1, got %d", p.Read(m.SelectedSchedEvent))
	}
	p.Key("end")
	p.Frame()
	if p.Read(m.SelectedSchedEvent) != len(schedDoc.Sched.Events)-1 {
		t.Fatalf("expected End -> %d, got %d", len(schedDoc.Sched.Events)-1, p.Read(m.SelectedSchedEvent))
	}
	p.Key("up")
	p.Frame()
	if p.Read(m.SelectedSchedEvent) != len(schedDoc.Sched.Events)-2 {
		t.Fatalf("expected Up -> %d, got %d", len(schedDoc.Sched.Events)-2, p.Read(m.SelectedSchedEvent))
	}

	// Filter: Preemptions -> only index 2 (switch + Preempted: true).
	p.Tap("Preemptions")
	p.Frame()
	if rows := p.Read(m.VisibleSchedIndices); len(rows) != 1 || rows[0] != 2 {
		t.Fatalf("expected Preemptions filter -> [2], got %v", rows)
	}
	if p.Read(m.SelectedSchedEvent) != 2 {
		t.Fatalf("expected SelectedSchedEvent synced to 2, got %d", p.Read(m.SelectedSchedEvent))
	}

	// Filter: Locks -> indices [1, 3, 4, 5].
	p.Tap("Locks")
	p.Frame()
	if rows := p.Read(m.VisibleSchedIndices); len(rows) != 4 || rows[0] != 1 || rows[3] != 5 {
		t.Fatalf("expected Locks filter -> [1 3 4 5], got %v", rows)
	}
	// Click the 2nd visible row in the Concurrency Schedule Diagram (selects row index 1 -> orig event 3, and focuses canvas).
	canvasFound, ok := p.Find("Concurrency Schedule Diagram")
	if !ok {
		t.Fatal("expected Concurrency Schedule Diagram in semantics")
	}
	p.Click(ggui.Pt(canvasFound.Rect.Origin.X+220, canvasFound.Rect.Origin.Y+schedTopH+schedRowH*1.5))
	p.Frame()
	if p.Read(m.SelectedSchedEvent) != 3 {
		t.Fatalf("expected clicking 2nd Locks row to select event 3, got %d", p.Read(m.SelectedSchedEvent))
	}
	p.Key("end")
	p.Frame()
	if p.Read(m.SelectedSchedEvent) != 5 {
		t.Fatalf("expected End under Locks -> 5, got %d", p.Read(m.SelectedSchedEvent))
	}
	p.Key("home")
	p.Frame()
	if p.Read(m.SelectedSchedEvent) != 1 {
		t.Fatalf("expected Home under Locks -> 1, got %d", p.Read(m.SelectedSchedEvent))
	}
	p.Key("down")
	p.Frame()
	if p.Read(m.SelectedSchedEvent) != 3 {
		t.Fatalf("expected Down under Locks -> 3, got %d", p.Read(m.SelectedSchedEvent))
	}
	p.Key("up")
	p.Frame()
	if p.Read(m.SelectedSchedEvent) != 1 {
		t.Fatalf("expected Up under Locks -> 1, got %d", p.Read(m.SelectedSchedEvent))
	}

	// Filter: Blocked -> indices [3 (block_lock), 6 (recv_pre)].
	p.Tap("Blocked")
	p.Frame()
	if rows := p.Read(m.VisibleSchedIndices); len(rows) != 2 || rows[0] != 3 || rows[1] != 6 {
		t.Fatalf("expected Blocked filter -> [3 6], got %v", rows)
	}

	// Filter: Deadlock on non-deadlock trace -> empty result sets SelectedSchedEvent == -1!
	p.Tap("Deadlock")
	p.Frame()
	if rows := p.Read(m.VisibleSchedIndices); len(rows) != 0 {
		t.Fatalf("expected empty Deadlock filter, got %v", rows)
	}
	if p.Read(m.SelectedSchedEvent) != -1 {
		t.Fatalf("expected SelectedSchedEvent == -1 for empty filter, got %d", p.Read(m.SelectedSchedEvent))
	}
	// Focus canvas and verify navigation keys on empty filter remain safe and keep -1.
	p.Click(ggui.Pt(canvasFound.Rect.Origin.X+220, canvasFound.Rect.Origin.Y+schedTopH+16))
	p.Key("end")
	p.Key("home")
	p.Key("up")
	p.Key("down")
	p.Frame()
	if p.Read(m.SelectedSchedEvent) != -1 {
		t.Fatalf("expected SelectedSchedEvent to stay -1 after nav on empty filter, got %d", p.Read(m.SelectedSchedEvent))
	}

	// Also verify DemoDocument() tab 4 (AB-BA deadlock cycle + Jump to Deadlock + light/dark toggle).
	var dm *model
	dp := ggui.ProbeBuilder(func() ggui.Widget {
		dm = newModel(DemoDocument())
		return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(dm), buildView(dm)))
	}, ggui.Sz(1280, 900))
	defer dp.Close()
	dp.StrictDiagnostics(t)
	dp.Key("ctrl+5")
	dp.Frame()
	if dp.Read(dm.Tab) != 4 {
		t.Fatalf("expected DemoDocument ctrl+5 -> tab 4, got %d", dp.Read(dm.Tab))
	}
	dp.Key("home")
	dp.Frame()
	if dp.Read(dm.SelectedSchedEvent) != 0 {
		t.Fatalf("expected Home on demo sched -> 0, got %d", dp.Read(dm.SelectedSchedEvent))
	}
	dp.Tap("Jump to Deadlock")
	dp.Frame()
	if got := dp.Read(dm.SelectedSchedEvent); got != len(DemoDocument().Sched.Events)-1 {
		t.Fatalf("expected Jump to Deadlock -> %d, got %d", len(DemoDocument().Sched.Events)-1, got)
	}
	dp.Set(dm.Dark, false)
	dp.Frame()
}

func TestSchedStressLayout12Workers256Events(t *testing.T) {
	// Build 12 workers ("0", "0.0" .. "0.10") x 256 events with missing Workers list,
	// Deadlock == true with empty DeadlockCycle, self-loop switch, and Goodlock warnings.
	workerPaths := []string{"0"}
	for i := range 11 {
		workerPaths = append(workerPaths, fmt.Sprintf("0.%d", i))
	}
	events := make([]SchedEvent, 0, 256)
	kinds := []string{"switch", "lock_pre", "lock", "unlock", "block_lock", "rlock", "runlock", "block_wg"}
	locks := []string{"", "M1", "M1", "M1", "M2", "RW1", "RW1", "WG1"}
	for i := range 256 {
		w := workerPaths[i%len(workerPaths)]
		prev := workerPaths[(i+len(workerPaths)-1)%len(workerPaths)]
		if i == 16 {
			// Exercise self-loop switch handling cleanly.
			prev = w
		}
		k := kinds[i%len(kinds)]
		ev := SchedEvent{
			Step:      i/2 + 1, // Multiple events sharing the same Step!
			Worker:    w,
			Kind:      k,
			LockID:    locks[i%len(locks)],
			Location:  fmt.Sprintf("stress_test.go:%d", 10+(i%90)),
			Detail:    fmt.Sprintf("event #%d on %s", i, w),
			Preempted: k == "switch" && i%3 == 0,
		}
		if k == "switch" {
			ev.PrevWorker = prev
		}
		events = append(events, ev)
	}

	stressDoc := &Document{
		Source: "stress-12x256.json",
		Sched: &SchedTrace{
			Title:         "Stress 12 Workers × 256 Events (Missing Workers + Empty Cycle)",
			ReplayToken:   "v1:feedface:256:0123456789abcdef:01020304",
			Failure:       "all 12 goroutines blocked (no lock cycle)",
			Steps:         128,
			Preemptions:   11,
			Goroutines:    12,
			Deadlock:      true,
			DeadlockCycle: nil, // Explicitly empty cycle with Deadlock == true
			PCTDepth:      3,
			ChangeSteps:   []int{10, 42, 99},
			Workers:       nil, // Explicitly missing Workers list!
			Events:        events,
			OmittedEvents: 128,
			LockOrderWarnings: []SchedLockOrderWarning{
				{
					LockA:   "M1",
					LockB:   "M2",
					Worker1: "0.0",
					Site1:   "stress_test.go:21 -> stress_test.go:25",
					Worker2: "0.10",
					Site2:   "stress_test.go:40 -> stress_test.go:44",
				},
			},
		},
	}

	// Verify deterministic natural spawn-path derivation with missing Workers list.
	lanes, idxMap := deriveSchedLanes(stressDoc.Sched)
	if len(lanes) != 12 {
		t.Fatalf("expected 12 derived lanes, got %d", len(lanes))
	}
	if lanes[0].Path != "0" || lanes[1].Path != "0.0" || lanes[10].Path != "0.9" || lanes[11].Path != "0.10" {
		t.Fatalf("expected natural spawn-path ordering, got first=%q second=%q [10]=%q last=%q",
			lanes[0].Path, lanes[1].Path, lanes[10].Path, lanes[11].Path)
	}
	if idxMap["0.10"] != 11 {
		t.Fatalf("expected idxMap[0.10]=11, got %d", idxMap["0.10"])
	}

	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(stressDoc)
		return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(m), buildView(m)))
	}, ggui.Sz(1240, 820))
	defer p.Close()
	p.StrictDiagnostics(t)

	// Layout & paint in dark mode, pan horizontally & vertically, toggle light mode, and filter.
	p.Frame()
	if p.Read(m.Tab) != 4 {
		t.Fatalf("expected auto-select tab 4, got %d", p.Read(m.Tab))
	}
	if sem := p.Semantics().String(); !strings.Contains(sem, "Lock-Order Warnings (1)") || !strings.Contains(sem, "Deadlock Cycle") {
		t.Fatalf("expected Lock-Order Warnings and Deadlock Cycle in inspector semantics:\n%s", sem)
	}

	// Pan horizontally across the 12 worker lanes and vertically across 256 rows.
	p.Set(m.SchedHOffset, 420)
	p.Set(m.SchedOffset, 3600)
	p.Frame()

	// Scroll to bottom (deadlock banner) and toggle light mode.
	p.Key("end")
	p.Set(m.Dark, false)
	p.Frame()
	if p.Read(m.SelectedSchedEvent) != 255 {
		t.Fatalf("expected End to select event 255, got %d", p.Read(m.SelectedSchedEvent))
	}
	p.Key("home")
	p.Set(m.SchedHOffset, 0)
	p.Frame()
	if p.Read(m.SelectedSchedEvent) != 0 {
		t.Fatalf("expected Home to select event 0, got %d", p.Read(m.SelectedSchedEvent))
	}
}

func TestLoadBytesLinearizeWorkersBounds(t *testing.T) {
	cases := []struct {
		name string
		json string
	}{
		{"max_int64", `{"kind":"linearize","workers":9223372036854775807}`},
		{"billion", `{"kind":"linearize","workers":1000000000}`},
		{"negative", `{"kind":"linearize","workers":-1}`},
		{"bundle_huge", `{"kind":"bundle","linearize":{"workers":9223372036854775807}}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadBytes([]byte(tc.json), tc.name+".json"); err == nil {
				t.Fatalf("expected error for %s payload, got nil", tc.name)
			}
		})
	}
	l := layoutLinear(&LinearizeTrace{Workers: math.MaxInt})
	if got := l.workers(); got != maxLinearizeWorkers {
		t.Fatalf("expected layoutLinear to clamp workers to %d, got %d", maxLinearizeWorkers, got)
	}
}

func TestUIMoveEventTopologyAndDSTFamilyCache(t *testing.T) {
	// 1. moveEvent when SelectedEvent == -1 with delta == -1 selects last row; delta == 1 selects first row.
	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(DemoDocument())
		return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(m), buildView(m)))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.Frame()

	lastEvent := len(DemoDocument().DST.Events) - 1
	// Focus the DST Sequence Diagram canvas so arrow keys route directly to m.moveEvent.
	diagram, ok := p.Find("DST Sequence Diagram")
	if !ok {
		t.Fatal("missing diagram")
	}
	p.Click(ggui.Pt(diagram.Rect.Origin.X+200, diagram.Rect.Origin.Y+dstTopH+dstRowH*0.5))
	p.Set(m.SelectedEvent, -1)
	p.Frame()
	p.Key("up")
	p.Frame()
	if got := p.Read(m.SelectedEvent); got != lastEvent {
		t.Fatalf("expected Up with SelectedEvent=-1 to select last event %d, got %d", lastEvent, got)
	}

	p.Set(m.SelectedEvent, -1)
	p.Frame()
	p.Key("down")
	p.Frame()
	if got := p.Read(m.SelectedEvent); got != 0 {
		t.Fatalf("expected Down with SelectedEvent=-1 to select first event 0, got %d", got)
	}

	// 2. Topology node click when SelectedEvent == -1 searches from len(d.Events)-1.
	p.Set(m.SelectedEvent, -1)
	p.Frame()
	topo, ok := p.Find("Network topology map")
	if !ok {
		t.Fatal("missing topology")
	}
	p.Click(ggui.Pt(topo.Rect.Origin.X+60, topo.Rect.Origin.Y+120))
	p.Frame()
	if got := p.Read(m.SelectedEvent); got != 15 {
		t.Fatalf("expected topology n2 click with SelectedEvent=-1 to select 15, got %d", got)
	}

	// 3. dstCanvas caches empty messageFamily when ev.ID == 0.
	zeroIDDoc := &Document{
		Source: "zero-id.json",
		DST: &DSTTrace{
			Title:  "Zero ID DST",
			Nodes:  []string{"n0", "n1"},
			Events: []TraceEvent{{Kind: "ADVANCE", ID: 0, Detail: "+1ms"}},
		},
	}
	var zm *model
	var dc *dstCanvas
	zp := ggui.ProbeBuilder(func() ggui.Widget {
		zm = newModel(zeroIDDoc)
		anim := newReveal("en")
		w := ggui.Custom(func(mt *ggui.Mount) *dstCanvas {
			dc = &dstCanvas{
				anim:       anim,
				model:      zm,
				dst:        zm.doc.DST,
				indices:    anim.rows(zm.VisibleDSTIndices),
				selected:   zm.SelectedEvent,
				hovered:    -1,
				nodeIdxMap: map[string]int{"n0": 0, "n1": 1},
				crashedAt:  []map[string]bool{{}},
			}
			mt.Handle(ggui.Handlers{Pointer: dc.pointer, Key: dc.key, Describe: dc.Describe})
			return dc
		})
		return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(zm), w))
	}, ggui.Sz(800, 400))
	defer zp.Close()
	zp.Frame()
	if dc == nil || !dc.familyValid || dc.familyFocus != 0 || len(dc.family) != 0 {
		t.Fatalf("expected cached empty family (valid=true, focus=0, len=0), got valid=%v focus=%d family=%v", dc != nil && dc.familyValid, dc.familyFocus, dc.family)
	}
	// Replace sentinel map; a second Paint with the same focus=0 must NOT recompute because familyValid is true.
	sentinel := map[uint64]bool{99: true}
	dc.family = sentinel
	zp.Frame()
	if !dc.family[99] {
		t.Fatal("expected dstCanvas to reuse cached family when ev.ID == 0 and focus is unchanged")
	}
}

func TestUIEventPlayerAndMoveSchedEventFromUnselected(t *testing.T) {
	// 1. eventPlayer Next/Prev from -1 and stale index must select ids[0] / ids[len-1] (not skip ids[0]).
	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(DemoDocument())
		return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(m), buildView(m)))
	}, ggui.Sz(1280, 900))
	defer p.Close()
	p.StrictDiagnostics(t)
	p.Frame()

	// Filter DST to Faults so ids[0] > 0, then test Next/Prev from -1 and from a stale non-member index.
	p.Tap("Faults")
	p.Frame()
	ids := p.Read(m.VisibleDSTIndices)
	if len(ids) < 2 {
		t.Fatalf("expected >= 2 Faults events in DemoDocument, got %v", ids)
	}
	staleIdx := 0
	for slices.Contains(ids, staleIdx) {
		staleIdx++
	}

	for _, start := range []int{-1, staleIdx} {
		p.Set(m.SelectedEvent, start)
		p.Frame()
		p.Tap("Next")
		p.Frame()
		if got := p.Read(m.SelectedEvent); got != ids[0] {
			t.Fatalf("eventPlayer Next from %d: got %d, want ids[0]=%d (ids=%v)", start, got, ids[0], ids)
		}

		p.Set(m.SelectedEvent, start)
		p.Frame()
		p.Tap("Prev")
		p.Frame()
		if got := p.Read(m.SelectedEvent); got != ids[len(ids)-1] {
			t.Fatalf("eventPlayer Prev from %d: got %d, want ids[last]=%d (ids=%v)", start, got, ids[len(ids)-1], ids)
		}
	}

	// 2. moveSchedEvent with pos < 0 (-1 and stale index not in filtered rows).
	p.Key("ctrl+5")
	p.Frame()
	p.Tap("Locks")
	p.Frame()
	schedRows := p.Read(m.VisibleSchedIndices)
	if len(schedRows) < 2 {
		t.Fatalf("expected >= 2 Locks rows in DemoDocument, got %v", schedRows)
	}
	staleSched := 0
	for slices.Contains(schedRows, staleSched) {
		staleSched++
	}
	canvasFound, ok := p.Find("Concurrency Schedule Diagram")
	if !ok {
		t.Fatal("missing Concurrency Schedule Diagram")
	}
	// Focus the sched canvas so up/down route through moveSchedEvent.
	p.Click(ggui.Pt(canvasFound.Rect.Origin.X+220, canvasFound.Rect.Origin.Y+schedTopH+schedRowH*0.5))
	p.Frame()
	for _, start := range []int{-1, staleSched} {
		p.Set(m.SelectedSchedEvent, start)
		p.Frame()
		p.Key("down")
		p.Frame()
		if got := p.Read(m.SelectedSchedEvent); got != schedRows[0] {
			t.Fatalf("moveSchedEvent(+1) from %d: got %d, want %d", start, got, schedRows[0])
		}

		p.Set(m.SelectedSchedEvent, start)
		p.Frame()
		p.Key("up")
		p.Frame()
		if got := p.Read(m.SelectedSchedEvent); got != schedRows[len(schedRows)-1] {
			t.Fatalf("moveSchedEvent(-1) from %d: got %d, want %d", start, got, schedRows[len(schedRows)-1])
		}
	}
}

func TestUIEmptyDocumentsTabsAndNavigation(t *testing.T) {
	cases := []struct {
		name string
		doc  *Document
	}{
		{"all_nil", &Document{Source: "empty.json"}},
		{
			"empty_non_nil",
			&Document{
				Source:    "empty-non-nil.json",
				DST:       &DSTTrace{Title: "Empty DST"},
				Linearize: &LinearizeTrace{Title: "Empty Linearize", Verdict: "linearizable"},
				Disks:     []DiskTrace{{Node: "n0", SectorSize: 4096}},
				Sched:     &SchedTrace{Title: "Empty Sched"},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var m *model
			p := ggui.ProbeBuilder(func() ggui.Widget {
				m = newModel(tc.doc)
				return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(m), buildView(m)))
			}, ggui.Sz(1240, 820))
			defer p.Close()
			p.StrictDiagnostics(t)
			p.Frame()

			for tabIdx, chord := range []string{"ctrl+1", "ctrl+2", "ctrl+3", "ctrl+4", "ctrl+5"} {
				p.Key(chord)
				p.Frame()
				if got := p.Read(m.Tab); got != tabIdx {
					t.Fatalf("%s: expected tab %d, got %d", chord, tabIdx, got)
				}
				for _, nav := range []string{"home", "end", "up", "down", "left", "right"} {
					p.Key(nav)
					p.Frame()
				}
			}
		})
	}
}

func TestLoadBytesErrorsLoadFileMissingAndLoadCorpusDirFiltering(t *testing.T) {
	// 1. LoadBytes error paths & sched:null in bundle.
	errCases := []struct {
		name string
		raw  string
	}{
		{"malformed_json", `{"kind":`},
		{"unknown_kind", `{"schema_version":1,"kind":"mystery"}`},
		{"malformed_dst", `{"kind":"dst","events":"not-an-array"}`},
		{"malformed_linearize", `{"kind":"linearize","operations":"bad"}`},
		{"malformed_sched", `{"kind":"sched","events":"bad"}`},
		{"malformed_sched_in_bundle", `{"kind":"bundle","sched":{"events":"bad"}}`},
	}
	for _, tc := range errCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := LoadBytes([]byte(tc.raw), tc.name+".json"); err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
		})
	}

	doc, err := LoadBytes([]byte(`{"schema_version":1,"kind":"bundle","title":"NullSched","sched":null}`), "nullsched.json")
	if err != nil {
		t.Fatalf("bundle with sched:null should succeed, got: %v", err)
	}
	if doc.Sched != nil {
		t.Fatalf("expected doc.Sched == nil for sched:null, got %+v", doc.Sched)
	}

	// 2. LoadFile on missing path.
	if _, err := LoadFile(filepath.Join(t.TempDir(), "does-not-exist.json")); err == nil {
		t.Fatal("expected error from LoadFile on missing file")
	}

	// 3. LoadCorpusDir ignoring symlinks, non-.replay files, and corrupt v1/v2 tokens.
	root := t.TempDir()
	propDir := filepath.Join(root, "TestProp_12345678")
	if err := os.MkdirAll(propDir, 0o755); err != nil {
		t.Fatal(err)
	}
	validTok := "v1:9ee8f7d7:4:2b51e07be041112d:01020000\n"
	validPath := filepath.Join(propDir, "valid.replay")
	if err := os.WriteFile(validPath, []byte(validTok), 0o644); err != nil {
		t.Fatal(err)
	}
	// Corrupt v1 token (truncated hex) and unsupported v2 token.
	if err := os.WriteFile(filepath.Join(propDir, "corrupt_v1.replay"), []byte("v1:9ee8f7d7:4:2b51e07be041112d:zz\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(propDir, "v2.replay"), []byte("v2:9ee8f7d7:4:2b51e07be041112d:01020000\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Non-.replay file with valid token content.
	if err := os.WriteFile(filepath.Join(propDir, "ignored.txt"), []byte(validTok), 0o644); err != nil {
		t.Fatal(err)
	}
	// Symlink to valid .replay file must be ignored (best-effort on Windows without symlink privileges).
	symPath := filepath.Join(propDir, "symlink.replay")
	if err := os.Symlink(validPath, symPath); err != nil && !os.IsPermission(err) {
		t.Logf("symlink skipped: %v", err)
	}

	entries := LoadCorpusDir(root)
	if len(entries) != 1 {
		t.Fatalf("expected exactly 1 valid corpus entry, got %d: %+v", len(entries), entries)
	}
	if entries[0].Path != validPath || entries[0].Property != "TestProp_12345678" || entries[0].Count != 4 {
		t.Fatalf("unexpected corpus entry: %+v", entries[0])
	}
	if got := LoadCorpusDir(""); got != nil {
		t.Fatalf("LoadCorpusDir(\"\") = %v, want nil", got)
	}
}
