// Package homun provides a zero-reflection, Go 1.27+ property-based, differential,
// stateful, and concurrent linearizability testing framework.
//
// Core design:
//   - Unified Choice-Tape engine driving random exploration (Check), differential testing
//     (CheckDiff), targeted hill-climbing (t.Target), native Go fuzzing (Fuzz), virtual-time
//     bubbles (SyncTest), strict Replay, and two-stage shortlex shrinking.
//   - Go 1.27 generic methods on concrete Gen[T] (Map, FlatMap, Filter) and *homun.T (Draw).
//   - Zero external runtime dependencies (100% Go standard library).
package homun

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun/internal/linearize"
	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/testhook"
	"github.com/ironpark/homun/internal/valfmt"
)

// CodegenV1 is referenced by generated files (var _ = homun.CodegenV1)
// to guard against runtime/codegen version skew at compile time.
const CodegenV1 = 1

func init() {
	testhook.EvalShrinkTape = func(propAny any, values []uint64) testhook.TapeEvalResult {
		prop := propAny.(func(*T))
		src := tape.NewShrinkSource(values, tape.Limits{})
		out := runSingle(nil, "testhook", src, prop, nil)
		return buildHookResult(out, tape.OutcomePass)
	}
	testhook.EvalStrictReplay = func(propName string, propAny any, encoded string) (testhook.TapeEvalResult, error) {
		prop := propAny.(func(*T))
		rd, err := tape.DecodeReplay(encoded, tape.DefaultMaxDraws)
		if err != nil {
			return testhook.TapeEvalResult{}, err
		}
		src := tape.NewReplaySource(rd.Values, tape.Limits{})
		out := runSingle(nil, propName, src, prop, nil)
		schema := src.ValidateReplay(rd.Count, rd.SchemaHash)
		return buildHookResult(out, schema), nil
	}
}

func buildHookResult(out runOutcome, schema tape.Outcome) testhook.TapeEvalResult {
	var spans [][2]int
	for _, sp := range out.spans {
		if sp.Kind == tape.SpanElement && sp.Parent == -1 && sp.Start < sp.End {
			spans = append(spans, [2]int{sp.Start, sp.End})
		}
	}
	return testhook.TapeEvalResult{
		Outcome:      out.outcome,
		SchemaStatus: schema,
		Sig:          out.sig,
		Canonical:    out.canonical,
		ElementSpans: spans,
		Logs:         out.payload.logs,
	}
}

type pruneMode uint8

const (
	pruneOff pruneMode = iota
	pruneApply
	pruneDryRun
)

type config struct {
	checks          int
	seed            uint64
	hasSeed         bool
	maxShrinks      int
	maxCandidates   int
	shrinkTimeout   time.Duration
	shrinkAny       bool
	maxDiscards     int
	maxDraws        int
	propID          string
	replayOverride  string
	ignorePropHash  bool
	noCache         bool
	cacheDir        string
	corpusDir       string
	saveCorpus      bool
	strictCorpus    bool
	pruneMode       pruneMode
	pruneReportPath string
	pruneEventsPath string
	stats           bool
	noTarget        bool
	workers         int
	workersSet      bool
	maxFailures     int
}

func resolveConfig(opts []Option, applyEnv bool) config {
	cfg := config{
		checks:        100,
		maxShrinks:    1000,
		shrinkTimeout: 10 * time.Second,
		maxDraws:      tape.DefaultMaxDraws,
		maxFailures:   1,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(&cfg)
		}
	}
	if !applyEnv {
		return cfg
	}
	// Environment variables override code-level Options in Check/Fuzz/Replay so CI/CLI
	// invocations can adjust check counts, seeds, or replays without editing tests.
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
	if v := os.Getenv("HOMUN_MAX_DRAWS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.maxDraws = n
		}
	}
	if strings.EqualFold(os.Getenv("HOMUN_SHRINK"), "any") {
		cfg.shrinkAny = true
	}
	if v := os.Getenv("HOMUN_REPLAY"); v != "" {
		cfg.replayOverride = v
	}
	if isEnvTrue(os.Getenv("HOMUN_NO_CACHE")) {
		cfg.noCache = true
	}
	if isEnvTrue(os.Getenv("HOMUN_SAVE_CORPUS")) {
		cfg.saveCorpus = true
	}
	if isEnvTrue(os.Getenv("HOMUN_CORPUS_STRICT")) {
		cfg.strictCorpus = true
	}
	if isEnvTrue(os.Getenv("HOMUN_STATS")) {
		cfg.stats = true
	}
	if isEnvTrue(os.Getenv("HOMUN_NO_TARGET")) {
		cfg.noTarget = true
	}
	if !cfg.workersSet {
		if v := strings.TrimSpace(os.Getenv("HOMUN_WORKERS")); v != "" {
			if n, err := strconv.Atoi(v); err == nil && n > 0 {
				cfg.workers = n
			}
		}
	}
	if v := strings.TrimSpace(os.Getenv("HOMUN_MAX_FAILURES")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			cfg.maxFailures = n
		}
	}
	if v := strings.TrimSpace(os.Getenv("HOMUN_CORPUS_PRUNE")); v != "" {
		switch {
		case strings.EqualFold(v, "dry-run"):
			cfg.pruneMode = pruneDryRun
			cfg.saveCorpus = false
			cfg.noCache = true
		case isEnvTrue(v) && !isCIEnv():
			cfg.pruneMode = pruneApply
		}
		cfg.pruneReportPath = strings.TrimSpace(os.Getenv("HOMUN_CORPUS_PRUNE_REPORT"))
		cfg.pruneEventsPath = strings.TrimSpace(os.Getenv("HOMUN_CORPUS_PRUNE_EVENTS"))
	}
	return cfg
}

func isEnvTrue(v string) bool {
	s := strings.TrimSpace(v)
	return s == "1" || strings.EqualFold(s, "true")
}

// Option customizes Check, Run, Fuzz, or Replay behavior.
type Option func(*config)

// WithChecks sets the number of passing test cases required by Check/Run (default 100).
func WithChecks(n int) Option {
	return func(c *config) {
		if n > 0 {
			c.checks = n
		}
	}
}

// WithSeed pins the PRNG seed for deterministic Check/Run execution.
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

// WithMaxDiscards caps discarded inputs before giving up.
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

// WithNoCache disables reading and writing the out-of-tree local failure cache.
func WithNoCache() Option {
	return func(c *config) {
		c.noCache = true
	}
}

// WithCacheDir overrides the out-of-tree local failure cache directory (default: os.UserCacheDir()/homun).
func WithCacheDir(dir string) Option {
	return func(c *config) {
		c.cacheDir = dir
	}
}

// WithCorpusDir overrides the permanent regression corpus directory (default: testdata/homun).
func WithCorpusDir(dir string) Option {
	return func(c *config) {
		c.corpusDir = dir
	}
}

// WithSaveCorpus opts in to saving shrunk failing counterexamples atomically under testdata/homun
// (disabled automatically when CI is set; default false so the source tree remains read-only).
func WithSaveCorpus(save bool) Option {
	return func(c *config) {
		c.saveCorpus = save
	}
}

// WithStrictCorpus causes Check to fail loudly if any entry in the executed property's
// regression corpus directory is unverifiable, corrupt, has a mismatched PropHash, or is
// schema-stale (programmatic equivalent of HOMUN_CORPUS_STRICT=1).
func WithStrictCorpus() Option {
	return func(c *config) {
		c.strictCorpus = true
	}
}

// WithPropID sets an explicit, stable property identifier used for replay tokens,
// local failure cache keys, and permanent corpus directories. Use this in tests with
// multiple homun.Check calls so inserting a new Check does not shift later IDs.
func WithPropID(id string) Option {
	return func(c *config) {
		c.propID = strings.TrimSpace(id)
	}
}

// WithStats logs a sorted label/coverage distribution table via t.Logf in Check (visible on
// failure or with `go test -v`) and populates Result.StatsReport in Run. Can also be enabled
// globally for Check via HOMUN_STATS=1.
func WithStats() Option {
	return func(c *config) {
		c.stats = true
	}
}

// WithNoTargeting disables targeted hill-climbing even when the property calls t.Target or
// t.TargetNamed. Score validation (rejecting NaN/±Inf) and passive TargetBest recording remain
// active, while generation stays pure ModeCheck. Can also be set globally via HOMUN_NO_TARGET=1.
func WithNoTargeting() Option {
	return func(c *config) {
		c.noTarget = true
	}
}

// WithWorkers runs ModeCheck iterations concurrently across n worker goroutines while
// committing results strictly in deterministic logical attempt order (0, 1, 2, ...).
//
// Determinism & targeting semantics:
//   - Each logical attempt index derives an independent deterministic PRNG from the seed, so
//     varying n (for any n > 1) with the same WithSeed always finds the same lowest-index
//     counterexample and produces identical LabelCounts/CoverCounts.
//   - If targeting is active (default) and the first committed passing iteration observes a
//     t.Target/t.TargetNamed score, dispatch stops, in-flight workers are joined (discarding
//     higher-index speculative results), and the remaining checks continue sequentially on the
//     targeted hill-climbing engine.
//   - Shrinking always runs sequentially after joining all workers.
//   - The property function must be safe for concurrent execution when n > 1 (no unsynchronized
//     shared mutable state and no direct calls to outer *testing.T methods).
//   - Values n <= 1 explicitly pin the standard sequential loop (taking precedence over
//     HOMUN_WORKERS so tests with non-thread-safe properties can opt out). When WithWorkers is
//     not passed, HOMUN_WORKERS=n sets the worker count.
//   - Speculative execution is bounded to a sliding window of at most 2*n attempts ahead of
//     the next commit index.
func WithWorkers(n int) Option {
	return func(c *config) {
		c.workersSet = true
		if n > 1 {
			c.workers = n
		} else {
			c.workers = 1
		}
	}
}

