// Package homun provides a zero-reflection, Go 1.27+ property-based and stateful testing framework.
//
// Core design:
//   - Unified 3-mode Choice-Tape engine (Check, Fuzz, strict Replay) with shortlex shrinking.
//   - Go 1.27 generic methods on concrete Gen[T] (Map, FlatMap, Filter) and *homun.T (Draw).
//   - Zero external runtime dependencies.
package homun

import (
	"flag"
	"fmt"
	"math/rand/v2"
	"os"
	"reflect"
	"runtime/debug"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun/internal/tape"
)

// CodegenV1 is referenced by generated files (var _ = homun.CodegenV1)
// to guard against runtime/codegen version skew at compile time.
const CodegenV1 = 1

type config struct {
	checks         int
	seed           uint64
	hasSeed        bool
	maxShrinks     int
	maxCandidates  int
	shrinkTimeout  time.Duration
	shrinkAny      bool
	maxDiscards    int
	maxDraws       int
	replayOverride string
	ignorePropHash bool
}

func resolveConfig(opts []Option) config {
	cfg := config{
		checks:        100,
		maxShrinks:    1000,
		shrinkTimeout: 10 * time.Second,
		maxDraws:      tape.DefaultMaxDraws,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	// Environment variables override code-level Options so CI/CLI invocations can
	// bump check counts, pin seeds, or replay counterexamples without editing tests.
	if v := os.Getenv("HOMUN_CHECKS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.checks = n
		}
	}
	if v := os.Getenv("HOMUN_SEED"); v != "" {
		if s, err := strconv.ParseUint(v, 0, 64); err == nil {
			cfg.seed = s
			cfg.hasSeed = true
		}
	}
	if v := os.Getenv("HOMUN_MAX_SHRINKS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.maxShrinks = n
		}
	}
	if strings.EqualFold(os.Getenv("HOMUN_SHRINK"), "any") {
		cfg.shrinkAny = true
	}
	if v := os.Getenv("HOMUN_REPLAY"); v != "" {
		cfg.replayOverride = v
	}
	return cfg
}

// Option customizes Check, Fuzz, or Replay behavior.
type Option func(*config)

// WithChecks sets the number of passing test cases required by Check (default 100).
func WithChecks(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.checks = n
		}
	}
}

// WithSeed pins the PRNG seed for deterministic Check runs.
func WithSeed(seed uint64) Option {
	return func(c *config) {
		c.seed = seed
		c.hasSeed = true
	}
}

// WithMaxShrinks sets the maximum number of property re-evaluations during shrinking.
func WithMaxShrinks(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxShrinks = n
		}
	}
}

// WithMaxCandidates sets the maximum number of shrink candidates enumerated.
func WithMaxCandidates(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxCandidates = n
		}
	}
}

// WithShrinkTimeout caps wall-clock time spent shrinking a counterexample.
func WithShrinkTimeout(d time.Duration) Option {
	return func(c *config) {
		c.shrinkTimeout = d
	}
}

// WithShrinkAnyFailure allows shrinking to jump to a different failure signature.
// By default, homun preserves the original failure signature and reports any distinct
// smaller failure under "also found".
func WithShrinkAnyFailure() Option {
	return func(c *config) {
		c.shrinkAny = true
	}
}

// WithMaxDiscards caps discarded inputs before failing Check.
func WithMaxDiscards(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxDiscards = n
		}
	}
}

// WithMaxDraws caps primitive choices and loop steps in a single iteration.
func WithMaxDraws(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.maxDraws = n
		}
	}
}

// WithIgnorePropHash allows Replay to run a replay string recorded under a different test name.
func WithIgnorePropHash() Option {
	return func(c *config) {
		c.ignorePropHash = true
	}
}

type runPayload struct {
	drawn       []drawnEntry
	logs        []string
	failMsgs    []string
	panicVal    any
	panicStack  string
	cleanupErrs []any
}

type runOutcome struct {
	outcome   tape.Outcome
	sig       tape.FailureSig
	choices   []tape.Choice
	canonical []uint64
	spans     []tape.Span
	payload   runPayload
}

