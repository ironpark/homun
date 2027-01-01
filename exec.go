package homun

import (
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun/internal/tape"
)

type runPayload struct {
	drawn         []drawnEntry
	novelty       []noveltyObs
	statefulMetas []tape.StatefulRunMeta
	replaySteps   []tape.ReplayStep
	logs          []string
	labels        map[string]int
	covers        map[string]coverEntry
	targets       map[string]float64
	always        map[string]int
	sometimes     map[string]bool
	failMsgs      []string
	panicVal      any
	panicStack    string
	cleanupErrs   []any
	htmlTimeline  func(title, replayToken, failure string) string
	traceJSON     func(title, replayToken, failure string) ([]byte, error)
}

type runOutcome struct {
	outcome            tape.Outcome
	sig                tape.FailureSig
	synctestDeadlocked bool
	maxDrawsHit        bool
	choices            []tape.Choice
	canonical          []uint64
	spans              []tape.Span
	repeats            []tape.RepeatMeta
	shrinkHints        []tape.ShrinkHint
	payload            runPayload
}

type runSingleOpts struct {
	trackNovelty      bool
	recordReplayTrace bool
}

// runSingle executes prop once on the caller's goroutine with sentinel panic isolation.
// If prop invokes runtime.Goexit (e.g., outer *testing.T.Fatal), onGoexit (if non-nil) is
// called directly inside the defer before the goroutine exits because Goexit cannot return.
func runSingle(outer testing.TB, propName string, src *tape.Source, prop func(*T), onGoexit func() string) runOutcome {
	return runSingleWithOpts(outer, propName, src, prop, onGoexit, runSingleOpts{})
}