// WithMaxFailures collects up to n distinct FailureSig counterexamples (each independently
// shrunk) in a single Check/Run execution before failing (default 1 = fail fast).
//
// In multi-failure mode (n > 1), total non-discard iterations (passes + failures) are bounded
// by WithChecks so properties that always fail with a single signature still terminate cleanly.
// Can also be set via HOMUN_MAX_FAILURES=n.
func WithMaxFailures(n int) Option {
	return func(c *config) {
		if n > 1 {
			c.maxFailures = n
		} else {
			c.maxFailures = 1
		}
	}
}

// per-testing.T Check invocation counter so multiple Check calls inside a single test
// function receive distinct property IDs ("TestFoo", "TestFoo#2", ...) for cache & replay.
var (
	checkCallCounts      sync.Map // map[*testing.T]*atomic.Int64 (ordinal Check calls without WithPropID)
	protectedCorpusFiles sync.Map // map[string]bool (absPath -> true if any Check saw Fail or Pass+schemaOK)
	explicitPropIDSite   sync.Map // map[string]string (explicit propID -> first caller file:line)
	duplicatePropIDs     sync.Map // map[string]bool (explicit propID reused from distinct call sites)
)

func nextPropID(t *testing.T) (propID string, counter *atomic.Int64) {
	val, loaded := checkCallCounts.LoadOrStore(t, &atomic.Int64{})
	if !loaded {
		t.Cleanup(func() { checkCallCounts.Delete(t) })
	}
	cnt := val.(*atomic.Int64)
	n := cnt.Add(1)
	if n == 1 {
		return t.Name(), cnt
	}
	return fmt.Sprintf("%s#%d", t.Name(), n), cnt
}

