package ui

import (
	"os"
	"path/filepath"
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
	p.Click(ggui.Pt(952, 656))
	if p.Read(m.SelectedEvent) != 15 {
		t.Fatalf("topology n2 selected %d", p.Read(m.SelectedEvent))
	}
	p.Click(ggui.Pt(340, 372))
	if p.Read(m.SelectedEvent) != 4 {
		t.Fatal("click SEND")
	}
	p.Key("ctrl+2")
	if p.Read(m.Tab) != 1 {
		t.Fatal("tab")
	}
	p.Key("left")
	if p.Read(m.PrefixSlider) != 3 || p.Read(m.PrefixStep) != 3 {
		t.Fatal("slider sync")
	}
	p.Tap("Blocked #6")
	if p.Read(m.SelectedOp) != 6 || p.Read(m.PrefixStep) != 4 {
		t.Fatal("blocked jump")
	}
	p.Click(ggui.Pt(460, 702))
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