// runSingle executes prop once on the caller's goroutine with sentinel panic isolation.
// If prop invokes runtime.Goexit (e.g., outer *testing.T.Fatal), onGoexit (if non-nil) is
// called directly inside the defer before the goroutine exits because Goexit cannot return.
func runSingle(outer testing.TB, src *tape.Source, prop func(*T), onGoexit func() string) (res runOutcome) {
	h := newT(outer, src)
	normalExit := false
	panicked := false
	var overrunReason string

	defer func() {
		src.CloseOpenSpans()

		// Detect runtime.Goexit(): recover() is nil AND normalExit was never reached.
		if !normalExit && !panicked {
			// Still run cleanups so iteration resources (TempDir, Context) are released.
			_ = h.runCleanups()
			if outer != nil {
				extra := ""
				if onGoexit != nil {
					extra = onGoexit()
				}
				outer.Errorf("homun: property exited via runtime.Goexit (likely called outer *testing.T.Fatal instead of *homun.T.Fatal; shrinking cannot resume after Goexit)%s", extra)
			}
			return
		}

		// Execute cleanups BEFORE finalizing Outcome so cleanup failures/panics are never swallowed.
		cOut := h.runCleanups()
		drawn, logs, failMsgs, failed, skipped, failID, failLoc := h.snapshot()

		res.choices = src.Choices()
		res.canonical = src.RawValues()
		res.spans = src.Spans()
		res.payload.drawn = drawn
		res.payload.logs = logs
		if overrunReason != "" {
			res.payload.failMsgs = append(res.payload.failMsgs, overrunReason)
		}
		res.payload.failMsgs = append(res.payload.failMsgs, failMsgs...)
		res.payload.cleanupErrs = cOut.errors

		// Promote Pass/Discard to Fail if a cleanup failed or panicked.
		if res.outcome != tape.OutcomeFail && res.outcome != tape.OutcomeOverrun {
			if cOut.panicked {
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:        failID,
					Kind:      tape.FailurePanic,
					Location:  cOut.panicLoc,
					PanicType: cOut.panicType,
				}
				res.payload.panicVal = cOut.panicVal
			} else if failed {
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:       failID,
					Kind:     tape.FailureAssert,
					Location: failLoc,
				}
			} else if normalExit {
				if skipped {
					res.outcome = tape.OutcomeDiscard
				} else {
					res.outcome = tape.OutcomePass
				}
			}
		}
	}()

	func() {
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			panicked = true
			_, _, _, failed, _, failID, failLoc := h.snapshot()
			switch sig := r.(type) {
			case failNowSignal:
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:       failID,
					Kind:     tape.FailureAssert,
					Location: failLoc,
				}
			case skipNowSignal:
				if failed {
					res.outcome = tape.OutcomeFail
					res.sig = tape.FailureSig{
						ID:       failID,
						Kind:     tape.FailureAssert,
						Location: failLoc,
					}
				} else {
					res.outcome = tape.OutcomeDiscard
				}
			case tape.DiscardSignal:
				if failed {
					res.outcome = tape.OutcomeFail
					res.sig = tape.FailureSig{
						ID:       failID,
						Kind:     tape.FailureAssert,
						Location: failLoc,
					}
				} else {
					res.outcome = tape.OutcomeDiscard
				}
			case tape.OverrunSignal:
				res.outcome = tape.OutcomeOverrun
				overrunReason = sig.Reason
			default:
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:        failID,
					Kind:      tape.FailurePanic,
					Location:  h.captureUserLocation(3),
					PanicType: fmt.Sprintf("%T", r),
				}
				res.payload.panicVal = r
				res.payload.panicStack = trimPanicStack(string(debug.Stack()))
			}
		}()

		prop(h)
		normalExit = true
	}()

	if normalExit {
		_, _, _, failed, skipped, failID, failLoc := h.snapshot()
		if failed {
			res.outcome = tape.OutcomeFail
			res.sig = tape.FailureSig{
				ID:       failID,
				Kind:     tape.FailureAssert,
				Location: failLoc,
			}
		} else if skipped {
			res.outcome = tape.OutcomeDiscard
		} else {
			res.outcome = tape.OutcomePass
		}
	}
	return res
}