func recordExplicitPropIDCallSite(propID string) (duplicated bool) {
	var pcs [8]uintptr
	n := runtime.Callers(2, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	site := ""
	for {
		fr, more := frames.Next()
		if fr.Function != "" &&
			!strings.HasPrefix(fr.Function, "github.com/ironpark/homun.") &&
			!strings.HasPrefix(fr.Function, "github.com/ironpark/homun/stateful.") &&
			!strings.HasPrefix(fr.Function, "runtime.") &&
			!strings.HasPrefix(fr.Function, "testing.") {
			site = fmt.Sprintf("%s:%d", fr.File, fr.Line)
			break
		}
		if !more {
			break
		}
	}
	if site == "" {
		return false
	}
	prev, loaded := explicitPropIDSite.LoadOrStore(propID, site)
	if loaded && prev.(string) != site {
		duplicatePropIDs.Store(propID, true)
		return true
	}
	_, dup := duplicatePropIDs.Load(propID)
	return dup
}

type runPayload struct {
	drawn        []drawnEntry
	logs         []string
	labels       map[string]int
	covers       map[string]coverEntry
	targets      map[string]float64
	failMsgs     []string
	panicVal     any
	panicStack   string
	cleanupErrs  []any
	htmlTimeline func(title string) string
	traceJSON    func(title, replayToken, failure string) ([]byte, error)
}

type runOutcome struct {
	outcome     tape.Outcome
	sig         tape.FailureSig
	choices     []tape.Choice
	canonical   []uint64
	spans       []tape.Span
	repeats     []tape.RepeatMeta
	shrinkHints []tape.ShrinkHint
	payload     runPayload
}

// runSingle executes prop once on the caller's goroutine with sentinel panic isolation.
// If prop invokes runtime.Goexit (e.g., outer *testing.T.Fatal), onGoexit (if non-nil) is
// called directly inside the defer before the goroutine exits because Goexit cannot return.
func runSingle(outer testing.TB, propName string, src *tape.Source, prop func(*T), onGoexit func() string) (res runOutcome) {
	h := newT(outer, propName, src)
	normalExit := false
	panicked := false
	var overrunReason string

	defer func() {
		src.CloseOpenSpans()

		// Detect runtime.Goexit(): recover() is nil AND normalExit was never reached.
		if !normalExit && !panicked {
			_ = h.runCleanups()
			if outer != nil && !outer.Skipped() {
				extra := ""
				if onGoexit != nil {
					extra = onGoexit()
				}
				outer.Errorf("homun: property exited via runtime.Goexit (likely called outer *testing.T.Fatal instead of *homun.T.Fatal; shrinking cannot resume after Goexit)%s", extra)
			}
			return
		}

		// Execute cleanups BEFORE finalizing Outcome so cleanup failures/panics are handled properly.
		cOut := h.runCleanups()
		drawn, logs, failMsgs, failed, skipped, failID, failLoc, htmlTimeline, traceJSON := h.snapshot()
		labels, covers, targets := h.snapshotStats()

		res.choices = src.Choices()
		res.canonical = src.RawValues()
		res.spans = src.Spans()
		res.repeats = src.Repeats()
		res.shrinkHints = src.ShrinkHints()
		res.payload.drawn = drawn
		res.payload.logs = logs
		res.payload.labels = labels
		res.payload.covers = covers
		res.payload.targets = targets
		res.payload.htmlTimeline = htmlTimeline
		res.payload.traceJSON = traceJSON
		if overrunReason != "" {
			res.payload.failMsgs = append(res.payload.failMsgs, overrunReason)
		}
		res.payload.failMsgs = append(res.payload.failMsgs, failMsgs...)
		res.payload.cleanupErrs = cOut.errors

		// Handle cleanup failures/panics:
		//   - Body already Failed: preserve primary failure (cleanup errors attached above).
		//   - Cleanup panicked: ALWAYS promote to OutcomeFail (even after Discard or Overrun).
		//   - Body Overrun or Discarded (Assume/Skip): ignore non-panic cleanup assertions.
		//   - Body Passed: promote both cleanup assertions and cleanup panics to Fail.
		if res.outcome != tape.OutcomeFail {
			if cOut.panicked {
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:        failID,
					Kind:      tape.FailurePanic,
					Location:  cOut.panicLoc,
					PanicType: cOut.panicType,
				}
				res.payload.panicVal = cOut.panicVal
				res.payload.panicStack = cOut.panicStack
			} else if res.outcome == tape.OutcomeOverrun || res.outcome == tape.OutcomeDiscard {
				// Keep OutcomeOverrun / OutcomeDiscard; do not promote non-panic cleanup assertions.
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
			_, _, _, failed, _, failID, failLoc, _, _ := h.snapshot()
			switch sig := r.(type) {
			case tape.FailNowSignal:
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:       failID,
					Kind:     tape.FailureAssert,
					Location: failLoc,
				}
			case tape.SkipNowSignal:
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
				overrunReason = sig.Reason
				if failed {
					// Preserve any failure already recorded on t before hitting tape EOF/overrun
					// so a schema change after a failing assertion never masks a real regression.
					res.outcome = tape.OutcomeFail
					res.sig = tape.FailureSig{
						ID:       failID,
						Kind:     tape.FailureAssert,
						Location: failLoc,
					}
				} else {
					res.outcome = tape.OutcomeOverrun
				}
			case syncTestBubbledPanic:
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:        failID,
					Kind:      tape.FailurePanic,
					Location:  sig.location,
					PanicType: sig.panicType,
				}
				res.payload.panicVal = sig.val
				res.payload.panicStack = sig.stack
			default:
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:        failID,
					Kind:      tape.FailurePanic,
					Location:  h.captureUserLocation(),
					PanicType: fmt.Sprintf("%T", r),
				}
				res.payload.panicVal = r
				res.payload.panicStack = tape.TrimPanicStack(string(debug.Stack()))
			}
		}()

		prop(h)
		normalExit = true
	}()

	if normalExit {
		_, _, _, failed, skipped, failID, failLoc, _, _ := h.snapshot()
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

// shrinkFailure runs the unified Choice-Tape shrinker on an initial failing runOutcome.
func shrinkFailure(
	outer testing.TB,
	propID string,
	testName string,
	seed uint64,
	cfg config,
	initialOut runOutcome,
	prop func(*T),
) tape.ShrinkResult {
	limits := tape.Limits{MaxDraws: cfg.maxDraws}
	bestSoFarReplay := tape.EncodeReplay(propID, initialOut.choices, initialOut.spans)
	goexitShrinkHint := func() string {
		if testName == "" {
			return ""
		}
		return fmt.Sprintf("\n  (occurred during shrinking; last known failing tape)\n  HOMUN_REPLAY=%s go test -run=^%s$\n  HOMUN_NO_CACHE=1 HOMUN_SEED=%d go test -run=^%s$",
			bestSoFarReplay, testName, seed, testName)
	}

	initial := tape.EvalResult{
		Outcome:   initialOut.outcome,
		Choices:   initialOut.choices,
		Canonical: initialOut.canonical,
		Spans:     initialOut.spans,
		Sig:       initialOut.sig,
		Payload:   initialOut.payload,
	}
	maxRuns := cfg.maxShrinks
	if initialOut.sig.ID == syncTestDeadlockFailureID && maxRuns > maxSyncTestDeadlockShrinks {
		maxRuns = maxSyncTestDeadlockShrinks
	}
	sCfg := tape.ShrinkConfig{
		MaxRuns:       maxRuns,
		MaxCandidates: cfg.maxCandidates,
		Timeout:       cfg.shrinkTimeout,
		AnyFailure:    cfg.shrinkAny,
	}
	return tape.Shrink(initial, sCfg, func(cand []uint64) tape.EvalResult {
		ss := tape.NewShrinkSource(cand, limits)
		r := runSingle(outer, propID, ss, prop, goexitShrinkHint)
		if r.outcome == tape.OutcomeFail && tape.ShortlexLess(r.canonical, initial.Canonical) {
			bestSoFarReplay = tape.EncodeReplay(propID, r.choices, r.spans)
		}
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
}

type collectedFailure struct {
	origOut   runOutcome
	shrinkRes tape.ShrinkResult
}

type checkExecution struct {
	passed      bool
	gaveUp      bool
	goexited    bool
	coverFailed bool
	coverReport string
	statsReport string
	labelCounts map[string]int
	coverCounts map[string]int
	coverChecks int
	targetBest  map[string]float64
	seed        uint64
	checks      int
	discards    int
	origOut     runOutcome
	shrinkRes   tape.ShrinkResult
	failures    []collectedFailure
}

// wilsonUpperBound computes the one-sided 99.95% Wilson score upper confidence bound (z ≈ 3.2905)
// for hits successes out of n trials, returning a value in [0, 1].
func wilsonUpperBound(hits, n int) float64 {
	if n <= 0 {
		return 1.0
	}
	if hits >= n {
		return 1.0
	}
	const z = 3.2905267314919255 // Phi^-1(0.9995): <0.05% false-positive rate per requirement
	nf := float64(n)
	p := float64(hits) / nf
	z2 := z * z
	denom := 1.0 + z2/nf
	center := p + z2/(2.0*nf)
	margin := z * math.Sqrt((p*(1.0-p)+z2/(4.0*nf))/nf)
	ub := (center + margin) / denom
	if ub > 1.0 {
		return 1.0
	}
	return ub
}

func formatDistributionReport(header string, total int, labelHits map[string]int, coverReqs map[string]float64, coverHits map[string]int) (report string, failed bool) {
	coverNames := make([]string, 0, len(coverReqs))
	for k := range coverReqs {
		coverNames = append(coverNames, k)
	}
	slices.Sort(coverNames)

	labelNames := make([]string, 0, len(labelHits))
	for k := range labelHits {
		labelNames = append(labelNames, k)
	}
	slices.Sort(labelNames)

	var sb strings.Builder
	fmt.Fprintf(&sb, "%s (%d passing checks):\n", header, total)
	for _, name := range coverNames {
		minPct := coverReqs[name]
		hits := coverHits[name]
		pct := 0.0
		if total > 0 {
			pct = float64(hits) * 100.0 / float64(total)
		}
		ubPct := wilsonUpperBound(hits, total) * 100.0
		status := "PASS"
		switch {
		case pct >= minPct:
			status = "PASS"
		case ubPct < minPct:
			status = "FAIL"
			failed = true
		default:
			status = "WARN"
		}
		fmt.Fprintf(&sb, "  [%s] %-24s %5d/%-5d (%6.2f%%, required >= %.2f%%, 99.95%% UB %.2f%%)\n",
			status, name, hits, total, pct, minPct, ubPct)
	}
	for _, name := range labelNames {
		hits := labelHits[name]
		pct := 0.0
		if total > 0 {
			pct = float64(hits) * 100.0 / float64(total)
		}
		fmt.Fprintf(&sb, "  [INFO] %-24s %5d/%-5d (%6.2f%%)\n", name, hits, total, pct)
	}
	return strings.TrimRight(sb.String(), "\n"), failed
}

// executeCheck is the shared find+shrink core used by both Check and Run.
func executeCheck(outer testing.TB, propID, testName string, cfg config, prop func(*T)) checkExecution {
	if !cfg.hasSeed {
		cfg.seed = rand.Uint64()
	}
	if cfg.maxDiscards <= 0 {
		cfg.maxDiscards = max(cfg.checks*10, 1000)
	}
	limits := tape.Limits{MaxDraws: cfg.maxDraws}
	rng := rand.New(rand.NewPCG(cfg.seed, cfg.seed^0x9e3779b97f4a7c15))

	goexitCheckHint := func() string {
		if testName == "" {
			return ""
		}
		return fmt.Sprintf("\n  seed: HOMUN_NO_CACHE=1 HOMUN_SEED=%d go test -run=^%s$", cfg.seed, testName)
	}

	const goldenRatioFrac = 0.6180339887498949

	passed := 0
	discards := 0
	preTargetingPassed := 0
	unbiasedPostWarmup := 0
	var (
		labelHits         map[string]int
		coverReqs         map[string]float64
		coverHits         map[string]int
		unbiasedCoverReqs map[string]float64
		unbiasedCoverHits map[string]int
		passiveTargetBest map[string]float64
		te                *targetEngine
	)

	effectiveCoverStats := func() (reqs map[string]float64, hits map[string]int, denom int, isUnbiased bool) {
		if te != nil && te.targetedRuns > 0 {
			if unbiasedPostWarmup > 0 {
				if len(coverReqs) == 0 {
					return unbiasedCoverReqs, unbiasedCoverHits, unbiasedPostWarmup, true
				}
				// Merge warmup ModeCheck Cover requirements so conditional Cover seen during
				// warmup is never silently dropped if that branch is missed post-warmup.
				merged := make(map[string]float64, len(coverReqs)+len(unbiasedCoverReqs))
				for k, v := range coverReqs {
					merged[k] = v
				}
				for k, v := range unbiasedCoverReqs {
					if prev, ok := merged[k]; !ok || v > prev {
						merged[k] = v
					}
				}
				return merged, unbiasedCoverHits, unbiasedPostWarmup, true
			}
			// Defense-in-depth: never silently drop Cover requirements if no post-warmup
			// unbiased run occurred (e.g., early failure or late activation).
			return coverReqs, coverHits, preTargetingPassed, false
		}
		return coverReqs, coverHits, passed, false
	}

	buildStatsReport := func() string {
		if !cfg.stats {
			return ""
		}
		var parts []string
		cReqs, cHits, cDenom, targetedActive := effectiveCoverStats()
		if targetedActive {
			if len(cReqs) > 0 {
				rep, _ := formatDistributionReport("homun: coverage (unbiased post-warmup random sample)", cDenom, nil, cReqs, cHits)
				parts = append(parts, rep)
			}
			if len(labelHits) > 0 {
				rep, _ := formatDistributionReport("homun: label distribution (all passing checks, targeted)", passed, labelHits, nil, nil)
				parts = append(parts, rep)
			}
			if ts := formatTargetSummary(te.bestScores, te.targetedRuns, te.skippedOversized); ts != "" {
				parts = append(parts, ts)
			}
		} else {
			if cDenom != passed {
				if len(cReqs) > 0 {
					rep, _ := formatDistributionReport("homun: coverage (pre-targeting sample)", cDenom, nil, cReqs, cHits)
					parts = append(parts, rep)
				}
				if len(labelHits) > 0 {
					rep, _ := formatDistributionReport("homun: label distribution", passed, labelHits, nil, nil)
					parts = append(parts, rep)
				}
			} else if len(labelHits) > 0 || len(cReqs) > 0 {
				rep, _ := formatDistributionReport("homun: label distribution", passed, labelHits, cReqs, cHits)
				parts = append(parts, rep)
			}
			best := passiveTargetBest
			targetedRuns := 0
			skipped := 0
			if te != nil && len(te.bestScores) > 0 {
				best = te.bestScores
				targetedRuns = te.targetedRuns
				skipped = te.skippedOversized
			}
			if ts := formatTargetSummary(best, targetedRuns, skipped); ts != "" {
				parts = append(parts, ts)
			}
		}
		return strings.Join(parts, "\n")
	}

	snapshotTargetBest := func() map[string]float64 {
		if te != nil {
			return te.bestSnapshot()
		}
		if len(passiveTargetBest) == 0 {
			return nil
		}
		out := make(map[string]float64, len(passiveTargetBest))
		for k, v := range passiveTargetBest {
			out[k] = v
		}
		return out
	}

	consecDiscards := 0
	multiFail := cfg.maxFailures > 1
	failedAttempts := 0
	var (
		seenOrigSigs map[string]bool
		reportedSigs map[string]bool
		collected    []collectedFailure
	)
	if multiFail {
		seenOrigSigs = make(map[string]bool, cfg.maxFailures)
		reportedSigs = make(map[string]bool, cfg.maxFailures)
	}
	if cfg.workers > 1 && cfg.checks > 1 {
		// Deterministic parallel ModeCheck phase:
		// Each logical attempt index gets an independent deterministic PRNG and size, and
		// results commit strictly in index order 0, 1, 2, ... so findings, LabelCounts,
		// CoverCounts, and TargetBest are identical across all parallel worker counts (n >= 2).
		numWorkers := min(cfg.workers, cfg.checks)
		maxInFlight := numWorkers
		maxWindow := min(numWorkers*2, max(cfg.checks, numWorkers))

		type workerResult struct {
			idx      int
			out      runOutcome
			skipped  bool
			goexited bool
		}
		jobsCh := make(chan int, maxInFlight)
		resultsCh := make(chan workerResult, maxInFlight)

		var stopped atomic.Bool
		var wg sync.WaitGroup
		for range numWorkers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for idx := range jobsCh {
					if stopped.Load() {
						resultsCh <- workerResult{idx: idx, skipped: true}
						continue
					}
					func(attemptIdx int) {
						sent := false
						defer func() {
							if !sent {
								stopped.Store(true)
								resultsCh <- workerResult{idx: attemptIdx, goexited: true}
							}
						}()
						var attemptSize float64
						if attemptIdx < cfg.checks {
							attemptSize = float64(attemptIdx) / float64(cfg.checks-1)
						} else {
							attemptSize = math.Mod(float64(attemptIdx-cfg.checks+1)*goldenRatioFrac, 1.0)
						}
						wRNG := rand.New(rand.NewPCG(
							cfg.seed^0x9e3779b97f4a7c15,
							uint64(attemptIdx+1)*0xbf58476d1ce4e5b9,
						))
						src := tape.NewCheckSource(wRNG, attemptSize, limits)
						out := runSingle(outer, propID, src, prop, goexitCheckHint)
						resultsCh <- workerResult{idx: attemptIdx, out: out}
						sent = true
					}(idx)
				}
			}()
		}

		type completedEntry struct {
			out      runOutcome
			goexited bool
		}
		completed := make(map[int]completedEntry, maxWindow)
		nextDispatch := 0
		nextCommit := 0
		inFlight := 0
		activeWorkers := numWorkers
		stopDispatch := false
		doneCommit := false
		jobsClosed := false

		var (
			failOut           *runOutcome
			pendingOrigFails  []runOutcome
			otherOut          *runOutcome
			gaveUp            bool
			goexitedCommitted bool
			anyGoexit         bool
			handoffTarget     bool
		)

		dispatchMore := func() {
			for !stopDispatch && inFlight < maxInFlight && nextDispatch-nextCommit < maxWindow {
				jobsCh <- nextDispatch
				nextDispatch++
				inFlight++
			}
		}

		dispatchMore()
		for inFlight > 0 && activeWorkers > 0 {
			wr := <-resultsCh
			inFlight--
			if wr.skipped {
				continue
			}
			if wr.goexited {
				activeWorkers--
				anyGoexit = true
				stopDispatch = true
				stopped.Store(true)
				if !jobsClosed {
					close(jobsCh)
					jobsClosed = true
				}
			}
			if !doneCommit {
				completed[wr.idx] = completedEntry{out: wr.out, goexited: wr.goexited}
				for {
					entry, ok := completed[nextCommit]
					if !ok {
						break
					}
					delete(completed, nextCommit)
					nextCommit++

					if entry.goexited {
						goexitedCommitted = true
						doneCommit = true
						stopDispatch = true
						stopped.Store(true)
						break
					}
					out := entry.out
					switch out.outcome {
					case tape.OutcomePass:
						passed++
						consecDiscards = 0
						preTargetingPassed++
						if len(out.payload.labels) > 0 {
							if labelHits == nil {
								labelHits = make(map[string]int)
							}
							for k, cnt := range out.payload.labels {
								if cnt > 0 {
									labelHits[k]++
								}
							}
						}
						if len(out.payload.covers) > 0 {
							if coverReqs == nil {
								coverReqs = make(map[string]float64)
								coverHits = make(map[string]int)
							}
							for k, ce := range out.payload.covers {
								if prev, ok := coverReqs[k]; !ok || ce.minPct > prev {
									coverReqs[k] = ce.minPct
								}
								if ce.hit {
									coverHits[k]++
								}
							}
						}
						if len(out.payload.targets) > 0 {
							if cfg.noTarget {
								if passiveTargetBest == nil {
									passiveTargetBest = make(map[string]float64)
								}
								for k, sc := range out.payload.targets {
									if prev, exists := passiveTargetBest[k]; !exists || sc > prev {
										passiveTargetBest[k] = sc
									}
								}
							} else {
								te = newTargetEngine(cfg.seed, cfg.checks, cfg.maxDraws)
								te.observeRandom(out)
								handoffTarget = true
								doneCommit = true
								stopDispatch = true
							}
						}
						if passed+failedAttempts >= cfg.checks {
							doneCommit = true
							stopDispatch = true
						}
					case tape.OutcomeDiscard:
						discards++
						consecDiscards++
						if discards > cfg.maxDiscards {
							gaveUp = true
							doneCommit = true
							stopDispatch = true
						}
					case tape.OutcomeFail:
						if multiFail {
							failedAttempts++
							consecDiscards = 0
							sigKey := out.sig.String()
							if !seenOrigSigs[sigKey] {
								seenOrigSigs[sigKey] = true
								pendingOrigFails = append(pendingOrigFails, out)
							}
							if len(pendingOrigFails) >= cfg.maxFailures || passed+failedAttempts >= cfg.checks {
								doneCommit = true
								stopDispatch = true
							}
						} else {
							o := out
							failOut = &o
							doneCommit = true
							stopDispatch = true
						}
					default:
						o := out
						otherOut = &o
						doneCommit = true
						stopDispatch = true
					}
					if doneCommit {
						stopped.Store(true)
						break
					}
				}
			}
			if stopDispatch {
				stopped.Store(true)
				if !jobsClosed {
					close(jobsCh)
					jobsClosed = true
				}
			} else {
				dispatchMore()
			}
		}
		stopped.Store(true)
		if !jobsClosed {
			close(jobsCh)
			jobsClosed = true
		}
		wg.Wait()

		if len(pendingOrigFails) > 0 {
			for _, orig := range pendingOrigFails {
				sRes := shrinkFailure(outer, propID, testName, cfg.seed, cfg, orig, prop)
				bestKey := sRes.BestSig.String()
				if reportedSigs[bestKey] {
					continue
				}
				reportedSigs[bestKey] = true
				collected = append(collected, collectedFailure{origOut: orig, shrinkRes: sRes})
			}
			if len(collected) > 0 && (!handoffTarget || len(collected) >= cfg.maxFailures || passed+failedAttempts >= cfg.checks) {
				_, cHits, cDenom, _ := effectiveCoverStats()
				return checkExecution{
					passed:      false,
					seed:        cfg.seed,
					checks:      passed,
					discards:    discards,
					origOut:     collected[0].origOut,
					shrinkRes:   collected[0].shrinkRes,
					failures:    collected,
					labelCounts: labelHits,
					coverCounts: cHits,
					coverChecks: cDenom,
					targetBest:  snapshotTargetBest(),
					statsReport: buildStatsReport(),
				}
			}
		}
		if failOut != nil {
			sRes := shrinkFailure(outer, propID, testName, cfg.seed, cfg, *failOut, prop)
			_, cHits, cDenom, _ := effectiveCoverStats()
			return checkExecution{
				passed:      false,
				seed:        cfg.seed,
				checks:      passed,
				discards:    discards,
				origOut:     *failOut,
				shrinkRes:   sRes,
				failures:    []collectedFailure{{origOut: *failOut, shrinkRes: sRes}},
				labelCounts: labelHits,
				coverCounts: cHits,
				coverChecks: cDenom,
				targetBest:  snapshotTargetBest(),
				statsReport: buildStatsReport(),
			}
		}
		if goexitedCommitted || (anyGoexit && (!doneCommit || (outer != nil && outer.Failed()))) {
			_, cHits, cDenom, _ := effectiveCoverStats()
			return checkExecution{
				passed:      false,
				goexited:    true,
				seed:        cfg.seed,
				checks:      passed,
				discards:    discards,
				labelCounts: labelHits,
				coverCounts: cHits,
				coverChecks: cDenom,
				targetBest:  snapshotTargetBest(),
				statsReport: buildStatsReport(),
			}
		}
		if gaveUp {
			_, cHits, cDenom, _ := effectiveCoverStats()
			return checkExecution{
				passed:      false,
				gaveUp:      true,
				seed:        cfg.seed,
				checks:      passed,
				discards:    discards,
				labelCounts: labelHits,
				coverCounts: cHits,
				coverChecks: cDenom,
				targetBest:  snapshotTargetBest(),
				statsReport: buildStatsReport(),
			}
		}
		if otherOut != nil {
			_, cHits, cDenom, _ := effectiveCoverStats()
			return checkExecution{
				passed:      false,
				seed:        cfg.seed,
				checks:      passed,
				discards:    discards,
				origOut:     *otherOut,
				labelCounts: labelHits,
				coverCounts: cHits,
				coverChecks: cDenom,
				targetBest:  snapshotTargetBest(),
				statsReport: buildStatsReport(),
			}
		}
		_ = handoffTarget
	}

seqLoop:
	for passed+failedAttempts < cfg.checks {
		size := 0.0
		if cfg.checks > 1 {
			size = float64(passed+failedAttempts) / float64(cfg.checks-1)
		}
		if consecDiscards >= 3 {
			// When consecutive Assume/Filter discards stall progress (whether rejecting
			// small inputs at size=0 like `Assume(len(xs) >= 30)` OR rejecting large inputs
			// at size=1 like `Assume(len(xs) <= 2)` / `Assume(IsSorted(xs))`), sweep
			// bidirectionally across [0, 1) via golden-ratio low-discrepancy steps.
			// Leaves zero-discard runs bit-for-bit identical and preserves unbiased Cover
			// distributions for size-independent Assume predicates.
			size = math.Mod(size+float64(consecDiscards-2)*goldenRatioFrac, 1.0)
		}

		isMutated := false
		isUnbiasedPostWarmup := false
		hasCover := len(coverReqs) > 0 || len(unbiasedCoverReqs) > 0
		remaining := max(cfg.checks-(passed+failedAttempts), 1)
		var (
			activeLabel string
			activeMove  tape.ChoiceMove
			src         *tape.Source
		)
		if te != nil && te.shouldMutate(passed, remaining, hasCover, unbiasedPostWarmup) {
			if lbl, seedVals, mv, ok := te.propose(remaining); ok {
				isMutated = true
				activeLabel = lbl
				activeMove = mv
				src = tape.NewMutateSource(seedVals, te.rng, size, limits)
				src.EnableRepeatTracking()
			}
		}
		if !isMutated {
			runSize := size
			if te != nil && te.targetedRuns > 0 {
				// Use a golden-ratio low-discrepancy sequence over [0, 1) so post-warmup
				// unbiased ModeCheck checks span the full size ramp without warmup bias.
				isUnbiasedPostWarmup = true
				runSize = math.Mod(0.5+float64(unbiasedPostWarmup)*goldenRatioFrac, 1.0)
			}
			src = tape.NewCheckSource(rng, runSize, limits)
			if te != nil {
				src.EnableRepeatTracking()
			}
		}

		out := runSingle(outer, propID, src, prop, goexitCheckHint)

		switch out.outcome {
		case tape.OutcomePass:
			passed++
			consecDiscards = 0
			if isUnbiasedPostWarmup {
				unbiasedPostWarmup++
			} else if !isMutated {
				preTargetingPassed++
			}
			if len(out.payload.labels) > 0 {
				if labelHits == nil {
					labelHits = make(map[string]int)
				}
				for k, cnt := range out.payload.labels {
					if cnt > 0 {
						labelHits[k]++
					}
				}
			}
			if !isMutated && len(out.payload.covers) > 0 {
				if isUnbiasedPostWarmup {
					if unbiasedCoverReqs == nil {
						unbiasedCoverReqs = make(map[string]float64)
						unbiasedCoverHits = make(map[string]int)
					}
					for k, ce := range out.payload.covers {
						if prev, ok := unbiasedCoverReqs[k]; !ok || ce.minPct > prev {
							unbiasedCoverReqs[k] = ce.minPct
						}
						if ce.hit {
							unbiasedCoverHits[k]++
						}
					}
				} else {
					if coverReqs == nil {
						coverReqs = make(map[string]float64)
						coverHits = make(map[string]int)
					}
					for k, ce := range out.payload.covers {
						if prev, ok := coverReqs[k]; !ok || ce.minPct > prev {
							coverReqs[k] = ce.minPct
						}
						if ce.hit {
							coverHits[k]++
						}
					}
				}
			}
			if isMutated {
				te.observeMutationPass(activeLabel, activeMove, out, max(cfg.checks-(passed+failedAttempts), 0))
			} else if len(out.payload.targets) > 0 {
				if cfg.noTarget {
					if passiveTargetBest == nil {
						passiveTargetBest = make(map[string]float64)
					}
					for k, sc := range out.payload.targets {
						if prev, exists := passiveTargetBest[k]; !exists || sc > prev {
							passiveTargetBest[k] = sc
						}
					}
				} else {
					if te == nil {
						te = newTargetEngine(cfg.seed, cfg.checks, cfg.maxDraws)
					}
					te.observeRandom(out)
				}
			}
		case tape.OutcomeDiscard:
			if isMutated {
				te.observeMutationDiscard(activeLabel, max(cfg.checks-(passed+failedAttempts), 0))
				continue
			}
			discards++
			consecDiscards++
			if discards > cfg.maxDiscards {
				if len(collected) > 0 {
					break seqLoop
				}
				_, cHits, cDenom, _ := effectiveCoverStats()
				return checkExecution{
					passed:      false,
					gaveUp:      true,
					seed:        cfg.seed,
					checks:      passed,
					discards:    discards,
					labelCounts: labelHits,
					coverCounts: cHits,
					coverChecks: cDenom,
					targetBest:  snapshotTargetBest(),
					statsReport: buildStatsReport(),
				}
			}
		case tape.OutcomeFail:
			if multiFail {
				failedAttempts++
				consecDiscards = 0
				sigKey := out.sig.String()
				if !seenOrigSigs[sigKey] && !reportedSigs[sigKey] {
					seenOrigSigs[sigKey] = true
					sRes := shrinkFailure(outer, propID, testName, cfg.seed, cfg, out, prop)
					bestKey := sRes.BestSig.String()
					if !reportedSigs[bestKey] {
						reportedSigs[bestKey] = true
						collected = append(collected, collectedFailure{origOut: out, shrinkRes: sRes})
					}
					if len(collected) >= cfg.maxFailures {
						break seqLoop
					}
				}
				continue
			}
			sRes := shrinkFailure(outer, propID, testName, cfg.seed, cfg, out, prop)
			_, cHits, cDenom, _ := effectiveCoverStats()
			return checkExecution{
				passed:      false,
				seed:        cfg.seed,
				checks:      passed,
				discards:    discards,
				origOut:     out,
				shrinkRes:   sRes,
				failures:    []collectedFailure{{origOut: out, shrinkRes: sRes}},
				labelCounts: labelHits,
				coverCounts: cHits,
				coverChecks: cDenom,
				targetBest:  snapshotTargetBest(),
				statsReport: buildStatsReport(),
			}
		default:
			if len(collected) > 0 {
				break seqLoop
			}
			_, cHits, cDenom, _ := effectiveCoverStats()
			return checkExecution{
				passed:      false,
				seed:        cfg.seed,
				checks:      passed,
				discards:    discards,
				origOut:     out,
				labelCounts: labelHits,
				coverCounts: cHits,
				coverChecks: cDenom,
				targetBest:  snapshotTargetBest(),
			}
		}
	}

	if len(collected) > 0 {
		_, cHits, cDenom, _ := effectiveCoverStats()
		return checkExecution{
			passed:      false,
			seed:        cfg.seed,
			checks:      passed,
			discards:    discards,
			origOut:     collected[0].origOut,
			shrinkRes:   collected[0].shrinkRes,
			failures:    collected,
			labelCounts: labelHits,
			coverCounts: cHits,
			coverChecks: cDenom,
			targetBest:  snapshotTargetBest(),
			statsReport: buildStatsReport(),
		}
	}

	cReqs, cHits, cDenom, targetedActive := effectiveCoverStats()
	exec := checkExecution{
		passed:      true,
		seed:        cfg.seed,
		checks:      passed,
		discards:    discards,
		labelCounts: labelHits,
		coverCounts: cHits,
		coverChecks: cDenom,
		targetBest:  snapshotTargetBest(),
		statsReport: buildStatsReport(),
	}
	if len(cReqs) > 0 {
		var (
			rep    string
			failed bool
		)
		if targetedActive {
			rep, failed = formatDistributionReport("homun: coverage thresholds not met (unbiased post-warmup random sample)", cDenom, nil, cReqs, cHits)
		} else if cDenom != passed {
			rep, failed = formatDistributionReport("homun: coverage thresholds not met (pre-targeting sample)", cDenom, nil, cReqs, cHits)
		} else {
			rep, failed = formatDistributionReport("homun: coverage thresholds not met", passed, labelHits, cReqs, cHits)
		}
		if failed {
			exec.passed = false
			exec.coverFailed = true
			exec.coverReport = fmt.Sprintf("%s\n  seed: HOMUN_NO_CACHE=1 HOMUN_SEED=%d", rep, cfg.seed)
			return exec
		}
	}
	return exec
}

// FailureSummary holds the shrunk diagnostics for a single distinct failure signature
// collected during a property run (populated in Result.Failures).
type FailureSummary struct {
	FailureSig      string
	FailureReport   string
	ShrinkStatus    string
	ShrinkRuns      int
	OrigChoices     int
	MinChoices      int
	Replay          string
	AlsoFoundReplay string
	Logs            []string
}

// Result holds structured diagnostics returned by Run.
// Most tests should call Check(t, prop, opts...) directly.
type Result struct {
	Passed          bool
	Seed            uint64
	Checks          int
	Discards        int
	ShrinkStatus    string
	ShrinkRuns      int
	OrigChoices     int
	MinChoices      int
	FailureSig      string
	FailureReport   string
	Logs            []string
	LabelCounts     map[string]int     // Passing iterations in which each Label/Classify was hit at least once.
	CoverCounts     map[string]int     // Passing iterations in which each Cover condition held true (over CoverChecks).
	CoverChecks     int                // Denominator for CoverCounts (Checks normally; unbiased post-warmup sample size when targeting is active).
	TargetBest      map[string]float64 // Best score reached per target label across passing runs (nil if t.Target was never called).
	StatsReport     string             // Formatted distribution/target table when WithStats() is enabled.
	Replay          string
	AlsoFoundReplay string
	Failures        []FailureSummary // All distinct shrunk failures collected (len == 1 in default mode; up to WithMaxFailures(n) when n > 1).
}

// Run executes a property check without a *testing.T and returns structured results.
// Unlike Check, Run is strictly deterministic from opts alone and does NOT read HOMUN_*
// environment variables or the local failure cache.
func Run(propName string, prop func(t *T), opts ...Option) Result {
	cfg := resolveConfig(opts, false)
	propID := propName
	if cfg.propID != "" {
		propID = cfg.propID
	}
	execRes := executeCheck(nil, propID, propName, cfg, prop)
	if execRes.passed {
		return Result{
			Passed:      true,
			Seed:        execRes.seed,
			Checks:      execRes.checks,
			Discards:    execRes.discards,
			LabelCounts: execRes.labelCounts,
			CoverCounts: execRes.coverCounts,
			CoverChecks: execRes.coverChecks,
			TargetBest:  execRes.targetBest,
			StatsReport: execRes.statsReport,
		}
	}
	if execRes.coverFailed {
		return Result{
			Passed:        false,
			Seed:          execRes.seed,
			Checks:        execRes.checks,
			Discards:      execRes.discards,
			FailureSig:    "coverage",
			FailureReport: execRes.coverReport,
			LabelCounts:   execRes.labelCounts,
			CoverCounts:   execRes.coverCounts,
			CoverChecks:   execRes.coverChecks,
			TargetBest:    execRes.targetBest,
			StatsReport:   execRes.statsReport,
		}
	}
	if execRes.goexited {
		return Result{
			Passed:        false,
			Seed:          execRes.seed,
			Checks:        execRes.checks,
			Discards:      execRes.discards,
			FailureSig:    "goexit",
			FailureReport: "homun: property exited via runtime.Goexit (likely called outer *testing.T.Fatal instead of *homun.T.Fatal; shrinking cannot resume after Goexit)",
			LabelCounts:   execRes.labelCounts,
			CoverCounts:   execRes.coverCounts,
			CoverChecks:   execRes.coverChecks,
			TargetBest:    execRes.targetBest,
			StatsReport:   execRes.statsReport,
		}
	}
	if execRes.gaveUp {
		return Result{
			Passed:        false,
			Seed:          execRes.seed,
			Checks:        execRes.checks,
			Discards:      execRes.discards,
			FailureReport: fmt.Sprintf("homun: gave up after %d discarded inputs (%d passed)", execRes.discards, execRes.checks),
			LabelCounts:   execRes.labelCounts,
			CoverCounts:   execRes.coverCounts,
			CoverChecks:   execRes.coverChecks,
			TargetBest:    execRes.targetBest,
			StatsReport:   execRes.statsReport,
		}
	}
	failures := execRes.failures
	if len(failures) == 0 {
		failures = []collectedFailure{{origOut: execRes.origOut, shrinkRes: execRes.shrinkRes}}
	}
	summaries := make([]FailureSummary, 0, len(failures))
	for _, f := range failures {
		sr := f.shrinkRes
		sum := FailureSummary{
			FailureSig:    sr.BestSig.String(),
			FailureReport: formatFailureReport(propID, propName, execRes.seed, len(f.origOut.canonical), f.origOut, &sr),
			ShrinkStatus:  sr.Status.String(),
			ShrinkRuns:    sr.Runs,
			OrigChoices:   len(f.origOut.canonical),
			MinChoices:    len(sr.Best),
			Replay:        tape.EncodeReplay(propID, sr.BestChoices, sr.BestSpans),
		}
		if p, ok := sr.BestPayload.(runPayload); ok {
			sum.Logs = p.logs
		}
		if sr.AlsoFound != nil {
			sum.AlsoFoundReplay = tape.EncodeReplay(propID, sr.AlsoFound.Choices, sr.AlsoFound.Spans)
		}
		summaries = append(summaries, sum)
	}
	first := summaries[0]
	return Result{
		Passed:          false,
		Seed:            execRes.seed,
		Checks:          execRes.checks,
		Discards:        execRes.discards,
		ShrinkStatus:    first.ShrinkStatus,
		ShrinkRuns:      first.ShrinkRuns,
		OrigChoices:     first.OrigChoices,
		MinChoices:      first.MinChoices,
		FailureSig:      first.FailureSig,
		FailureReport:   formatMultiFailureReport(propID, propName, execRes.seed, failures),
		Logs:            first.Logs,
		LabelCounts:     execRes.labelCounts,
		CoverCounts:     execRes.coverCounts,
		CoverChecks:     execRes.coverChecks,
		TargetBest:      execRes.targetBest,
		StatsReport:     execRes.statsReport,
		Replay:          first.Replay,
		AlsoFoundReplay: first.AlsoFoundReplay,
		Failures:        summaries,
	}
}

// Check runs prop repeatedly against generated inputs, shrinking any counterexample
// using the unified Choice-Tape shortlex shrinker before reporting to t.
func Check(t *testing.T, prop func(t *T), opts ...Option) {
	t.Helper()
	cfg := resolveConfig(opts, true)
	propID := cfg.propID
	isExplicitPropID := propID != ""
	var ordinalCounter *atomic.Int64
	if !isExplicitPropID {
		propID, ordinalCounter = nextPropID(t)
	} else if recordExplicitPropIDCallSite(propID) {
		appendPruneReport(cfg.pruneEventsPath, "DUP_PROPID\t"+propID)
		t.Logf("homun: warning: duplicate WithPropID(%q) used across multiple call sites; auto-pruning disabled for this ID", propID)
	}

	// When HOMUN_REPLAY is set via env, only intercept the exact matching property ID
	// so multi-Check tests and `go test ./...` are never disrupted by unrelated replays
	// (including unrelated tests with smaller WithMaxDraws limits).
	if cfg.replayOverride != "" && cfg.pruneMode == pruneOff {
		if peekHash, ok := tape.PeekReplayPropHash(cfg.replayOverride); ok && !cfg.ignorePropHash && peekHash != tape.PropHash(propID) {
			// Belongs to another property; ignore cleanly.
		} else if rd, err := tape.DecodeReplay(cfg.replayOverride, cfg.maxDraws); err == nil {
			if cfg.ignorePropHash || rd.PropHash == tape.PropHash(propID) {
				runStrictReplay(t, propID, cfg.replayOverride, cfg, prop, true)
				return
			}
		} else if os.Getenv("HOMUN_REPLAY") != "" {
			t.Fatalf("%v", err)
		}
	}

	// Phase 0a (Permanent Regression Corpus): replay any committed testdata/homun entries first
	// (outside the WithChecks budget). Committed files are read-only unless HOMUN_CORPUS_PRUNE=1
	// (outside CI) or HOMUN_CORPUS_PRUNE=dry-run is explicitly requested.
	//
	// Deletions are deferred to t.Cleanup so if another Check in the same test uses ordinal IDs
	// (ordinal shift) or shares a WithPropID and finds the file valid/failing, it is NEVER deleted.
	limits := tape.Limits{MaxDraws: cfg.maxDraws}
	corpusBase, corpusSubdir := resolveCorpusBaseAndSubdir(cfg, propID)
	corpusEntries, corpusWarnings := loadCorpusEntries(corpusBase, corpusSubdir)
	var strictStaleMsgs []string
	for _, w := range corpusWarnings {
		if cfg.strictCorpus && cfg.pruneMode == pruneOff {
			strictStaleMsgs = append(strictStaleMsgs, fmt.Sprintf("unverifiable corpus entry (%s)", w))
		} else {
			t.Logf("homun: corpus warning: %s", w)
		}
	}
	schedulePrune := func(entry corpusEntry, reason string) {
		dryRun := cfg.pruneMode == pruneDryRun
		reportPath := cfg.pruneReportPath
		eventsPath := cfg.pruneEventsPath
		t.Cleanup(func() {
			if _, protected := protectedCorpusFiles.Load(entry.absPath); protected {
				appendPruneReport(eventsPath, "PROTECT\t"+entry.absPath)
				t.Logf("homun: preserving corpus file %s (validated by another Check in this run)", entry.path)
				return
			}
			if isExplicitPropID {
				if _, dup := duplicatePropIDs.Load(propID); dup {
					appendPruneReport(eventsPath, "DUP_PROPID\t"+propID)
					t.Logf("homun: refusing to prune %s because WithPropID(%q) is reused across multiple call sites", entry.path, propID)
					return
				}
			} else if ordinalCounter != nil && ordinalCounter.Load() > 1 {
				appendPruneReport(eventsPath, "PROTECT\t"+entry.absPath)
				t.Logf("homun: refusing to auto-prune %s because %s has multiple Check calls without explicit WithPropID(...)", entry.path, t.Name())
				return
			}
			if eventsPath != "" {
				// CLI-orchestrated cross-test prune: emit structured STALE event and defer actual
				// deletion until the entire `go test` invocation completes and events are aggregated.
				appendPruneReport(eventsPath, fmt.Sprintf("STALE\t%s\t%s\t%s\t%s\t%s\t%s",
					entry.absPath, entry.baseDir, entry.propSubdir, entry.fileName, propID, reason))
				if dryRun {
					appendPruneReport(reportPath, fmt.Sprintf("[dry-run] prune stale %s (%s)", entry.path, reason))
				}
				return
			}
			if !dryRun && isExplicitPropID && strings.Contains(t.Name(), "/") {
				// Sequential subtests run t.Cleanup before later sibling subtests execute, so a
				// duplicate WithPropID in a later subtest cannot be detected in time. Refuse
				// per-subtest deletion here and direct callers to `homun corpus prune -stale`.
				t.Logf("homun: refusing per-subtest auto-prune for %s with explicit WithPropID(%q); run `homun corpus prune -stale` for cross-subtest safe pruning", entry.path, propID)
				return
			}
			if msg, pErr := pruneStaleCorpusEntry(entry, dryRun, reportPath, reason); pErr != nil {
				t.Logf("homun: failed to prune stale corpus file %s: %v", entry.path, pErr)
			} else if msg != "" {
				t.Logf("homun: %s", msg)
			}
		})
	}
	for _, entry := range corpusEntries {
		rd, err := tape.DecodeReplay(entry.replay, cfg.maxDraws)
		if err != nil {
			// Only prune confirmed corrupt v1: syntax (never unknown v2: versions or ErrTooManyChoices).
			isCorruptV1 := strings.HasPrefix(entry.replay, "v1:") && !errors.Is(err, tape.ErrTooManyChoices)
			if isCorruptV1 && cfg.pruneMode != pruneOff {
				schedulePrune(entry, fmt.Sprintf("corrupt v1: %v", err))
			} else if cfg.strictCorpus && cfg.pruneMode == pruneOff {
				strictStaleMsgs = append(strictStaleMsgs, fmt.Sprintf("%s: invalid corpus (%v)", entry.path, err))
			} else {
				t.Logf("homun: skipping invalid corpus file %s: %v", entry.path, err)
			}
			continue
		}
		if rd.PropHash != tape.PropHash(propID) {
			// Never auto-prune PropHash mismatch: the file may belong to another property/Check.
			if cfg.strictCorpus && cfg.pruneMode == pruneOff {
				strictStaleMsgs = append(strictStaleMsgs, fmt.Sprintf("%s: prop hash mismatch (expected %08x for %q, got %08x)", entry.path, tape.PropHash(propID), propID, rd.PropHash))
			} else {
				t.Logf("homun: skipping corpus file %s (prop hash mismatch; preserved)", entry.path)
			}
			continue
		}
		cSrc := tape.NewReplaySource(rd.Values, limits)
		cOut := runSingle(t, propID, cSrc, prop, nil)
		schemaOK := cSrc.ValidateReplay(rd.Count, rd.SchemaHash) == tape.OutcomePass
		switch {
		case cOut.outcome == tape.OutcomeFail:
			// A reproduced failure MUST ALWAYS fail (and is permanently protected from pruning),
			// even if the generator schema changed since the corpus was saved.
			protectedCorpusFiles.Store(entry.absPath, true)
			appendPruneReport(cfg.pruneEventsPath, "PROTECT\t"+entry.absPath)
			note := ""
			if !schemaOK {
				note = " (note: generator schema changed since corpus was saved; re-encoded replay below)"
			}
			freshReplay := tape.EncodeReplay(propID, cOut.choices, cOut.spans)
			htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, cOut.payload)
			t.Fatalf("homun: regression corpus entry failed (%s)%s\ncorpus: %s\n%s%s\nreproduce:\n  HOMUN_REPLAY=%s go test -run=%s",
				cOut.sig, note, entry.path, formatPayloadDetails(cOut.payload), htmlNote, freshReplay, formatGoTestRunPattern(t.Name()))
			return
		case cOut.outcome == tape.OutcomePass && schemaOK:
			// Valid passing regression guard — always preserved and protected!
			protectedCorpusFiles.Store(entry.absPath, true)
			appendPruneReport(cfg.pruneEventsPath, "PROTECT\t"+entry.absPath)
		case cOut.outcome == tape.OutcomeDiscard:
			// Discard (e.g., Assume/flaky parallel all-Unknown) is NOT proof of staleness; preserve.
			protectedCorpusFiles.Store(entry.absPath, true)
			appendPruneReport(cfg.pruneEventsPath, "PROTECT\t"+entry.absPath)
			t.Logf("homun: preserving discarded corpus file %s (discard, schemaOK=%v)", entry.path, schemaOK)
		default:
			// Confirmed structural stale for this exact PropHash: Overrun or Pass+!schemaOK.
			reason := fmt.Sprintf("%s, schemaOK=%v", cOut.outcome, schemaOK)
			if cfg.pruneMode != pruneOff {
				schedulePrune(entry, reason)
			} else if cfg.strictCorpus {
				strictStaleMsgs = append(strictStaleMsgs, fmt.Sprintf("%s: stale (%s)", entry.path, reason))
			} else {
				t.Logf("homun: skipping stale corpus file %s (%s)", entry.path, reason)
			}
		}
	}
	if len(strictStaleMsgs) > 0 {
		t.Fatalf("homun: HOMUN_CORPUS_STRICT=1 failed on %d stale/invalid corpus entry(ies) (re-capture or run `homun corpus prune -stale`):\n  %s",
			len(strictStaleMsgs), strings.Join(strictStaleMsgs, "\n  "))
		return
	}

	// Phase 0b (Local Failure Cache): replay the last cached failing counterexample first (outside Checks budget).
	cachePath := resolveCachePath(cfg, propID)
	if cfg.maxFailures <= 1 {
		if cached, cachedSig, ok := loadCachedReplay(cachePath); ok {
			if rd, err := tape.DecodeReplay(cached, cfg.maxDraws); err != nil || rd.PropHash != tape.PropHash(propID) {
				removeCachedReplay(cachePath)
			} else {
				cSrc := tape.NewReplaySource(rd.Values, limits)
				cOut := runSingle(t, propID, cSrc, prop, nil)
				schemaOK := cSrc.ValidateReplay(rd.Count, rd.SchemaHash) == tape.OutcomePass
				sigMatches := cachedSig == "" || cOut.sig.String() == cachedSig
				switch {
				case cOut.outcome == tape.OutcomeFail && schemaOK && sigMatches:
					// Exact same failure & schema still reproduces. Honor HOMUN_SAVE_CORPUS=1 on cache hit.
					saveNote := ""
					if savedPath, saveErr := saveCorpusEntry(cfg, propID, cached); saveErr != nil {
						saveNote = fmt.Sprintf("\ncorpus save error: %v", saveErr)
					} else if savedPath != "" {
						saveNote = fmt.Sprintf("\nsaved corpus: %s", savedPath)
					}
					htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, cOut.payload)
					jsonNote := maybeWriteTraceJSON(t, propID, cfg, cached, cOut.payload)
					t.Fatalf("homun: cached failure still reproduces (%s)\n%s\ncache: %s (disable with HOMUN_NO_CACHE=1)%s%s%s\nreproduce:\n  HOMUN_REPLAY=%s go test -run=^%s$",
						cOut.sig, formatPayloadDetails(cOut.payload), cachePath, saveNote, htmlNote, jsonNote, cached, t.Name())
					return
				case cOut.outcome == tape.OutcomeFail && (!schemaOK || !sigMatches):
					// A reproduced failure MUST NEVER be silently skipped even when the generator
					// schema or failure signature changed after test/model edits. Re-shrink this
					// failure under the current schema/signature so the user gets a minimal
					// counterexample and an up-to-date cache entry.
					switch {
					case !schemaOK && !sigMatches:
						t.Logf("homun: cached failure schema and signature changed for %s (%s -> %s); re-shrinking", propID, cachedSig, cOut.sig)
					case !schemaOK:
						t.Logf("homun: cached failure schema changed for %s; re-shrinking under current schema", propID)
					default:
						t.Logf("homun: cached failure signature changed for %s (%s -> %s); re-shrinking", propID, cachedSig, cOut.sig)
					}
					removeCachedReplay(cachePath)
					sRes := shrinkFailure(t, propID, t.Name(), cfg.seed, cfg, cOut, prop)
					bestReplay := tape.EncodeReplay(propID, sRes.BestChoices, sRes.BestSpans)
					if sRes.Status != tape.ShrinkFlaky {
						saveCachedReplay(cachePath, bestReplay, sRes.BestSig.String())
						if savedPath, err := saveCorpusEntry(cfg, propID, bestReplay); err != nil {
							t.Logf("homun: failed to save regression corpus entry: %v", err)
						} else if savedPath != "" {
							t.Logf("homun: saved regression corpus entry to %s", savedPath)
						}
					}
					if bestPayload, ok := sRes.BestPayload.(runPayload); ok {
						if htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, bestPayload); htmlNote != "" {
							t.Logf("%s", strings.TrimPrefix(htmlNote, "\n"))
						}
						if jsonNote := maybeWriteTraceJSON(t, propID, cfg, bestReplay, bestPayload); jsonNote != "" {
							t.Logf("%s", strings.TrimPrefix(jsonNote, "\n"))
						}
					}
					t.Fatalf("%s", formatFailureReport(propID, t.Name(), cfg.seed, len(cOut.canonical), cOut, &sRes))
					return
				case cOut.outcome == tape.OutcomePass && schemaOK:
					removeCachedReplay(cachePath)
				default:
					t.Logf("homun: skipping stale cached failure for %s (%s)", propID, cOut.outcome)
					removeCachedReplay(cachePath)
				}
			}
		}
	}

	execRes := executeCheck(t, propID, t.Name(), cfg, prop)
	if execRes.passed {
		if cfg.stats && execRes.statsReport != "" {
			t.Logf("%s", execRes.statsReport)
		}
		return
	}
	if cfg.stats && execRes.statsReport != "" {
		t.Logf("%s", execRes.statsReport)
	}
	if execRes.coverFailed {
		t.Fatalf("%s", execRes.coverReport)
		return
	}
	if execRes.goexited {
		if !t.Failed() && !t.Skipped() {
			t.Errorf("homun: property exited via runtime.Goexit (likely called outer *testing.T.Fatal instead of *homun.T.Fatal; shrinking cannot resume after Goexit)")
		}
		t.FailNow()
		return
	}
	if execRes.gaveUp {
		t.Fatalf("homun: gave up after %d discarded inputs (%d passed); loosen Assume/Filter constraints (HOMUN_NO_CACHE=1 HOMUN_SEED=%d)",
			execRes.discards, execRes.checks, execRes.seed)
		return
	}
	failures := execRes.failures
	if len(failures) == 0 {
		failures = []collectedFailure{{origOut: execRes.origOut, shrinkRes: execRes.shrinkRes}}
	}
	bestReplay := tape.EncodeReplay(propID, failures[0].shrinkRes.BestChoices, failures[0].shrinkRes.BestSpans)
	if failures[0].shrinkRes.Status != tape.ShrinkFlaky {
		saveCachedReplay(cachePath, bestReplay, failures[0].shrinkRes.BestSig.String())
	}
	for _, f := range failures {
		if f.shrinkRes.Status == tape.ShrinkFlaky {
			continue
		}
		rep := tape.EncodeReplay(propID, f.shrinkRes.BestChoices, f.shrinkRes.BestSpans)
		if savedPath, err := saveCorpusEntry(cfg, propID, rep); err != nil {
			t.Logf("homun: failed to save regression corpus entry: %v", err)
		} else if savedPath != "" {
			t.Logf("homun: saved regression corpus entry to %s", savedPath)
		}
	}
	if bestPayload, ok := failures[0].shrinkRes.BestPayload.(runPayload); ok {
		if htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, bestPayload); htmlNote != "" {
			t.Logf("%s", strings.TrimPrefix(htmlNote, "\n"))
		}
		if jsonNote := maybeWriteTraceJSON(t, propID, cfg, bestReplay, bestPayload); jsonNote != "" {
			t.Logf("%s", strings.TrimPrefix(jsonNote, "\n"))
		}
	}
	t.Fatalf("%s", formatMultiFailureReport(propID, t.Name(), execRes.seed, failures))
}

