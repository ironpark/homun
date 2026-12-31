package homun

import (
	"flag"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun/internal/tape"
)

func isFuzzingWorker() bool {
	if fl := flag.Lookup("test.fuzz"); fl != nil && fl.Value.String() != "" {
		return true
	}
	if fl := flag.Lookup("test.fuzzworker"); fl != nil && fl.Value.String() == "true" {
		return true
	}
	return false
}

// Fuzz bridges a homun property directly into Go's native coverage-guided fuzzer.
//
// Behavior:
//   - During active fuzzing (`go test -fuzz=...`), homun shrinking and corpus saving are
//     disabled so they never conflict with Go's native fuzzer minimization.
//   - During normal `go test` seed/corpus execution, failing seeds are shrunk by homun;
//     when HOMUN_SAVE_CORPUS=1 (or WithSaveCorpus(true)) is set outside CI, the shrunk
//     counterexample is verified under strict ModeReplay before saving to the corpus.
//   - If HOMUN_REPLAY matches propID (f.Name() or WithPropID), strict Replay runs against that recorded tape.
func Fuzz(f *testing.F, prop func(t *T), opts ...Option) {
	if f == nil {
		panic("homun.Fuzz: nil *testing.F")
	}
	if prop == nil {
		panic("homun.Fuzz: nil property function")
	}
	f.Helper()
	cfg := resolveConfig(opts, true)
	limits := tape.Limits{MaxDraws: cfg.maxDraws}
	fuzzTestName := f.Name()
	propID := fuzzTestName
	if cfg.propID != "" {
		propID = cfg.propID
	}

	replayForThisFuzz, err := matchReplayOverride(cfg, propID)
	if err != nil {
		f.Fatalf("%v", err)
	}

	f.Add([]byte{})

	var ranReplay atomic.Bool
	f.Fuzz(func(t *testing.T, data []byte) {
		if replayForThisFuzz {
			if !ranReplay.CompareAndSwap(false, true) {
				return
			}
			runStrictReplay(t, propID, cfg.replayOverride, cfg, prop, true)
			return
		}

		src := tape.NewFuzzSource(data, limits)
		out := runSingle(t, propID, src, prop, nil)
		switch out.outcome {
		case tape.OutcomePass, tape.OutcomeDiscard:
			return
		case tape.OutcomeFail:
			if isFuzzingWorker() {
				replayStr := tape.EncodeReplay(propID, out.choices, out.spans)
				htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, replayStr, out.payload)
				jsonNote := maybeWriteTraceJSON(t, propID, cfg, replayStr, out.payload)
				t.Fatalf("homun: fuzz property failed (%s)\n%s%s%s\nreproduce:\n  HOMUN_REPLAY=%s go test -run=%s",
					out.sig, formatPayloadDetails(out.payload), htmlNote, jsonNote, replayStr, formatGoTestRunPattern(fuzzTestName))
				return
			}
			sRes := shrinkFailure(t, propID, fuzzTestName, 0, cfg, out, prop, nil, nil)
			bestReplay := tape.EncodeReplay(propID, sRes.BestChoices, sRes.BestSpans)
			if cfg.saveCorpus && !isCIEnv() && sRes.Status != tape.ShrinkFlaky {
				wantSchema := tape.SchemaHash(sRes.BestChoices, sRes.BestSpans)
				verifySrc := tape.NewReplaySource(sRes.Best, limits)
				verifyOut := runSingle(t, propID, verifySrc, prop, nil)
				schemaStatus := verifySrc.ValidateReplay(len(sRes.BestChoices), wantSchema)
				sigOK := cfg.shrinkAny || sRes.BestSig.Matches(verifyOut.sig)
				if verifyOut.outcome == tape.OutcomeFail && schemaStatus == tape.OutcomePass && sigOK {
					if savedPath, err := saveCorpusEntry(cfg, propID, bestReplay); err != nil {
						t.Logf("homun: failed to save regression corpus entry: %v", err)
					} else if savedPath != "" {
						t.Logf("homun: saved regression corpus entry to %s", savedPath)
					}
				} else {
					t.Logf("homun: skipping corpus save: strict ModeReplay verification did not reproduce shrunk failure (outcome=%s, schema=%s, sig=%s, want=%s)",
						verifyOut.outcome, schemaStatus, verifyOut.sig, sRes.BestSig)
				}
			}
			if bestPayload, ok := sRes.BestPayload.(runPayload); ok {
				if htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, bestReplay, bestPayload); htmlNote != "" {
					t.Logf("%s", strings.TrimPrefix(htmlNote, "\n"))
				}
				if jsonNote := maybeWriteTraceJSON(t, propID, cfg, bestReplay, bestPayload); jsonNote != "" {
					t.Logf("%s", strings.TrimPrefix(jsonNote, "\n"))
				}
			}
			t.Fatalf("%s", formatFailureReport(propID, fuzzTestName, 0, false, len(out.canonical), out, &sRes))
		default:
			t.Fatalf("homun: unexpected fuzz outcome %s", out.outcome)
		}
	})
}
