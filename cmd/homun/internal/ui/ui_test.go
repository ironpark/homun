package ui

import (
	"os"
	"path/filepath"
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
