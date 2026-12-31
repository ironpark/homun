package homun

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/homun/internal/tape"
)

type drawnEntry struct {
	label string
	val   any
}

type noveltyObs struct {
	kind string
	hash uint64
}

const maxNoveltyObsPerRun = 512

type coverEntry struct {
	minPct            float64
	hit               bool
	sawFalse          bool
	hasCover          bool
	sometimesSawFalse bool
}

// T is the isolated property test execution handle passed to Check, Fuzz, and Replay callbacks.
//
// Design notes:
//   - Name your callback parameter `t *homun.T` to shadow the outer `*testing.T` and prevent
//     accidental calls to outer `t.Fatalf` (which cannot be recovered by shrinking).
//   - T intentionally does NOT embed `testing.TB` so process-global or non-isolated methods
//     (`Setenv`, `Chdir`, `Parallel`, `TempDir`) cannot leak to the outer test.
//   - T is safe for concurrent Log/Error/Fail/Cleanup calls from goroutines spawned within
//     a single property iteration. Draw, Repeat, and Scope must be called on the main test goroutine.
type T struct {
	outer             testing.TB
	propName          string
	src               *Source
	trackNovelty      bool
	recordReplayTrace bool

	mu                   sync.Mutex
	drawn                []drawnEntry
	novelty              []noveltyObs
	statefulMetas        []tape.StatefulRunMeta
	replaySteps          []tape.ReplayStep
	logs                 []string
	labels               map[string]int
	covers               map[string]coverEntry
	targets              map[string]float64
	alwaysReached        map[string]int
	sometimes            map[string]bool
	sometimesSawFalse    map[string]bool
	cleanups             []func()
	cleanupsStarted      bool
	failed               bool
	skipped              bool
	synctestDeadlocked   bool
	failureID            string
	scopeStack           []string
	failLoc              string
	failMsgs             []string
	bubbleCleanupErrs    []any
	helpers              map[string]struct{}
	baseCtx              context.Context
	ctx                  context.Context
	cancelCtx            context.CancelFunc
	htmlTimeline         func(title, replayToken, failure string) string
	htmlTimelinePriority int
	traces               traceRegistry
}

func newT(outer testing.TB, propName string, src *tape.Source) *T {
	return &T{
		outer:    outer,
		propName: propName,
		src:      &Source{inner: src},
	}
}

// Draw generates a value from g under label and records it for counterexample reporting.
func (t *T) Draw[V any](label string, g Gen[V]) V {
	if g.draw == nil {
		panic("homun: nil generator passed to T.Draw")
	}
	id := t.src.inner.BeginSpan(tape.SpanLabel, label)
	v := g.draw(t.src)
	t.src.inner.EndSpan(id)

	t.mu.Lock()
	t.drawn = append(t.drawn, drawnEntry{label: label, val: v})
	t.mu.Unlock()
	return v
}

// Branch describes a named, optionally weighted branch for (*T).Choose.
// A Weight of 0 defaults to 1; negative weights panic in (*T).Choose.
type Branch struct {
	Name   string
	Weight int
	Fn     func(t *T)
}

// Case constructs a Branch with default weight 1 for (*T).Choose.
func Case(name string, fn func(t *T)) Branch {
	return Branch{Name: name, Weight: 1, Fn: fn}
}

// WeightedCase constructs a Branch with an explicit positive relative weight for (*T).Choose.
// Panics if weight <= 0.
func WeightedCase(name string, weight int, fn func(t *T)) Branch {
	if weight <= 0 {
		panic(fmt.Sprintf("homun.WeightedCase: weight (%d) must be positive", weight))
	}
	return Branch{Name: name, Weight: weight, Fn: fn}
}

// Choose selects one branch from branches, records its name in the iteration's draw
// log under label, invokes the chosen branch's Fn, and returns the branch name.
//
// Branches are ordered by shrinking preference (branch 0 is smallest on the Choice-Tape).
// A branch with Weight == 0 defaults to weight 1.
// Panics if branches is empty, any branch has a nil Fn, or any branch has a negative Weight.
func (t *T) Choose(label string, branches ...Branch) string {
	if len(branches) == 0 {
		panic("homun: T.Choose requires at least one branch")
	}
	weights := make([]int, len(branches))
	allEqual := true
	firstWeight := 0
	for i, b := range branches {
		if b.Fn == nil {
			panic(fmt.Sprintf("homun: T.Choose branch %d (%q) has nil Fn", i, b.Name))
		}
		if b.Weight < 0 {
			panic(fmt.Sprintf("homun: T.Choose branch %d (%q) has negative weight %d", i, b.Name, b.Weight))
		}
		w := b.Weight
		if w == 0 {
			w = 1
		}
		weights[i] = w
		if i == 0 {
			firstWeight = w
		} else if w != firstWeight {
			allEqual = false
		}
	}

	spanID := t.src.inner.BeginSpan(tape.SpanLabel, label)
	var idx int
	if allEqual {
		idx = int(t.src.DrawUint64(uint64(len(branches) - 1)))
	} else {
		idx = t.src.DrawWeighted(weights)
	}
	t.src.inner.EndSpan(spanID)

	name := branches[idx].Name
	if name == "" {
		name = fmt.Sprintf("case_%d", idx)
	}
	t.mu.Lock()
	t.drawn = append(t.drawn, drawnEntry{label: label, val: name})
	t.mu.Unlock()

	branches[idx].Fn(t)
	return name
}

