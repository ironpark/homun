package ui

import (
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

func assertValidSVG(t *testing.T, svg string) {
	t.Helper()
	if !strings.HasPrefix(svg, `<svg xmlns="http://www.w3.org/2000/svg"`) {
		t.Fatalf("SVG missing expected root element header:\n%.200s", svg)
	}
	if !strings.HasSuffix(strings.TrimSpace(svg), "</svg>") {
		t.Fatalf("SVG missing closing </svg> tag")
	}

	// Verify 100% well-formed XML 1.0 via stdlib encoding/xml.
	dec := xml.NewDecoder(strings.NewReader(svg))
	var rootName string
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("invalid XML in rendered SVG: %v", err)
		}
		if se, ok := tok.(xml.StartElement); ok && rootName == "" {
			rootName = se.Name.Local
		}
	}
	if rootName != "svg" {
		t.Fatalf("expected root element <svg>, got <%s>", rootName)
	}

	// Verify zero external URLs (only the SVG namespace URI is permitted).
	stripped := strings.ReplaceAll(svg, "http://www.w3.org/2000/svg", "")
	if strings.Contains(stripped, "http://") || strings.Contains(stripped, "https://") {
		t.Fatalf("rendered SVG must not contain external URLs")
	}
}

func TestRenderSVGAllSectionsAndThemes(t *testing.T) {
	doc := DemoDocument()

	for _, th := range []SVGTheme{SVGThemeAuto, SVGThemeDark, SVGThemeLight} {
		t.Run("theme_"+string(th), func(t *testing.T) {
			svg1, err := RenderSVG(doc, SVGOptions{Theme: th})
			if err != nil {
				t.Fatalf("RenderSVG(%s): %v", th, err)
			}
			assertValidSVG(t, svg1)

			// Must be strictly deterministic.
			svg2, err := RenderSVG(doc, SVGOptions{Theme: th})
			if err != nil {
				t.Fatalf("RenderSVG second call(%s): %v", th, err)
			}
			if svg1 != svg2 {
				t.Fatalf("RenderSVG(%s) produced non-deterministic output", th)
			}

			if th == SVGThemeAuto && !strings.Contains(svg1, "prefers-color-scheme: dark") {
				t.Errorf("auto theme should emit prefers-color-scheme media query")
			}
			if th != SVGThemeAuto && strings.Contains(svg1, "prefers-color-scheme") {
				t.Errorf("explicit theme %s should not emit prefers-color-scheme media query", th)
			}

			for _, want := range []string{
				"DST Network Sequence",
				"Linearizability Timeline",
				"Concurrency Schedule",
				"Disk Trace",
				"DEADLOCK WAIT-FOR CYCLE:",
				"HOMUN_REPLAY=",
				"POWER LOSS · BOOT #2",
			} {
				if !strings.Contains(svg1, want) {
					t.Errorf("theme %s: expected SVG to contain %q", th, want)
				}
			}
		})
	}

	// Individual section filters.
	sectionExpect := map[SVGSection]string{
		SVGSectionDST:       "DST Network Sequence",
		SVGSectionLinearize: "Linearizability Timeline",
		SVGSectionSched:     "Concurrency Schedule",
		SVGSectionDisk:      "Disk Trace",
	}
	for sec, want := range sectionExpect {
		t.Run("section_"+string(sec), func(t *testing.T) {
			svg, err := RenderSVG(doc, SVGOptions{Section: sec})
			if err != nil {
				t.Fatalf("RenderSVG(section=%s): %v", sec, err)
			}
			assertValidSVG(t, svg)
			if !strings.Contains(svg, want) {
				t.Errorf("section %s: expected %q in output", sec, want)
			}
			for otherSec, otherHeading := range sectionExpect {
				if otherSec != sec && strings.Contains(svg, otherHeading) {
					t.Errorf("section %s: unexpected heading %q from section %s", sec, otherHeading, otherSec)
				}
			}
		})
	}
}

