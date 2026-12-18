package stateful

import (
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/homun/internal/linearize"
)

// stepBarrier aligns active workers participating in step k to maximize concurrent overlap,
// while releasing immediately on cancelCh if any worker aborts early (zero deadlock risk).
type stepBarrier struct {
	rem     atomic.Int64
	release chan struct{}
}

func newStepBarrier(n int) *stepBarrier {
	b := &stepBarrier{release: make(chan struct{})}
	b.rem.Store(int64(n))
	return b
}

func (b *stepBarrier) wait(cancelCh <-chan struct{}) {
	if b.rem.Add(-1) == 0 {
		close(b.release)
		return
	}
	select {
	case <-b.release:
	case <-cancelCh:
	}
}

// workerRunState isolates all mutable worker state behind a mutex so that if AttemptTimeout
// or a synctest bubble deadlock fires while workers are still active, snapshotting never
// races with workers and late-waking workers cannot start additional Invoke calls.
type workerRunState[M any] struct {
	mu              sync.Mutex
	cancelled       bool
	completed       [][]linearize.Op[M]
	inFlight        []*linearize.Op[M]
	sutPanic        any
	sutPanicDesc    string
	sutPanicStack   string
	modelPanic      any
	modelPanicWhere string
	modelPanicStack string
	workerGoexit    bool
}

func copyWorkerSnapshot[M any](st *workerRunState[M], res *parallelAttempt[M]) (stuckWorkers []string) {
	st.mu.Lock()
	defer st.mu.Unlock()
	workers := len(st.completed)
	totalOps := 0
	for w := range workers {
		totalOps += len(st.completed[w])
		if st.inFlight[w] != nil {
			totalOps++
		}
	}
	allOps := make([]linearize.Op[M], 0, totalOps)
	for w := range workers {
		for _, op := range st.completed[w] {
			op.ID = len(allOps)
			allOps = append(allOps, op)
		}
		if inf := st.inFlight[w]; inf != nil {
			op := *inf
			op.ID = len(allOps)
			allOps = append(allOps, op)
			stuckWorkers = append(stuckWorkers, fmt.Sprintf("W%d:%s", w, op.Desc))
		}
	}
	res.ops = allOps
	res.sutPanic = st.sutPanic
	res.sutPanicDesc = st.sutPanicDesc
	res.sutPanicStack = st.sutPanicStack
	res.modelPanic = st.modelPanic
	res.modelPanicWhere = st.modelPanicWhere
	res.modelPanicStack = st.modelPanicStack
	res.workerGoexit = st.workerGoexit
	return stuckWorkers
}

