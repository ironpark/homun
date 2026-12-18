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
	"math"
	"math/rand/v2"
	"runtime"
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
		return fmt.Sprintf("\n  seed: HOMUN_NO_CACHE=1 HOMUN_SEED=%d go test -run=%s", cfg.seed, formatGoTestRunPattern(testName))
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
		ce                *coverageEngine
	)
	if cfg.coverageGuided {
		ce = newCoverageEngine(cfg.seed, cfg.checks, cfg.maxDraws)
	}

	recordLabels := func(labels map[string]int) {
		if len(labels) == 0 {
			return
		}
		if labelHits == nil {
			labelHits = make(map[string]int)
		}
		for k, cnt := range labels {
			if cnt > 0 {
				labelHits[k]++
			}
		}
	}
	recordCovers := func(covers map[string]coverEntry, unbiased bool) {
		if len(covers) == 0 {
			return
		}
		reqs, hits := &coverReqs, &coverHits
		if unbiased {
			reqs, hits = &unbiasedCoverReqs, &unbiasedCoverHits
		}
		if *reqs == nil {
			*reqs = make(map[string]float64)
			*hits = make(map[string]int)
		}
		for k, ce := range covers {
			if prev, ok := (*reqs)[k]; !ok || ce.minPct > prev {
				(*reqs)[k] = ce.minPct
			}
			if ce.hit {
				(*hits)[k]++
			}
		}
	}
	recordPassiveTargets := func(targets map[string]float64) {
		if passiveTargetBest == nil {
			passiveTargetBest = make(map[string]float64)
		}
		for k, sc := range targets {
			if prev, exists := passiveTargetBest[k]; !exists || sc > prev {
				passiveTargetBest[k] = sc
			}
		}
	}

	effectiveCoverStats := func() (reqs map[string]float64, hits map[string]int, denom int, isUnbiased bool) {
		guidedActive := (te != nil && te.targetedRuns > 0) || (ce != nil && ce.guidedRuns > 0)
		if guidedActive {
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
		cReqs, cHits, cDenom, guidedActive := effectiveCoverStats()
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
			if len(labelHits) > 0 {
				rep, _ := formatDistributionReport(fmt.Sprintf("homun: label distribution (all passing checks, %s)", modeLabel), passed, labelHits, nil, nil)
				parts = append(parts, rep)
			}
		} else {
			if cDenom != passed {
				if len(cReqs) > 0 {
					rep, _ := formatDistributionReport(fmt.Sprintf("homun: coverage (%s sample)", preLabel), cDenom, nil, cReqs, cHits)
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
		if cs := ce.formatSummary(); cs != "" {
			parts = append(parts, cs)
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

	baseExec := func() checkExecution {
		_, cHits, cDenom, _ := effectiveCoverStats()
		return checkExecution{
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
	if cfg.workers > 1 && cfg.checks > 1 && !cfg.coverageGuided {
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
						if cfg.swarm {
							src.EnableSwarm(cfg.seed ^ (uint64(attemptIdx+1) * 0x9e3779b97f4a7c15))
						}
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
		completed := collections.NewReorderBuffer[completedEntry](maxWindow)
		nextDispatch := 0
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
			for !stopDispatch && inFlight < maxInFlight && nextDispatch-completed.Next() < maxWindow {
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
				completed.Put(wr.idx, completedEntry{out: wr.out, goexited: wr.goexited})
				for {
					entry, ok := completed.Pop()
					if !ok {
						break
					}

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
						recordLabels(out.payload.labels)
						recordCovers(out.payload.covers, false)
						if len(out.payload.targets) > 0 {
							if cfg.noTarget {
								recordPassiveTargets(out.payload.targets)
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
				exec := baseExec()
				exec.origOut = collected[0].origOut
				exec.shrinkRes = collected[0].shrinkRes
				exec.failures = collected
				return exec
			}
		}
		if failOut != nil {
			sRes := shrinkFailure(outer, propID, testName, cfg.seed, cfg, *failOut, prop)
			exec := baseExec()
			exec.origOut = *failOut
			exec.shrinkRes = sRes
			exec.failures = []collectedFailure{{origOut: *failOut, shrinkRes: sRes}}
			return exec
		}
		if goexitedCommitted || (anyGoexit && (!doneCommit || (outer != nil && outer.Failed()))) {
			exec := baseExec()
			exec.goexited = true
			return exec
		}
		if gaveUp {
			exec := baseExec()
			exec.gaveUp = true
			return exec
		}
		if otherOut != nil {
			exec := baseExec()
			exec.origOut = *otherOut
			return exec
		}
		_ = handoffTarget
	}

	seqAttempt := 0
seqLoop:
	for passed+failedAttempts < cfg.checks {
		seqAttempt++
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

		isTargetMut := false
		isCovMut := false
		isUnbiasedPostWarmup := false
		hasCover := len(coverReqs) > 0 || len(unbiasedCoverReqs) > 0
		remaining := max(cfg.checks-(passed+failedAttempts), 1)
		var (
			activeLabel  string
			activeMove   tape.ChoiceMove
			covParentIdx = -1
			src          *tape.Source
		)
		wantTarget := te != nil && te.shouldMutate(passed, remaining, hasCover, unbiasedPostWarmup)
		wantCov := ce != nil && ce.shouldMutate(passed, remaining, hasCover, unbiasedPostWarmup)
		preferCov := wantCov && (!wantTarget || (seqAttempt&1) == 1)

		if wantTarget && !preferCov {
			if lbl, seedVals, mv, ok := te.propose(remaining); ok {
				isTargetMut = true
				activeLabel = lbl
				activeMove = mv
				src = tape.NewMutateSource(seedVals, te.rng, size, limits)
				if cfg.swarm {
					src.EnableSwarm(cfg.seed ^ (uint64(seqAttempt) * 0x9e3779b97f4a7c15))
				}
				src.EnableRepeatTracking()
			}
		}
		if !isTargetMut && wantCov {
			if pIdx, seedVals, ok := ce.propose(); ok {
				isCovMut = true
				covParentIdx = pIdx
				src = tape.NewMutateSource(seedVals, ce.rng, size, limits)
				if cfg.swarm {
					src.EnableSwarm(cfg.seed ^ (uint64(seqAttempt) * 0x9e3779b97f4a7c15))
				}
				src.EnableRepeatTracking()
			}
		}
		isMutated := isTargetMut || isCovMut
		if !isMutated {
			runSize := size
			if (te != nil && te.targetedRuns > 0) || (ce != nil && ce.guidedRuns > 0) {
				// Use a golden-ratio low-discrepancy sequence over [0, 1) so post-warmup
				// unbiased ModeCheck checks span the full size ramp without warmup bias.
				isUnbiasedPostWarmup = true
				runSize = math.Mod(0.5+float64(unbiasedPostWarmup)*goldenRatioFrac, 1.0)
			}
			src = tape.NewCheckSource(rng, runSize, limits)
			// Keep post-warmup unbiased t.Cover samples free of Swarm subset bias when Cover is active.
			if cfg.swarm && !(isUnbiasedPostWarmup && hasCover) {
				src.EnableSwarm(cfg.seed ^ (uint64(seqAttempt) * 0x9e3779b97f4a7c15))
			}
			if te != nil || ce != nil {
				src.EnableRepeatTracking()
			}
		}

		if ce != nil {
			ce.beginIteration()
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
			recordLabels(out.payload.labels)
			if !isMutated {
				recordCovers(out.payload.covers, isUnbiasedPostWarmup)
			}
			if ce != nil {
				ce.observePass(out, isCovMut, covParentIdx)
			}
			if isTargetMut {
				te.observeMutationPass(activeLabel, activeMove, out, max(cfg.checks-(passed+failedAttempts), 0))
			} else if len(out.payload.targets) > 0 {
				if cfg.noTarget {
					recordPassiveTargets(out.payload.targets)
				} else {
					if te == nil {
						te = newTargetEngine(cfg.seed, cfg.checks, cfg.maxDraws)
					}
					te.observeRandom(out)
				}
			}
		case tape.OutcomeDiscard:
			if isTargetMut {
				te.observeMutationDiscard(activeLabel, max(cfg.checks-(passed+failedAttempts), 0))
				if ce != nil {
					ce.observeDiscard(false)
				}
				continue
			}
			if isCovMut {
				ce.observeDiscard(true)
				continue
			}
			if ce != nil {
				ce.observeDiscard(false)
			}
			discards++
			consecDiscards++
			if discards > cfg.maxDiscards {
				if len(collected) > 0 {
					break seqLoop
				}
				exec := baseExec()
				exec.gaveUp = true
				return exec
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
			exec := baseExec()
			exec.origOut = out
			exec.shrinkRes = sRes
			exec.failures = []collectedFailure{{origOut: out, shrinkRes: sRes}}
			return exec
		default:
			if len(collected) > 0 {
				break seqLoop
			}
			exec := baseExec()
			exec.origOut = out
			return exec
		}
	}

	if len(collected) > 0 {
		exec := baseExec()
		exec.origOut = collected[0].origOut
		exec.shrinkRes = collected[0].shrinkRes
		exec.failures = collected
		return exec
	}

	cReqs, cHits, cDenom, targetedActive := effectiveCoverStats()
	exec := baseExec()
	exec.passed = true
	if len(cReqs) > 0 {
		var (
			rep    string
			failed bool
		)
		if targetedActive {
			rep, failed = formatDistributionReport("homun: coverage thresholds not met (unbiased post-warmup random sample)", cDenom, nil, cReqs, cHits)
		} else if cDenom != passed {
			preLabel := "pre-guided"
			if te != nil && te.targetedRuns > 0 {
				preLabel = "pre-targeting"
			}
			rep, failed = formatDistributionReport(fmt.Sprintf("homun: coverage thresholds not met (%s sample)", preLabel), cDenom, nil, cReqs, cHits)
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
			htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, freshReplay, cOut.payload)
			jsonNote := maybeWriteTraceJSON(t, propID, cfg, freshReplay, cOut.payload)
			t.Fatalf("homun: regression corpus entry failed (%s)%s\ncorpus: %s\n%s%s%s\nreproduce:\n  HOMUN_REPLAY=%s go test -run=%s",
				cOut.sig, note, entry.path, formatPayloadDetails(cOut.payload), htmlNote, jsonNote, freshReplay, formatGoTestRunPattern(t.Name()))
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
						if htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, bestReplay, bestPayload); htmlNote != "" {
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
		if htmlNote := maybeWriteHTMLTimeline(t, propID, cfg, bestReplay, bestPayload); htmlNote != "" {
			t.Logf("%s", strings.TrimPrefix(htmlNote, "\n"))
		}
		if jsonNote := maybeWriteTraceJSON(t, propID, cfg, bestReplay, bestPayload); jsonNote != "" {
			t.Logf("%s", strings.TrimPrefix(jsonNote, "\n"))
		}
	}
	t.Fatalf("%s", formatMultiFailureReport(propID, t.Name(), execRes.seed, failures))
}
