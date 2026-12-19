package homun_test

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

type parsedExploreEvent struct {
	V               int    `json:"v"`
	PID             int    `json:"pid"`
	Kind            string `json:"kind"`
	PropID          string `json:"prop_id"`
	TestName        string `json:"test_name"`
	ExplicitPropID  bool   `json:"explicit_prop_id"`
	DuplicatePropID bool   `json:"duplicate_prop_id"`
	Known           bool   `json:"known"`
	AlsoFound       bool   `json:"also_found"`
	FailureSig      string `json:"failure_sig"`
	ReplayToken     string `json:"replay_token"`
	OrigChoices     int    `json:"orig_choices"`
	MinChoices      int    `json:"min_choices"`
	ShrinkStatus    string `json:"shrink_status"`
	Flaky           bool   `json:"flaky"`
	Seed            uint64 `json:"seed"`
	Checks          int    `json:"checks"`
	Discards        int    `json:"discards"`
	Summary         string `json:"summary"`
	TraceJSONFile   string `json:"trace_json_file"`
	CorpusSubdir    string `json:"corpus_subdir"`
	CustomCorpusDir bool   `json:"custom_corpus_dir"`
}

func readExploreEvents(t *testing.T, path string) []parsedExploreEvent {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatalf("open explore events %s: %v", path, err)
	}
	defer f.Close()
	var out []parsedExploreEvent
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev parsedExploreEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("unmarshal explore event %q: %v", line, err)
		}
		out = append(out, ev)
	}
	if err := sc.Err(); err != nil {
		t.Fatalf("scan explore events: %v", err)
	}
	return out
}

func TestExploreEvents_PassAndRunIgnored(t *testing.T) {
	evPath := filepath.Join(t.TempDir(), "events.jsonl")
	t.Setenv("HOMUN_EXPLORE_EVENTS", evPath)
	t.Setenv("HOMUN_NO_CACHE", "1")
	t.Setenv("HOMUN_SAVE_CORPUS", "0")

	// homun.Run must NEVER read HOMUN_EXPLORE_EVENTS.
	res := homun.Run("ignored_run", func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 10))
	}, homun.WithChecks(5), homun.WithSeed(7))
	if !res.Passed {
		t.Fatalf("expected Run to pass")
	}
	if _, err := os.Stat(evPath); !os.IsNotExist(err) {
		t.Fatalf("expected homun.Run not to create %s, err=%v", evPath, err)
	}

	// Passing Check emits a single kind="pass" event.
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("x", gen.IntRange(0, 10))
	}, homun.WithChecks(12), homun.WithSeed(42), homun.WithPropID("pass_prop"))

	events := readExploreEvents(t, evPath)
	if len(events) != 1 {
		t.Fatalf("expected 1 pass event, got %d: %+v", len(events), events)
	}
	ev := events[0]
	if ev.V != 1 || ev.PID != os.Getpid() || ev.Kind != "pass" || ev.PropID != "pass_prop" || !ev.ExplicitPropID {
		t.Fatalf("unexpected pass event: %+v", ev)
	}
	if ev.Checks != 12 || ev.Seed != 42 || ev.CorpusSubdir == "" {
		t.Fatalf("unexpected pass stats: %+v", ev)
	}
}

func TestExploreEvents_HelperSubprocess(t *testing.T) {
	mode := os.Getenv("HOMUN_EXPLORE_EVENTS_HELPER_MODE")
	if mode == "" {
		return
	}
	switch mode {
	case "multi_failure":
		homun.Check(t, func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 100))
			ht.AttachTraceJSON(func(title, replay, summary string) ([]byte, error) {
				return json.Marshal(map[string]any{
					"schema":  "homun.trace.v1",
					"kind":    "sched",
					"title":   title,
					"replay":  replay,
					"summary": summary,
				})
			})
			if x%2 == 0 && x >= 10 {
				ht.FailureID("bug_even")
				ht.Fatalf("even bug: %d", x)
			}
			if x%2 == 1 && x >= 11 {
				ht.FailureID("bug_odd")
				ht.Fatalf("odd bug: %d", x)
			}
		}, homun.WithChecks(50), homun.WithSeed(101), homun.WithMaxFailures(2), homun.WithSaveCorpus(true), homun.WithCorpusDir(os.Getenv("HOMUN_EXPLORE_EVENTS_CORPUS_DIR")))
	case "coverage_fail":
		homun.Check(t, func(ht *homun.T) {
			x := ht.Draw("x", gen.IntRange(0, 10))
			ht.Sometimes("never_true", x < 0)
		}, homun.WithChecks(10), homun.WithSeed(7))
	}
}

