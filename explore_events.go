package homun

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun/internal/atomicfile"
)

type exploreEvent struct {
	V               int    `json:"v"`
	PID             int    `json:"pid"`
	Kind            string `json:"kind"`
	PropID          string `json:"prop_id"`
	TestName        string `json:"test_name"`
	ExplicitPropID  bool   `json:"explicit_prop_id,omitempty"`
	DuplicatePropID bool   `json:"duplicate_prop_id,omitempty"`
	Known           bool   `json:"known,omitempty"`
	AlsoFound       bool   `json:"also_found,omitempty"`
	FailureSig      string `json:"failure_sig,omitempty"`
	ReplayToken     string `json:"replay_token,omitempty"`
	OrigChoices     int    `json:"orig_choices,omitempty"`
	MinChoices      int    `json:"min_choices,omitempty"`
	ShrinkStatus    string `json:"shrink_status,omitempty"`
	Flaky           bool   `json:"flaky,omitempty"`
	Seed            uint64 `json:"seed,omitempty"`
	Checks          int    `json:"checks,omitempty"`
	Discards        int    `json:"discards,omitempty"`
	CovHits         int    `json:"cov_hits,omitempty"`
	CovBuckets      int    `json:"cov_buckets,omitempty"`
	CovEdges        int    `json:"cov_edges,omitempty"`
	NoveltyHits     int    `json:"novelty_hits,omitempty"`
	CmpProgress     int    `json:"cmp_progress,omitempty"`
	CorpusSize      int    `json:"corpus_size,omitempty"`
	Summary         string `json:"summary,omitempty"`
	TraceJSONFile   string `json:"trace_json_file,omitempty"`
	CorpusSubdir    string `json:"corpus_subdir,omitempty"`
	CustomCorpusDir bool   `json:"custom_corpus_dir,omitempty"`
}

var (
	exploreEventsMu sync.Mutex
	exploreTraceSeq atomic.Uint64
)

func emitExploreEvent(cfg config, ev exploreEvent) {
	if cfg.exploreEventsPath == "" {
		return
	}
	ev.V = 1
	ev.PID = os.Getpid()
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	raw = append(raw, '\n')

	exploreEventsMu.Lock()
	defer exploreEventsMu.Unlock()
	f, err := os.OpenFile(cfg.exploreEventsPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return
	}
	_, _ = f.Write(raw)
	_ = f.Close()
}

// maybeWriteExploreTraceJSON writes a trace JSON file for payload and returns:
//   - note: the human-readable log note (same format as maybeWriteTraceJSON)
//   - basename: when cfg.exploreEventsPath != "" and HOMUN_TRACE_JSON points to a directory,
//     the unique basename written inside that directory (never a full path).
//
// When cfg.exploreEventsPath == "", it delegates directly to maybeWriteTraceJSON so
// existing trace filenames and behavior remain completely unchanged.
func maybeWriteExploreTraceJSON(t *testing.T, propID string, cfg config, replayToken string, payload runPayload) (note string, basename string) {
	if payload.traceJSON == nil || cfg.pruneMode == pruneDryRun {
		return "", ""
	}
	if cfg.exploreEventsPath == "" {
		return maybeWriteTraceJSON(t, propID, cfg, replayToken, payload), ""
	}
	env := strings.TrimSpace(os.Getenv("HOMUN_TRACE_JSON"))
	if env == "" || env == "0" || strings.EqualFold(env, "false") {
		return "", ""
	}
	if env == "1" || strings.EqualFold(env, "true") || strings.HasSuffix(strings.ToLower(env), ".json") {
		return maybeWriteTraceJSON(t, propID, cfg, replayToken, payload), ""
	}
	sum := sha256.Sum256([]byte(propID + "\x00" + replayToken))
	seq := exploreTraceSeq.Add(1)
	name := fmt.Sprintf("%d_%d_%s.trace.json", os.Getpid(), seq, hex.EncodeToString(sum[:6]))
	path := filepath.Join(env, name)
	data, err := payload.traceJSON(propID, replayToken, payloadFailureSummary(payload))
	if err != nil {
		t.Logf("homun: failed to encode trace JSON for %s: %v", path, err)
		return "", ""
	}
	if err := atomicfile.WriteFile(path, ".homun-trace-*.json", string(data)); err != nil {
		t.Logf("homun: failed to write trace JSON to %s: %v", path, err)
		return "", ""
	}
	return fmt.Sprintf("\ntrace json: %s\n  inspect: homun ui %s", path, path), name
}