// Check runs prop repeatedly against generated inputs, shrinking any counterexample
// using the unified Choice-Tape shortlex shrinker before reporting to t.
func Check(t *testing.T, prop func(t *T), opts ...Option) {
	t.Helper()
	cfg := resolveConfig(opts)

	// When HOMUN_REPLAY is set via env, only intercept the test whose PropHash matches
	// so `HOMUN_REPLAY=... go test ./...` doesn't break unrelated tests in the same binary.
	if cfg.replayOverride != "" {
		if rd, err := tape.DecodeReplay(cfg.replayOverride, cfg.maxDraws); err == nil {
			if cfg.ignorePropHash || rd.PropHash == tape.PropHash(t.Name()) {
				runStrictReplay(t, t.Name(), cfg.replayOverride, cfg, prop)
				return
			}
		} else if os.Getenv("HOMUN_REPLAY") != "" {
			// Malformed HOMUN_REPLAY should be reported loudly.
			t.Fatalf("%v", err)
		}
	}

	if !cfg.hasSeed {
		cfg.seed = rand.Uint64()
	}
	if cfg.maxDiscards <= 0 {
		cfg.maxDiscards = max(cfg.checks*10, 1000)
	}
	limits := tape.Limits{MaxDraws: cfg.maxDraws}

	rng := rand.New(rand.NewPCG(cfg.seed, cfg.seed^0x9e3779b97f4a7c15))
	passed := 0
	discards := 0

	goexitCheckHint := func() string {
		return fmt.Sprintf("\n  seed: HOMUN_SEED=%d go test -run=^%s$", cfg.seed, t.Name())
	}

	for passed < cfg.checks {
		size := 0.0
		if cfg.checks > 1 {
			size = float64(passed) / float64(cfg.checks-1)
		}
		src := tape.NewCheckSource(rng, size, limits)
		out := runSingle(t, src, prop, goexitCheckHint)

		switch out.outcome {
		case tape.OutcomePass:
			passed++
		case tape.OutcomeDiscard:
			discards++
			if discards > cfg.maxDiscards {
				t.Fatalf("homun: gave up after %d discarded inputs (%d passed); loosen Assume/Filter constraints (HOMUN_SEED=%d)",
					discards, passed, cfg.seed)
			}
		case tape.OutcomeFail:
			bestSoFarReplay := tape.EncodeReplay(t.Name(), out.choices, out.spans)
			goexitShrinkHint := func() string {
				return fmt.Sprintf("\n  (occurred during shrinking; last known failing tape)\n  HOMUN_REPLAY=%s go test -run=^%s$\n  HOMUN_SEED=%d go test -run=^%s$",
					bestSoFarReplay, t.Name(), cfg.seed, t.Name())
			}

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
			sRes := tape.Shrink(initial, sCfg, func(cand []uint64) tape.EvalResult {
				ss := tape.NewShrinkSource(cand, limits)
				r := runSingle(t, ss, prop, goexitShrinkHint)
				if r.outcome == tape.OutcomeFail && tape.ShortlexLess(r.canonical, initial.Canonical) {
					bestSoFarReplay = tape.EncodeReplay(t.Name(), r.choices, r.spans)
				}
				return tape.EvalResult{
					Outcome:   r.outcome,
					Choices:   r.choices,
					Canonical: r.canonical,
					Spans:     r.spans,
					Sig:       r.sig,
					Payload:   r.payload,
				}
			})
			t.Fatalf("%s", formatFailureReport(t.Name(), cfg.seed, len(out.canonical), out, &sRes))
			return
		default:
			t.Fatalf("homun: unexpected outcome %s during Check (HOMUN_SEED=%d)", out.outcome, cfg.seed)
		}
	}
}

func isFuzzingWorker() bool {
	fl := flag.Lookup("test.fuzz")
	if fl == nil {
		return false
	}
	v := fl.Value.String()
	return v != "" && v != "false"
}