// Repeat runs body between minLen and maxLen times inside homun's unified shrinkable
// SpanElement sequence frame, passing the iteration's *Source so callers (such as
// stateful.Run) can draw step choices cleanly without cluttering top-level drawn logs.
func (t *T) Repeat(minLen, maxLen int, body func(s *Source, step int) bool) {
	t.src.Repeat(minLen, maxLen, func(step int) bool {
		return body(t.src, step)
	})
}

// Assume discards the current input if cond is false.
// If the iteration has already been marked failed, failure is preserved.
func (t *T) Assume(cond bool) {
	if !cond {
		if t.Failed() {
			panic(tape.FailNowSignal{})
		}
		panic(tape.DiscardSignal{Reason: "Assume(false)"})
	}
}

// Label records a named observation tag for distribution reporting.
func (t *T) Label(name string) {
	if name == "" {
		return
	}
	t.mu.Lock()
	if t.labels == nil {
		t.labels = make(map[string]int)
	}
	t.labels[name]++
	t.mu.Unlock()
}

// Classify records name as a distribution label when cond is true.
func (t *T) Classify(name string, cond bool) {
	if cond {
		t.Label(name)
	}
}

// CoverageGuided reports whether coverage-guided exploration is active for this iteration.
// Callers with expensive novelty hash computations (such as full model hashing) can guard
// them with `if t.CoverageGuided()` to incur zero overhead during plain Check, shrinking,
// replay, or fuzzing.
func (t *T) CoverageGuided() bool {
	return t.trackNovelty
}

// ObserveNovelty records a domain-specific 64-bit novelty fingerprint under kind
// (such as a stateful model state hash or action transition n-gram) for
// WithCoverageGuided() exploration. When coverage-guided exploration is not active,
// ObserveNovelty is a zero-allocation, lock-free no-op.
// Draws zero Choice-Tape values and never alters SchemaHash or Replay.
func (t *T) ObserveNovelty(kind string, hash uint64) {
	if !t.trackNovelty || kind == "" {
		return
	}
	t.mu.Lock()
	if len(t.novelty) < maxNoveltyObsPerRun {
		t.novelty = append(t.novelty, noveltyObs{kind: kind, hash: hash})
	}
	t.mu.Unlock()
}

// Cover asserts that cond holds in at least minPct percent (0..100) of passing
// Check/Run iterations. When targeted search (t.Target/t.TargetNamed) is active,
// Cover is evaluated strictly over the unbiased post-warmup ModeCheck sample
// (reported in Result.CoverChecks) so hill-climbing bias does not trigger false
// coverage failures. To avoid flaky failures on small sample sizes (e.g. HOMUN_CHECKS=10),
// Cover only fails when the 99.95% Wilson upper confidence bound for the observed hit rate
// falls strictly below minPct; smaller shortfalls are reported as warnings when stats are shown.
//
// Calling Cover multiple times with the same name within a single iteration counts as at most
// one hit for that iteration (taking the strictest minPct). Coverage thresholds are evaluated
// only after Check/Run exploration passes, not during single-tape Replay or Fuzz callbacks.
func (t *T) Cover(name string, minPct float64, cond bool) {
	if name == "" {
		panic("homun: T.Cover name must not be empty")
	}
	if math.IsNaN(minPct) || minPct < 0 || minPct > 100 {
		panic(fmt.Sprintf("homun: T.Cover minPct (%v) must be in [0, 100]", minPct))
	}
	t.mu.Lock()
	if t.covers == nil {
		t.covers = make(map[string]coverEntry)
	}
	cur := t.covers[name]
	cur.hasCover = true
	if minPct > cur.minPct {
		cur.minPct = minPct
	}
	if cond {
		cur.hit = true
	} else {
		cur.sawFalse = true
	}
	t.covers[name] = cur
	t.mu.Unlock()
}