func formatMultiFailureReport(propID, testName string, seed uint64, failures []collectedFailure) string {
	if len(failures) == 1 {
		f := failures[0]
		return formatFailureReport(propID, testName, seed, len(f.origOut.canonical), f.origOut, &f.shrinkRes)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "homun: collected %d distinct failures for %s (seed=%d)\n", len(failures), testName, seed)
	for i, f := range failures {
		fmt.Fprintf(&b, "\n--- failure %d/%d (%s) ---\n", i+1, len(failures), f.shrinkRes.BestSig)
		b.WriteString(formatFailureReport(propID, testName, seed, len(f.origOut.canonical), f.origOut, &f.shrinkRes))
		if i+1 < len(failures) {
			b.WriteByte('\n')
		}
	}
	return b.String()
}

func isArtifactsEnabled() bool {
	fl := flag.Lookup("test.artifacts")
	if fl == nil {
		return false
	}
	v := fl.Value.String()
	return v == "true" || v == "1"
}

// maybeWriteHTMLTimeline writes a self-contained HTML timeline ONCE for the final failure
// payload when HOMUN_HTML_TIMELINE is set (and not in dry-run prune mode).
// When HOMUN_HTML_TIMELINE=1:
//   - If `go test -artifacts` is active, writes into Go 1.27's persistent t.ArtifactDir().
//   - Otherwise writes into a persistent directory under os.TempDir()/homun-timelines so the
//     file survives after `go test` exits (t.ArtifactDir() is deleted on exit without -artifacts).
//
// Write errors are logged without masking the actual test failure.
func maybeWriteHTMLTimeline(t *testing.T, propID string, cfg config, payload runPayload) string {
	if payload.htmlTimeline == nil || cfg.pruneMode == pruneDryRun {
		return ""
	}
	env := strings.TrimSpace(os.Getenv("HOMUN_HTML_TIMELINE"))
	if env == "" || env == "0" || strings.EqualFold(env, "false") {
		return ""
	}
	var dir string
	if env == "1" || strings.EqualFold(env, "true") {
		if isArtifactsEnabled() {
			dir = t.ArtifactDir()
		} else {
			dir = filepath.Join(os.TempDir(), "homun-timelines")
		}
	} else {
		dir = env
	}
	if dir == "" {
		return ""
	}
	path := filepath.Join(dir, timelineFilename(propID))
	content := payload.htmlTimeline(propID)
	if err := linearize.WriteHTMLFile(path, content); err != nil {
		t.Logf("homun: failed to write HTML timeline to %s: %v", path, err)
		return ""
	}
	return fmt.Sprintf("\nhtml timeline: %s", path)
}

