package main

import (
	"bytes"
	"encoding/xml"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func verifyXML(t *testing.T, raw string) {
	t.Helper()
	dec := xml.NewDecoder(strings.NewReader(raw))
	for {
		_, err := dec.Token()
		if err == io.EOF {
			return
		}
		if err != nil {
			t.Fatalf("invalid XML output: %v", err)
		}
	}
}

func TestRunSVGDemoToStdout(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := runSVG([]string{"-demo", "-o", "-", "-theme=auto"}, &stdout, &stderr); err != nil {
		t.Fatalf("runSVG(-demo): %v", err)
	}
	out := stdout.String()
	verifyXML(t, out)
	if !strings.Contains(out, "DST Network Sequence") || !strings.Contains(out, "Concurrency Schedule") {
		t.Fatalf("expected demo sections in SVG stdout")
	}
	if stderr.Len() != 0 {
		t.Errorf("expected empty stderr when writing to stdout, got %q", stderr.String())
	}
}

func TestRunSVGFileToFile(t *testing.T) {
	tmp := t.TempDir()
	inPath := filepath.Join(tmp, "trace.json")
	outPath := filepath.Join(tmp, "out", "bug.svg")

	traceJSON := `{
		"schema_version": 1,
		"kind": "dst",
		"title": "Lease Bug",
		"failure": "split brain",
		"replay_token": "v1:deadbeef:2:0123456789abcdef:0102",
		"nodes": ["n0", "n1"],
		"stats": {"Sent": 1, "Delivered": 1},
		"events": [
			{"At": 0, "Kind": "SEND", "ID": 1, "From": "n0", "To": "n1", "Detail": "AppendEntries"},
			{"At": 5000000, "Kind": "DELIVER", "ID": 1, "From": "n0", "To": "n1", "Detail": "AppendEntries"}
		]
	}`
	if err := os.WriteFile(inPath, []byte(traceJSON), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	err := runSVG([]string{
		"-o", outPath,
		"-theme=light",
		"-section=dst",
		"-width=900",
		"-max-events=20",
		"-title=Custom PR Diagram",
		inPath,
	}, &stdout, &stderr)
	if err != nil {
		t.Fatalf("runSVG(file): %v", err)
	}
	if stdout.Len() != 0 {
		t.Errorf("expected empty stdout when -o is set, got %d bytes", stdout.Len())
	}
	if !strings.Contains(stderr.String(), outPath) {
		t.Errorf("expected confirmation with %q on stderr, got %q", outPath, stderr.String())
	}

	raw, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read output SVG: %v", err)
	}
	svg := string(raw)
	verifyXML(t, svg)
	for _, want := range []string{
		`width="900"`,
		"Custom PR Diagram",
		"HOMUN_REPLAY=v1:deadbeef:2:0123456789abcdef:0102",
		"AppendEntries",
	} {
		if !strings.Contains(svg, want) {
			t.Errorf("expected %q in generated SVG", want)
		}
	}
}

func TestRunSVGErrors(t *testing.T) {
	tmp := t.TempDir()
	tracePath := filepath.Join(tmp, "dst.json")
	if err := os.WriteFile(tracePath, []byte(`{"schema_version":1,"kind":"dst","nodes":["n0"],"events":[]}`), 0o644); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name string
		args []string
	}{
		{"no_args", nil},
		{"demo_and_file", []string{"-demo", tracePath}},
		{"too_many_args", []string{tracePath, tracePath}},
		{"invalid_theme", []string{"-demo", "-theme=rainbow"}},
		{"invalid_section", []string{"-demo", "-section=unknown"}},
		{"missing_section", []string{"-section=sched", tracePath}},
		{"missing_file", []string{filepath.Join(tmp, "nope.json")}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if err := runSVG(tc.args, &stdout, &stderr); err == nil {
				t.Errorf("expected error for %v, got nil", tc.args)
			}
		})
	}
}