// CoverOneOf asserts that each variant v in all is observed as got in at least minPct
// percent (0..100) of passing Check/Run iterations.
//
// Calling CoverOneOf unconditionally avoids vacuous branch-local Cover labels because
// every variant records both true and false observations on every iteration. Each variant
// is labeled using fmt.Sprintf("%s:%v", prefix, v), so %v formatting must uniquely
// distinguish all variants in all.
// Panics if prefix is empty, all is empty, or minPct is not in [0, 100].
func (t *T) CoverOneOf[V comparable](prefix string, minPct float64, got V, all ...V) {
	if prefix == "" {
		panic("homun: T.CoverOneOf prefix must not be empty")
	}
	if len(all) == 0 {
		panic("homun: T.CoverOneOf requires at least one variant")
	}
	if math.IsNaN(minPct) || minPct < 0 || minPct > 100 {
		panic(fmt.Sprintf("homun: T.CoverOneOf minPct (%v) must be in [0, 100]", minPct))
	}
	for _, v := range all {
		t.Cover(fmt.Sprintf("%s:%v", prefix, v), minPct, got == v)
	}
}

// CoverBool asserts that cond is true in at least minTruePct percent and false in at least
// minFalsePct percent (0..100) of passing Check/Run iterations.
//
// Panics if name is empty or either percentage is not in [0, 100].
func (t *T) CoverBool(name string, minTruePct, minFalsePct float64, cond bool) {
	if name == "" {
		panic("homun: T.CoverBool name must not be empty")
	}
	if math.IsNaN(minTruePct) || minTruePct < 0 || minTruePct > 100 {
		panic(fmt.Sprintf("homun: T.CoverBool minTruePct (%v) must be in [0, 100]", minTruePct))
	}
	if math.IsNaN(minFalsePct) || minFalsePct < 0 || minFalsePct > 100 {
		panic(fmt.Sprintf("homun: T.CoverBool minFalsePct (%v) must be in [0, 100]", minFalsePct))
	}
	t.Cover(name+":true", minTruePct, cond)
	t.Cover(name+":false", minFalsePct, !cond)
}

// Target records a finite score for the default target ("") to maximize during Check/Run
// exploration. To minimize a metric (e.g., distance to a threshold or free capacity), pass -metric.
//
// Repeated calls within a single iteration keep the maximum score observed (ideal for peak
// queue depth or peak latency across loops and stateful steps). Panics if score is NaN or Inf.
func (t *T) Target(score float64) {
	t.TargetNamed("", score)
}

// TargetNamed records a finite score under label to maximize during Check/Run exploration.
// Multiple labels are optimized via deterministic round-robin hill-climbing.
//
// Repeated calls for the same label within a single iteration keep the maximum score observed.
// Panics if score is NaN or Inf across all execution modes.
func (t *T) TargetNamed(label string, score float64) {
	if math.IsNaN(score) || math.IsInf(score, 0) {
		panic(fmt.Sprintf("homun: T.Target(%q) score must be finite (got %v)", label, score))
	}
	if score == 0 {
		score = 0 // normalize -0.0 to +0.0
	}
	t.mu.Lock()
	if t.targets == nil {
		t.targets = make(map[string]float64)
	}
	if prev, ok := t.targets[label]; !ok || score > prev {
		t.targets[label] = score
	}
	t.mu.Unlock()
}

// FailureID sets an explicit failure identifier used by SameFailure shrinking.
// Once a failure with an explicit ID has been recorded, later calls do not overwrite it.
func (t *T) FailureID(id string) {
	t.mu.Lock()
	if !t.failed || t.failureID == "" {
		t.failureID = id
	}
	t.mu.Unlock()
}

func (t *T) setFailureIDIfNotFailed(id string) {
	t.mu.Lock()
	if !t.failed && t.failureID == "" {
		t.failureID = id
	}
	t.mu.Unlock()
}

// Scope runs fn with name pushed onto the iteration's failure-scope stack.
// Any assertion failure or panic originating inside fn without an explicit
// FailureID automatically receives a FailureID equal to the colon-joined scope
// path (e.g., "outer:inner") so SameFailure shrinking isolates sub-invariants.
//
// Like Draw and Repeat, Scope must only be called on the main test goroutine.
// Panics if name is empty or fn is nil.
func (t *T) Scope(name string, fn func(t *T)) {
	if name == "" {
		panic("homun: T.Scope name must not be empty")
	}
	if fn == nil {
		panic("homun: T.Scope requires a non-nil function")
	}
	t.mu.Lock()
	t.scopeStack = append(t.scopeStack, name)
	t.mu.Unlock()

	defer func() {
		t.mu.Lock()
		scopeID := strings.Join(t.scopeStack, ":")
		if len(t.scopeStack) > 0 {
			t.scopeStack = t.scopeStack[:len(t.scopeStack)-1]
		}
		t.mu.Unlock()

		if r := recover(); r != nil {
			switch r.(type) {
			case tape.DiscardSignal, tape.SkipNowSignal, tape.OverrunSignal, tape.FailNowSignal:
				// Control-flow signals: FailNow already recorded via markFailed;
				// Discard/Skip/Overrun are not failures.
			default:
				t.setFailureIDIfNotFailed(scopeID)
			}
			panic(r)
		}
	}()

	fn(t)
}

