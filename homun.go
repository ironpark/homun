// Package homun provides a Go 1.27+ property-based, differential, stateful,
// concurrent linearizability, and deterministic simulation testing framework
// with zero-reflection generation and shrinking.
//
// Core design:
//   - Unified Choice-Tape engine driving random exploration (Check), differential testing
//     (CheckDiff), targeted hill-climbing (t.Target), native Go fuzzing (Fuzz), virtual-time
//     bubbles (SyncTest), strict Replay, and two-stage shortlex shrinking.
//   - Go 1.27 generic methods on concrete Gen[T] (Map, FlatMap, Filter) and *homun.T (Draw).
//   - Zero external runtime dependencies (100% Go standard library).
package homun

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun/internal/collections"
	"github.com/ironpark/homun/internal/tape"
)

// CodegenV1 is referenced by generated files (var _ = homun.CodegenV1)
// to guard against runtime/codegen version skew at compile time.
const CodegenV1 = 1

// per-testing.T Check invocation counter so multiple Check calls inside a single test
// function receive distinct property IDs ("TestFoo", "TestFoo#2", ...) for cache & replay.
var (
	checkCallCounts      sync.Map // map[*testing.T]*atomic.Int64 (ordinal Check calls without WithPropID)
	protectedCorpusFiles sync.Map // map[string]bool (absPath -> true if any Check saw Fail or Pass+schemaOK)
	explicitPropIDSite   sync.Map // map[string]string (explicit propID -> first caller file:line)
	duplicatePropIDs     sync.Map // map[string]bool (explicit propID reused from distinct call sites)
)