func TestRenderSVGStandaloneKindsAndErrors(t *testing.T) {
	cases := []struct {
		name    string
		jsonRaw string
		want    string
	}{
		{
			name: "dst_only",
			jsonRaw: `{
				"schema_version": 1,
				"kind": "dst",
				"title": "Partition Split",
				"failure": "dual leaders",
				"nodes": ["a", "b"],
				"stats": {"Sent": 2, "Delivered": 1, "DroppedCut": 1, "Cuts": 1},
				"events": [
					{"At": 0, "Kind": "SEND", "ID": 1, "From": "a", "To": "b", "Detail": "msg"},
					{"At": 1000000, "Kind": "CRASH", "From": "b"},
					{"At": 2000000, "Kind": "RESTART", "From": "b"},
					{"At": 3000000, "Kind": "SEND", "ID": 2, "From": "a", "To": "a", "Detail": "self"}
				]
			}`,
			want: "DST Network Sequence",
		},
		{
			name: "linearize_only",
			jsonRaw: `{
				"schema_version": 1,
				"kind": "linearize",
				"title": "KV Check",
				"verdict": "linearizable",
				"workers": 2,
				"operations": [
					{"idx": 0, "worker": 0, "call": 0, "return": 1000000, "label": "Put(k,1)"},
					{"idx": 1, "worker": 1, "call": 500000, "return": 2000000, "label": "Get(k)->1"}
				],
				"best_prefix": [0, 1]
			}`,
			want: "LINEARIZABLE",
		},
		{
			name: "sched_only",
			jsonRaw: `{
				"schema_version": 1,
				"kind": "sched",
				"title": "Race Schedule",
				"steps": 3,
				"preemptions": 1,
				"goroutines": 2,
				"deadlock": false,
				"workers": [
					{"path": "0", "priority": 1, "state": "done"},
					{"path": "0.0", "priority": 2, "state": "done"}
				],
				"events": [
					{"step": 1, "worker": "0", "kind": "spawn", "detail": "0.0"},
					{"step": 2, "worker": "0.0", "prev_worker": "0", "kind": "switch", "preempted": true}
				]
			}`,
			want: "Concurrency Schedule",
		},
		{
			name: "disk_only_bundle",
			jsonRaw: `{
				"schema_version": 1,
				"kind": "bundle",
				"title": "WAL Crash",
				"failure": "torn write lost commit",
				"disks": [{
					"node": "db0",
					"sector_size": 512,
					"stats": {"Writes": 1, "PowerLosses": 1, "TornWrites": 1, "Corruptions": 1},
					"events": [
						{"Seq": 1, "Boot": 1, "Kind": "WRITE", "Path": "wal.bin", "Detail": "off=0 len=512"},
						{"Seq": 2, "Boot": 2, "Kind": "POWERLOSS", "Path": ".", "Detail": "torn sector"}
					]
				}]
			}`,
			want: "Disk Trace · db0",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			doc, err := LoadBytes([]byte(tc.jsonRaw), tc.name+".json")
			if err != nil {
				t.Fatalf("LoadBytes: %v", err)
			}
			svg, err := RenderSVG(doc, SVGOptions{})
			if err != nil {
				t.Fatalf("RenderSVG: %v", err)
			}
			assertValidSVG(t, svg)
			if !strings.Contains(svg, tc.want) {
				t.Errorf("expected %q in rendered SVG", tc.want)
			}
		})
	}

	// Error cases.
	if _, err := RenderSVG(nil, SVGOptions{}); err == nil {
		t.Error("expected error for nil doc")
	}
	if _, err := RenderSVG(&Document{}, SVGOptions{}); err == nil {
		t.Error("expected error for empty doc")
	}
	if _, err := RenderSVG(DemoDocument(), SVGOptions{Theme: "neon"}); err == nil {
		t.Error("expected error for invalid theme")
	}
	if _, err := RenderSVG(DemoDocument(), SVGOptions{Section: "nope"}); err == nil {
		t.Error("expected error for invalid section")
	}
	dstOnly := &Document{DST: DemoDocument().DST}
	if _, err := RenderSVG(dstOnly, SVGOptions{Section: SVGSectionSched}); err == nil {
		t.Error("expected error when requesting missing sched section")
	}
}

func TestRenderSVGXMLSafetyAndXSS(t *testing.T) {
	evil := `<script>alert("xss")</script> & ']]>'\x00` + "\x00\x07\x0b\x1f\x7f"
	doc := &Document{
		Source: evil,
		DST: &DSTTrace{
			Title:       "Title " + evil,
			Failure:     "Failure " + evil,
			ReplayToken: "v1:" + evil,
			Nodes:       []string{"n0" + evil, "n1"},
			Events: []TraceEvent{
				{At: time.Millisecond, Kind: "SEND", ID: 1, From: "n0" + evil, To: "n1", Detail: evil, Location: "f.go:1:" + evil},
			},
		},
		Linearize: &LinearizeTrace{
			Title:   evil,
			Verdict: "non-linearizable",
			Reason:  evil,
			Workers: 1,
			Operations: []LinearizeOp{
				{Idx: 0, Worker: 0, Call: 0, Return: time.Millisecond, Label: evil, Location: evil},
			},
			Blocked: []BlockedOp{{OpIdx: 0, Err: evil}},
		},
		Sched: &SchedTrace{
			Title:         evil,
			Deadlock:      true,
			DeadlockCycle: []string{"0" + evil, "0.0"},
			Workers:       []SchedWorkerInfo{{Path: "0" + evil, State: "blocked_lock", WaitingOn: evil, Location: evil}},
			Events:        []SchedEvent{{Step: 1, Worker: "0" + evil, Kind: "deadlock", LockID: evil, Detail: evil, Location: evil}},
		},
		Disks: []DiskTrace{{
			Node:   evil,
			Events: []DiskEvent{{Seq: 1, Boot: 1, Kind: "WRITE", Path: evil, Detail: evil, Location: evil}},
		}},
	}

	svg, err := RenderSVG(doc, SVGOptions{Title: evil})
	if err != nil {
		t.Fatalf("RenderSVG with adversarial text: %v", err)
	}
	assertValidSVG(t, svg)
	if strings.Contains(svg, "<script>") {
		t.Fatalf("unescaped <script> tag leaked into SVG")
	}
	if !strings.Contains(svg, "&lt;script&gt;") {
		t.Fatalf("expected escaped &lt;script&gt; text in SVG")
	}
}