func formatAssertionFailure(kind, name string, msgAndArgs ...any) string {
	var prefix string
	if kind == "Unreachable" {
		prefix = fmt.Sprintf("homun: Unreachable(%q) reached", name)
	} else {
		prefix = fmt.Sprintf("homun: %s(%q) failed", kind, name)
	}
	if len(msgAndArgs) == 0 {
		return prefix
	}
	var detail string
	if len(msgAndArgs) == 1 {
		detail = fmt.Sprint(msgAndArgs[0])
	} else if fmtStr, ok := msgAndArgs[0].(string); ok {
		detail = fmt.Sprintf(fmtStr, msgAndArgs[1:]...)
	} else {
		var sb strings.Builder
		for i, a := range msgAndArgs {
			if i > 0 {
				sb.WriteByte(' ')
			}
			sb.WriteString(fmt.Sprint(a))
		}
		detail = sb.String()
	}
	if detail == "" {
		return prefix
	}
	return prefix + ": " + detail
}

// Always asserts that cond holds whenever this point is reached and records that name was
// reached during the iteration (for Result.AlwaysCounts, HOMUN_STATS=1, and WithExpectReached).
// Panics if name is empty. Draws zero Choice-Tape values.
func (t *T) Always(name string, cond bool, msgAndArgs ...any) {
	if name == "" {
		panic("homun: T.Always name must not be empty")
	}
	t.mu.Lock()
	if t.alwaysReached == nil {
		t.alwaysReached = make(map[string]int)
	}
	t.alwaysReached[name]++
	t.mu.Unlock()
	if !cond {
		t.setFailureIDIfNotFailed("always:" + name)
		t.Fatalf("%s", formatAssertionFailure("Always", name, msgAndArgs...))
	}
}

// AlwaysOrUnreachable asserts that cond holds whenever this point is reached, explicitly
// documenting that reaching this branch is optional (unless listed in WithExpectReached).
// Records reach counts in AlwaysCounts for HOMUN_STATS=1 and WithExpectReached.
// Panics if name is empty. Draws zero Choice-Tape values.
func (t *T) AlwaysOrUnreachable(name string, cond bool, msgAndArgs ...any) {
	if name == "" {
		panic("homun: T.AlwaysOrUnreachable name must not be empty")
	}
	t.mu.Lock()
	if t.alwaysReached == nil {
		t.alwaysReached = make(map[string]int)
	}
	t.alwaysReached[name]++
	t.mu.Unlock()
	if !cond {
		t.setFailureIDIfNotFailed("always:" + name)
		t.Fatalf("%s", formatAssertionFailure("AlwaysOrUnreachable", name, msgAndArgs...))
	}
}

// Sometimes asserts that cond holds in at least one passing Check/Run iteration across the
// run. If Sometimes(name, ...) is observed during passing iterations but cond never evaluates
// to true, Check/Run fails after exploration completes.
//
// Sometimes is aggregated across all passing runs (including guided/targeted runs), rewards
// newly hit conditions in WithCoverageGuided(), and is not enforced during Replay or Fuzz.
// Panics if name is empty. Draws zero Choice-Tape values.
func (t *T) Sometimes(name string, cond bool) {
	if name == "" {
		panic("homun: T.Sometimes name must not be empty")
	}
	t.mu.Lock()
	if t.sometimes == nil {
		t.sometimes = make(map[string]bool)
	}
	t.sometimes[name] = t.sometimes[name] || cond
	if !cond {
		if t.sometimesSawFalse == nil {
			t.sometimesSawFalse = make(map[string]bool)
		}
		t.sometimesSawFalse[name] = true
	}
	t.mu.Unlock()
}

// Unreachable fails the current iteration immediately if reached.
// Panics if name is empty. Draws zero Choice-Tape values.
func (t *T) Unreachable(name string, msgAndArgs ...any) {
	if name == "" {
		panic("homun: T.Unreachable name must not be empty")
	}
	t.setFailureIDIfNotFailed("unreachable:" + name)
	t.Fatalf("%s", formatAssertionFailure("Unreachable", name, msgAndArgs...))
}

// AttachHTMLTimeline registers a lazy HTML timeline renderer for this iteration.
// When HOMUN_HTML_TIMELINE is set (e.g. HOMUN_HTML_TIMELINE=1 or HOMUN_HTML_TIMELINE=/tmp/out),
// homun invokes render ONCE on the final shrunk failure reported to *testing.T (never during shrinking).
func (t *T) AttachHTMLTimeline(render func(title string) string) {
	if render == nil {
		t.attachHTMLTimelineWithPriority(100, nil)
		return
	}
	t.attachHTMLTimelineWithPriority(100, func(title, _, _ string) string {
		return render(title)
	})
}