// Fuzz bridges a homun property directly into Go's native coverage-guided fuzzer.
//
// Behavior:
//   - During active fuzzing (`go test -fuzz=...`), homun shrinking is disabled so it never
//     conflicts with Go's native fuzzer minimization.
//   - During normal `go test` seed/corpus execution, failing seeds are shrunk by homun.
//   - If HOMUN_REPLAY matches f.Name(), strict Replay runs against that recorded tape.
func Fuzz(f *testing.F, prop func(t *T), opts ...Option) {
	f.Helper()
	cfg := resolveConfig(opts)
	limits := tape.Limits{MaxDraws: cfg.maxDraws}
	fuzzName := f.Name()

	// Check if HOMUN_REPLAY targets this fuzz test.
	replayForThisFuzz := false
	if cfg.replayOverride != "" {
		rd, err := tape.DecodeReplay(cfg.replayOverride, cfg.maxDraws)
		if err != nil {
			f.Fatalf("%v", err)
		}
		if cfg.ignorePropHash || rd.PropHash == tape.PropHash(fuzzName) {
			replayForThisFuzz = true
		}
	}

	f.Add([]byte{})

	ranReplay := false
	f.Fuzz(func(t *testing.T, data []byte) {
		t.Helper()
		if replayForThisFuzz {
			if ranReplay {
				return
			}
			ranReplay = true
			runStrictReplay(t, fuzzName, cfg.replayOverride, cfg, prop)
			return
		}

		src := tape.NewFuzzSource(data, limits)
		out := runSingle(t, src, prop, nil)
		switch out.outcome {
		case tape.OutcomePass, tape.OutcomeDiscard:
			return
		case tape.OutcomeFail:
			if isFuzzingWorker() {
				replayStr := tape.EncodeReplay(fuzzName, out.choices, out.spans)
				t.Fatalf("homun: fuzz property failed (%s)\n%s\nreproduce:\n  HOMUN_REPLAY=%s go test -run=^%s$",
					out.sig, formatPayloadDetails(out.payload), replayStr, fuzzName)
				return
			}
			// Regular `go test` seed replay: shrink with homun's unified shrinker.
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
			sRes := tape.Shrink(initial, sCfg, func(cand []uint64) tape.EvalResult {
				ss := tape.NewShrinkSource(cand, limits)
				r := runSingle(t, ss, prop, nil)
				return tape.EvalResult{
					Outcome:   r.outcome,
					Choices:   r.choices,
					Canonical: r.canonical,
					Spans:     r.spans,
					Sig:       r.sig,
					Payload:   r.payload,
				}
			})
			t.Fatalf("%s", formatFailureReport(fuzzName, 0, len(out.canonical), out, &sRes))
		default:
			t.Fatalf("homun: unexpected fuzz outcome %s", out.outcome)
		}
	})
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
	cfg := resolveConfig(opts)
	runStrictReplay(t, t.Name(), encoded, cfg, prop)
}

func runStrictReplay(t *testing.T, propName string, encoded string, cfg config, prop func(t *T)) {
	t.Helper()
	rd, err := tape.DecodeReplay(encoded, cfg.maxDraws)
	if err != nil {
		t.Fatalf("%v", err)
	}
	if want := tape.PropHash(propName); !cfg.ignorePropHash && rd.PropHash != want {
		t.Fatalf("homun: replay prop hash mismatch: tape has %08x, test %q has %08x (pass homun.WithIgnorePropHash() to override)",
			rd.PropHash, propName, want)
	}

	src := tape.NewReplaySource(rd.Values, tape.Limits{MaxDraws: cfg.maxDraws})
	out := runSingle(t, src, prop, nil)

	if out.outcome == tape.OutcomeOverrun {
		t.Fatalf("homun: replay overrun (generator schema likely changed): %s", strings.Join(out.payload.failMsgs, "; "))
	}
	if out.outcome == tape.OutcomeDiscard {
		t.Fatalf("homun: replay was discarded (Assume/Filter rejected recorded tape)")
	}
	if out.outcome == tape.OutcomeFail {
		if src.ValidateReplay(rd.Count, rd.SchemaHash) == tape.OutcomeSchemaMismatch {
			t.Fatalf("homun: replay failed, but tape schema/consumption mismatched recorded trace (got %d choices, want %d)\n%s",
				len(out.choices), rd.Count, formatPayloadDetails(out.payload))
		}
		t.Fatalf("homun: replay reproduced failure (%s)\n%s", out.sig, formatPayloadDetails(out.payload))
	}
	if src.ValidateReplay(rd.Count, rd.SchemaHash) == tape.OutcomeSchemaMismatch {
		t.Fatalf("homun: replay passed with schema mismatch (got %d choices, want %d)", len(out.choices), rd.Count)
	}
	t.Logf("homun: replay passed (recorded failure no longer reproduces)")
}

