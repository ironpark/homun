package homun

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/valfmt"
)

type replayTraceDraw struct {
	Label string `json:"label"`
	Type  string `json:"type"`
	GoLit string `json:"go_lit"`
	Exact bool   `json:"exact"`
	Text  string `json:"text"`
}

type replayTraceRecord struct {
	PropID     string            `json:"prop_id"`
	TestName   string            `json:"test_name"`
	PkgName    string            `json:"pkg_name,omitempty"`
	Token      string            `json:"token"`
	Outcome    string            `json:"outcome"`
	FailureSig string            `json:"failure_sig,omitempty"`
	FailureMsg string            `json:"failure_msg,omitempty"`
	Draws      []replayTraceDraw `json:"draws,omitempty"`
	Steps      []tape.ReplayStep `json:"steps,omitempty"`
	Logs       []string          `json:"logs,omitempty"`
}

func detectCallerPackageName(fallback string) string {
	var pcs [32]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
		if !isIgnoredFrame(fr.Function, nil) {
			if pkg := readGoFilePackageClause(fr.File); pkg != "" {
				return pkg
			}
			if pkg := packageNameFromFunc(fr.Function); pkg != "" {
				return pkg
			}
			break
		}
		if !more {
			break
		}
	}
	return fallback
}

func readGoFilePackageClause(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for lines := 0; lines < 200 && sc.Scan(); lines++ {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "package ") {
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				return strings.TrimRight(fields[1], ";")
			}
		}
	}
	return ""
}

func packageNameFromFunc(fn string) string {
	if slash := strings.LastIndexByte(fn, '/'); slash >= 0 {
		fn = fn[slash+1:]
	}
	if dot := strings.IndexByte(fn, '.'); dot > 0 {
		return fn[:dot]
	}
	return ""
}

func emitReplayTrace(t *testing.T, tracePath, localPkg, propID, encoded string, out runOutcome) {
	if tracePath == "" {
		return
	}
	pkgName := detectCallerPackageName(localPkg)
	draws := make([]replayTraceDraw, 0, len(out.payload.drawn))
	for _, d := range out.payload.drawn {
		typStr := "any"
		if d.val != nil {
			typStr = reflect.TypeOf(d.val).String()
		}
		goLit, exact := valfmt.GoLiteral(d.val, pkgName)
		draws = append(draws, replayTraceDraw{
			Label: d.label,
			Type:  typStr,
			GoLit: goLit,
			Exact: exact,
			Text:  valfmt.Format(d.val),
		})
	}
	rec := replayTraceRecord{
		PropID:     propID,
		TestName:   t.Name(),
		PkgName:    pkgName,
		Token:      strings.TrimSpace(encoded),
		Outcome:    out.outcome.String(),
		FailureMsg: payloadFailureSummary(out.payload),
		Draws:      draws,
		Steps:      out.payload.replaySteps,
		Logs:       out.payload.logs,
	}
	if out.outcome == tape.OutcomeFail {
		rec.FailureSig = out.sig.String()
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return
	}
	appendPruneReport(tracePath, string(b))
}

func matchReplayOverride(cfg config, propID string) (bool, error) {
	if cfg.replayOverride == "" {
		return false, nil
	}
	if peekHash, ok := tape.PeekReplayPropHash(cfg.replayOverride); ok && !cfg.ignorePropHash && peekHash != tape.PropHash(propID) {
		return false, nil
	}
	rd, err := tape.DecodeReplay(cfg.replayOverride, cfg.maxDraws)
	if err != nil {
		return false, err
	}
	return cfg.ignorePropHash || rd.PropHash == tape.PropHash(propID), nil
}

// Replay strictly reproduces a single encoded counterexample without clamp or 0-fill.
//
// Contract:
//   - PropHash mismatch, schema/consumption mismatch, or overrun fails loudly.
//   - If schema matches and prop fails: fails with counterexample details.
//   - If schema matches and prop passes: PASSES with a log note (suitable for fix verification
//     and regression tests).
func Replay(t *testing.T, encoded string, prop func(t *T), opts ...Option) {
	if t == nil {
		panic("homun.Replay: nil *testing.T")
	}
	if prop == nil {
		panic("homun.Replay: nil property function")
	}
	t.Helper()
	cfg := resolveConfig(opts, true)
	propID := t.Name()
	if cfg.propID != "" {
		propID = cfg.propID
	}
	runStrictReplay(t, propID, encoded, cfg, prop, false)
}