func (t *T) attachHTMLTimelineWithPriority(priority int, render func(title, replayToken, failure string) string) {
	t.mu.Lock()
	if render == nil {
		if priority >= t.htmlTimelinePriority {
			t.htmlTimeline = nil
			t.htmlTimelinePriority = 0
		}
	} else if t.htmlTimeline == nil || priority >= t.htmlTimelinePriority {
		t.htmlTimeline = render
		t.htmlTimelinePriority = priority
	}
	t.mu.Unlock()
}

func (t *T) attachTraceSection(key string, render TraceRenderer) {
	t.mu.Lock()
	t.traces.register(key, render)
	t.mu.Unlock()
}

// AttachTraceJSON registers a lazy JSON trace serializer (homun.trace.v1) for this iteration.
// When HOMUN_TRACE_JSON is set (e.g. HOMUN_TRACE_JSON=1, HOMUN_TRACE_JSON=/tmp/out, or
// HOMUN_TRACE_JSON=/tmp/trace.json), homun invokes render ONCE on the final shrunk failure
// reported to *testing.T (never during shrinking), passing the property title, encoded v1:
// replay token, and failure summary so tools such as `homun ui` can open it directly.
func (t *T) AttachTraceJSON(render func(title, replayToken, failure string) ([]byte, error)) {
	t.mu.Lock()
	t.traces.setOverride(render)
	t.mu.Unlock()
}

// Helper marks the calling function as a test helper so failure location attribution skips it.
func (t *T) Helper() {
	t.registerHelper()
}

// registerHelper uses runtime.CallersFrames (not runtime.FuncForPC) so compiler-inlined
// helper functions and inlined (*T).Helper calls are resolved to their true logical frame
// consistently across OS/arch and build flags.
func (t *T) registerHelper() {
	var pcs [8]uintptr
	n := runtime.Callers(1, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
		if fr.Function != "" &&
			!strings.HasSuffix(fr.Function, ".(*T).Helper") &&
			!strings.HasSuffix(fr.Function, ".(*T).registerHelper") &&
			!strings.HasSuffix(fr.Function, ".(*tbAdapter).Helper") {
			t.mu.Lock()
			if t.helpers == nil {
				t.helpers = make(map[string]struct{})
			}
			t.helpers[fr.Function] = struct{}{}
			t.mu.Unlock()
			return
		}
		if !more {
			break
		}
	}
}

// Name returns the property / outer test name.
func (t *T) Name() string {
	if t.propName != "" {
		return t.propName
	}
	if t.outer != nil {
		return t.outer.Name()
	}
	return "homun"
}

// Replaying reports whether the current iteration is shrinking or replaying a recorded tape
// rather than exploring fresh random inputs (useful for raising retry counts in concurrent tests).
func (t *T) Replaying() bool {
	m := t.src.inner.Mode()
	return m == tape.ModeShrink || m == tape.ModeReplay
}

// Log formats its arguments using default formatting and records the text in the iteration log.
func (t *T) Log(args ...any) {
	msg := fmt.Sprintln(args...)
	t.mu.Lock()
	t.logs = append(t.logs, msg)
	t.mu.Unlock()
}

// Logf formats its arguments according to format and records the text in the iteration log.
func (t *T) Logf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	t.mu.Lock()
	t.logs = append(t.logs, msg)
	t.mu.Unlock()
}

func (t *T) markFailed(msg string) {
	loc := t.captureUserLocation()
	t.mu.Lock()
	if msg != "" {
		t.failMsgs = append(t.failMsgs, msg)
	}
	if !t.failed {
		t.failed = true
		if t.failLoc == "" {
			t.failLoc = loc
		}
		if t.failureID == "" && len(t.scopeStack) > 0 {
			t.failureID = strings.Join(t.scopeStack, ":")
		}
	}
	t.mu.Unlock()
}

// Fail marks the iteration as failed while continuing execution.
func (t *T) Fail() {
	t.markFailed("")
}

// Failed reports whether the iteration has failed.
func (t *T) Failed() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failed
}

// FailNow marks the iteration as failed and stops its execution immediately.
func (t *T) FailNow() {
	t.markFailed("")
	panic(tape.FailNowSignal{})
}

// Error is equivalent to Log followed by Fail.
func (t *T) Error(args ...any) {
	msg := strings.TrimRight(fmt.Sprintln(args...), "\n")
	t.markFailed(msg)
}

