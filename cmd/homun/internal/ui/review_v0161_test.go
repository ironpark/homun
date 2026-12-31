package ui

import (
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLoadBytesSchemaVersionAndErrorPrefix(t *testing.T) {
	if _, err := LoadBytes([]byte(`{"schema_version":2,"kind":"dst"}`), "future.json"); err == nil || !strings.Contains(err.Error(), "schema_version") {
		t.Fatalf("expected unsupported schema_version error, got %v", err)
	}
	if _, err := LoadBytes([]byte(`{bad json`), "bad.json"); err == nil || strings.Contains(err.Error(), "homun ui:") {
		t.Fatalf("expected ui/trace.go error without hardcoded 'homun ui:' prefix, got %v", err)
	}
}

func TestLoadFileAndWriteSVGRejectSymlinks(t *testing.T) {
	dir := t.TempDir()
	realFile := filepath.Join(dir, "trace.json")
	if err := os.WriteFile(realFile, []byte(`{"schema_version":1,"kind":"dst","nodes":["a"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.json")
	if err := os.Symlink(realFile, link); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, err := LoadFile(link); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected LoadFile to reject symlink, got %v", err)
	}
	svgLink := filepath.Join(dir, "out.svg")
	if err := os.Symlink(filepath.Join(dir, "target.svg"), svgLink); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if err := WriteSVG(svgLink, DemoDocument(), SVGOptions{}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected WriteSVG to reject symlink, got %v", err)
	}
}

func TestSVGWrapEllipsisAndCapsAndOverflow(t *testing.T) {
	wrapped := svgWrap("one two three four five six seven eight", 10, 2)
	if len(wrapped) != 2 || !strings.HasSuffix(wrapped[1], "…") {
		t.Fatalf("expected ellipsis on truncated svgWrap line, got %q", wrapped)
	}

	// Huge duration axis ticks must not overflow int64 into negative timestamps.
	ops := make([]LinearizeOp, maxSVGLinOps+10)
	for i := range ops {
		ops[i] = LinearizeOp{Idx: i, Worker: i % 2, Call: 0, Return: time.Duration(math.MaxInt64 / 2), Label: "Op"}
	}
	nodes := make([]string, maxSVGDSTNodes+5)
	for i := range nodes {
		nodes[i] = fmt.Sprintf("n%d", i)
	}
	disks := make([]DiskTrace, maxSVGDisks+2)
	for i := range disks {
		disks[i] = DiskTrace{Node: fmt.Sprintf("d%d", i)}
	}
	schedWorkers := make([]SchedWorkerInfo, maxSVGSchedLanes+4)
	for i := range schedWorkers {
		schedWorkers[i] = SchedWorkerInfo{Path: fmt.Sprintf("0.%d", i)}
	}
	schedEvents := []SchedEvent{
		{Step: 1, Worker: "0.0", Kind: "spawn"},
		{Step: 2, Worker: schedWorkers[maxSVGSchedLanes+1].Path, PrevWorker: schedWorkers[maxSVGSchedLanes+2].Path, Kind: "switch"},
	}
	doc := &Document{
		Source:    "caps.json",
		DST:       &DSTTrace{Nodes: nodes, Events: []TraceEvent{{At: time.Millisecond, Kind: "SEND", From: "n0", To: "n1"}}},
		Linearize: &LinearizeTrace{Verdict: "unknown", Workers: 2, Operations: ops},
		Sched:     &SchedTrace{Workers: schedWorkers, Events: schedEvents},
		Disks:     disks,
	}
	svg, err := RenderSVG(doc, SVGOptions{Section: SVGSectionAll})
	if err != nil {
		t.Fatalf("RenderSVG caps: %v", err)
	}
	for _, want := range []string{"nodes omitted", "operations omitted", "goroutine lanes omitted", "additional disk traces omitted"} {
		if !strings.Contains(svg, want) {
			t.Fatalf("expected omission banner %q in rendered SVG", want)
		}
	}
}

func TestCanvasCheckpointParityAndTopologyCap(t *testing.T) {
	// Sched checkpoints must match computeSchedBlockedAt across checkpoint boundaries (>256 events).
	events := make([]SchedEvent, stateCheckpointInterval*2+25)
	for i := range events {
		w := fmt.Sprintf("0.%d", i%3)
		switch i % 5 {
		case 0:
			events[i] = SchedEvent{Step: i, Worker: w, Kind: "lock_pre", LockID: "M1"}
		case 1:
			events[i] = SchedEvent{Step: i, Worker: w, Kind: "switch"}
		case 2:
			events[i] = SchedEvent{Step: i, Worker: w, Kind: "lock", LockID: "M1"}
		default:
			events[i] = SchedEvent{Step: i, Worker: w, Kind: "point"}
		}
	}
	full := computeSchedBlockedAt(events)
	sc := &schedCanvas{
		sched:              &SchedTrace{Events: events},
		blockedCheckpoints: computeSchedBlockedCheckpoints(events),
	}
	for i := range events {
		got := sc.blockedStateAt(i)
		if !maps.Equal(got, full[i]) {
			t.Fatalf("sched checkpoint mismatch at index %d: got=%v want=%v", i, got, full[i])
		}
	}

	// DST checkpoints must match full CRASH/RESTART replay across boundaries.
	dstEvents := make([]TraceEvent, stateCheckpointInterval*2+10)
	for i := range dstEvents {
		kind := "SEND"
		if i%17 == 0 {
			kind = "CRASH"
		} else if i%29 == 0 {
			kind = "RESTART"
		}
		dstEvents[i] = TraceEvent{At: time.Duration(i), Kind: kind, From: fmt.Sprintf("n%d", i%4)}
	}
	dc := &dstCanvas{dst: &DSTTrace{Events: dstEvents}}
	down := map[string]bool{}
	want := make([]map[string]bool, len(dstEvents))
	for i, ev := range dstEvents {
		if i%stateCheckpointInterval == 0 {
			dc.crashedCheckpoints = append(dc.crashedCheckpoints, maps.Clone(down))
		}
		if ev.Kind == "CRASH" {
			down[ev.From] = true
		} else if ev.Kind == "RESTART" {
			delete(down, ev.From)
		}
		want[i] = maps.Clone(down)
	}
	for i := range dstEvents {
		if got := dc.crashedStateAt(i); !maps.Equal(got, want[i]) {
			t.Fatalf("dst checkpoint mismatch at index %d: got=%v want=%v", i, got, want[i])
		}
	}

	// Topology node cap and deduplication.
	raw := make([]string, maxTopologyNodes+20)
	for i := range raw {
		raw[i] = fmt.Sprintf("node-%d", i)
	}
	raw[1] = "node-0"
	dedup := dedupTopologyNodes(raw)
	if len(dedup) != maxTopologyNodes || dedup[1] == dedup[0] {
		t.Fatalf("unexpected dedupTopologyNodes result: len=%d first2=%v", len(dedup), dedup[:2])
	}
}