func formatFailureReport(testName string, seed uint64, origLen int, orig runOutcome, sRes *tape.ShrinkResult) string {
	var b strings.Builder
	if sRes == nil {
		fmt.Fprintf(&b, "homun: property failed (%s)\n", orig.sig)
		b.WriteString(formatPayloadDetails(orig.payload))
		if seed != 0 {
			fmt.Fprintf(&b, "\nseed: HOMUN_SEED=%d", seed)
		}
		return b.String()
	}

	payload, _ := sRes.BestPayload.(runPayload)
	replayStr := tape.EncodeReplay(testName, sRes.BestChoices, sRes.BestSpans)

	fmt.Fprintf(&b, "homun: property failed after shrinking (%s, status=%s, runs=%d, choices=%d->%d)\n",
		sRes.BestSig, sRes.Status, sRes.Runs, origLen, len(sRes.Best))
	b.WriteString(formatPayloadDetails(payload))
	fmt.Fprintf(&b, "\nreproduce:\n  HOMUN_REPLAY=%s go test -run=^%s$", replayStr, testName)
	if seed != 0 {
		fmt.Fprintf(&b, "\n  HOMUN_SEED=%d go test -run=^%s$", seed, testName)
	}

	if sRes.AlsoFound != nil {
		afPayload, _ := sRes.AlsoFound.Payload.(runPayload)
		afReplay := tape.EncodeReplay(testName, sRes.AlsoFound.Choices, sRes.AlsoFound.Spans)
		qualifier := "distinct"
		if tape.ShortlexLess(sRes.AlsoFound.Tape, sRes.Best) {
			qualifier = "smaller distinct"
		}
		fmt.Fprintf(&b, "\n\nalso found %s failure (%s, choices=%d):\n%s\n  HOMUN_REPLAY=%s go test -run=^%s$",
			qualifier, sRes.AlsoFound.Sig, len(sRes.AlsoFound.Tape), formatPayloadDetails(afPayload), afReplay, testName)
	}
	return b.String()
}

func formatPayloadDetails(p runPayload) string {
	var b strings.Builder
	if len(p.drawn) > 0 {
		b.WriteString("drawn:\n")
		for _, d := range p.drawn {
			fmt.Fprintf(&b, "  %s = %s\n", d.label, formatDrawnValue(d.val))
		}
	}
	if len(p.failMsgs) > 0 {
		b.WriteString("failure:\n")
		for _, m := range p.failMsgs {
			fmt.Fprintf(&b, "  %s\n", m)
		}
	}
	if p.panicVal != nil {
		fmt.Fprintf(&b, "panic: %v\n", p.panicVal)
		if p.panicStack != "" {
			lines := strings.Split(p.panicStack, "\n")
			limit := min(len(lines), 12)
			for _, ln := range lines[:limit] {
				if ln != "" {
					fmt.Fprintf(&b, "  %s\n", ln)
				}
			}
		}
	}
	if len(p.logs) > 0 {
		b.WriteString("logs:\n")
		for _, l := range p.logs {
			fmt.Fprintf(&b, "  %s\n", strings.TrimRight(l, "\n"))
		}
	}
	if len(p.cleanupErrs) > 0 {
		b.WriteString("cleanup errors:\n")
		for _, ce := range p.cleanupErrs {
			fmt.Fprintf(&b, "  %v\n", ce)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

// formatDrawnValue formats a drawn value for failure reports, dereferencing single-level
// non-nil pointers so fields like *int64 print as &500 instead of raw memory addresses.
func formatDrawnValue(v any) string {
	if v == nil {
		return "<nil>"
	}
	rv := reflect.ValueOf(v)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return fmt.Sprintf("(%T)(nil)", v)
		}
		return fmt.Sprintf("&%#v", rv.Elem().Interface())
	}
	return fmt.Sprintf("%#v", v)
}

// trimPanicStack skips the debug.Stack/recover/runtime.gopanic preamble so the user's
// panic site appears at the top of the failure report.
func trimPanicStack(stack string) string {
	lines := strings.Split(stack, "\n")
	for i, ln := range lines {
		if strings.HasPrefix(ln, "panic(") || strings.Contains(ln, "runtime.gopanic(") {
			if i+2 < len(lines) {
				return strings.Join(lines[i+2:], "\n")
			}
		}
	}
	return stack
}