func runWorkersAndCheck[S any, M any](
	cfg ParallelConfig[S, M],
	attemptTimeout time.Duration,
	sut S,
	prefixModel M,
	workerPlans [][]drawnStep[S, M],
	inSyncTest bool,
	activeState **workerRunState[M],
	res *parallelAttempt[M],
) {
	workers := len(workerPlans)
	st := &workerRunState[M]{
		completed: make([][]linearize.Op[M], workers),
		inFlight:  make([]*linearize.Op[M], workers),
	}
	if activeState != nil {
		*activeState = st
	}

	// Build per-step barriers so fast concurrent operations align and actually overlap in time.
	maxSteps := 0
	for _, wp := range workerPlans {
		if len(wp) > maxSteps {
			maxSteps = len(wp)
		}
	}
	barriers := make([]*stepBarrier, maxSteps)
	for stepIdx := range maxSteps {
		participants := 0
		for _, wp := range workerPlans {
			if len(wp) > stepIdx {
				participants++
			}
		}
		if participants >= 2 {
			barriers[stepIdx] = newStepBarrier(participants)
		}
	}

	var (
		seq        atomic.Int64
		wg         sync.WaitGroup
		cancelOnce sync.Once
		cancelCh   = make(chan struct{})
	)
	cancelAll := func() {
		st.mu.Lock()
		st.cancelled = true
		st.mu.Unlock()
		cancelOnce.Do(func() { close(cancelCh) })
	}

	for w := range workers {
		plan := workerPlans[w]
		if len(plan) == 0 {
			continue
		}
		wg.Add(1)
		go func(workerID int, steps []drawnStep[S, M]) {
			finished := false

			// Top-level defer ALWAYS releases barriers and catches unexpected worker
			// runtime.Goexit() so no history is silently lost.
			defer func() {
				if !finished {
					cancelAll()
					st.mu.Lock()
					if inf := st.inFlight[workerID]; inf != nil {
						st.completed[workerID] = append(st.completed[workerID], *inf)
						st.inFlight[workerID] = nil
					}
					if st.sutPanic == nil && st.modelPanic == nil {
						st.workerGoexit = true
					}
					st.mu.Unlock()
				}
				wg.Done()
			}()

			for stepIdx, ds := range steps {
				if b := barriers[stepIdx]; b != nil {
					b.wait(cancelCh)
				}

				// Atomically check cancellation and register inFlight under st.mu so once
				// AttemptTimeout or another worker aborts, ZERO additional Invoke calls start.
				st.mu.Lock()
				if st.cancelled {
					st.mu.Unlock()
					finished = true
					return
				}
				callSeq := seq.Add(1)
				st.inFlight[workerID] = &linearize.Op[M]{
					Worker:     workerID,
					CallSeq:    callSeq,
					Incomplete: true,
					Desc:       ds.actDesc,
				}
				st.mu.Unlock()

				var obs Observation[M]
				if pval, stack, ok := guardRecover(func() { obs = ds.act.Invoke(sut) }); ok {
					cancelAll()
					st.mu.Lock()
					st.inFlight[workerID] = nil
					if rmp, isRulePanic := pval.(ruleModelPanic); isRulePanic {
						if st.modelPanic == nil {
							st.modelPanic = rmp.val
							st.modelPanicWhere = rmp.where
							st.modelPanicStack = rmp.stack
						}
						st.mu.Unlock()
						finished = true
						return
					}
					st.completed[workerID] = append(st.completed[workerID], linearize.Op[M]{
						Worker:     workerID,
						CallSeq:    callSeq,
						Incomplete: true,
						Desc:       ds.actDesc,
					})
					if st.sutPanic == nil {
						st.sutPanic = pval
						st.sutPanicDesc = ds.actDesc
						st.sutPanicStack = stack
					}
					st.mu.Unlock()
					finished = true
					return
				}
				retSeq := seq.Add(1)

				// Clear inFlight immediately after Invoke returns so slow Observation.String()
				// formatting is never misclassified as an in-flight SUT deadlock.
				st.mu.Lock()
				st.inFlight[workerID] = nil
				if obs == nil {
					if st.modelPanic == nil {
						st.modelPanic = "nil Observation returned from Invoke"
						st.modelPanicWhere = ds.actDesc + ".Invoke"
					}
					st.mu.Unlock()
					cancelAll()
					finished = true
					return
				}
				st.mu.Unlock()

				var obsDesc string
				if pval, stack, ok := guardRecover(func() { obsDesc = obs.String() }); ok {
					cancelAll()
					st.mu.Lock()
					if st.modelPanic == nil {
						st.modelPanic = pval
						st.modelPanicWhere = ds.actDesc + ".Observation.String"
						st.modelPanicStack = stack
					}
					st.mu.Unlock()
					finished = true
					return
				}

				indet := false
				if ic, ok := obs.(indeterminateChecker); ok && ic.isIndeterminate() {
					indet = true
				}
				op := linearize.Op[M]{
					Worker:     workerID,
					CallSeq:    callSeq,
					ReturnSeq:  retSeq,
					Incomplete: indet,
					Desc:       formatStep(ds.actDesc, obsDesc),
					Step:       obs.Step,
				}
				if indet {
					op.ReturnSeq = 0
				}

				st.mu.Lock()
				st.completed[workerID] = append(st.completed[workerID], op)
				st.mu.Unlock()
			}
			finished = true
		}(w, plan)
	}

	timedOut := false
	var doneCh chan struct{}
	if !inSyncTest && attemptTimeout > 0 {
		doneCh = make(chan struct{})
		go func() {
			wg.Wait()
			close(doneCh)
		}()
		timer := time.NewTimer(attemptTimeout)
		select {
		case <-doneCh:
			timer.Stop()
		case <-timer.C:
			// Double-check doneCh in case both channels became ready simultaneously.
			select {
			case <-doneCh:
			default:
				timedOut = true
				cancelAll()
			}
		}
	} else {
		wg.Wait()
	}

	stuckWorkers := copyWorkerSnapshot(st, res)

	if timedOut {
		if len(stuckWorkers) > 0 {
			res.workerTimeout = fmt.Sprintf("exceeded AttemptTimeout (%s); stuck in-flight: %s", attemptTimeout, strings.Join(stuckWorkers, ", "))
		} else {
			res.workerTimeout = fmt.Sprintf("exceeded AttemptTimeout (%s)", attemptTimeout)
		}
		// Always wait briefly for stuck workers to exit before CloseSUT runs (invoking optional
		// AbortSUT concurrently inside the same grace window so a blocking AbortSUT cannot hang
		// forever). If either workers or AbortSUT fail to finish within grace, skip CloseSUT so
		// resource teardown never races with active worker Invoke calls.
		grace := attemptTimeout
		if grace > maxCloseGraceTimeout {
			grace = maxCloseGraceTimeout
		}
		var abortDone <-chan hookRunOutcome
		if cfg.AbortSUT != nil {
			abortDone = runHookAsync(func() { cfg.AbortSUT(sut) })
		}
		if doneCh != nil {
			joinTimer := time.NewTimer(grace)
			defer joinTimer.Stop()

			workersJoined := false
			abortFinished := abortDone == nil
			for !workersJoined || !abortFinished {
				var waitWorkers <-chan struct{}
				if !workersJoined {
					waitWorkers = doneCh
				}
				var waitAbort <-chan hookRunOutcome
				if !abortFinished {
					waitAbort = abortDone
				}
				select {
				case <-waitWorkers:
					workersJoined = true
				case out := <-waitAbort:
					abortFinished = true
					if out.goexit {
						res.abortPanic = "runtime.Goexit()"
					} else if out.panicVal != nil {
						res.abortPanic = out.panicVal
					}
				case <-joinTimer.C:
					if cfg.AbortSUT != nil {
						res.abortIncomplete = true
					}
					res.skipClose = true
					return
				}
			}
		}
		return
	}

	if res.sutPanic != nil || res.modelPanic != nil || res.workerGoexit {
		return
	}

	// Preferred quiescent final-state verification: capture snapshot ONCE before CloseSUT,
	// producing a non-nil pure closure that never touches `sut` so linearize.Check can run
	// outside synctest bubbles with real wall-clock LinearizeTimeout.
	if cfg.FinalSnapshot != nil {
		var fn func(M) error
		if pval, stack, ok := guardRecover(func() { fn = cfg.FinalSnapshot(sut) }); ok {
			res.modelPanic = pval
			res.modelPanicWhere = "ParallelConfig.FinalSnapshot"
			res.modelPanicStack = stack
			return
		}
		if fn == nil {
			res.modelPanic = "ParallelConfig.FinalSnapshot returned nil check function"
			res.modelPanicWhere = "ParallelConfig.FinalSnapshot"
			return
		}
		res.finalCheck = fn
		if !inSyncTest {
			res.linRes = linearize.Check(res.ops, cfg.linearizeConfig(prefixModel, res.finalCheck, cfg.LinearizeTimeout))
			res.linChecked = true
		}
		return
	}

	// Legacy live-SUT CheckInvariant path (must run before CloseSUT while sut is alive).
	if cfg.CheckInvariant != nil || !inSyncTest {
		timeout := cfg.LinearizeTimeout
		if inSyncTest {
			timeout = -1
		}
		var finalCheck func(M) error
		if cfg.CheckInvariant != nil {
			finalCheck = func(finalM M) error {
				return cfg.CheckInvariant(sut, finalM)
			}
		}
		res.linRes = linearize.Check(res.ops, cfg.linearizeConfig(prefixModel, finalCheck, timeout))
		res.linChecked = true
	}
}