func TestExploreEvents_MultiFailureTracesAndSaveCorpusOverride(t *testing.T) {
	tmp := t.TempDir()
	evPath := filepath.Join(tmp, "events.jsonl")
	traceDir := filepath.Join(tmp, "traces")
	if err := os.MkdirAll(traceDir, 0o755); err != nil {
		t.Fatal(err)
	}
	corpusDir := filepath.Join(tmp, "testdata", "homun")

	cmd := exec.Command("go", "test", "-count=1", "-run=^TestExploreEvents_HelperSubprocess$", ".")
	cmd.Env = append(os.Environ(),
		"HOMUN_EXPLORE_EVENTS_HELPER_MODE=multi_failure",
		"HOMUN_EXPLORE_EVENTS_CORPUS_DIR="+corpusDir,
		"HOMUN_EXPLORE_EVENTS="+evPath,
		"HOMUN_TRACE_JSON="+traceDir,
		"HOMUN_NO_CACHE=1",
		"HOMUN_SAVE_CORPUS=0",
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected helper failure, got pass:\n%s", out)
	}

	// Verify HOMUN_SAVE_CORPUS=0 overrode WithSaveCorpus(true).
	if _, statErr := os.Stat(corpusDir); !os.IsNotExist(statErr) {
		t.Fatalf("expected HOMUN_SAVE_CORPUS=0 to suppress corpus writes")
	}

	events := readExploreEvents(t, evPath)
	var primaries []parsedExploreEvent
	for _, ev := range events {
		if ev.Kind == "failure" && !ev.AlsoFound {
			primaries = append(primaries, ev)
		}
	}
	if len(primaries) != 2 {
		t.Fatalf("expected 2 primary failure events, got %d (%+v)\noutput:\n%s", len(primaries), events, out)
	}
	sigs := map[string]bool{}
	traces := map[string]bool{}
	for _, ev := range primaries {
		sigs[ev.FailureSig] = true
		if ev.ReplayToken == "" || !strings.HasPrefix(ev.ReplayToken, "v1:") {
			t.Fatalf("missing v1 replay token in %+v", ev)
		}
		if ev.TraceJSONFile == "" || filepath.Base(ev.TraceJSONFile) != ev.TraceJSONFile {
			t.Fatalf("expected basename-only trace_json_file, got %q", ev.TraceJSONFile)
		}
		traces[ev.TraceJSONFile] = true
		if _, err := os.Stat(filepath.Join(traceDir, ev.TraceJSONFile)); err != nil {
			t.Fatalf("expected trace file %s to exist: %v", ev.TraceJSONFile, err)
		}
	}
	if !sigs["id=bug_even"] || !sigs["id=bug_odd"] {
		t.Fatalf("expected both id=bug_even and id=bug_odd, got %v", sigs)
	}
	if len(traces) != 2 {
		t.Fatalf("expected 2 distinct trace files for 2 failures, got %v", traces)
	}
}

func TestExploreEvents_CoverageFailure(t *testing.T) {
	tmp := t.TempDir()
	evPath := filepath.Join(tmp, "events.jsonl")
	cmd := exec.Command("go", "test", "-count=1", "-run=^TestExploreEvents_HelperSubprocess$", ".")
	cmd.Env = append(os.Environ(),
		"HOMUN_EXPLORE_EVENTS_HELPER_MODE=coverage_fail",
		"HOMUN_EXPLORE_EVENTS="+evPath,
		"HOMUN_NO_CACHE=1",
		"HOMUN_SAVE_CORPUS=0",
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected coverage helper failure, got pass:\n%s", out)
	}
	events := readExploreEvents(t, evPath)
	if len(events) != 1 || events[0].Kind != "coverage_failure" {
		t.Fatalf("expected 1 coverage_failure event, got %+v", events)
	}
}