func nextPropID(t *testing.T) (propID string, counter *atomic.Int64) {
	t.Helper()
	val, loaded := checkCallCounts.LoadOrStore(t, &atomic.Int64{})
	if !loaded {
		t.Cleanup(func() { checkCallCounts.Delete(t) })
	}
	cnt := val.(*atomic.Int64)
	n := cnt.Add(1)
	if n == 1 {
		return t.Name(), cnt
	}
	propID = fmt.Sprintf("%s#%d", t.Name(), n)
	if n == 2 {
		t.Logf("homun: note: %s calls Check multiple times without explicit WithPropID(...); using ordinal ID %q (add homun.WithPropID for stable replay/corpus identity across reorders)", t.Name(), propID)
	}
	return propID, cnt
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
			!strings.HasPrefix(fr.Function, "github.com/ironpark/homun/sim.") &&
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

const checkGoldenRatioFrac = 0.6180339887498949

// checkStats tracks label distributions, coverage requirements/hits (split across
// warmup and unbiased post-warmup samples when guided exploration is active), and
// passive target observations for a single executeCheck invocation.
type checkStats struct {
	labelHits              map[string]int
	coverReqs              map[string]float64
	coverHits              map[string]int
	coverFalseHits         map[string]int
	unbiasedCoverReqs      map[string]float64
	unbiasedCoverHits      map[string]int
	unbiasedCoverFalseHits map[string]int
	alwaysCounts           map[string]int
	sometimesCounts        map[string]int
	sometimesFalseHits     map[string]int
	passiveTargetBest      map[string]float64
	statefulMachines       []statefulMachineStats
	preTargetingPassed     int
	unbiasedPostWarmup     int
}

type statefulMachineStats struct {
	actions        []string
	execCounts     []int
	transitions    map[uint64]int
	hasTransitions bool
}

func (s *checkStats) recordStatefulMetas(metas []tape.StatefulRunMeta) {
	if len(metas) == 0 {
		return
	}
	const maxStatefulSchemas = 8
	for _, meta := range metas {
		if len(meta.Actions) == 0 {
			continue
		}
		idx := -1
		for i := range s.statefulMachines {
			if slices.Equal(s.statefulMachines[i].actions, meta.Actions) {
				idx = i
				break
			}
		}
		if idx < 0 {
			if len(s.statefulMachines) >= maxStatefulSchemas {
				continue
			}
			idx = len(s.statefulMachines)
			s.statefulMachines = append(s.statefulMachines, statefulMachineStats{
				actions:    slices.Clone(meta.Actions),
				execCounts: make([]int, len(meta.Actions)),
			})
		}
		m := &s.statefulMachines[idx]
		for i := 0; i < len(meta.Executed) && i < len(m.execCounts); i++ {
			if meta.Executed[i] {
				m.execCounts[i]++
			}
		}
		if meta.HasTransitions {
			m.hasTransitions = true
			if len(meta.Transitions) > 0 {
				if m.transitions == nil {
					m.transitions = make(map[uint64]int)
				}
				for _, tr := range meta.Transitions {
					m.transitions[tr]++
				}
			}
		}
	}
}

func cloneIntMap(m map[string]int) map[string]int {
	if len(m) == 0 {
		return nil
	}
	return maps.Clone(m)
}

func (s *checkStats) recordAlways(always map[string]int) {
	if len(always) == 0 {
		return
	}
	if s.alwaysCounts == nil {
		s.alwaysCounts = make(map[string]int)
	}
	for k, cnt := range always {
		if cnt > 0 {
			s.alwaysCounts[k]++
		}
	}
}

func (s *checkStats) recordSometimes(sometimes map[string]bool, covers map[string]coverEntry) {
	if len(sometimes) == 0 {
		return
	}
	if s.sometimesCounts == nil {
		s.sometimesCounts = make(map[string]int)
	}
	for k, hit := range sometimes {
		if _, exists := s.sometimesCounts[k]; !exists {
			s.sometimesCounts[k] = 0
		}
		if hit {
			s.sometimesCounts[k]++
		}
		if !hit || covers[k].sometimesSawFalse {
			if s.sometimesFalseHits == nil {
				s.sometimesFalseHits = make(map[string]int)
			}
			s.sometimesFalseHits[k]++
		}
	}
}

func (s *checkStats) recordLabels(labels map[string]int) {
	if len(labels) == 0 {
		return
	}
	if s.labelHits == nil {
		s.labelHits = make(map[string]int)
	}
	for k, cnt := range labels {
		if cnt > 0 {
			s.labelHits[k]++
		}
	}
}

func (s *checkStats) recordCovers(covers map[string]coverEntry, unbiased bool) {
	if len(covers) == 0 {
		return
	}
	reqs, hits, falseHits := &s.coverReqs, &s.coverHits, &s.coverFalseHits
	if unbiased {
		reqs, hits, falseHits = &s.unbiasedCoverReqs, &s.unbiasedCoverHits, &s.unbiasedCoverFalseHits
	}
	for k, ce := range covers {
		if !ce.hasCover {
			continue
		}
		if *reqs == nil {
			*reqs = make(map[string]float64)
			*hits = make(map[string]int)
			*falseHits = make(map[string]int)
		}
		if prev, ok := (*reqs)[k]; !ok || ce.minPct > prev {
			(*reqs)[k] = ce.minPct
		}
		if ce.hit {
			(*hits)[k]++
		}
		if ce.sawFalse {
			(*falseHits)[k]++
		}
	}
}

func (s *checkStats) recordPassiveTargets(targets map[string]float64) {
	if s.passiveTargetBest == nil {
		s.passiveTargetBest = make(map[string]float64)
	}
	for k, sc := range targets {
		if prev, exists := s.passiveTargetBest[k]; !exists || sc > prev {
			s.passiveTargetBest[k] = sc
		}
	}
}

func (s *checkStats) hasCover() bool {
	return len(s.coverReqs) > 0 || len(s.unbiasedCoverReqs) > 0
}

func (s *checkStats) effectiveCoverStats(passed int, te *targetEngine, ce *coverageEngine) (reqs map[string]float64, hits map[string]int, falseHits map[string]int, denom int, isUnbiased bool) {
	guidedActive := (te != nil && te.targetedRuns > 0) || (ce != nil && ce.guidedRuns > 0)
	if guidedActive {
		if s.unbiasedPostWarmup > 0 {
			if len(s.coverReqs) == 0 {
				return s.unbiasedCoverReqs, s.unbiasedCoverHits, s.unbiasedCoverFalseHits, s.unbiasedPostWarmup, true
			}
			// Merge warmup ModeCheck Cover requirements so conditional Cover seen during
			// warmup is never silently dropped if that branch is missed post-warmup.
			merged := make(map[string]float64, len(s.coverReqs)+len(s.unbiasedCoverReqs))
			maps.Copy(merged, s.coverReqs)
			for k, v := range s.unbiasedCoverReqs {
				if prev, ok := merged[k]; !ok || v > prev {
					merged[k] = v
				}
			}
			return merged, s.unbiasedCoverHits, s.unbiasedCoverFalseHits, s.unbiasedPostWarmup, true
		}
		// Defense-in-depth: never silently drop Cover requirements if no post-warmup
		// unbiased run occurred (e.g., early failure or late activation).
		return s.coverReqs, s.coverHits, s.coverFalseHits, s.preTargetingPassed, false
	}
	return s.coverReqs, s.coverHits, s.coverFalseHits, passed, false
}

func (s *checkStats) detectVacuousObservations(passed int, te *targetEngine, ce *coverageEngine, expectReached []string) []string {
	var warnings []string

	cReqs, cHits, cFalse, cDenom, _ := s.effectiveCoverStats(passed, te, ce)
	if cDenom >= 2 && len(cReqs) > 0 {
		for name := range cReqs {
			hits := cHits[name]
			if hits > 0 && hits < cDenom && cFalse[name] == 0 {
				warnings = append(warnings, fmt.Sprintf(
					"cover %q was only observed with cond=true on %d/%d passing runs (0 false observations); avoid dynamic labels or branch-local t.Cover — use t.CoverOneOf or call t.Cover unconditionally",
					name, hits, cDenom,
				))
			}
		}
	}

	if passed >= 2 && len(s.sometimesCounts) > 0 {
		expected := make(map[string]struct{}, len(expectReached))
		for _, name := range expectReached {
			expected[name] = struct{}{}
		}
		for name, hits := range s.sometimesCounts {
			if _, ok := expected[name]; ok {
				continue
			}
			if hits > 0 && hits < passed && s.sometimesFalseHits[name] == 0 {
				warnings = append(warnings, fmt.Sprintf(
					"sometimes %q was only observed with cond=true on %d/%d passing runs (0 false observations); call t.Sometimes unconditionally or register %q in WithExpectReached",
					name, hits, passed, name,
				))
			}
		}
	}

	slices.Sort(warnings)
	return warnings
}

func (s *checkStats) snapshotTargetBest(te *targetEngine) map[string]float64 {
	if te != nil {
		return te.bestSnapshot()
	}
	if len(s.passiveTargetBest) == 0 {
		return nil
	}
	out := make(map[string]float64, len(s.passiveTargetBest))
	maps.Copy(out, s.passiveTargetBest)
	return out
}

func (s *checkStats) buildStatsReport(enabled bool, passed int, te *targetEngine, ce *coverageEngine, expectReached []string) string {
	if !enabled {
		return ""
	}
	var parts []string
	cReqs, cHits, _, cDenom, guidedActive := s.effectiveCoverStats(passed, te, ce)
	targetActive := te != nil && te.targetedRuns > 0
	modeLabel := "guided"
	preLabel := "pre-guided"
	if targetActive {
		modeLabel = "targeted"
		preLabel = "pre-targeting"
	}
	if guidedActive {
		if len(cReqs) > 0 {
			rep, _ := formatDistributionReport("homun: coverage (unbiased post-warmup random sample)", cDenom, nil, cReqs, cHits)
			parts = append(parts, rep)
		}
		if len(s.labelHits) > 0 {
			rep, _ := formatDistributionReport(fmt.Sprintf("homun: label distribution (all passing checks, %s)", modeLabel), passed, s.labelHits, nil, nil)
			parts = append(parts, rep)
		}
	} else {
		if cDenom != passed {
			if len(cReqs) > 0 {
				rep, _ := formatDistributionReport(fmt.Sprintf("homun: coverage (%s sample)", preLabel), cDenom, nil, cReqs, cHits)
				parts = append(parts, rep)
			}
			if len(s.labelHits) > 0 {
				rep, _ := formatDistributionReport("homun: label distribution", passed, s.labelHits, nil, nil)
				parts = append(parts, rep)
			}
		} else if len(s.labelHits) > 0 || len(cReqs) > 0 {
			rep, _ := formatDistributionReport("homun: label distribution", passed, s.labelHits, cReqs, cHits)
			parts = append(parts, rep)
		}
	}
	if ar, _ := formatAssertionsReport("homun: property assertions", passed, s.alwaysCounts, s.sometimesCounts, expectReached); ar != "" {
		parts = append(parts, ar)
	}
	best := s.passiveTargetBest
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
	if cs := ce.formatSummary(); cs != "" {
		parts = append(parts, cs)
	}
	if sd := formatStatefulDiagnostics(passed, s.statefulMachines); sd != "" {
		parts = append(parts, sd)
	}
	if warnings := s.detectVacuousObservations(passed, te, ce, expectReached); len(warnings) > 0 {
		parts = append(parts, formatVacuousWarningsReport("homun: vacuous coverage/sometimes diagnostics", warnings))
	}
	return strings.Join(parts, "\n")
}

func (s *checkStats) evaluateCoverThresholds(passed int, te *targetEngine, ce *coverageEngine) (coverReport string, failed bool) {
	cReqs, cHits, _, cDenom, targetedActive := s.effectiveCoverStats(passed, te, ce)
	if len(cReqs) == 0 {
		return "", false
	}
	var rep string
	if targetedActive {
		rep, failed = formatDistributionReport("homun: coverage thresholds not met (unbiased post-warmup random sample)", cDenom, nil, cReqs, cHits)
	} else if cDenom != passed {
		preLabel := "pre-guided"
		if te != nil && te.targetedRuns > 0 {
			preLabel = "pre-targeting"
		}
		rep, failed = formatDistributionReport(fmt.Sprintf("homun: coverage thresholds not met (%s sample)", preLabel), cDenom, nil, cReqs, cHits)
	} else {
		rep, failed = formatDistributionReport("homun: coverage thresholds not met", passed, s.labelHits, cReqs, cHits)
	}
	if !failed {
		return "", false
	}
	return rep, true
}

func (s *checkStats) evaluateAssertions(passed int, expectReached []string) (assertReport string, failed bool) {
	rep, failed := formatAssertionsReport("homun: property assertions not met", passed, s.alwaysCounts, s.sometimesCounts, expectReached)
	if !failed {
		return "", false
	}
	return rep, true
}

type checkRunner struct {
	outer             testing.TB
	propID            string
	testName          string
	cfg               config
	prop              func(*T)
	workerPropFactory func() (func(*T), func())
	shrinkPool        *shrinkWorkerPool
	shrinkPoolTried   bool
	limits            tape.Limits
	rng               *rand.Rand
	multiFail         bool

	stats          checkStats
	te             *targetEngine
	ce             *coverageEngine
	passed         int
	discards       int
	consecDiscards int
	failedAttempts int
	seenOrigSigs   map[string]bool
	reportedSigs   map[string]bool
	collected      []collectedFailure
}

func newCheckRunner(outer testing.TB, propID, testName string, cfg config, prop func(*T)) *checkRunner {
	if !cfg.hasSeed {
		cfg.seed = rand.Uint64()
	}
	if cfg.maxDiscards <= 0 {
		cfg.maxDiscards = max(cfg.checks*10, 1000)
	}
	r := &checkRunner{
		outer:     outer,
		propID:    propID,
		testName:  testName,
		cfg:       cfg,
		prop:      prop,
		limits:    tape.Limits{MaxDraws: cfg.maxDraws},
		rng:       rand.New(rand.NewPCG(cfg.seed, cfg.seed^0x9e3779b97f4a7c15)),
		multiFail: cfg.maxFailures > 1,
	}
	if cfg.coverageGuided {
		r.ce = newCoverageEngine(cfg.seed, cfg.checks, cfg.maxDraws)
		r.ce.trackSpans = cfg.frontierDir != "" && cfg.pruneMode == pruneOff
	}
	if r.multiFail {
		r.seenOrigSigs = make(map[string]bool, cfg.maxFailures)
		r.reportedSigs = make(map[string]bool, cfg.maxFailures)
	}
	return r
}

func (r *checkRunner) goexitCheckHint() string {
	if r.testName == "" {
		return ""
	}
	return fmt.Sprintf("\n  seed: HOMUN_NO_CACHE=1 HOMUN_SEED=%d go test -run=%s", r.cfg.seed, formatGoTestRunPattern(r.testName))
}

func (r *checkRunner) baseExec() checkExecution {
	_, cHits, _, cDenom, _ := r.stats.effectiveCoverStats(r.passed, r.te, r.ce)
	exec := checkExecution{
		seed:            r.cfg.seed,
		checks:          r.passed,
		discards:        r.discards,
		labelCounts:     cloneIntMap(r.stats.labelHits),
		coverCounts:     cloneIntMap(cHits),
		coverChecks:     cDenom,
		alwaysCounts:    cloneIntMap(r.stats.alwaysCounts),
		sometimesCounts: cloneIntMap(r.stats.sometimesCounts),
		targetBest:      r.stats.snapshotTargetBest(r.te),
		statsReport:     r.stats.buildStatsReport(r.cfg.stats, r.passed, r.te, r.ce, r.cfg.expectReached),
	}
	if r.ce != nil {
		exec.covHits = r.ce.discoveredCov
		exec.covBuckets = r.ce.discoveredBkts
		exec.covEdges = r.ce.discoveredEdges
		exec.noveltyHits = r.ce.discoveredNovelty
		exec.cmpProgress = r.ce.discoveredCmp
		exec.corpusSize = len(r.ce.corpus)
	}
	return exec
}

func (r *checkRunner) getShrinkPool(orig runOutcome) *shrinkWorkerPool {
	if r.cfg.workers <= 1 || orig.sig.ID == syncTestDeadlockFailureID || orig.synctestDeadlocked {
		return nil
	}
	if r.shrinkPool != nil && r.shrinkPool.aborted.Load() {
		r.shrinkPool.close()
		r.shrinkPool = nil
		r.shrinkPoolTried = false
	}
	if !r.shrinkPoolTried {
		r.shrinkPoolTried = true
		if pool, ok := startShrinkWorkerPool(r.cfg.workers, r.outer, r.propID, r.limits, r.prop, r.workerPropFactory); ok {
			r.shrinkPool = pool
		}
	}
	return r.shrinkPool
}

func (r *checkRunner) closeShrinkPool() {
	if r.shrinkPool != nil {
		r.shrinkPool.close()
		r.shrinkPool = nil
	}
}

func (r *checkRunner) shrinkAndReportSingle(orig runOutcome) checkExecution {
	sRes := shrinkFailure(r.outer, r.propID, r.testName, r.cfg.seed, r.cfg, orig, r.prop, r.workerPropFactory, r.getShrinkPool(orig))
	exec := r.baseExec()
	exec.origOut = orig
	exec.shrinkRes = sRes
	exec.failures = []collectedFailure{{origOut: orig, shrinkRes: sRes}}
	return exec
}

func (r *checkRunner) shrinkAndCollect(orig runOutcome) {
	sRes := shrinkFailure(r.outer, r.propID, r.testName, r.cfg.seed, r.cfg, orig, r.prop, r.workerPropFactory, r.getShrinkPool(orig))
	bestKey := sRes.BestSig.String()
	if r.reportedSigs[bestKey] {
		return
	}
	r.reportedSigs[bestKey] = true
	r.collected = append(r.collected, collectedFailure{origOut: orig, shrinkRes: sRes})
}

func (r *checkRunner) reportCollected() checkExecution {
	exec := r.baseExec()
	exec.origOut = r.collected[0].origOut
	exec.shrinkRes = r.collected[0].shrinkRes
	exec.failures = r.collected
	return exec
}

type parallelCommitState struct {
	failOut          *runOutcome
	pendingOrigFails []runOutcome
	otherOut         *runOutcome
	gaveUp           bool
	handoffTarget    bool
	doneCommit       bool
	stopDispatch     bool
}

func (r *checkRunner) runParallelAttempt(attemptIdx int, prop func(*T)) runOutcome {
	var attemptSize float64
	if attemptIdx < r.cfg.checks {
		attemptSize = float64(attemptIdx) / float64(r.cfg.checks-1)
	} else {
		attemptSize = math.Mod(float64(attemptIdx-r.cfg.checks+1)*checkGoldenRatioFrac, 1.0)
	}
	wRNG := rand.New(rand.NewPCG(
		r.cfg.seed^0x9e3779b97f4a7c15,
		uint64(attemptIdx+1)*0xbf58476d1ce4e5b9,
	))
	src := tape.NewCheckSource(wRNG, attemptSize, r.limits)
	if r.cfg.swarm {
		src.EnableSwarm(r.cfg.seed ^ (uint64(attemptIdx+1) * 0x9e3779b97f4a7c15))
	}
	return runSingle(r.outer, r.propID, src, prop, r.goexitCheckHint)
}

func (r *checkRunner) commitParallelOutcome(out runOutcome, st *parallelCommitState) {
	switch out.outcome {
	case tape.OutcomePass:
		r.passed++
		r.consecDiscards = 0
		r.stats.preTargetingPassed++
		r.stats.recordLabels(out.payload.labels)
		r.stats.recordCovers(out.payload.covers, false)
		r.stats.recordAlways(out.payload.always)
		r.stats.recordSometimes(out.payload.sometimes, out.payload.covers)
		r.stats.recordStatefulMetas(out.payload.statefulMetas)
		if len(out.payload.targets) > 0 {
			if r.cfg.noTarget {
				r.stats.recordPassiveTargets(out.payload.targets)
			} else {
				r.te = newTargetEngine(r.cfg.seed, r.cfg.checks, r.cfg.maxDraws)
				r.te.observeRandom(out)
				st.handoffTarget = true
				st.doneCommit = true
				st.stopDispatch = true
			}
		}
		if r.passed+r.failedAttempts >= r.cfg.checks {
			st.doneCommit = true
			st.stopDispatch = true
		}
	case tape.OutcomeDiscard:
		r.discards++
		r.consecDiscards++
		if r.discards > r.cfg.maxDiscards {
			st.gaveUp = true
			st.doneCommit = true
			st.stopDispatch = true
		}
	case tape.OutcomeFail:
		if r.multiFail {
			r.failedAttempts++
			r.consecDiscards = 0
			sigKey := out.sig.String()
			if !r.seenOrigSigs[sigKey] {
				r.seenOrigSigs[sigKey] = true
				st.pendingOrigFails = append(st.pendingOrigFails, out)
			}
			if len(st.pendingOrigFails) >= r.cfg.maxFailures || r.passed+r.failedAttempts >= r.cfg.checks {
				st.doneCommit = true
				st.stopDispatch = true
			}
		} else {
			o := out
			st.failOut = &o
			st.doneCommit = true
			st.stopDispatch = true
		}
	default:
		o := out
		st.otherOut = &o
		st.doneCommit = true
		st.stopDispatch = true
	}
}

func makeWorkerLifecyclePanicOutcome(phase string, panicVal any, stack string) runOutcome {
	return runOutcome{
		outcome: tape.OutcomeFail,
		sig: tape.FailureSig{
			ID:        "fixture:" + phase,
			Kind:      tape.FailurePanic,
			Location:  captureStackUserLocation(nil),
			PanicType: fmt.Sprintf("%T", panicVal),
		},
		payload: runPayload{
			failMsgs:   []string{fmt.Sprintf("homun: worker fixture %s panicked", phase)},
			panicVal:   panicVal,
			panicStack: tape.TrimPanicStack(stack),
		},
	}
}

func (r *checkRunner) finishParallel(st *parallelCommitState, goexitedCommitted, anyGoexit bool, lifecycleFail *runOutcome) (checkExecution, bool) {
	if len(st.pendingOrigFails) > 0 {
		for _, orig := range st.pendingOrigFails {
			r.shrinkAndCollect(orig)
		}
		if len(r.collected) > 0 && (!st.handoffTarget || len(r.collected) >= r.cfg.maxFailures || r.passed+r.failedAttempts >= r.cfg.checks) {
			return r.reportCollected(), true
		}
	}
	if st.failOut != nil {
		orig := *st.failOut
		if lifecycleFail != nil && lifecycleFail.payload.panicVal != nil {
			orig.payload.cleanupErrs = append(orig.payload.cleanupErrs, lifecycleFail.payload.panicVal)
		}
		return r.shrinkAndReportSingle(orig), true
	}
	if lifecycleFail != nil {
		exec := r.baseExec()
		exec.origOut = *lifecycleFail
		exec.shrinkRes = tape.ShrinkResult{
			Status:      tape.ShrinkFlaky,
			BestSig:     lifecycleFail.sig,
			BestPayload: lifecycleFail.payload,
		}
		exec.failures = []collectedFailure{{origOut: exec.origOut, shrinkRes: exec.shrinkRes}}
		return exec, true
	}
	if goexitedCommitted || (anyGoexit && (!st.doneCommit || (r.outer != nil && (r.outer.Failed() || r.outer.Skipped())))) {
		exec := r.baseExec()
		exec.goexited = true
		return exec, true
	}
	if st.gaveUp {
		exec := r.baseExec()
		exec.gaveUp = true
		return exec, true
	}
	if st.otherOut != nil {
		exec := r.baseExec()
		exec.origOut = *st.otherOut
		return exec, true
	}
	return checkExecution{}, false
}

// A worker may dequeue an attempt and be descheduled before it checks
// cancellation. A speculative Goexit must leave every lower index runnable.
// Multiple Goexits can lower the cutoff, but none may raise it again.
type parallelCutoff struct {
	firstSkipped atomic.Int64
}

func (c *parallelCutoff) skip(idx int) bool {
	return int64(idx) >= c.firstSkipped.Load()
}

func (c *parallelCutoff) stopAt(idx int) {
	for {
		old := c.firstSkipped.Load()
		if int64(idx) >= old || c.firstSkipped.CompareAndSwap(old, int64(idx)) {
			return
		}
	}
}

// runParallel executes the deterministic parallel ModeCheck phase.
// Each logical attempt index gets an independent deterministic PRNG and size, and
// results commit strictly in index order 0, 1, 2, ... so findings, LabelCounts,
// CoverCounts, and TargetBest are identical across all parallel worker counts (n >= 2).
func (r *checkRunner) runParallel() (checkExecution, bool) {
	numWorkers := min(r.cfg.workers, r.cfg.checks)
	maxInFlight := numWorkers
	maxWindow := min(numWorkers*2, max(r.cfg.checks, numWorkers))

	type workerResult struct {
		idx           int
		out           runOutcome
		skipped       bool
		goexited      bool
		setupGoexit   bool
		lifecycleFail bool
	}
	jobsCh := make(chan int, maxInFlight)
	resultsCh := make(chan workerResult, maxInFlight+numWorkers*2)

	var cutoff parallelCutoff
	cutoff.firstSkipped.Store(math.MaxInt64)
	var wg sync.WaitGroup
	for range numWorkers {
		wg.Go(func() {
			workerProp := r.prop
			if r.workerPropFactory != nil {
				var workerCleanup func()
				setupDone := false
				setupPanicked := false
				defer func() {
					if !setupDone && !setupPanicked {
						// setup exited via runtime.Goexit (e.g., tb.SkipNow/tb.FailNow).
						cutoff.stopAt(0)
						resultsCh <- workerResult{setupGoexit: true}
						return
					}
					if workerCleanup != nil {
						cleanupDone := false
						cleanupPanicked := false
						defer func() {
							if !cleanupDone && !cleanupPanicked {
								cutoff.stopAt(0)
								resultsCh <- workerResult{setupGoexit: true}
							}
						}()
						func() {
							defer func() {
								if pv := recover(); pv != nil {
									cleanupPanicked = true
									cutoff.stopAt(0)
									resultsCh <- workerResult{
										lifecycleFail: true,
										out:           makeWorkerLifecyclePanicOutcome("cleanup", pv, string(debug.Stack())),
									}
								}
							}()
							workerCleanup()
							cleanupDone = true
						}()
					}
				}()
				func() {
					defer func() {
						if pv := recover(); pv != nil {
							setupPanicked = true
							cutoff.stopAt(0)
							resultsCh <- workerResult{
								lifecycleFail: true,
								out:           makeWorkerLifecyclePanicOutcome("setup", pv, string(debug.Stack())),
							}
						}
					}()
					workerProp, workerCleanup = r.workerPropFactory()
					setupDone = true
				}()
				if setupPanicked {
					return
				}
			}
			for idx := range jobsCh {
				if cutoff.skip(idx) {
					resultsCh <- workerResult{idx: idx, skipped: true}
					continue
				}
				func(attemptIdx int) {
					sent := false
					defer func() {
						if !sent {
							cutoff.stopAt(attemptIdx)
							resultsCh <- workerResult{idx: attemptIdx, goexited: true}
						}
					}()
					out := r.runParallelAttempt(attemptIdx, workerProp)
					resultsCh <- workerResult{idx: attemptIdx, out: out}
					sent = true
				}(idx)
			}
		})
	}

	type completedEntry struct {
		out      runOutcome
		goexited bool
	}
	completed := collections.NewReorderBuffer[completedEntry](maxWindow)
	nextDispatch := 0
	inFlight := 0
	activeWorkers := numWorkers
	jobsClosed := false
	var (
		st                parallelCommitState
		goexitedCommitted bool
		anyGoexit         bool
		lifecycleFail     *runOutcome
	)

	dispatchMore := func() {
		for !st.stopDispatch && inFlight < maxInFlight && nextDispatch-completed.Next() < maxWindow {
			jobsCh <- nextDispatch
			nextDispatch++
			inFlight++
		}
	}

	dispatchMore()
	for inFlight > 0 && activeWorkers > 0 {
		wr := <-resultsCh
		if wr.lifecycleFail {
			activeWorkers--
			if lifecycleFail == nil {
				o := wr.out
				lifecycleFail = &o
			}
			st.stopDispatch = true
			st.doneCommit = true
			cutoff.stopAt(0)
			if !jobsClosed {
				close(jobsCh)
				jobsClosed = true
			}
			continue
		}
		if wr.setupGoexit {
			activeWorkers--
			anyGoexit = true
			st.stopDispatch = true
			if !jobsClosed {
				close(jobsCh)
				jobsClosed = true
			}
			continue
		}
		inFlight--
		if wr.skipped {
			continue
		}
		if wr.goexited {
			activeWorkers--
			anyGoexit = true
			st.stopDispatch = true
		}
		if !st.doneCommit {
			completed.Put(wr.idx, completedEntry{out: wr.out, goexited: wr.goexited})
			for {
				entry, ok := completed.Pop()
				if !ok {
					break
				}
				if entry.goexited {
					goexitedCommitted = true
					st.doneCommit = true
					st.stopDispatch = true
					cutoff.stopAt(0)
					break
				}
				r.commitParallelOutcome(entry.out, &st)
				if st.doneCommit {
					cutoff.stopAt(0)
					break
				}
			}
		}
		if st.stopDispatch {
			if !jobsClosed {
				close(jobsCh)
				jobsClosed = true
			}
		} else {
			dispatchMore()
		}
	}
	cutoff.stopAt(0)
	if !jobsClosed {
		close(jobsCh)
		jobsClosed = true
	}
	wg.Wait()
	close(resultsCh)
	for wr := range resultsCh {
		if wr.lifecycleFail && lifecycleFail == nil {
			o := wr.out
			lifecycleFail = &o
		}
		if wr.setupGoexit {
			anyGoexit = true
		}
	}

	return r.finishParallel(&st, goexitedCommitted, anyGoexit, lifecycleFail)
}

type seqAttemptPlan struct {
	src                  *tape.Source
	isTargetMut          bool
	isCovMut             bool
	isMutated            bool
	isUnbiasedPostWarmup bool
	activeLabel          string
	activeMove           tape.ChoiceMove
	covParentIdx         int
}

func (r *checkRunner) prepareSequentialAttempt(seqAttempt int) seqAttemptPlan {
	size := 0.0
	if r.cfg.checks > 1 {
		size = float64(r.passed+r.failedAttempts) / float64(r.cfg.checks-1)
	}
	if r.consecDiscards >= 3 {
		// When consecutive Assume/Filter discards stall progress (whether rejecting
		// small inputs at size=0 like `Assume(len(xs) >= 30)` OR rejecting large inputs
		// at size=1 like `Assume(len(xs) <= 2)` / `Assume(IsSorted(xs))`), sweep
		// bidirectionally across [0, 1) via golden-ratio low-discrepancy steps.
		// Leaves zero-discard runs bit-for-bit identical and preserves unbiased Cover
		// distributions for size-independent Assume predicates.
		size = math.Mod(size+float64(r.consecDiscards-2)*checkGoldenRatioFrac, 1.0)
	}

	plan := seqAttemptPlan{covParentIdx: -1}
	hasCover := r.stats.hasCover()
	remaining := max(r.cfg.checks-(r.passed+r.failedAttempts), 1)
	wantTarget := r.te != nil && r.te.shouldMutate(r.passed, remaining, hasCover, r.stats.unbiasedPostWarmup)
	wantCov := r.ce != nil && r.ce.shouldMutate(r.passed, remaining, hasCover, r.stats.unbiasedPostWarmup)
	preferCov := wantCov && (!wantTarget || (seqAttempt&1) == 1)

	if wantTarget && !preferCov {
		if lbl, seedVals, mv, ok := r.te.propose(remaining); ok {
			plan.isTargetMut = true
			plan.activeLabel = lbl
			plan.activeMove = mv
			plan.src = tape.NewMutateSource(seedVals, r.te.rng, size, r.limits)
			if r.cfg.swarm {
				plan.src.EnableSwarm(r.cfg.seed ^ (uint64(seqAttempt) * 0x9e3779b97f4a7c15))
			}
			plan.src.EnableRepeatTracking()
		}
	}
	if !plan.isTargetMut && wantCov {
		if pIdx, seedVals, ok := r.ce.propose(); ok {
			plan.isCovMut = true
			plan.covParentIdx = pIdx
			plan.src = tape.NewMutateSource(seedVals, r.ce.rng, size, r.limits)
			if r.cfg.swarm {
				plan.src.EnableSwarm(r.cfg.seed ^ (uint64(seqAttempt) * 0x9e3779b97f4a7c15))
			}
			plan.src.EnableRepeatTracking()
		}
	}
	plan.isMutated = plan.isTargetMut || plan.isCovMut
	if !plan.isMutated {
		runSize := size
		if (r.te != nil && r.te.targetedRuns > 0) || (r.ce != nil && r.ce.guidedRuns > 0) {
			// Use a golden-ratio low-discrepancy sequence over [0, 1) so post-warmup
			// unbiased ModeCheck checks span the full size ramp without warmup bias.
			plan.isUnbiasedPostWarmup = true
			runSize = math.Mod(0.5+float64(r.stats.unbiasedPostWarmup)*checkGoldenRatioFrac, 1.0)
		}
		plan.src = tape.NewCheckSource(r.rng, runSize, r.limits)
		// Keep post-warmup unbiased t.Cover samples free of Swarm subset bias when Cover is active.
		if r.cfg.swarm && !(plan.isUnbiasedPostWarmup && hasCover) {
			plan.src.EnableSwarm(r.cfg.seed ^ (uint64(seqAttempt) * 0x9e3779b97f4a7c15))
		}
		if r.te != nil || r.ce != nil {
			plan.src.EnableRepeatTracking()
		}
	}
	return plan
}

func (r *checkRunner) recordSequentialPass(plan seqAttemptPlan, out runOutcome) {
	r.passed++
	r.consecDiscards = 0
	if plan.isUnbiasedPostWarmup {
		r.stats.unbiasedPostWarmup++
	} else if !plan.isMutated {
		r.stats.preTargetingPassed++
	}
	r.stats.recordLabels(out.payload.labels)
	if !plan.isMutated {
		r.stats.recordCovers(out.payload.covers, plan.isUnbiasedPostWarmup)
	}
	r.stats.recordAlways(out.payload.always)
	r.stats.recordSometimes(out.payload.sometimes, out.payload.covers)
	r.stats.recordStatefulMetas(out.payload.statefulMetas)
	if r.ce != nil {
		r.ce.observePass(out, plan.isCovMut, plan.covParentIdx)
	}
	if plan.isTargetMut {
		r.te.observeMutationPass(plan.activeLabel, plan.activeMove, out, max(r.cfg.checks-(r.passed+r.failedAttempts), 0))
	} else if len(out.payload.targets) > 0 {
		if r.cfg.noTarget {
			r.stats.recordPassiveTargets(out.payload.targets)
		} else {
			if r.te == nil {
				r.te = newTargetEngine(r.cfg.seed, r.cfg.checks, r.cfg.maxDraws)
			}
			r.te.observeRandom(out)
		}
	}
}

func (r *checkRunner) handleSequentialDiscard(plan seqAttemptPlan) (gaveUp bool) {
	if plan.isTargetMut {
		r.te.observeMutationDiscard(plan.activeLabel, max(r.cfg.checks-(r.passed+r.failedAttempts), 0))
		if r.ce != nil {
			r.ce.observeDiscard(false)
		}
		return false
	}
	if plan.isCovMut {
		r.ce.observeDiscard(true)
		return false
	}
	if r.ce != nil {
		r.ce.observeDiscard(false)
	}
	r.discards++
	r.consecDiscards++
	return r.discards > r.cfg.maxDiscards
}

func (r *checkRunner) loadFrontierSeeds() (checkExecution, bool) {
	if r.ce == nil || r.cfg.frontierDir == "" || r.cfg.pruneMode != pruneOff {
		return checkExecution{}, false
	}
	loaded := loadFrontierTokens(r.cfg.frontierDir, r.propID, r.cfg.maxDraws)
	if len(loaded) == 0 {
		return checkExecution{}, false
	}
	maxSeed := min(len(loaded), max(r.cfg.checks/2, 8))
	if len(loaded) > maxSeed {
		for i := range maxSeed {
			j := i + r.ce.rng.N(len(loaded)-i)
			loaded[i], loaded[j] = loaded[j], loaded[i]
		}
		loaded = loaded[:maxSeed]
	}
	for _, rd := range loaded {
		src := tape.NewReplaySource(rd.Values, r.limits)
		src.EnableRepeatTracking()
		r.ce.beginIteration()
		out := runSingleWithOpts(r.outer, r.propID, src, r.prop, r.goexitCheckHint, runSingleOpts{
			trackNovelty: true,
		})
		switch out.outcome {
		case tape.OutcomePass:
			r.ce.observeFrontierSeed(out)
		case tape.OutcomeFail:
			r.ce.stopIterCapture()
			if r.multiFail {
				r.failedAttempts++
				r.consecDiscards = 0
				sigKey := out.sig.String()
				if !r.seenOrigSigs[sigKey] && !r.reportedSigs[sigKey] {
					r.seenOrigSigs[sigKey] = true
					r.shrinkAndCollect(out)
					if len(r.collected) >= r.cfg.maxFailures {
						return checkExecution{}, false
					}
				}
				continue
			}
			return r.shrinkAndReportSingle(out), true
		default:
			r.ce.stopIterCapture()
		}
	}
	if r.ce.frontierLoaded > 0 {
		r.ce.warmupChecks = min(r.ce.warmupChecks, max(2, r.cfg.checks/20))
	}
	return checkExecution{}, false
}

func (r *checkRunner) saveFrontier() {
	if r.ce == nil || r.cfg.frontierDir == "" || r.cfg.pruneMode != pruneOff {
		return
	}
	tokens := r.ce.exportFrontierTokens(r.propID, maxFrontierFilesPerProp)
	if len(tokens) > 0 {
		saveFrontierTokens(r.cfg.frontierDir, r.propID, tokens)
	}
}

func (r *checkRunner) runSequential() (checkExecution, bool) {
	if exec, done := r.loadFrontierSeeds(); done {
		return exec, true
	}
	if r.multiFail && len(r.collected) >= r.cfg.maxFailures {
		return checkExecution{}, false
	}
	seqAttempt := 0
	for r.passed+r.failedAttempts < r.cfg.checks {
		seqAttempt++
		plan := r.prepareSequentialAttempt(seqAttempt)

		if r.ce != nil {
			r.ce.beginIteration()
		}
		out := runSingleWithOpts(r.outer, r.propID, plan.src, r.prop, r.goexitCheckHint, runSingleOpts{
			trackNovelty: r.ce != nil,
		})

		switch out.outcome {
		case tape.OutcomePass:
			r.recordSequentialPass(plan, out)
		case tape.OutcomeDiscard:
			if r.handleSequentialDiscard(plan) {
				if len(r.collected) > 0 {
					return checkExecution{}, false
				}
				exec := r.baseExec()
				exec.gaveUp = true
				return exec, true
			}
		case tape.OutcomeFail:
			if r.ce != nil {
				r.ce.stopIterCapture()
			}
			if r.multiFail {
				r.failedAttempts++
				r.consecDiscards = 0
				sigKey := out.sig.String()
				if !r.seenOrigSigs[sigKey] && !r.reportedSigs[sigKey] {
					r.seenOrigSigs[sigKey] = true
					r.shrinkAndCollect(out)
					if len(r.collected) >= r.cfg.maxFailures {
						return checkExecution{}, false
					}
				}
				continue
			}
			return r.shrinkAndReportSingle(out), true
		default:
			if r.ce != nil {
				r.ce.stopIterCapture()
			}
			if len(r.collected) > 0 {
				return checkExecution{}, false
			}
			exec := r.baseExec()
			exec.origOut = out
			return exec, true
		}
	}
	return checkExecution{}, false
}

func (r *checkRunner) finalize() checkExecution {
	if len(r.collected) > 0 {
		return r.reportCollected()
	}

	exec := r.baseExec()
	exec.passed = true
	coverReport, coverFailed := r.stats.evaluateCoverThresholds(r.passed, r.te, r.ce)
	assertReport, assertFailed := r.stats.evaluateAssertions(r.passed, r.cfg.expectReached)
	warnings := r.stats.detectVacuousObservations(r.passed, r.te, r.ce, r.cfg.expectReached)
	strictVacuousFailed := r.cfg.strictCoverage && len(warnings) > 0
	if coverFailed || assertFailed || strictVacuousFailed {
		exec.passed = false
		exec.coverFailed = true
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
		exec.coverSig = strings.Join(sigParts, "+")
		exec.coverReport = fmt.Sprintf("%s\n  seed: HOMUN_NO_CACHE=1 HOMUN_SEED=%d", strings.Join(parts, "\n"), r.cfg.seed)
	}
	return exec
}

func executeCheckWithFactory(outer testing.TB, propID, testName string, cfg config, prop func(*T), workerPropFactory func() (func(*T), func())) (checkExecution, []string) {
	r := newCheckRunner(outer, propID, testName, cfg, prop)
	r.workerPropFactory = workerPropFactory
	defer r.saveFrontier()
	defer r.closeShrinkPool()
	if r.cfg.workers > 1 && r.cfg.checks > 1 && !r.cfg.coverageGuided {
		if exec, done := r.runParallel(); done {
			return exec, r.stats.detectVacuousObservations(r.passed, r.te, r.ce, r.cfg.expectReached)
		}
	}
	if exec, done := r.runSequential(); done {
		return exec, r.stats.detectVacuousObservations(r.passed, r.te, r.ce, r.cfg.expectReached)
	}
	exec := r.finalize()
	return exec, r.stats.detectVacuousObservations(r.passed, r.te, r.ce, r.cfg.expectReached)
}

func executeCheckFull(outer testing.TB, propID, testName string, cfg config, prop func(*T)) (checkExecution, []string) {
	return executeCheckWithFactory(outer, propID, testName, cfg, prop, nil)
}

// executeCheck is the shared find+shrink core used by both Check and Run.
func executeCheck(outer testing.TB, propID, testName string, cfg config, prop func(*T)) checkExecution {
	exec, _ := executeCheckFull(outer, propID, testName, cfg, prop)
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
	AlwaysCounts    map[string]int     // Passing iterations in which each Always/AlwaysOrUnreachable was reached at least once.
	SometimesCounts map[string]int     // Passing iterations in which each observed Sometimes condition held true.
	TargetBest      map[string]float64 // Best score reached per target label across passing runs (nil if t.Target was never called).
	StatsReport     string             // Formatted distribution/target table when WithStats() is enabled.
	VacuousWarnings []string           // Diagnostics for Cover/Sometimes observations never seen with cond=false on partial passing runs.
	Replay          string
	AlsoFoundReplay string
	Failures        []FailureSummary // All distinct shrunk failures collected (len == 1 in default mode; up to WithMaxFailures(n) when n > 1).
}

// Run executes a property check without a *testing.T and returns structured results.
// Unlike Check, Run is strictly deterministic from opts alone and does NOT read HOMUN_*
// environment variables or the local failure cache.
func Run(propName string, prop func(t *T), opts ...Option) Result {
	if prop == nil {
		panic("homun.Run: nil property function")
	}
	return runWithFactory(propName, prop, nil, opts...)
}

func runWithFactory(propName string, prop func(t *T), workerPropFactory func() (func(*T), func()), opts ...Option) Result {
	cfg := resolveConfig(opts, false)
	propID := propName
	if cfg.propID != "" {
		propID = cfg.propID
	}
	execRes, vacuousWarnings := executeCheckWithFactory(nil, propID, propName, cfg, prop, workerPropFactory)
	if execRes.passed {
		return Result{
			Passed:          true,
			Seed:            execRes.seed,
			Checks:          execRes.checks,
			Discards:        execRes.discards,
			LabelCounts:     execRes.labelCounts,
			CoverCounts:     execRes.coverCounts,
			CoverChecks:     execRes.coverChecks,
			AlwaysCounts:    execRes.alwaysCounts,
			SometimesCounts: execRes.sometimesCounts,
			TargetBest:      execRes.targetBest,
			StatsReport:     execRes.statsReport,
			VacuousWarnings: vacuousWarnings,
		}
	}
	if execRes.coverFailed {
		sig := execRes.coverSig
		if sig == "" {
			sig = "coverage"
		}
		return Result{
			Passed:          false,
			Seed:            execRes.seed,
			Checks:          execRes.checks,
			Discards:        execRes.discards,
			FailureSig:      sig,
			FailureReport:   execRes.coverReport,
			LabelCounts:     execRes.labelCounts,
			CoverCounts:     execRes.coverCounts,
			CoverChecks:     execRes.coverChecks,
			AlwaysCounts:    execRes.alwaysCounts,
			SometimesCounts: execRes.sometimesCounts,
			TargetBest:      execRes.targetBest,
			StatsReport:     execRes.statsReport,
			VacuousWarnings: vacuousWarnings,
		}
	}
	if execRes.goexited {
		return Result{
			Passed:          false,
			Seed:            execRes.seed,
			Checks:          execRes.checks,
			Discards:        execRes.discards,
			FailureSig:      "goexit",
			FailureReport:   "homun: property exited via runtime.Goexit (likely called outer *testing.T.Fatal instead of *homun.T.Fatal; shrinking cannot resume after Goexit)",
			LabelCounts:     execRes.labelCounts,
			CoverCounts:     execRes.coverCounts,
			CoverChecks:     execRes.coverChecks,
			AlwaysCounts:    execRes.alwaysCounts,
			SometimesCounts: execRes.sometimesCounts,
			TargetBest:      execRes.targetBest,
			StatsReport:     execRes.statsReport,
			VacuousWarnings: vacuousWarnings,
		}
	}
	if execRes.gaveUp {
		return Result{
			Passed:          false,
			Seed:            execRes.seed,
			Checks:          execRes.checks,
			Discards:        execRes.discards,
			FailureSig:      "gave_up",
			FailureReport:   fmt.Sprintf("homun: gave up after %d discarded inputs (%d passed)", execRes.discards, execRes.checks),
			LabelCounts:     execRes.labelCounts,
			CoverCounts:     execRes.coverCounts,
			CoverChecks:     execRes.coverChecks,
			AlwaysCounts:    execRes.alwaysCounts,
			SometimesCounts: execRes.sometimesCounts,
			TargetBest:      execRes.targetBest,
			StatsReport:     execRes.statsReport,
			VacuousWarnings: vacuousWarnings,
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
			FailureReport: formatFailureReport(propID, propName, execRes.seed, true, len(f.origOut.canonical), f.origOut, &sr),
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
		AlwaysCounts:    execRes.alwaysCounts,
		SometimesCounts: execRes.sometimesCounts,
		TargetBest:      execRes.targetBest,
		StatsReport:     execRes.statsReport,
		VacuousWarnings: vacuousWarnings,
		Replay:          first.Replay,
		AlsoFoundReplay: first.AlsoFoundReplay,
		Failures:        summaries,
	}
}

// Check runs prop repeatedly against generated inputs, shrinking any counterexample
// using the unified Choice-Tape shortlex shrinker before reporting to t.
func Check(t *testing.T, prop func(t *T), opts ...Option) {
	if t == nil {
		panic("homun.Check: nil *testing.T")
	}
	if prop == nil {
		panic("homun.Check: nil property function")
	}
	t.Helper()
	checkWithFactory(t, prop, nil, opts...)
}

func checkWithFactory(t *testing.T, prop func(t *T), workerPropFactory func() (func(*T), func()), opts ...Option) {
	t.Helper()
	cfg := resolveConfig(opts, true)
	propID := cfg.propID
	isExplicitPropID := propID != ""
	var ordinalCounter *atomic.Int64
	if !isExplicitPropID {
		propID, ordinalCounter = nextPropID(t)
	} else if recordExplicitPropIDCallSite(propID) {
		emitCorpusPruneEvent(cfg.pruneEventsPath, corpusPruneEvent{Kind: "DUP_PROPID", PropID: propID})
		t.Logf("homun: warning: duplicate WithPropID(%q) used across multiple call sites; auto-pruning disabled for this ID", propID)
	}

	// When HOMUN_REPLAY is set via env, only intercept the exact matching property ID
	// so multi-Check tests and `go test ./...` are never disrupted by unrelated replays
	// (including unrelated tests with smaller WithMaxDraws limits).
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
				emitCorpusPruneEvent(eventsPath, corpusPruneEvent{Kind: "PROTECT", AbsPath: entry.absPath})
				t.Logf("homun: preserving corpus file %s (validated by another Check in this run)", entry.path)
				return
			}
			if isExplicitPropID {
				if _, dup := duplicatePropIDs.Load(propID); dup {
					emitCorpusPruneEvent(eventsPath, corpusPruneEvent{Kind: "DUP_PROPID", PropID: propID})
					t.Logf("homun: refusing to prune %s because WithPropID(%q) is reused across multiple call sites", entry.path, propID)
					return
				}
			} else if ordinalCounter != nil && ordinalCounter.Load() > 1 {
				emitCorpusPruneEvent(eventsPath, corpusPruneEvent{Kind: "PROTECT", AbsPath: entry.absPath})
				t.Logf("homun: refusing to auto-prune %s because %s has multiple Check calls without explicit WithPropID(...)", entry.path, t.Name())
				return
			}
			if eventsPath != "" {
				// CLI-orchestrated cross-test prune: emit structured JSONL STALE event and defer actual
				// deletion until the entire `go test` invocation completes and events are aggregated.
				emitCorpusPruneEvent(eventsPath, corpusPruneEvent{
					Kind:       "STALE",
					AbsPath:    entry.absPath,
					BaseDir:    entry.baseDir,
					PropSubdir: entry.propSubdir,
					FileName:   entry.fileName,
					PropID:     propID,
					Reason:     reason,
				})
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
			emitCorpusPruneEvent(cfg.pruneEventsPath, corpusPruneEvent{Kind: "PROTECT", AbsPath: entry.absPath})
			note := ""
			if !schemaOK {
				note = " (note: generator schema changed since corpus was saved; re-encoded replay below)"
			}
			freshReplay := tape.EncodeReplay(propID, cOut.choices, cOut.spans)
			htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, freshReplay, cOut.payload)
			jsonNote, traceBase := maybeWriteExploreTraceJSON(t, propID, cfg, freshReplay, cOut.payload)
			_, isDupPropID := duplicatePropIDs.Load(propID)
			emitExploreEvent(cfg, exploreEvent{
				Kind:            "corpus_failure",
				PropID:          propID,
				TestName:        t.Name(),
				ExplicitPropID:  isExplicitPropID,
				DuplicatePropID: isExplicitPropID && isDupPropID,
				Known:           true,
				FailureSig:      cOut.sig.String(),
				ReplayToken:     freshReplay,
				OrigChoices:     len(cOut.canonical),
				MinChoices:      len(cOut.canonical),
				Summary:         payloadFailureSummary(cOut.payload),
				TraceJSONFile:   traceBase,
				CorpusSubdir:    corpusSubdir,
				CustomCorpusDir: cfg.corpusDir != "",
			})
			t.Fatalf("homun: regression corpus entry failed (%s)%s\ncorpus: %s\n%s%s%s\nreproduce:\n  HOMUN_REPLAY=%s go test -run=%s",
				cOut.sig, note, entry.path, formatPayloadDetails(cOut.payload), htmlNote, jsonNote, freshReplay, formatGoTestRunPattern(t.Name()))
			return
		case cOut.outcome == tape.OutcomePass && schemaOK:
			// Valid passing regression guard — always preserved and protected!
			protectedCorpusFiles.Store(entry.absPath, true)
			emitCorpusPruneEvent(cfg.pruneEventsPath, corpusPruneEvent{Kind: "PROTECT", AbsPath: entry.absPath})
		case cOut.outcome == tape.OutcomeDiscard:
			// Discard (e.g., Assume/flaky parallel all-Unknown) is NOT proof of staleness; preserve.
			protectedCorpusFiles.Store(entry.absPath, true)
			emitCorpusPruneEvent(cfg.pruneEventsPath, corpusPruneEvent{Kind: "PROTECT", AbsPath: entry.absPath})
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
		emitExploreEvent(cfg, exploreEvent{
			Kind:            "corpus_strict_failure",
			PropID:          propID,
			TestName:        t.Name(),
			ExplicitPropID:  isExplicitPropID,
			Known:           true,
			FailureSig:      "corpus_strict",
			Summary:         firstLineSummary(strictStaleMsgs[0]),
			CorpusSubdir:    corpusSubdir,
			CustomCorpusDir: cfg.corpusDir != "",
		})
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
					htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, cached, cOut.payload)
					jsonNote := maybeWriteTraceJSON(t, propID, cfg, cached, cOut.payload)
					t.Fatalf("homun: cached failure still reproduces (%s)\n%s\ncache: %s (disable with HOMUN_NO_CACHE=1)%s%s%s\nreproduce:\n  HOMUN_REPLAY=%s go test -run=%s",
						cOut.sig, formatPayloadDetails(cOut.payload), cachePath, saveNote, htmlNote, jsonNote, cached, formatGoTestRunPattern(t.Name()))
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
					sRes := shrinkFailure(t, propID, t.Name(), cfg.seed, cfg, cOut, prop, workerPropFactory, nil)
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
						if htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, bestReplay, bestPayload); htmlNote != "" {
							t.Logf("%s", strings.TrimPrefix(htmlNote, "\n"))
						}
						if jsonNote := maybeWriteTraceJSON(t, propID, cfg, bestReplay, bestPayload); jsonNote != "" {
							t.Logf("%s", strings.TrimPrefix(jsonNote, "\n"))
						}
					}
					t.Fatalf("%s", formatFailureReport(propID, t.Name(), cfg.seed, true, len(cOut.canonical), cOut, &sRes))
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

	execRes, _ := executeCheckWithFactory(t, propID, t.Name(), cfg, prop, workerPropFactory)
	_, isDupPropID := duplicatePropIDs.Load(propID)
	if execRes.passed {
		emitExploreEvent(cfg, exploreEvent{
			Kind:            "pass",
			PropID:          propID,
			TestName:        t.Name(),
			ExplicitPropID:  isExplicitPropID,
			DuplicatePropID: isExplicitPropID && isDupPropID,
			Seed:            execRes.seed,
			Checks:          execRes.checks,
			Discards:        execRes.discards,
			CovHits:         execRes.covHits,
			CovBuckets:      execRes.covBuckets,
			CovEdges:        execRes.covEdges,
			NoveltyHits:     execRes.noveltyHits,
			CmpProgress:     execRes.cmpProgress,
			CorpusSize:      execRes.corpusSize,
			CorpusSubdir:    corpusSubdir,
			CustomCorpusDir: cfg.corpusDir != "",
		})
		if cfg.stats && execRes.statsReport != "" {
			t.Logf("%s", execRes.statsReport)
		}
		return
	}
	if cfg.stats && execRes.statsReport != "" {
		t.Logf("%s", execRes.statsReport)
	}
	if execRes.coverFailed {
		covSig := execRes.coverSig
		if covSig == "" {
			covSig = "coverage"
		}
		emitExploreEvent(cfg, exploreEvent{
			Kind:            "coverage_failure",
			PropID:          propID,
			TestName:        t.Name(),
			ExplicitPropID:  isExplicitPropID,
			DuplicatePropID: isExplicitPropID && isDupPropID,
			FailureSig:      covSig,
			Seed:            execRes.seed,
			Checks:          execRes.checks,
			Discards:        execRes.discards,
			CovHits:         execRes.covHits,
			CovBuckets:      execRes.covBuckets,
			CovEdges:        execRes.covEdges,
			NoveltyHits:     execRes.noveltyHits,
			CmpProgress:     execRes.cmpProgress,
			CorpusSize:      execRes.corpusSize,
			Summary:         firstLineSummary(execRes.coverReport),
			CorpusSubdir:    corpusSubdir,
			CustomCorpusDir: cfg.corpusDir != "",
		})
		t.Fatalf("%s", execRes.coverReport)
		return
	}
	if execRes.goexited {
		if t.Skipped() && !t.Failed() {
			t.SkipNow()
			return
		}
		emitExploreEvent(cfg, exploreEvent{
			Kind:            "goexit",
			PropID:          propID,
			TestName:        t.Name(),
			ExplicitPropID:  isExplicitPropID,
			DuplicatePropID: isExplicitPropID && isDupPropID,
			FailureSig:      "goexit",
			Seed:            execRes.seed,
			Checks:          execRes.checks,
			Discards:        execRes.discards,
			Summary:         "property exited via runtime.Goexit",
			CorpusSubdir:    corpusSubdir,
			CustomCorpusDir: cfg.corpusDir != "",
		})
		if !t.Failed() && !t.Skipped() {
			t.Errorf("homun: property exited via runtime.Goexit (likely called outer *testing.T.Fatal instead of *homun.T.Fatal; shrinking cannot resume after Goexit)")
		}
		t.FailNow()
		return
	}
	if execRes.gaveUp {
		emitExploreEvent(cfg, exploreEvent{
			Kind:            "gave_up",
			PropID:          propID,
			TestName:        t.Name(),
			ExplicitPropID:  isExplicitPropID,
			DuplicatePropID: isExplicitPropID && isDupPropID,
			FailureSig:      "gave_up",
			Seed:            execRes.seed,
			Checks:          execRes.checks,
			Discards:        execRes.discards,
			CovHits:         execRes.covHits,
			CovBuckets:      execRes.covBuckets,
			CovEdges:        execRes.covEdges,
			NoveltyHits:     execRes.noveltyHits,
			CmpProgress:     execRes.cmpProgress,
			CorpusSize:      execRes.corpusSize,
			Summary:         fmt.Sprintf("gave up after %d discarded inputs (%d passed)", execRes.discards, execRes.checks),
			CorpusSubdir:    corpusSubdir,
			CustomCorpusDir: cfg.corpusDir != "",
		})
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
	for i, f := range failures {
		rep := tape.EncodeReplay(propID, f.shrinkRes.BestChoices, f.shrinkRes.BestSpans)
		if f.shrinkRes.Status != tape.ShrinkFlaky {
			if savedPath, err := saveCorpusEntry(cfg, propID, rep); err != nil {
				t.Logf("homun: failed to save regression corpus entry: %v", err)
			} else if savedPath != "" {
				t.Logf("homun: saved regression corpus entry to %s", savedPath)
			}
		}
		var traceBase string
		var summary string
		if bestPayload, ok := f.shrinkRes.BestPayload.(runPayload); ok {
			summary = payloadFailureSummary(bestPayload)
			if i == 0 {
				if htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, rep, bestPayload); htmlNote != "" {
					t.Logf("%s", strings.TrimPrefix(htmlNote, "\n"))
				}
				jsonNote, base := maybeWriteExploreTraceJSON(t, propID, cfg, rep, bestPayload)
				traceBase = base
				if jsonNote != "" {
					t.Logf("%s", strings.TrimPrefix(jsonNote, "\n"))
				}
			} else if cfg.exploreEventsPath != "" {
				_, traceBase = maybeWriteExploreTraceJSON(t, propID, cfg, rep, bestPayload)
			}
		}
		if cfg.exploreEventsPath != "" {
			ev := exploreEvent{
				Kind:            "failure",
				PropID:          propID,
				TestName:        t.Name(),
				ExplicitPropID:  isExplicitPropID,
				DuplicatePropID: isExplicitPropID && isDupPropID,
				FailureSig:      f.shrinkRes.BestSig.String(),
				ReplayToken:     rep,
				OrigChoices:     len(f.origOut.canonical),
				MinChoices:      len(f.shrinkRes.Best),
				ShrinkStatus:    f.shrinkRes.Status.String(),
				Flaky:           f.shrinkRes.Status == tape.ShrinkFlaky,
				Seed:            execRes.seed,
				Checks:          execRes.checks,
				Discards:        execRes.discards,
				Summary:         summary,
				TraceJSONFile:   traceBase,
				CorpusSubdir:    corpusSubdir,
				CustomCorpusDir: cfg.corpusDir != "",
			}
			if i == 0 {
				ev.CovHits = execRes.covHits
				ev.CovBuckets = execRes.covBuckets
				ev.CovEdges = execRes.covEdges
				ev.NoveltyHits = execRes.noveltyHits
				ev.CmpProgress = execRes.cmpProgress
				ev.CorpusSize = execRes.corpusSize
			}
			emitExploreEvent(cfg, ev)
			if af := f.shrinkRes.AlsoFound; af != nil {
				afRep := tape.EncodeReplay(propID, af.Choices, af.Spans)
				var afSummary, afTraceBase string
				if afPayload, ok := af.Payload.(runPayload); ok {
					afSummary = payloadFailureSummary(afPayload)
					_, afTraceBase = maybeWriteExploreTraceJSON(t, propID, cfg, afRep, afPayload)
				}
				emitExploreEvent(cfg, exploreEvent{
					Kind:            "failure",
					PropID:          propID,
					TestName:        t.Name(),
					ExplicitPropID:  isExplicitPropID,
					DuplicatePropID: isExplicitPropID && isDupPropID,
					AlsoFound:       true,
					FailureSig:      af.Sig.String(),
					ReplayToken:     afRep,
					OrigChoices:     len(af.Tape),
					MinChoices:      len(af.Tape),
					ShrinkStatus:    "also_found",
					Seed:            execRes.seed,
					Checks:          execRes.checks,
					Discards:        execRes.discards,
					Summary:         afSummary,
					TraceJSONFile:   afTraceBase,
					CorpusSubdir:    corpusSubdir,
					CustomCorpusDir: cfg.corpusDir != "",
				})
			}
		}
	}
	t.Fatalf("%s", formatMultiFailureReport(propID, t.Name(), execRes.seed, failures))
}
