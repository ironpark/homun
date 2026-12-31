package homun

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ironpark/homun/internal/tape"
)

const defaultExhaustMaxCases = 1024

// ExhaustResult holds structured diagnostics returned by RunExhaust.
type ExhaustResult struct {
	Passed        bool
	Cases         int
	Discards      int
	Exhausted     bool
	Truncated     bool
	FailureSig    string
	FailureReport string
	Replay        string
	Logs          []string
}

// RunExhaust deterministically enumerates the finite Choice-Tape decision tree of prop in
// lexicographic order without a *testing.T and returns structured results.
//
// Unlike Exhaust, RunExhaust is strictly deterministic from opts alone and does not read
// HOMUN_* environment variables. The total number of evaluated cases (Cases + Discards) is
// capped at 1024 by default, or n when WithChecks(n) is explicitly passed; if the domain
// exceeds the cap, RunExhaust stops with Truncated == true, Exhausted == false, Passed == false.
//
// Panics immediately if prop is nil.
func RunExhaust(propName string, prop func(t *T), opts ...Option) ExhaustResult {
	if prop == nil {
		panic("homun.RunExhaust: prop must not be nil")
	}
	cfg := resolveConfig(opts, false)
	propID := propName
	if cfg.propID != "" {
		propID = cfg.propID
	}
	res, _, _ := executeExhaust(nil, propID, propName, cfg, prop)
	return res
}

// Exhaust deterministically enumerates the entire finite Choice-Tape decision tree of prop
// in lexicographic order.
//
// Properties that draw zero choices run exactly once. Discarded paths (t.Assume / gen.Filter)
// prune their unevaluated subtrees immediately. The first failing case is reported with a
// standard v1: Replay token (and HOMUN_REPLAY is honored just like Check).
//
// Total evaluated cases (Cases + Discards) are capped at 1024 by default, or n when
// WithChecks(n) (or HOMUN_CHECKS) is explicitly set. If the domain exceeds this cap before
// completing enumeration, Exhaust fails loudly via t.Fatalf so oversized domains are never
// mistaken for complete verification.
//
// Panics immediately if t or prop is nil.
func Exhaust(t *testing.T, prop func(t *T), opts ...Option) {
	if t == nil {
		panic("homun.Exhaust: t must not be nil")
	}
	if prop == nil {
		panic("homun.Exhaust: prop must not be nil")
	}
	t.Helper()

	cfg := resolveConfig(opts, true)
	propID := cfg.propID
	if propID == "" {
		propID, _ = nextPropID(t)
	} else if recordExplicitPropIDCallSite(propID) {
		emitCorpusPruneEvent(cfg.pruneEventsPath, corpusPruneEvent{Kind: "DUP_PROPID", PropID: propID})
		t.Logf("homun: warning: duplicate WithPropID(%q) used across multiple call sites", propID)
	}

	if cfg.replayOverride != "" && cfg.pruneMode == pruneOff {
		matched, err := matchReplayOverride(cfg, propID)
		if err != nil {
			t.Fatalf("%v", err)
		}
		if matched {
			runStrictReplay(t, propID, cfg.replayOverride, cfg, prop, true)
			return
		}
	}

	res, statsReport, failOut := executeExhaust(t, propID, t.Name(), cfg, prop)
	if cfg.stats && statsReport != "" {
		t.Logf("%s", statsReport)
	}
	if !res.Passed {
		if failOut != nil && res.Replay != "" {
			if htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, res.Replay, failOut.payload); htmlNote != "" {
				t.Logf("%s", strings.TrimPrefix(htmlNote, "\n"))
			}
			if jsonNote := maybeWriteTraceJSON(t, propID, cfg, res.Replay, failOut.payload); jsonNote != "" {
				t.Logf("%s", strings.TrimPrefix(jsonNote, "\n"))
			}
		}
		t.Fatalf("%s", res.FailureReport)
	}
}