// Errorf is equivalent to Logf followed by Fail.
func (t *T) Errorf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	t.markFailed(msg)
}

// Fatal is equivalent to Log followed by FailNow.
func (t *T) Fatal(args ...any) {
	msg := strings.TrimRight(fmt.Sprintln(args...), "\n")
	t.markFailed(msg)
	panic(tape.FailNowSignal{})
}

// Fatalf is equivalent to Logf followed by FailNow.
func (t *T) Fatalf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	t.markFailed(msg)
	panic(tape.FailNowSignal{})
}

func (t *T) skipNow() {
	t.mu.Lock()
	failed := t.failed
	if !failed {
		t.skipped = true
	}
	t.mu.Unlock()
	if failed {
		panic(tape.FailNowSignal{})
	}
	panic(tape.SkipNowSignal{})
}

// Skip discards the current iteration (same semantics as Assume(false)).
// If the iteration has already failed, the failure is preserved.
func (t *T) Skip(args ...any) {
	t.Log(args...)
	t.skipNow()
}

// Skipf discards the current iteration with a formatted log message.
// If the iteration has already failed, the failure is preserved.
func (t *T) Skipf(format string, args ...any) {
	t.Logf(format, args...)
	t.skipNow()
}

// SkipNow discards the current iteration immediately.
// If the iteration has already failed, the failure is preserved.
func (t *T) SkipNow() {
	t.skipNow()
}

// Skipped reports whether the iteration was skipped.
func (t *T) Skipped() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.skipped
}

// Cleanup registers a function to be called in LIFO order when the current iteration completes.
// Cleanups registered inside other cleanups are also executed in LIFO order.
func (t *T) Cleanup(fn func()) {
	if fn == nil {
		return
	}
	t.mu.Lock()
	t.cleanups = append(t.cleanups, fn)
	t.mu.Unlock()
}

// Context returns a context that is canceled just before Cleanup-registered functions
// run at the end of the current property iteration (or when homun.SyncTest finishes
// if called inside a SyncTest bubble).
func (t *T) Context() context.Context {
	return t.iterContext()
}

// Output returns an io.Writer that forwards written lines into this iteration's isolated test log.
func (t *T) Output() io.Writer {
	return &tbLogWriter{h: t}
}