func TestRenderSVGEventWindowing(t *testing.T) {
	dstEvs := make([]TraceEvent, 120)
	schedEvs := make([]SchedEvent, 120)
	diskEvs := make([]DiskEvent, 120)
	for i := range 120 {
		dstEvs[i] = TraceEvent{At: time.Duration(i) * time.Millisecond, Kind: "SEND", ID: uint64(i + 1), From: "n0", To: "n1", Detail: "m"}
		schedEvs[i] = SchedEvent{Step: i + 1, Worker: "0", Kind: "lock", LockID: "M1"}
		diskEvs[i] = DiskEvent{Seq: uint64(i + 1), Boot: 1, Kind: "WRITE", Path: "wal.log", Detail: "w"}
	}
	doc := &Document{
		DST:   &DSTTrace{Title: "Big", Nodes: []string{"n0", "n1"}, Events: dstEvs},
		Sched: &SchedTrace{Title: "Big", Steps: 120, Goroutines: 1, Events: schedEvs},
		Disks: []DiskTrace{{Node: "n0", Events: diskEvs}},
	}

	svg, err := RenderSVG(doc, SVGOptions{MaxEvents: 25, Width: 900})
	if err != nil {
		t.Fatalf("RenderSVG windowed: %v", err)
	}
	assertValidSVG(t, svg)
	for _, want := range []string{
		"95 earlier events omitted",
		"95 earlier schedule events omitted",
		"95 earlier disk events omitted",
	} {
		if !strings.Contains(svg, want) {
			t.Errorf("expected omission banner %q in windowed SVG", want)
		}
	}
}

func TestWriteSVGAndDefaultExportPath(t *testing.T) {
	tmp := t.TempDir()
	doc := DemoDocument()
	doc.SourcePath = filepath.Join(tmp, "traces", "bug.json")

	got := DefaultSVGExportPath(doc, "")
	want := filepath.Join(tmp, "traces", "bug.svg")
	if got != want {
		t.Fatalf("DefaultSVGExportPath = %q, want %q", got, want)
	}
	if gotOverride := DefaultSVGExportPath(doc, tmp); gotOverride != filepath.Join(tmp, "bug.svg") {
		t.Fatalf("DefaultSVGExportPath(override) = %q", gotOverride)
	}
	if gotFallback := DefaultSVGExportPath(&Document{}, ""); gotFallback != "homun-trace.svg" {
		t.Fatalf("DefaultSVGExportPath(fallback) = %q", gotFallback)
	}

	if err := WriteSVG(want, doc, SVGOptions{Theme: SVGThemeDark}); err != nil {
		t.Fatalf("WriteSVG: %v", err)
	}
	raw, err := os.ReadFile(want)
	if err != nil {
		t.Fatalf("ReadFile(%s): %v", want, err)
	}
	assertValidSVG(t, string(raw))
}

func TestUIHeadlessProbeExportSVG(t *testing.T) {
	tmp := t.TempDir()
	doc := DemoDocument()
	doc.SourcePath = filepath.Join(tmp, "counterexample.json")

	var m *model
	p := ggui.ProbeBuilder(func() ggui.Widget {
		m = newModel(doc)
		return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(m), buildView(m)))
	}, ggui.Sz(1280, 860))
	defer p.Close()

	p.Frame()
	p.Tap("Export SVG")
	p.Frame()

	outPath := filepath.Join(tmp, "counterexample.svg")
	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("expected Export SVG button to write %s: %v", outPath, err)
	}
	assertValidSVG(t, string(raw))
	// Default UI theme is Dark=true, so exported SVG should use explicit dark theme.
	if strings.Contains(string(raw), "prefers-color-scheme") {
		t.Errorf("expected UI dark-mode export to use explicit dark palette")
	}
	status := p.Read(m.ExportStatus)
	if !strings.Contains(status, outPath) {
		t.Errorf("expected ExportStatus to mention %q, got %q", outPath, status)
	}
}