type replayEvent struct {
	Kind        string `json:"kind"`
	TokenSHA256 string `json:"token_sha256"`
	PropID      string `json:"prop_id"`
	FailureSig  string `json:"failure_sig,omitempty"`
}

func emitReplayEvent(evPath string, ev replayEvent) {
	if evPath == "" || ev.Kind == "" {
		return
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return
	}
	appendPruneReport(evPath, string(b))
}

func runStrictReplay(t *testing.T, propID string, encoded string, cfg config, prop func(t *T), fromEnv bool) {
	t.Helper()
	rd, err := tape.DecodeReplay(encoded, cfg.maxDraws)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if want := tape.PropHash(propID); !cfg.ignorePropHash && rd.PropHash != want {
		t.Fatalf("homun: replay prop hash mismatch: tape has %08x, test %q has %08x (pass homun.WithIgnorePropHash() to override)",
			rd.PropHash, propID, want)
	}
	if fromEnv {
		if evPath := os.Getenv("HOMUN_REPLAY_EVENTS"); evPath != "" {
			sum := sha256.Sum256([]byte(strings.TrimSpace(encoded)))
			emitReplayEvent(evPath, replayEvent{
				Kind:        "REPLAY_RUN",
				TokenSHA256: hex.EncodeToString(sum[:]),
				PropID:      propID,
			})
		}
	}

	tracePath := ""
	if fromEnv || (cfg.replayOverride != "" && strings.TrimSpace(encoded) == strings.TrimSpace(cfg.replayOverride)) {
		tracePath = strings.TrimSpace(os.Getenv("HOMUN_REPLAY_TRACE"))
	}
	localPkg := strings.TrimSpace(os.Getenv("HOMUN_REPLAY_LOCAL_PKG"))

	src := tape.NewReplaySource(rd.Values, tape.Limits{MaxDraws: cfg.maxDraws})
	out := runSingleWithOpts(t, propID, src, prop, nil, runSingleOpts{
		recordReplayTrace: tracePath != "",
	})

	emitReplayTrace(t, tracePath, localPkg, propID, encoded, out)

	if out.outcome == tape.OutcomeOverrun {
		t.Fatalf("homun: replay overrun (generator schema likely changed): %s", strings.Join(out.payload.failMsgs, "; "))
	}
	if out.outcome == tape.OutcomeDiscard {
		t.Fatalf("homun: replay was discarded (Assume/Filter rejected recorded tape)")
	}
	if out.outcome == tape.OutcomeFail {
		htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, encoded, out.payload)
		jsonNote := maybeWriteTraceJSON(t, propID, cfg, encoded, out.payload)
		if src.ValidateReplay(rd.Count, rd.SchemaHash) == tape.OutcomeSchemaMismatch {
			gotHash := tape.SchemaHash(out.choices, out.spans)
			t.Fatalf("homun: replay failed, but tape schema/consumption mismatched recorded trace (got %d choices, want %d; schema %016x != %016x)\n%s%s%s",
				len(out.choices), rd.Count, gotHash, rd.SchemaHash, formatPayloadDetails(out.payload), htmlNote, jsonNote)
		}
		if fromEnv {
			if evPath := os.Getenv("HOMUN_REPLAY_EVENTS"); evPath != "" {
				sum := sha256.Sum256([]byte(strings.TrimSpace(encoded)))
				emitReplayEvent(evPath, replayEvent{
					Kind:        "REPLAY_FAIL",
					TokenSHA256: hex.EncodeToString(sum[:]),
					PropID:      propID,
					FailureSig:  out.sig.String(),
				})
			}
		}
		t.Fatalf("homun: replay reproduced failure (%s)\n%s%s%s", out.sig, formatPayloadDetails(out.payload), htmlNote, jsonNote)
	}
	if src.ValidateReplay(rd.Count, rd.SchemaHash) == tape.OutcomeSchemaMismatch {
		gotHash := tape.SchemaHash(out.choices, out.spans)
		t.Fatalf("homun: replay passed with schema mismatch (got %d choices, want %d; schema %016x != %016x)",
			len(out.choices), rd.Count, gotHash, rd.SchemaHash)
	}
	t.Logf("homun: replay passed (recorded failure no longer reproduces)")
}