func executeExhaust(outer testing.TB, propID, testName string, cfg config, prop func(*T)) (ExhaustResult, string, *runOutcome) {
	maxCases := defaultExhaustMaxCases
	if cfg.checksSet {
		maxCases = cfg.checks
	}
	maxDraws := cfg.maxDraws
	if maxDraws <= 0 {
		maxDraws = tape.DefaultMaxDraws
	}
	limits := tape.Limits{MaxDraws: maxDraws}

	buf := make([]uint64, min(maxDraws, 1024))
	var prefix []uint64
	prevPrefixLen := 0

	var stats checkStats
	cases := 0
	discards := 0

	for {
		if len(prefix) > len(buf) {
			newCap := min(max(len(prefix), len(buf)*2), maxDraws)
			buf = make([]uint64, newCap)
			prevPrefixLen = 0
		}
		copy(buf, prefix)
		if prevPrefixLen > len(prefix) {
			clear(buf[len(prefix):prevPrefixLen])
		}
		prevPrefixLen = len(prefix)

		src := tape.NewExactReplaySource(buf, limits)
		out := runSingle(outer, propID, src, prop, nil)

		switch out.outcome {
		case tape.OutcomeOverrun:
			if len(out.choices) == len(buf) && len(buf) < maxDraws && slices.Contains(out.payload.failMsgs, "tape EOF") {
				buf = make([]uint64, min(len(buf)*2, maxDraws))
				prevPrefixLen = 0
				continue
			}
			statsReport := stats.buildStatsReport(cfg.stats, cases, nil, nil, cfg.expectReached)
			return ExhaustResult{
				Passed:     false,
				Cases:      cases,
				Discards:   discards,
				FailureSig: "overrun",
				FailureReport: fmt.Sprintf("homun: Exhaust encountered choice schema overrun (property choices may be non-deterministic): %s",
					strings.Join(out.payload.failMsgs, "; ")),
				Logs: out.payload.logs,
			}, statsReport, &out

		case tape.OutcomeFail:
			replay := tape.EncodeReplay(propID, out.choices, out.spans)
			statsReport := stats.buildStatsReport(cfg.stats, cases, nil, nil, cfg.expectReached)
			return ExhaustResult{
				Passed:        false,
				Cases:         cases,
				Discards:      discards,
				FailureSig:    out.sig.String(),
				FailureReport: formatExhaustFailureReport(testName, cases, discards, out, replay),
				Replay:        replay,
				Logs:          out.payload.logs,
			}, statsReport, &out

		case tape.OutcomePass:
			cases++
			stats.recordLabels(out.payload.labels)
			stats.recordCovers(out.payload.covers, false)
			stats.recordAlways(out.payload.always)
			stats.recordSometimes(out.payload.sometimes, out.payload.covers)

		case tape.OutcomeDiscard:
			discards++
			if out.maxDrawsHit {
				statsReport := stats.buildStatsReport(cfg.stats, cases, nil, nil, cfg.expectReached)
				return ExhaustResult{
					Passed:     false,
					Cases:      cases,
					Discards:   discards,
					Exhausted:  false,
					Truncated:  true,
					FailureSig: "truncated",
					FailureReport: fmt.Sprintf(
						"homun: Exhaust hit WithMaxDraws(%d) limit (%d passed, %d discarded), truncating the finite domain; raise the limit with homun.WithMaxDraws(n) or bound generator depth",
						maxDraws, cases, discards,
					),
					Logs: out.payload.logs,
				}, statsReport, nil
			}

		default:
			statsReport := stats.buildStatsReport(cfg.stats, cases, nil, nil, cfg.expectReached)
			return ExhaustResult{
				Passed:        false,
				Cases:         cases,
				Discards:      discards,
				FailureSig:    out.outcome.String(),
				FailureReport: fmt.Sprintf("homun: Exhaust stopped with unexpected outcome %s", out.outcome),
				Logs:          out.payload.logs,
			}, statsReport, &out
		}

		// Lexicographic odometer: advance the rightmost choice that has not yet reached Max.
		nextIdx := -1
		for i := len(out.choices) - 1; i >= 0; i-- {
			if out.choices[i].Value < out.choices[i].Max {
				nextIdx = i
				break
			}
		}
		if nextIdx < 0 {
			break
		}

		if cases+discards >= maxCases {
			statsReport := stats.buildStatsReport(cfg.stats, cases, nil, nil, cfg.expectReached)
			return ExhaustResult{
				Passed:     false,
				Cases:      cases,
				Discards:   discards,
				Exhausted:  false,
				Truncated:  true,
				FailureSig: "truncated",
				FailureReport: fmt.Sprintf(
					"homun: Exhaust domain exceeded limit of %d evaluated cases (%d passed, %d discarded) before completing enumeration; raise the cap with homun.WithChecks(n) or switch to homun.Check for random exploration",
					maxCases, cases, discards,
				),
			}, statsReport, nil
		}

		prefix = prefix[:0]
		for i := range nextIdx {
			prefix = append(prefix, out.choices[i].Value)
		}
		prefix = append(prefix, out.choices[nextIdx].Value+1)
	}

	statsReport := stats.buildStatsReport(cfg.stats, cases, nil, nil, cfg.expectReached)
	if cases == 0 && discards > 0 {
		return ExhaustResult{
			Passed:     false,
			Cases:      cases,
			Discards:   discards,
			Exhausted:  true,
			FailureSig: "all_discarded",
			FailureReport: fmt.Sprintf(
				"homun: Exhaust evaluated 0 passing cases because all %d finite path(s) were discarded (Assume(false) / Filter); loosen preconditions so at least one case passes",
				discards,
			),
		}, statsReport, nil
	}

	coverReport, coverFailed := stats.evaluateCoverThresholds(cases, nil, nil)
	assertReport, assertFailed := stats.evaluateAssertions(cases, cfg.expectReached)
	warnings := stats.detectVacuousObservations(cases, nil, nil, cfg.expectReached)
	strictVacuousFailed := cfg.strictCoverage && len(warnings) > 0
	if coverFailed || assertFailed || strictVacuousFailed {
		var parts []string
		var sigParts []string
		if coverFailed {
			parts = append(parts, coverReport)
			sigParts = append(sigParts, "coverage")
		}
		if assertFailed {
			parts = append(parts, assertReport)
			sigParts = append(sigParts, "assertions")
		}
		if strictVacuousFailed {
			parts = append(parts, formatVacuousWarningsReport("homun: strict coverage failed due to vacuous observations", warnings))
			sigParts = append(sigParts, "vacuous_coverage")
		}
		return ExhaustResult{
			Passed:        false,
			Cases:         cases,
			Discards:      discards,
			Exhausted:     true,
			FailureSig:    strings.Join(sigParts, "+"),
			FailureReport: strings.Join(parts, "\n"),
		}, statsReport, nil
	}

	return ExhaustResult{
		Passed:    true,
		Cases:     cases,
		Discards:  discards,
		Exhausted: true,
	}, statsReport, nil
}

func formatExhaustFailureReport(testName string, cases, discards int, out runOutcome, replay string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "homun: Exhaust failed (%s, passed=%d, discards=%d, choices=%d)\n",
		out.sig, cases, discards, len(out.choices))
	if details := formatPayloadDetails(out.payload); details != "" {
		b.WriteString(details)
		b.WriteByte('\n')
	}
	fmt.Fprintf(&b, "reproduce:\n  HOMUN_REPLAY=%s go test -run=%s", replay, formatGoTestRunPattern(testName))
	return b.String()
}