func runSingleWithOpts(outer testing.TB, propName string, src *tape.Source, prop func(*T), onGoexit func() string, opts runSingleOpts) (res runOutcome) {
	h := newT(outer, propName, src)
	h.trackNovelty = opts.trackNovelty
	h.recordReplayTrace = opts.recordReplayTrace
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
		h.mu.Lock()
		res.synctestDeadlocked = h.synctestDeadlocked
		h.mu.Unlock()
		snap := h.takeSnapshot()
		labels, covers, targets, always, sometimes := h.snapshotStats()

		res.choices = src.Choices()
		res.canonical = src.RawValues()
		res.spans = src.Spans()
		res.repeats = src.Repeats()
		res.shrinkHints = src.ShrinkHints()
		res.payload.drawn = snap.drawn
		res.payload.novelty = snap.novelty
		res.payload.statefulMetas = snap.statefulMetas
		res.payload.replaySteps = snap.replaySteps
		res.payload.logs = snap.logs
		res.payload.labels = labels
		res.payload.covers = covers
		res.payload.targets = targets
		res.payload.always = always
		res.payload.sometimes = sometimes
		res.payload.htmlTimeline = snap.htmlTimeline
		res.payload.traceJSON = snap.traceJSON
		if overrunReason != "" {
			res.payload.failMsgs = append(res.payload.failMsgs, overrunReason)
		}
		res.payload.failMsgs = append(res.payload.failMsgs, snap.failMsgs...)
		bubbleErrs := h.takeBubbleCleanupErrs()
		if len(bubbleErrs) > 0 {
			res.payload.cleanupErrs = append(bubbleErrs, cOut.errors...)
		} else {
			res.payload.cleanupErrs = cOut.errors
		}

		// Handle cleanup failures/panics:
		//   - Body already Failed: preserve primary failure (cleanup errors attached above).
		//   - Cleanup panicked: ALWAYS promote to OutcomeFail (even after Discard or Overrun).
		//   - Body Overrun or Discarded (Assume/Skip): ignore non-panic cleanup assertions.
		//   - Body Passed: promote both cleanup assertions and cleanup panics to Fail.
		if res.outcome != tape.OutcomeFail {
			if cOut.panicked {
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:        snap.failID,
					Kind:      tape.FailurePanic,
					Location:  cOut.panicLoc,
					PanicType: cOut.panicType,
				}
				res.payload.panicVal = cOut.panicVal
				res.payload.panicStack = cOut.panicStack
			} else if res.outcome == tape.OutcomeOverrun || res.outcome == tape.OutcomeDiscard {
				// Keep OutcomeOverrun / OutcomeDiscard; do not promote non-panic cleanup assertions.
			} else if snap.failed {
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:       snap.failID,
					Kind:     tape.FailureAssert,
					Location: snap.failLoc,
				}
			} else if normalExit {
				if snap.skipped {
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
			failed, _, failID, failLoc := h.status()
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
				if strings.Contains(sig.Reason, "max draws") || strings.Contains(sig.Reason, "max steps") {
					res.maxDrawsHit = true
				}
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
			case tape.CapturedPanicSignal:
				res.outcome = tape.OutcomeFail
				res.sig = tape.FailureSig{
					ID:        failID,
					Kind:      tape.FailurePanic,
					Location:  sig.Location,
					PanicType: sig.PanicType,
				}
				res.payload.panicVal = sig.Val
				res.payload.panicStack = sig.Stack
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
		failed, skipped, failID, failLoc := h.status()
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

type shrinkJob struct {
	idx        int
	cand       []uint64
	goexitHint func() string
	resCh      chan shrinkJobResult
}

type shrinkJobResult struct {
	idx                int
	evalRes            tape.EvalResult
	synctestDeadlocked bool
	goexited           bool
}

// shrinkWorkerPool manages persistent per-worker fixtures for parallel shrinking
// without leaking goroutines or fixtures on setup panics or worker runtime.Goexit.
type shrinkWorkerPool struct {
	jobsCh  chan shrinkJob
	aborted atomic.Bool
	wg      sync.WaitGroup
}

func startShrinkWorkerPool(
	numWorkers int,
	outer testing.TB,
	propID string,
	limits tape.Limits,
	prop func(*T),
	workerPropFactory func() (func(*T), func()),
) (*shrinkWorkerPool, bool) {
	pool := &shrinkWorkerPool{
		jobsCh: make(chan shrinkJob, numWorkers),
	}
	readyCh := make(chan bool, numWorkers)

	for range numWorkers {
		pool.wg.Go(func() {
			workerProp := prop
			var workerCleanup func()
			if workerPropFactory != nil {
				setupOK := false
				setupDone := false
				defer func() {
					if !setupDone {
						readyCh <- false
					}
				}()
				func() {
					defer func() {
						if r := recover(); r != nil {
							setupOK = false
						}
					}()
					workerProp, workerCleanup = workerPropFactory()
					setupOK = true
				}()
				setupDone = true
				if !setupOK {
					readyCh <- false
					return
				}
				if workerCleanup != nil {
					defer func() {
						defer func() { _ = recover() }()
						workerCleanup()
					}()
				}
			}
			readyCh <- true

			for job := range pool.jobsCh {
				if pool.aborted.Load() {
					job.resCh <- shrinkJobResult{
						idx:     job.idx,
						evalRes: tape.EvalResult{Outcome: tape.OutcomeOverrun},
					}
					continue
				}
				func(j shrinkJob) {
					sent := false
					defer func() {
						if !sent {
							pool.aborted.Store(true)
							j.resCh <- shrinkJobResult{
								idx:      j.idx,
								evalRes:  tape.EvalResult{Outcome: tape.OutcomeOverrun},
								goexited: true,
							}
						}
					}()
					ss := tape.NewShrinkSource(j.cand, limits)
					r := runSingle(outer, propID, ss, workerProp, j.goexitHint)
					j.resCh <- shrinkJobResult{
						idx:                j.idx,
						synctestDeadlocked: r.synctestDeadlocked,
						evalRes: tape.EvalResult{
							Outcome:     r.outcome,
							Choices:     r.choices,
							Canonical:   r.canonical,
							Spans:       r.spans,
							ShrinkHints: r.shrinkHints,
							Sig:         r.sig,
							Payload:     r.payload,
						},
					}
					sent = true
				}(job)
			}
		})
	}

	allReady := true
	for range numWorkers {
		if !<-readyCh {
			allReady = false
		}
	}
	if !allReady {
		pool.close()
		return nil, false
	}
	return pool, true
}

func (p *shrinkWorkerPool) evalBatch(cands [][]uint64, goexitHint func() string) ([]tape.EvalResult, int) {
	out := make([]tape.EvalResult, len(cands))
	if len(cands) == 0 {
		return out, 0
	}
	if p.aborted.Load() {
		for i := range out {
			out[i] = tape.EvalResult{Outcome: tape.OutcomeOverrun}
		}
		return out, 0
	}
	resCh := make(chan shrinkJobResult, len(cands))
	for i, cand := range cands {
		p.jobsCh <- shrinkJob{idx: i, cand: cand, goexitHint: goexitHint, resCh: resCh}
	}
	deadlocks := 0
	for range len(cands) {
		jr := <-resCh
		out[jr.idx] = jr.evalRes
		if jr.synctestDeadlocked {
			deadlocks++
		}
	}
	return out, deadlocks
}

func (p *shrinkWorkerPool) close() {
	close(p.jobsCh)
	p.wg.Wait()
}

// shrinkFailure runs the unified Choice-Tape shrinker on an initial failing runOutcome.
// When cfg.workers > 1 (and not in synctest-deadlock mode), speculative candidate batches
// execute concurrently across a persistent worker pool (reusing sharedPool when provided)
// with per-worker fixture isolation.
func shrinkFailure(
	outer testing.TB,
	propID string,
	testName string,
	seed uint64,
	cfg config,
	initialOut runOutcome,
	prop func(*T),
	workerPropFactory func() (func(*T), func()),
	sharedPool *shrinkWorkerPool,
) tape.ShrinkResult {
	limits := tape.Limits{MaxDraws: cfg.maxDraws}
	var bestMu sync.Mutex
	bestCanon := initialOut.canonical
	bestChoices := initialOut.choices
	bestSpans := initialOut.spans
	goexitShrinkHint := func() string {
		if testName == "" {
			return ""
		}
		pat := formatGoTestRunPattern(testName)
		bestMu.Lock()
		bc, bs := bestChoices, bestSpans
		bestMu.Unlock()
		bestSoFarReplay := tape.EncodeReplay(propID, bc, bs)
		return fmt.Sprintf("\n  (occurred during shrinking; last known failing tape)\n  HOMUN_REPLAY=%s go test -run=%s\n  HOMUN_NO_CACHE=1 HOMUN_SEED=%d go test -run=%s",
			bestSoFarReplay, pat, seed, pat)
	}

	initial := tape.EvalResult{
		Outcome:   initialOut.outcome,
		Choices:   initialOut.choices,
		Canonical: initialOut.canonical,
		Spans:     initialOut.spans,
		Sig:       initialOut.sig,
		Payload:   initialOut.payload,
	}
	isDeadlock := initialOut.sig.ID == syncTestDeadlockFailureID || initialOut.synctestDeadlocked
	maxRuns := cfg.maxShrinks
	if isDeadlock && maxRuns > maxSyncTestDeadlockShrinks {
		maxRuns = maxSyncTestDeadlockShrinks
	}

	updateBest := func(ev tape.EvalResult) {
		if ev.Outcome == tape.OutcomeFail &&
			(cfg.shrinkAny || initial.Sig.Matches(ev.Sig)) {
			bestMu.Lock()
			if tape.ShortlexLess(ev.Canonical, bestCanon) {
				bestCanon = ev.Canonical
				bestChoices = ev.Choices
				bestSpans = ev.Spans
			}
			bestMu.Unlock()
		}
	}

	sCfg := tape.ShrinkConfig{
		MaxRuns:       maxRuns,
		MaxCandidates: cfg.maxCandidates,
		Timeout:       cfg.shrinkTimeout,
		AnyFailure:    cfg.shrinkAny,
	}

	if cfg.workers > 1 && !isDeadlock {
		pool := sharedPool
		owned := false
		if pool == nil || pool.aborted.Load() {
			var ok bool
			pool, ok = startShrinkWorkerPool(cfg.workers, outer, propID, limits, prop, workerPropFactory)
			if ok {
				owned = true
			}
		}
		if pool != nil {
			if owned {
				defer pool.close()
			}
			var deadlockCount atomic.Int32
			sCfg.Workers = cfg.workers
			sCfg.Aborted = func() bool {
				return pool.aborted.Load() || deadlockCount.Load() >= maxSyncTestDeadlockShrinks
			}
			sCfg.EvalBatch = func(cands [][]uint64) []tape.EvalResult {
				if pool.aborted.Load() || deadlockCount.Load() >= maxSyncTestDeadlockShrinks {
					out := make([]tape.EvalResult, len(cands))
					for i := range out {
						out[i] = tape.EvalResult{Outcome: tape.OutcomeOverrun}
					}
					return out
				}
				results, dls := pool.evalBatch(cands, goexitShrinkHint)
				if dls > 0 {
					deadlockCount.Add(int32(dls))
				}
				for _, ev := range results {
					updateBest(ev)
				}
				return results
			}
			return tape.Shrink(initial, sCfg, func(cand []uint64) tape.EvalResult {
				return sCfg.EvalBatch([][]uint64{cand})[0]
			})
		}
	}

	return tape.Shrink(initial, sCfg, func(cand []uint64) tape.EvalResult {
		ss := tape.NewShrinkSource(cand, limits)
		r := runSingle(outer, propID, ss, prop, goexitShrinkHint)
		ev := tape.EvalResult{
			Outcome:     r.outcome,
			Choices:     r.choices,
			Canonical:   r.canonical,
			Spans:       r.spans,
			ShrinkHints: r.shrinkHints,
			Sig:         r.sig,
			Payload:     r.payload,
		}
		updateBest(ev)
		return ev
	})
}

type collectedFailure struct {
	origOut   runOutcome
	shrinkRes tape.ShrinkResult
}

type checkExecution struct {
	passed          bool
	gaveUp          bool
	goexited        bool
	coverFailed     bool
	coverSig        string
	coverReport     string
	statsReport     string
	labelCounts     map[string]int
	coverCounts     map[string]int
	coverChecks     int
	alwaysCounts    map[string]int
	sometimesCounts map[string]int
	targetBest      map[string]float64
	seed            uint64
	checks          int
	discards        int
	covHits         int
	covBuckets      int
	covEdges        int
	noveltyHits     int
	cmpProgress     int
	corpusSize      int
	origOut         runOutcome
	shrinkRes       tape.ShrinkResult
	failures        []collectedFailure
}
