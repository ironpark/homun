package homun

import (
	"math/rand/v2"
	"testing"

	"github.com/ironpark/homun/internal/tape"
)

// RunAndShrinkForTest runs Check's find+shrink loop without failing the outer testing.T,
// returning the ShrinkResult, drawn values, and Replay string for deterministic shrink tests.
func RunAndShrinkForTest(
	outer testing.TB,
	prop func(t *T),
	opts ...Option,
) (found bool, origLen int, sRes tape.ShrinkResult, replayStr string, drawn map[string]any) {
	cfg := resolveConfig(opts, false)
	if !cfg.hasSeed {
		cfg.seed = 1
	}
	if cfg.maxDiscards <= 0 {
		cfg.maxDiscards = max(cfg.checks*10, 1000)
	}
	limits := tape.Limits{MaxDraws: cfg.maxDraws}
	rng := rand.New(rand.NewPCG(cfg.seed, cfg.seed^0x9e3779b97f4a7c15))

	passed := 0
	discards := 0
	for passed < cfg.checks {
		size := 0.0
		if cfg.checks > 1 {
			size = float64(passed) / float64(cfg.checks-1)
		}
		src := tape.NewCheckSource(rng, size, limits)
		out := runSingle(outer, outer.Name(), src, prop, nil)
		switch out.outcome {
		case tape.OutcomePass:
			passed++
		case tape.OutcomeDiscard:
			discards++
			if discards > cfg.maxDiscards {
				return false, 0, tape.ShrinkResult{}, "", nil
			}
		case tape.OutcomeFail:
			initial := tape.EvalResult{
				Outcome:   out.outcome,
				Choices:   out.choices,
				Canonical: out.canonical,
				Spans:     out.spans,
				Sig:       out.sig,
				Payload:   out.payload,
			}
			sCfg := tape.ShrinkConfig{
				MaxRuns:       cfg.maxShrinks,
				MaxCandidates: cfg.maxCandidates,
				Timeout:       cfg.shrinkTimeout,
				AnyFailure:    cfg.shrinkAny,
			}
			res := tape.Shrink(initial, sCfg, func(cand []uint64) tape.EvalResult {
				ss := tape.NewShrinkSource(cand, limits)
				r := runSingle(outer, outer.Name(), ss, prop, nil)
				return tape.EvalResult{
					Outcome:     r.outcome,
					Choices:     r.choices,
					Canonical:   r.canonical,
					Spans:       r.spans,
					ShrinkHints: r.shrinkHints,
					Sig:         r.sig,
					Payload:     r.payload,
				}
			})
			rep := tape.EncodeReplay(outer.Name(), res.BestChoices, res.BestSpans)
			dm := make(map[string]any)
			if p, ok := res.BestPayload.(runPayload); ok {
				for _, d := range p.drawn {
					dm[d.label] = d.val
				}
			}
			return true, len(out.canonical), res, rep, dm
		}
	}
	return false, 0, tape.ShrinkResult{}, "", nil
}

// ReplayRawForTest executes strict ModeReplay and returns the raw Outcome + schema validation result.
func ReplayRawForTest(outer testing.TB, encoded string, prop func(t *T)) (tape.Outcome, tape.Outcome, error) {
	rd, err := tape.DecodeReplay(encoded, tape.DefaultMaxDraws)
	if err != nil {
		return tape.OutcomeSchemaMismatch, tape.OutcomeSchemaMismatch, err
	}
	src := tape.NewReplaySource(rd.Values, tape.Limits{})
	out := runSingle(outer, outer.Name(), src, prop, nil)
	schemaOut := src.ValidateReplay(rd.Count, rd.SchemaHash)
	return out.outcome, schemaOut, nil
}

// EvalFuzzBytesForTest executes prop once in ModeFuzz against data and returns Outcome.
func EvalFuzzBytesForTest(outer testing.TB, data []byte, prop func(t *T)) tape.Outcome {
	src := tape.NewFuzzSource(data, tape.Limits{MaxDraws: 2000})
	return runSingle(outer, outer.Name(), src, prop, nil).outcome
}

// EvalCheckSingleForTest runs prop once in ModeCheck and returns its Outcome and failure messages.
func EvalCheckSingleForTest(outer testing.TB, seed uint64, prop func(t *T)) (tape.Outcome, []string) {
	rng := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	src := tape.NewCheckSource(rng, 0.5, tape.Limits{})
	out := runSingle(outer, outer.Name(), src, prop, nil)
	return out.outcome, out.payload.failMsgs
}

// RunGoexitProbeForTest runs prop with outer TB directly so subprocess/Goexit behavior can be verified.
func RunGoexitProbeForTest(outer testing.TB, prop func(t *T)) {
	rng := rand.New(rand.NewPCG(1, 2))
	src := tape.NewCheckSource(rng, 0.5, tape.Limits{})
	_ = runSingle(outer, outer.Name(), src, prop, func() string { return "\n  probe_hint=ok" })
}
