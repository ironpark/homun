package homun

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/ironpark/homun/internal/tape"
)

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
	t.Helper()
	cfg := resolveConfig(opts, true)
	propID := t.Name()
	if cfg.propID != "" {
		propID = cfg.propID
	}
	runStrictReplay(t, propID, encoded, cfg, prop, false)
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
			appendPruneReport(evPath, fmt.Sprintf("REPLAY_RUN\t%s\t%s", hex.EncodeToString(sum[:]), propID))
		}
	}

	src := tape.NewReplaySource(rd.Values, tape.Limits{MaxDraws: cfg.maxDraws})
	out := runSingle(t, propID, src, prop, nil)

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
				appendPruneReport(evPath, fmt.Sprintf("REPLAY_FAIL\t%s\t%s\t%s", hex.EncodeToString(sum[:]), propID, out.sig.String()))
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