// TempDir returns a temporary directory scoped to the current property iteration.
// The directory is automatically removed via t.Cleanup when the iteration finishes
// (including across shrinking and replay).
func (t *T) TempDir() string {
	dir, err := os.MkdirTemp("", "homun-*")
	if err != nil {
		t.Fatalf("homun: TempDir failed: %v", err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func outerBaseContext(tb testing.TB) (ctx context.Context) {
	if tb == nil {
		return context.Background()
	}
	defer func() {
		if recover() != nil || ctx == nil {
			ctx = context.Background()
		}
	}()
	return tb.Context()
}

func (t *T) iterContext() context.Context {
	t.mu.Lock()
	if t.ctx != nil {
		ctx := t.ctx
		t.mu.Unlock()
		return ctx
	}
	base := t.baseCtx
	outer := t.outer
	t.mu.Unlock()

	if base == nil {
		base = outerBaseContext(outer)
	}

	t.mu.Lock()
	defer t.mu.Unlock()
	if t.ctx == nil {
		parent := t.baseCtx
		if parent == nil {
			parent = base
		}
		t.ctx, t.cancelCtx = context.WithCancel(parent)
		if t.cleanupsStarted {
			t.cancelCtx()
		}
	}
	return t.ctx
}

type cleanupOutcome struct {
	panicked   bool
	panicVal   any
	panicType  string
	panicLoc   string
	panicStack string
	errors     []any
}

// runCleanups cancels the iteration context and executes all registered cleanups in LIFO order,
// including cleanups registered dynamically while cleanups are running.
func (t *T) runCleanups() cleanupOutcome {
	t.mu.Lock()
	t.cleanupsStarted = true
	cancel := t.cancelCtx
	t.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return t.runCleanupsSince(0)
}

func (t *T) runCleanupsSince(base int) cleanupOutcome {
	var out cleanupOutcome
	var drain func()
	drain = func() {
		for {
			t.mu.Lock()
			n := len(t.cleanups)
			if n <= base {
				t.mu.Unlock()
				return
			}
			fn := t.cleanups[n-1]
			t.cleanups = t.cleanups[:n-1]
			t.mu.Unlock()

			finished := false
			func() {
				defer func() {
					if r := recover(); r != nil {
						finished = true
						switch r.(type) {
						case tape.FailNowSignal:
							// Failure already recorded on t via FailNow/Fatal*.
						case tape.SkipNowSignal, tape.DiscardSignal:
							// Skip/Assume inside cleanup stops only this cleanup.
						default:
							out.errors = append(out.errors, r)
							if !out.panicked {
								out.panicked = true
								out.panicVal = r
								out.panicType = fmt.Sprintf("%T", r)
								out.panicLoc = t.captureUserLocation()
								out.panicStack = tape.TrimPanicStack(string(debug.Stack()))
							}
						}
						return
					}
					if !finished {
						// Cleanup exited via runtime.Goexit(): drain remaining LIFO cleanups
						// before unwinding so earlier cleanups still release resources.
						drain()
					}
				}()
				fn()
				finished = true
			}()
		}
	}
	drain()
	return out
}

func (t *T) appendBubbleCleanupErrs(errs []any) {
	if len(errs) == 0 {
		return
	}
	t.mu.Lock()
	t.bubbleCleanupErrs = append(t.bubbleCleanupErrs, errs...)
	t.mu.Unlock()
}

func (t *T) takeBubbleCleanupErrs() []any {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.bubbleCleanupErrs) == 0 {
		return nil
	}
	errs := t.bubbleCleanupErrs
	t.bubbleCleanupErrs = nil
	return errs
}

func (t *T) recordStatefulMeta(meta tape.StatefulRunMeta) {
	if len(meta.Actions) == 0 {
		return
	}
	t.mu.Lock()
	if len(t.statefulMetas) < 8 {
		t.statefulMetas = append(t.statefulMetas, meta)
	}
	t.mu.Unlock()
}

func (t *T) recordReplayStep(step tape.ReplayStep) {
	if !t.recordReplayTrace {
		return
	}
	t.mu.Lock()
	if len(t.replaySteps) < 1024 {
		t.replaySteps = append(t.replaySteps, step)
	}
	t.mu.Unlock()
}

type tSnapshot struct {
	drawn         []drawnEntry
	novelty       []noveltyObs
	statefulMetas []tape.StatefulRunMeta
	replaySteps   []tape.ReplayStep
	logs          []string
	failMsgs      []string
	failed        bool
	skipped       bool
	failID        string
	failLoc       string
	htmlTimeline  func(title, replayToken, failure string) string
	traceJSON     func(title, replayToken, failure string) ([]byte, error)
}

func (t *T) status() (failed, skipped bool, failID, failLoc string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.failed, t.skipped, t.failureID, t.failLoc
}

func (t *T) takeSnapshot() tSnapshot {
	t.mu.Lock()
	defer t.mu.Unlock()
	snap := tSnapshot{
		drawn:         t.drawn,
		novelty:       t.novelty,
		statefulMetas: t.statefulMetas,
		replaySteps:   t.replaySteps,
		logs:          t.logs,
		failMsgs:      t.failMsgs,
		failed:        t.failed,
		skipped:       t.skipped,
		failID:        t.failureID,
		failLoc:       t.failLoc,
		htmlTimeline:  t.htmlTimeline,
		traceJSON:     t.traces.snapshot(),
	}
	t.drawn = nil
	t.novelty = nil
	t.statefulMetas = nil
	t.replaySteps = nil
	t.logs = nil
	t.failMsgs = nil
	return snap
}

func (t *T) snapshotStats() (labels map[string]int, covers map[string]coverEntry, targets map[string]float64, always map[string]int, sometimes map[string]bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.labels) > 0 {
		labels = t.labels
		t.labels = nil
	}
	if len(t.covers) > 0 || len(t.sometimesSawFalse) > 0 {
		if len(t.sometimesSawFalse) == 0 {
			covers = t.covers
			t.covers = nil
		} else {
			covers = t.covers
			if covers == nil {
				covers = make(map[string]coverEntry, len(t.sometimesSawFalse))
			}
			for k := range t.sometimesSawFalse {
				cur := covers[k]
				cur.sometimesSawFalse = true
				covers[k] = cur
			}
			t.covers = nil
			t.sometimesSawFalse = nil
		}
	}
	if len(t.targets) > 0 {
		targets = t.targets
		t.targets = nil
	}
	if len(t.alwaysReached) > 0 {
		always = t.alwaysReached
		t.alwaysReached = nil
	}
	if len(t.sometimes) > 0 {
		sometimes = t.sometimes
		t.sometimes = nil
	}
	return labels, covers, targets, always, sometimes
}

// captureUserLocation finds the first non-homun, non-helper logical stack frame file:line.
func (t *T) captureUserLocation() string {
	var helpers map[string]struct{}
	t.mu.Lock()
	if len(t.helpers) > 0 {
		helpers = maps.Clone(t.helpers)
	}
	t.mu.Unlock()
	return captureStackUserLocation(helpers)
}

func captureStackUserLocation(helpers map[string]struct{}) string {
	var pcs [32]uintptr
	n := runtime.Callers(1, pcs[:])
	frames := runtime.CallersFrames(pcs[:n])
	for {
		fr, more := frames.Next()
		if !isIgnoredFrame(fr.Function, helpers) {
			return fmt.Sprintf("%s:%d", filepath.Base(fr.File), fr.Line)
		}
		if !more {
			break
		}
	}
	return ""
}

func isIgnoredFrame(fn string, helpers map[string]struct{}) bool {
	if fn == "" {
		return true
	}
	if _, isHelper := helpers[fn]; isHelper {
		return true
	}
	if strings.HasPrefix(fn, "runtime.") || strings.HasPrefix(fn, "testing.") {
		return true
	}
	for _, pkg := range []string{
		"github.com/ironpark/homun.",
		"github.com/ironpark/homun/gen.",
		"github.com/ironpark/homun/oracle.",
		"github.com/ironpark/homun/stateful.",
		"github.com/ironpark/homun/sim.",
		"github.com/ironpark/homun/sched.",
	} {
		if after, ok := strings.CutPrefix(fn, pkg); ok {
			rest := after
			if !strings.HasPrefix(rest, "Test") && !strings.HasPrefix(rest, "Fuzz") && !strings.HasPrefix(rest, "Example") {
				return true
			}
		}
	}
	if strings.HasPrefix(fn, "github.com/ironpark/homun/internal/") || strings.HasPrefix(fn, "github.com/ironpark/homun/inject/") {
		return true
	}
	return false
}

// TB returns an opt-in testing.TB adapter for legacy helpers with signature `func(testing.TB)`.
//
// Isolation guarantees:
//   - Error*, Fatal*, Fail*, Log*, Skip*, Cleanup, Helper, Name route to this *homun.T.
//   - Context() returns a per-iteration context canceled before cleanups run.
//   - TempDir() creates a per-iteration temporary directory removed in iteration Cleanup.
//   - Setenv, Chdir, and ArtifactDir panic with a clear message because they mutate process-wide
//     or outer-test state across repeated iterations.
func (t *T) TB() testing.TB {
	return &tbAdapter{TB: t.outer, h: t}
}

type tbAdapter struct {
	testing.TB // embedded solely to satisfy testing.TB's unexported private() method
	h          *T
}

func (a *tbAdapter) Cleanup(fn func())               { a.h.Cleanup(fn) }
func (a *tbAdapter) Error(args ...any)               { a.h.Error(args...) }
func (a *tbAdapter) Errorf(format string, a2 ...any) { a.h.Errorf(format, a2...) }
func (a *tbAdapter) Fail()                           { a.h.Fail() }
func (a *tbAdapter) FailNow()                        { a.h.FailNow() }
func (a *tbAdapter) Failed() bool                    { return a.h.Failed() }
func (a *tbAdapter) Fatal(args ...any)               { a.h.Fatal(args...) }
func (a *tbAdapter) Fatalf(format string, a2 ...any) { a.h.Fatalf(format, a2...) }
func (a *tbAdapter) Helper()                         { a.h.registerHelper() }
func (a *tbAdapter) Log(args ...any)                 { a.h.Log(args...) }
func (a *tbAdapter) Logf(format string, a2 ...any)   { a.h.Logf(format, a2...) }
func (a *tbAdapter) Name() string                    { return a.h.Name() }
func (a *tbAdapter) Skip(args ...any)                { a.h.Skip(args...) }
func (a *tbAdapter) SkipNow()                        { a.h.SkipNow() }
func (a *tbAdapter) Skipf(format string, a2 ...any)  { a.h.Skipf(format, a2...) }
func (a *tbAdapter) Skipped() bool                   { return a.h.Skipped() }
func (a *tbAdapter) Context() context.Context        { return a.h.iterContext() }

func (a *tbAdapter) Output() io.Writer {
	return &tbLogWriter{h: a.h}
}

func (a *tbAdapter) TempDir() string {
	return a.h.TempDir()
}

func (a *tbAdapter) Attr(key, value string) {
	a.h.Logf("attr %s=%s", key, value)
}

func (a *tbAdapter) Setenv(_, _ string) {
	panic("homun: testing.TB.Setenv cannot be called inside repeated property iterations (mutates process environment)")
}

func (a *tbAdapter) Chdir(_ string) {
	panic("homun: testing.TB.Chdir cannot be called inside repeated property iterations (mutates process working directory)")
}

func (a *tbAdapter) ArtifactDir() string {
	panic("homun: testing.TB.ArtifactDir cannot be called inside repeated property iterations (outer test artifact dir is not isolated)")
}

type tbLogWriter struct {
	h *T
}

func (w *tbLogWriter) Write(p []byte) (int, error) {
	s := string(bytes.TrimRight(p, "\n"))
	if s != "" {
		w.h.Log(s)
	}
	return len(p), nil
}