func payloadFailureSummary(p runPayload) string {
	if len(p.failMsgs) > 0 {
		return firstLineSummary(p.failMsgs[0])
	}
	if p.panicVal != nil {
		return firstLineSummary(fmt.Sprintf("panic: %v", p.panicVal))
	}
	if len(p.cleanupErrs) > 0 {
		return firstLineSummary(fmt.Sprintf("cleanup error: %v", p.cleanupErrs[0]))
	}
	return ""
}

func firstLineSummary(s string) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return s
}

// maybeWriteTraceJSON writes a homun.trace.v1 JSON file ONCE for the final failure payload
// when HOMUN_TRACE_JSON is set (and not in dry-run prune mode).
// When HOMUN_TRACE_JSON=1:
//   - If `go test -artifacts` is active, writes into Go 1.27's persistent t.ArtifactDir().
//   - Otherwise writes into os.TempDir()/homun-traces so the file survives after `go test` exits.
//
// When HOMUN_TRACE_JSON ends with ".json", writes directly to that file path; otherwise treats
// it as an output directory.
func maybeWriteTraceJSON(t *testing.T, propID string, cfg config, replayToken string, payload runPayload) string {
	if payload.traceJSON == nil || cfg.pruneMode == pruneDryRun {
		return ""
	}
	env := strings.TrimSpace(os.Getenv("HOMUN_TRACE_JSON"))
	if env == "" || env == "0" || strings.EqualFold(env, "false") {
		return ""
	}
	var path string
	if env == "1" || strings.EqualFold(env, "true") {
		var dir string
		if isArtifactsEnabled() {
			dir = t.ArtifactDir()
		} else {
			dir = filepath.Join(os.TempDir(), "homun-traces")
		}
		path = filepath.Join(dir, traceJSONFilename(propID))
	} else if strings.HasSuffix(strings.ToLower(env), ".json") {
		path = env
	} else {
		path = filepath.Join(env, traceJSONFilename(propID))
	}
	if path == "" {
		return ""
	}
	data, err := payload.traceJSON(propID, replayToken, payloadFailureSummary(payload))
	if err != nil {
		t.Logf("homun: failed to encode trace JSON for %s: %v", path, err)
		return ""
	}
	if err := linearize.WriteFile(path, ".homun-trace-*.json", string(data)); err != nil {
		t.Logf("homun: failed to write trace JSON to %s: %v", path, err)
		return ""
	}
	return fmt.Sprintf("\ntrace json: %s\n  inspect: homun ui %s", path, path)
}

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
	f.Helper()
	cfg := resolveConfig(opts, true)
	limits := tape.Limits{MaxDraws: cfg.maxDraws}
	fuzzTestName := f.Name()
	propID := fuzzTestName
	if cfg.propID != "" {
		propID = cfg.propID
	}

	replayForThisFuzz := false
	if cfg.replayOverride != "" {
		if peekHash, ok := tape.PeekReplayPropHash(cfg.replayOverride); ok && !cfg.ignorePropHash && peekHash != tape.PropHash(propID) {
			// Belongs to another property; ignore cleanly.
		} else {
			rd, err := tape.DecodeReplay(cfg.replayOverride, cfg.maxDraws)
			if err != nil {
				f.Fatalf("%v", err)
			}
			if cfg.ignorePropHash || rd.PropHash == tape.PropHash(propID) {
				replayForThisFuzz = true
			}
		}
	}

	f.Add([]byte{})

	ranReplay := false
	f.Fuzz(func(t *testing.T, data []byte) {
		if replayForThisFuzz {
			if ranReplay {
				return
			}
			ranReplay = true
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
				htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, out.payload)
				t.Fatalf("homun: fuzz property failed (%s)\n%s%s\nreproduce:\n  HOMUN_REPLAY=%s go test -run=^%s$",
					out.sig, formatPayloadDetails(out.payload), htmlNote, replayStr, fuzzTestName)
				return
			}
			sRes := shrinkFailure(t, propID, fuzzTestName, 0, cfg, out, prop)
			if cfg.saveCorpus && !isCIEnv() && sRes.Status != tape.ShrinkFlaky {
				wantSchema := tape.SchemaHash(sRes.BestChoices, sRes.BestSpans)
				verifySrc := tape.NewReplaySource(sRes.Best, limits)
				verifyOut := runSingle(t, propID, verifySrc, prop, nil)
				schemaStatus := verifySrc.ValidateReplay(len(sRes.BestChoices), wantSchema)
				sigOK := cfg.shrinkAny || verifyOut.sig == sRes.BestSig
				if verifyOut.outcome == tape.OutcomeFail && schemaStatus == tape.OutcomePass && sigOK {
					replayStr := tape.EncodeReplay(propID, sRes.BestChoices, sRes.BestSpans)
					if savedPath, err := saveCorpusEntry(cfg, propID, replayStr); err != nil {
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
				if htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, bestPayload); htmlNote != "" {
					t.Logf("%s", strings.TrimPrefix(htmlNote, "\n"))
				}
			}
			t.Fatalf("%s", formatFailureReport(propID, fuzzTestName, 0, len(out.canonical), out, &sRes))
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
		htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, out.payload)
		jsonNote := maybeWriteTraceJSON(t, propID, cfg, encoded, out.payload)
		if src.ValidateReplay(rd.Count, rd.SchemaHash) == tape.OutcomeSchemaMismatch {
			gotHash := tape.SchemaHash(out.choices, out.spans)
			t.Fatalf("homun: replay failed, but tape schema/consumption mismatched recorded trace (got %d choices, want %d; schema %016x != %016x)\n%s%s%s",
				len(out.choices), rd.Count, gotHash, rd.SchemaHash, formatPayloadDetails(out.payload), htmlNote, jsonNote)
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

func formatGoTestRunPattern(testName string) string {
	if testName == "" {
		return "^$"
	}
	parts := strings.Split(testName, "/")
	for i, p := range parts {
		parts[i] = regexp.QuoteMeta(p)
	}
	return "^" + strings.Join(parts, "/") + "$"
}

func formatFailureReport(propID, testName string, seed uint64, origLen int, orig runOutcome, sRes *tape.ShrinkResult) string {
	var b strings.Builder
	if sRes == nil {
		fmt.Fprintf(&b, "homun: property failed (%s)\n", orig.sig)
		b.WriteString(formatPayloadDetails(orig.payload))
		if seed != 0 {
			fmt.Fprintf(&b, "\nseed: HOMUN_NO_CACHE=1 HOMUN_SEED=%d", seed)
		}
		return b.String()
	}

	payload, _ := sRes.BestPayload.(runPayload)
	replayStr := tape.EncodeReplay(propID, sRes.BestChoices, sRes.BestSpans)
	runPat := formatGoTestRunPattern(testName)

	fmt.Fprintf(&b, "homun: property failed after shrinking (%s, status=%s, runs=%d, choices=%d->%d)\n",
		sRes.BestSig, sRes.Status, sRes.Runs, origLen, len(sRes.Best))
	b.WriteString(formatPayloadDetails(payload))
	fmt.Fprintf(&b, "\nreproduce:\n  HOMUN_REPLAY=%s go test -run=%s", replayStr, runPat)
	if seed != 0 {
		fmt.Fprintf(&b, "\n  HOMUN_NO_CACHE=1 HOMUN_SEED=%d go test -run=%s", seed, runPat)
	}

	if sRes.AlsoFound != nil {
		afPayload, _ := sRes.AlsoFound.Payload.(runPayload)
		afReplay := tape.EncodeReplay(propID, sRes.AlsoFound.Choices, sRes.AlsoFound.Spans)
		qualifier := "distinct"
		if tape.ShortlexLess(sRes.AlsoFound.Tape, sRes.Best) {
			qualifier = "smaller distinct"
		}
		fmt.Fprintf(&b, "\n\nalso found %s failure (%s, choices=%d):\n%s\n  HOMUN_REPLAY=%s go test -run=%s",
			qualifier, sRes.AlsoFound.Sig, len(sRes.AlsoFound.Tape), formatPayloadDetails(afPayload), afReplay, runPat)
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

func formatDrawnValue(v any) string {
	return valfmt.Format(v)
}
