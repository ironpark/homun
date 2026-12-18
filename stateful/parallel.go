package stateful

import (
	"fmt"
	"math"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/linearize"
	"github.com/ironpark/homun/internal/tape"
)

const (
	defaultWorkers          = 2
	defaultMaxParallelSteps = 6
	defaultParallelRetries  = 5
	defaultAttemptTimeout   = 5 * time.Second
	maxCloseGraceTimeout    = 250 * time.Millisecond
)

// ParallelConfig configures concurrent linearizability testing via RunParallel.
// It embeds Config[S, M] so the exact same Action/Observation specification drives
// both sequential Run and concurrent RunParallel.
//
// Parallel contracts:
//   - MaxSteps from embedded Config is ignored; use MaxPrefixSteps and MaxParallelSteps instead.
//   - Prefix actions run sequentially first and advance the reference model. Worker action
//     generators and Pre checks are evaluated against the post-prefix model snapshot (as a
//     generation hint), and steps with Pre == false are skipped before worker execution.
//   - Concurrent actions must be total operations (domain errors/empty results encoded inside
//     Observation rather than panicking when another worker races ahead).
//   - On each ParallelRetries retry (attempt >= 1), prefix and worker actions are re-drawn
//     from their recorded per-step choice sub-tapes against the fresh retry's model so
//     stateful.Bundle[T] handles bind to the current retry's SUT. Within an attempt, Action
//     values must remain immutable and Observation.Step must not mutate captured state across
//     linearizer backtracking branches.
//   - FinalSnapshot (preferred over CheckInvariant for parallel final-state verification) is
//     invoked ONCE at quiescence before CloseSUT and must return a non-nil pure func(M) error
//     closure that does not touch the SUT. This allows linearizability search to run outside
//     synctest bubbles with real wall-clock LinearizeTimeout and zero side-effect risk.
//   - When both CheckInvariant and FinalSnapshot are set, CheckInvariant runs at init/prefix
//     and FinalSnapshot runs for the quiescent parallel final check.
//   - When UseSyncTest is true, CloseSUT must stop and join any background goroutines created
//     by the SUT before returning so the synctest.Test bubble exits cleanly.
//   - When UseSyncTest is false, AttemptTimeout bounds the concurrent worker phase (catching
//     mutex/channel deadlocks without hanging `go test`). Prefix deadlocks and sync.Mutex
//     deadlocks inside a synctest bubble are not covered by AttemptTimeout.
type ParallelConfig[S any, M any] struct {
	Config[S, M]

	Workers           int                         // Concurrent goroutines in parallel phase (default 2, min 2).
	MaxPrefixSteps    int                         // Sequential prefix steps before parallel phase (0 = no prefix).
	MaxParallelSteps  int                         // Max steps per worker in parallel phase (default 6).
	ParallelRetries   int                         // Fresh-SUT executions per plan during exploration (default 5).
	ShrinkRetries     int                         // Fresh-SUT executions per plan during shrink/replay (default max(ParallelRetries*4, 25)).
	CloneModel        func(M) M                   // Required: deep-copies model state per search branch.
	EqualModel        func(a, b M) bool           // Optional: enables linearizability failed-state cache.
	HashModel         func(M) uint64              // Optional: bucket hash paired with EqualModel.
	FinalSnapshot     func(sut S) func(m M) error // Optional: captures quiescent SUT state once and returns a non-nil pure final-model check.
	MaxLinearizeNodes int                         // Optional: linearizability node cap (default 200_000).
	LinearizeTimeout  time.Duration               // Optional: wall-clock search timeout (default 5s).
	AttemptTimeout    time.Duration               // Optional: non-synctest worker deadlock watchdog timeout (default 5s; <0 disables).
	AbortSUT          func(sut S)                 // Optional: concurrency-safe hook invoked on AttemptTimeout to unblock stuck workers before joining & CloseSUT.
	MaxUnknownRatio   float64                     // Optional: RunParallel fails if unknown/total attempts exceeds this ratio in (0, 1].
	UseSyncTest       bool                        // Run each attempt in a fresh Go 1.27 testing/synctest bubble (also honored when set on embedded Config.UseSyncTest).
}

func (cfg ParallelConfig[S, M]) useSyncTest() bool {
	return cfg.UseSyncTest || cfg.Config.UseSyncTest
}

type validatedParallelConfig[S any, M any] struct {
	vc               validatedConfig[S, M]
	workers          int
	maxPrefixSteps   int
	maxParallelSteps int
	retries          int
	shrinkRetries    int
	attemptTimeout   time.Duration
}

func validateParallelConfig[S any, M any](cfg ParallelConfig[S, M]) validatedParallelConfig[S, M] {
	vc := validateConfig(cfg.Config)
	if cfg.CloneModel == nil {
		panic("stateful: ParallelConfig.CloneModel must not be nil")
	}
	workers := cfg.Workers
	if workers <= 0 {
		workers = defaultWorkers
	}
	if workers < 2 {
		panic(fmt.Sprintf("stateful: ParallelConfig.Workers (%d) must be >= 2", workers))
	}
	maxPrefix := cfg.MaxPrefixSteps
	if maxPrefix < 0 {
		panic(fmt.Sprintf("stateful: ParallelConfig.MaxPrefixSteps (%d) must be >= 0", maxPrefix))
	}
	maxPar := cfg.MaxParallelSteps
	if maxPar <= 0 {
		maxPar = defaultMaxParallelSteps
	}
	retries := cfg.ParallelRetries
	if retries <= 0 {
		retries = defaultParallelRetries
	}
	shrinkRetries := cfg.ShrinkRetries
	if shrinkRetries <= 0 {
		shrinkRetries = max(retries*4, 25)
	}
	attemptTimeout := cfg.AttemptTimeout
	if attemptTimeout == 0 {
		attemptTimeout = defaultAttemptTimeout
	}
	if math.IsNaN(cfg.MaxUnknownRatio) || cfg.MaxUnknownRatio < 0 || cfg.MaxUnknownRatio > 1 {
		panic(fmt.Sprintf("stateful: ParallelConfig.MaxUnknownRatio (%v) must be in [0, 1]", cfg.MaxUnknownRatio))
	}
	return validatedParallelConfig[S, M]{
		vc:               vc,
		workers:          workers,
		maxPrefixSteps:   maxPrefix,
		maxParallelSteps: maxPar,
		retries:          retries,
		shrinkRetries:    shrinkRetries,
		attemptTimeout:   attemptTimeout,
	}
}

type parallelStats struct {
	totalAttempts atomic.Int64
	unknowns      atomic.Int64
}

type parallelAttempt[M any] struct {
	prefixLogs          []string
	ops                 []linearize.Op[M]
	prefixModel         M
	finalCheck          func(M) error
	linRes              linearize.Result[M]
	linChecked          bool
	prefixSpecErr       error
	prefixSpecName      string
	prefixStepDesc      string
	prefixIndeterminate bool
	rebindFailed        bool
	rebindPreSkipped    int
	initInvErr          error
	prefixInvErr        error
	sutPanic            any
	sutPanicStack       string
	sutPanicDesc        string
	workerGoexit        bool
	bubbleDeadlock      string
	workerTimeout       string
	abortPanic          any
	abortIncomplete     bool
	skipClose           bool
	closePanic          any
	closeGoexit         bool
	closeBlocked        bool
	modelPanic          any
	modelPanicWhere     string
	modelPanicStack     string
}

// RunParallel executes concurrent linearizability testing using the same Action/Observation
// specification as sequential Run.
//
// Because concurrent interleavings are non-deterministic, RunParallel disables the out-of-tree
// local failure cache by default (prepend WithNoCache; callers may override via opts).
func RunParallel[S any, M any](t *testing.T, cfg ParallelConfig[S, M], opts ...homun.Option) {
	t.Helper()
	var stats parallelStats
	prop := parallelProperty(t, cfg, &stats)
	if cfg.EqualModel == nil {
		t.Logf("homun: RunParallel: EqualModel is nil (failed-state memoization cache disabled); set EqualModel/HashModel for faster linearizability search")
	}

	// Report Unknown statistics in defer so even Fatal/discard-exhausted exits show why they stopped.
	defer func() {
		unk := stats.unknowns.Load()
		tot := stats.totalAttempts.Load()
		if unk == 0 {
			return
		}
		ratio := float64(unk) / float64(max(tot, 1))
		hint := "consider increasing MaxLinearizeNodes or LinearizeTimeout"
		if cfg.EqualModel == nil {
			hint = "EqualModel is nil — set EqualModel/HashModel to enable memoization, or increase MaxLinearizeNodes"
		}
		if !t.Failed() && cfg.MaxUnknownRatio > 0 && ratio > cfg.MaxUnknownRatio {
			t.Errorf("homun: RunParallel exceeded MaxUnknownRatio: %d/%d attempts (%.1f%% > %.1f%%) returned Unknown (%s)",
				unk, tot, ratio*100, cfg.MaxUnknownRatio*100, hint)
		} else {
			t.Logf("homun: RunParallel encountered %d/%d Unknown linearizability check(s) (%.1f%%); %s",
				unk, tot, ratio*100, hint)
		}
	}()

	allOpts := make([]homun.Option, 0, len(opts)+1)
	allOpts = append(allOpts, homun.WithNoCache())
	allOpts = append(allOpts, opts...)
	homun.Check(t, prop, allOpts...)
}

// ParallelProperty builds a homun property function for concurrent linearizability testing
// without testing/synctest (suitable for homun.Run, homun.Fuzz, or homun.Replay).
// Note: ParallelConfig.MaxUnknownRatio is enforced by RunParallel only.
// When UseSyncTest is true, use ParallelPropertyWithT(t, cfg) or RunParallel(t, cfg, opts...).
func ParallelProperty[S any, M any](cfg ParallelConfig[S, M]) func(t *homun.T) {
	if cfg.useSyncTest() {
		panic("stateful.ParallelProperty: UseSyncTest requires ParallelPropertyWithT(t, cfg) or RunParallel(t, cfg, ...)")
	}
	return parallelProperty(nil, cfg, nil)
}

// ParallelPropertyWithT builds a homun property function bound to outerT so UseSyncTest
// properties can also be passed directly to homun.Replay(t, rep, stateful.ParallelPropertyWithT(t, cfg)).
// Note: ParallelConfig.MaxUnknownRatio is enforced by RunParallel only.
func ParallelPropertyWithT[S any, M any](outerT *testing.T, cfg ParallelConfig[S, M]) func(t *homun.T) {
	return parallelProperty(outerT, cfg, nil)
}

// runInSyncTestBubble runs fn inside a Go 1.27 testing/synctest bubble while recovering
// bubble deadlock panics (which synctest raises on the CALLING goroutine outside fn) and
// snapshotting active worker state so deadlock reports include the full in-flight timeline.
func runInSyncTestBubble[M any](
	outerT *testing.T,
	activeState **workerRunState[M],
	res *parallelAttempt[M],
	fn func(),
) {
	defer func() {
		if r := recover(); r != nil {
			if isBubbleDeadlock(r) {
				res.bubbleDeadlock = fmt.Sprint(r)
				if activeState != nil && *activeState != nil {
					copyWorkerSnapshot(*activeState, res)
				}
				return
			}
			res.sutPanic = r
			res.sutPanicDesc = "synctest.Test"
			res.sutPanicStack = trimStack(string(debug.Stack()))
		}
	}()
	synctest.Test(outerT, func(_ *testing.T) {
		fn()
	})
}

type hookRunOutcome struct {
	panicVal any
	goexit   bool
}

// closeSUTSafe closes sut. In non-synctest mode with AttemptTimeout > 0, CloseSUT is always
// bounded on a separate goroutine so a lock-contending CloseSUT (whether workers timed out or
// leaked a mutex before returning) cannot hang `go test`. Goexit inside CloseSUT is also
// detected immediately instead of blocking until AttemptTimeout.
func closeSUTSafe[S any, M any](closeFn func(S), sut S, inSyncTest, timedOut bool, attemptTimeout time.Duration, res *parallelAttempt[M]) {
	if closeFn == nil || res.skipClose {
		return
	}
	if inSyncTest || attemptTimeout <= 0 {
		if pval, _, ok := guardRecover(func() { closeFn(sut) }); ok {
			res.closePanic = pval
		}
		return
	}

	grace := attemptTimeout
	if timedOut && grace > maxCloseGraceTimeout {
		grace = maxCloseGraceTimeout
	}
	done := make(chan hookRunOutcome, 1)
	go func() {
		completed := false
		defer func() {
			if !completed {
				done <- hookRunOutcome{goexit: true}
			}
		}()
		if pval, _, ok := guardRecover(func() { closeFn(sut) }); ok {
			completed = true
			done <- hookRunOutcome{panicVal: pval}
			return
		}
		completed = true
		done <- hookRunOutcome{}
	}()
	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case out := <-done:
		if out.goexit {
			res.closeGoexit = true
		} else if out.panicVal != nil {
			res.closePanic = out.panicVal
		}
	case <-timer.C:
		res.closeBlocked = true
	}
}

func parallelProperty[S any, M any](outerT *testing.T, cfg ParallelConfig[S, M], stats *parallelStats) func(t *homun.T) {
	vpc := validateParallelConfig(cfg)
	if cfg.useSyncTest() && outerT == nil {
		panic("stateful: ParallelConfig.UseSyncTest requires a non-nil *testing.T")
	}

	return func(t *homun.T) {
		targetRetries := vpc.retries
		if t.Replaying() {
			targetRetries = vpc.shrinkRetries
		}

		// Attempt 0: execute prefix live while drawing prefix steps from the Choice-Tape
		// so state-aware Gen(m) and worker Pre(m) observe the true post-prefix model state.
		var (
			plannedSteps int
			prefixPlan   []drawnStep[S, M]
			workerPlans  [][]drawnStep[S, M]
			attempt0     parallelAttempt[M]
			activeState0 *workerRunState[M]
			ctrlSignal   any
		)

		runAttempt0 := func(inSyncTest bool) {
			var (
				sut      S
				sutReady bool
			)
			defer func() {
				if sutReady {
					closeSUTSafe(cfg.CloseSUT, sut, inSyncTest, attempt0.workerTimeout != "", vpc.attemptTimeout, &attempt0)
				}
			}()
			defer func() {
				if r := recover(); r != nil {
					if tape.IsControlSignal(r) {
						ctrlSignal = r
						return
					}
					if isBubbleDeadlock(r) {
						attempt0.bubbleDeadlock = fmt.Sprint(r)
						return
					}
					attempt0.sutPanic = r
					if inSyncTest {
						attempt0.sutPanicDesc = "synctest.Test"
					} else {
						attempt0.sutPanicDesc = "parallel harness"
					}
					attempt0.sutPanicStack = trimStack(string(debug.Stack()))
				}
			}()

			if pval, stack, ok := guardRecover(func() { sut = cfg.NewSUT() }); ok {
				attempt0.sutPanic = pval
				attempt0.sutPanicDesc = "Config.NewSUT"
				attempt0.sutPanicStack = stack
				return
			}
			sutReady = true

			var model M
			if pval, stack, ok := guardRecover(func() { model = cfg.NewModel() }); ok {
				attempt0.modelPanic = pval
				attempt0.modelPanicWhere = "Config.NewModel"
				attempt0.modelPanicStack = stack
				return
			}

			if cfg.CheckInvariant != nil {
				var invErr error
				if pval, stack, ok := guardRecover(func() { invErr = cfg.CheckInvariant(sut, model) }); ok {
					attempt0.modelPanic = pval
					attempt0.modelPanicWhere = "CheckInvariant(init)"
					attempt0.modelPanicStack = stack
					return
				}
				if invErr != nil {
					attempt0.initInvErr = invErr
					return
				}
			}
			if cfg.AfterStep != nil {
				if pval, stack, ok := guardRecover(func() { cfg.AfterStep(t, sut, model) }); ok {
					if tape.IsControlSignal(pval) {
						panic(pval)
					}
					attempt0.modelPanic = pval
					attempt0.modelPanicWhere = "Config.AfterStep(init)"
					attempt0.modelPanicStack = stack
					return
				}
			}

			// Draw & execute sequential prefix live, advancing `model` step-by-step.
			if vpc.maxPrefixSteps > 0 {
				var prefixAborted bool
				t.Repeat(0, vpc.maxPrefixSteps, func(s *homun.Source, _ int) bool {
					ds := drawStep(t, s, cfg.Config, vpc.vc, model, true)
					plannedSteps++
					if !ds.preOK {
						return true
					}
					prefixPlan = append(prefixPlan, ds)
					if stop := execPrefixStep(cfg, sut, &model, ds, &attempt0); stop {
						prefixAborted = true
						return false
					}
					if cfg.AfterStep != nil {
						if pval, stack, ok := guardRecover(func() { cfg.AfterStep(t, sut, model) }); ok {
							if tape.IsControlSignal(pval) {
								panic(pval)
							}
							attempt0.modelPanic = pval
							attempt0.modelPanicWhere = fmt.Sprintf("Config.AfterStep(prefix: %s)", ds.actDesc)
							attempt0.modelPanicStack = stack
							prefixAborted = true
							return false
						}
					}
					return true
				})
				if prefixAborted {
					return
				}
			}

			attempt0.prefixModel = model

			// Draw worker plans using the TRUE post-prefix model snapshot, filtering Pre == false!
			workerPlans = make([][]drawnStep[S, M], vpc.workers)
			for w := range vpc.workers {
				t.Repeat(0, vpc.maxParallelSteps, func(s *homun.Source, _ int) bool {
					ds := drawStep(t, s, cfg.Config, vpc.vc, model, true)
					plannedSteps++
					if !ds.preOK {
						return true
					}
					workerPlans[w] = append(workerPlans[w], ds)
					return true
				})
			}

			// Execute attempt 0's parallel phase directly on `sut`.
			runWorkersAndCheck(cfg, vpc.attemptTimeout, sut, model, workerPlans, inSyncTest, &activeState0, &attempt0)
		}

		if cfg.useSyncTest() {
			runInSyncTestBubble(outerT, &activeState0, &attempt0, func() {
				runAttempt0(true)
			})
		} else {
			runAttempt0(false)
		}
		if ctrlSignal != nil {
			// If a discard/skip control signal (e.g. Assume(false)) triggered teardown and CloseSUT
			// panicked, Goexited, or blocked, report the teardown failure rather than discarding it.
			// Primary FailNow / Overrun signals keep precedence while logging teardown context.
			_, isFailNow := ctrlSignal.(tape.FailNowSignal)
			_, isOverrun := ctrlSignal.(tape.OverrunSignal)
			if !isFailNow && !isOverrun {
				if attempt0.closePanic != nil {
					t.FailureID("stateful:parallel:close_panic")
					t.Fatalf("stateful parallel CloseSUT panic: %v\nprefix:\n%s",
						attempt0.closePanic, formatPrefixLogs(attempt0.prefixLogs))
				}
				if attempt0.closeGoexit {
					t.FailureID("stateful:parallel:close_goexit")
					t.Fatalf("stateful parallel CloseSUT exited via runtime.Goexit\nprefix:\n%s",
						formatPrefixLogs(attempt0.prefixLogs))
				}
				if attempt0.closeBlocked {
					t.FailureID("stateful:parallel:deadlock")
					t.Fatalf("stateful parallel CloseSUT blocked past timeout (likely waiting on leaked lock; goroutine leaked)\nprefix:\n%s",
						formatPrefixLogs(attempt0.prefixLogs))
				}
			} else if attempt0.closePanic != nil {
				t.Logf("stateful parallel CloseSUT panic during teardown: %v", attempt0.closePanic)
			}
			panic(ctrlSignal)
		}

		allUnknown := true
		handleAttempt := func(attemptIdx int, res *parallelAttempt[M]) {
			// Check CloseSUT teardown failures BEFORE prefixIndeterminate early return so a
			// CloseSUT panic/Goexit/deadlock is never swallowed as a discard.
			if res.prefixIndeterminate || res.rebindFailed {
				if res.closePanic != nil {
					t.FailureID("stateful:parallel:close_panic")
					t.Fatalf("stateful parallel CloseSUT panic: %v\nprefix:\n%s",
						res.closePanic, formatPrefixLogs(res.prefixLogs))
				}
				if res.closeGoexit {
					t.FailureID("stateful:parallel:close_goexit")
					t.Fatalf("stateful parallel CloseSUT exited via runtime.Goexit\nprefix:\n%s",
						formatPrefixLogs(res.prefixLogs))
				}
				if res.closeBlocked {
					t.FailureID("stateful:parallel:deadlock")
					t.Fatalf("stateful parallel CloseSUT blocked past timeout (likely waiting on leaked lock; goroutine leaked)\nprefix:\n%s",
						formatPrefixLogs(res.prefixLogs))
				}
				if res.rebindFailed {
					t.Label("parallel:rebind_mismatch")
				}
				// Prefix hit an indeterminate/ambiguous outcome or retry rebinding could not
				// reproduce the attempt-0 choice structure; leave allUnknown unchanged so an
				// inconclusive retry never approves an Unknown attempt as Linearizable.
				return
			}
			if res.rebindPreSkipped > 0 {
				t.Label("parallel:rebind_pre_skip")
			}
			// Finish linearize.Check outside synctest bubble (real wall-clock timeout) when deferred.
			if !res.linChecked &&
				res.bubbleDeadlock == "" &&
				res.workerTimeout == "" &&
				!res.closeBlocked &&
				!res.closeGoexit &&
				res.modelPanic == nil &&
				res.sutPanic == nil &&
				!res.workerGoexit &&
				res.closePanic == nil &&
				res.initInvErr == nil &&
				res.prefixSpecErr == nil &&
				res.prefixInvErr == nil {
				res.linRes = linearize.Check(res.ops, linearize.Config[M]{
					InitModel:  res.prefixModel,
					CloneModel: cfg.CloneModel,
					EqualModel: cfg.EqualModel,
					HashModel:  cfg.HashModel,
					MaxNodes:   cfg.MaxLinearizeNodes,
					Timeout:    cfg.LinearizeTimeout,
					FinalCheck: res.finalCheck,
				})
				res.linChecked = true
			}

			closeSuffix := ""
			if res.abortPanic != nil {
				closeSuffix += fmt.Sprintf("\nAbortSUT panic: %v", res.abortPanic)
			}
			if res.abortIncomplete {
				closeSuffix += "\nAbortSUT did not unblock stuck workers within grace timeout; CloseSUT skipped to avoid race"
			} else if res.skipClose {
				closeSuffix += "\nCloseSUT skipped because stuck workers did not exit within grace timeout (provide ParallelConfig.AbortSUT to unblock stuck workers)"
			}
			if res.closePanic != nil {
				closeSuffix += fmt.Sprintf("\nCloseSUT panic: %v", res.closePanic)
			}
			if res.closeGoexit {
				closeSuffix += "\nCloseSUT exited via runtime.Goexit"
			}
			if res.closeBlocked {
				closeSuffix += "\nCloseSUT also blocked past grace timeout (likely waiting on leaked lock; goroutine leaked)"
			}

			attachTimeline := func(res *parallelAttempt[M]) {
				prefixCopy := slices.Clone(res.prefixLogs)
				opsCopy := slices.Clone(res.ops)
				checked := res.linChecked
				linRes := res.linRes
				t.AttachHTMLTimeline(func(title string) string {
					return linearize.FormatHTMLTimeline(title, prefixCopy, opsCopy, checked, linRes)
				})
				t.AttachTraceJSON(func(title, replayToken, failure string) ([]byte, error) {
					return linearize.MarshalTraceJSON(title, replayToken, failure, opsCopy, checked, linRes)
				})
			}

			if res.bubbleDeadlock != "" {
				attachTimeline(res)
				t.FailureID("stateful:parallel:deadlock")
				t.Fatalf("stateful parallel deadlock in synctest bubble: %s\nprefix:\n%s\ntimeline:\n%s%s",
					res.bubbleDeadlock, formatPrefixLogs(res.prefixLogs), linearize.FormatTimeline(res.ops), closeSuffix)
			}
			if res.workerTimeout != "" {
				attachTimeline(res)
				panicSuffix := ""
				if res.sutPanic != nil {
					panicSuffix = fmt.Sprintf("\nSUT panic also observed in %s: %v", res.sutPanicDesc, res.sutPanic)
				}
				t.FailureID("stateful:parallel:deadlock")
				t.Fatalf("stateful parallel worker timeout/deadlock (%s)\nprefix:\n%s\ntimeline:\n%s%s%s",
					res.workerTimeout, formatPrefixLogs(res.prefixLogs), linearize.FormatTimeline(res.ops), panicSuffix, closeSuffix)
			}
			if res.modelPanic != nil {
				t.FailureID("stateful:parallel:model_panic")
				t.Fatalf("stateful parallel model/harness panic in %s: %v\n%s%s",
					res.modelPanicWhere, res.modelPanic, res.modelPanicStack, closeSuffix)
			}
			if res.workerGoexit {
				attachTimeline(res)
				t.FailureID("stateful:parallel:worker_goexit")
				t.Fatalf("stateful parallel worker exited via runtime.Goexit\nprefix:\n%s\ntimeline:\n%s%s",
					formatPrefixLogs(res.prefixLogs), linearize.FormatTimeline(res.ops), closeSuffix)
			}
			if res.sutPanic != nil {
				attachTimeline(res)
				t.FailureID("stateful:parallel:sut_panic")
				t.Fatalf("stateful parallel SUT panic in %s: %v\n%s\nprefix:\n%s\ntimeline:\n%s%s",
					res.sutPanicDesc, res.sutPanic, res.sutPanicStack,
					formatPrefixLogs(res.prefixLogs), linearize.FormatTimeline(res.ops), closeSuffix)
			}
			if res.initInvErr != nil {
				t.FailureID("stateful:parallel:invariant:init")
				t.Fatalf("stateful parallel initial invariant violation: %v%s", res.initInvErr, closeSuffix)
			}
			if res.prefixSpecErr != nil {
				t.FailureID(fmt.Sprintf("stateful:parallel:prefix_spec:%s", res.prefixSpecName))
				t.Fatalf("stateful parallel prefix spec violation (%s): %v\nprefix:\n%s%s",
					res.prefixStepDesc, res.prefixSpecErr, formatPrefixLogs(res.prefixLogs), closeSuffix)
			}
			if res.prefixInvErr != nil {
				t.FailureID("stateful:parallel:prefix_invariant")
				t.Fatalf("stateful parallel prefix invariant violation: %v\nprefix:\n%s%s",
					res.prefixInvErr, formatPrefixLogs(res.prefixLogs), closeSuffix)
			}
			if res.closePanic != nil {
				attachTimeline(res)
				t.FailureID("stateful:parallel:close_panic")
				t.Fatalf("stateful parallel CloseSUT panic: %v\nprefix:\n%s\ntimeline:\n%s",
					res.closePanic, formatPrefixLogs(res.prefixLogs), linearize.FormatTimeline(res.ops))
			}
			if res.closeGoexit {
				attachTimeline(res)
				t.FailureID("stateful:parallel:close_goexit")
				t.Fatalf("stateful parallel CloseSUT exited via runtime.Goexit\nprefix:\n%s\ntimeline:\n%s",
					formatPrefixLogs(res.prefixLogs), linearize.FormatTimeline(res.ops))
			}
			if res.closeBlocked {
				attachTimeline(res)
				t.FailureID("stateful:parallel:deadlock")
				t.Fatalf("stateful parallel CloseSUT blocked past timeout (likely waiting on leaked lock; goroutine leaked)\nprefix:\n%s\ntimeline:\n%s",
					formatPrefixLogs(res.prefixLogs), linearize.FormatTimeline(res.ops))
			}
			if res.linRes.ModelPanic != nil {
				attachTimeline(res)
				t.FailureID("stateful:parallel:model_panic")
				t.Fatalf("stateful parallel model panic during linearizability check (op %d): %v\ntimeline:\n%s",
					res.linRes.ModelPanicOp, res.linRes.ModelPanic, linearize.FormatTimeline(res.ops))
			}

			if stats != nil {
				stats.totalAttempts.Add(1)
			}
			switch res.linRes.Verdict {
			case linearize.NonLinearizable:
				allUnknown = false
				attachTimeline(res)
				t.FailureID("stateful:parallel:non_linearizable")
				t.Fatalf("stateful parallel non-linearizable execution (attempt %d/%d, nodes=%d): %s\nprefix:\n%s\ntimeline:\n%s",
					attemptIdx+1, targetRetries, res.linRes.Nodes, res.linRes.Reason,
					formatPrefixLogs(res.prefixLogs), linearize.FormatTimelineWithResult(res.ops, res.linRes))
			case linearize.Unknown:
				if stats != nil {
					stats.unknowns.Add(1)
				}
				t.Label("parallel:unknown")
			case linearize.Linearizable:
				// Only clear allUnknown when this attempt executed the full plan without
				// skipping steps via rebindPreFalse, so a truncated retry cannot falsely
				// approve an Unknown full-plan attempt 0.
				if res.rebindPreSkipped == 0 {
					allUnknown = false
				}
			}
		}

		handleAttempt(0, &attempt0)

		// Check if there are any parallel operations worth retrying for alternate interleavings.
		activeWorkers := 0
		for _, wp := range workerPlans {
			if len(wp) > 0 {
				activeWorkers++
			}
		}
		if activeWorkers >= 2 {
			for attempt := 1; attempt < targetRetries; attempt++ {
				var (
					res         parallelAttempt[M]
					activeState *workerRunState[M]
				)
				if cfg.useSyncTest() {
					runInSyncTestBubble(outerT, &activeState, &res, func() {
						runParallelReplayAttempt(cfg, vpc.vc, vpc.attemptTimeout, prefixPlan, workerPlans, true, &activeState, &res)
					})
				} else {
					runParallelReplayAttempt(cfg, vpc.vc, vpc.attemptTimeout, prefixPlan, workerPlans, false, &activeState, &res)
				}
				handleAttempt(attempt, &res)
			}
		}

		// Never count an all-Unknown plan as a passing check!
		if allUnknown {
			t.Assume(false)
		}

		// Record action execution labels on the main property goroutine (never from workers).
		totalSteps := len(prefixPlan)
		for _, wp := range workerPlans {
			totalSteps += len(wp)
		}
		if totalSteps == 0 {
			if plannedSteps == 0 {
				t.Label("stateful:empty_plan")
			} else {
				t.Label("stateful:all_pre_skipped")
			}
		} else {
			executed := make([]bool, len(vpc.vc.names))
			for _, ds := range prefixPlan {
				executed[ds.specIdx] = true
			}
			for _, wp := range workerPlans {
				for _, ds := range wp {
					executed[ds.specIdx] = true
				}
			}
			for i, ran := range executed {
				if ran {
					t.Label("action:" + vpc.vc.names[i])
				}
			}
		}
	}
}

func runParallelReplayAttempt[S any, M any](
	cfg ParallelConfig[S, M],
	vc validatedConfig[S, M],
	attemptTimeout time.Duration,
	prefixPlan []drawnStep[S, M],
	workerPlans [][]drawnStep[S, M],
	inSyncTest bool,
	activeState **workerRunState[M],
	res *parallelAttempt[M],
) {
	var (
		sut      S
		sutReady bool
	)
	defer func() {
		if sutReady {
			closeSUTSafe(cfg.CloseSUT, sut, inSyncTest, res.workerTimeout != "", attemptTimeout, res)
		}
	}()
	defer func() {
		if r := recover(); r != nil {
			if isBubbleDeadlock(r) {
				res.bubbleDeadlock = fmt.Sprint(r)
				return
			}
			res.sutPanic = r
			if inSyncTest {
				res.sutPanicDesc = "synctest.Test"
			} else {
				res.sutPanicDesc = "parallel harness"
			}
			res.sutPanicStack = trimStack(string(debug.Stack()))
		}
	}()

	if pval, stack, ok := guardRecover(func() { sut = cfg.NewSUT() }); ok {
		res.sutPanic = pval
		res.sutPanicDesc = "Config.NewSUT"
		res.sutPanicStack = stack
		return
	}
	sutReady = true

	var model M
	if pval, stack, ok := guardRecover(func() { model = cfg.NewModel() }); ok {
		res.modelPanic = pval
		res.modelPanicWhere = "Config.NewModel"
		res.modelPanicStack = stack
		return
	}

	if cfg.CheckInvariant != nil {
		var invErr error
		if pval, stack, ok := guardRecover(func() { invErr = cfg.CheckInvariant(sut, model) }); ok {
			res.modelPanic = pval
			res.modelPanicWhere = "CheckInvariant(init)"
			res.modelPanicStack = stack
			return
		}
		if invErr != nil {
			res.initInvErr = invErr
			return
		}
	}

	for _, ds := range prefixPlan {
		stepDS, status := rebindStep(cfg.Config, vc, ds, model, res)
		switch status {
		case rebindModelPanic:
			return
		case rebindMismatch:
			res.rebindFailed = true
			return
		case rebindPreFalse:
			res.rebindPreSkipped++
			continue
		}
		if stop := execPrefixStep(cfg, sut, &model, stepDS, res); stop {
			return
		}
	}

	res.prefixModel = model

	// Re-bind every worker step against this retry's post-prefix model so runtime-allocated
	// handles (e.g. stateful.Bundle[T]) resolve to this retry's live SUT.
	reboundWorkers := make([][]drawnStep[S, M], len(workerPlans))
	reboundActiveWorkers := 0
	for w, wp := range workerPlans {
		for _, ds := range wp {
			stepDS, status := rebindStep(cfg.Config, vc, ds, model, res)
			switch status {
			case rebindModelPanic:
				return
			case rebindMismatch:
				res.rebindFailed = true
				return
			case rebindPreFalse:
				res.rebindPreSkipped++
				continue
			}
			reboundWorkers[w] = append(reboundWorkers[w], stepDS)
		}
		if len(reboundWorkers[w]) > 0 {
			reboundActiveWorkers++
		}
	}
	if reboundActiveWorkers < 2 {
		// Retry diverged so fewer than 2 workers remain executable; treat as inconclusive
		// rather than approving an empty/sequential history as Linearizable.
		res.rebindFailed = true
		return
	}
	runWorkersAndCheck(cfg, attemptTimeout, sut, model, reboundWorkers, inSyncTest, activeState, res)
}

type rebindStatus uint8

const (
	rebindOK rebindStatus = iota
	rebindPreFalse
	rebindMismatch
	rebindModelPanic
)

func rebindStep[S any, M any](
	cfg Config[S, M],
	vc validatedConfig[S, M],
	ds drawnStep[S, M],
	model M,
	res *parallelAttempt[M],
) (drawnStep[S, M], rebindStatus) {
	spec := cfg.Actions[ds.specIdx]
	specName := vc.names[ds.specIdx]

	var actGen homun.Gen[Action[S, M]]
	if pval, stack, ok := guardRecover(func() { actGen = spec.Gen(model) }); ok {
		res.modelPanic = pval
		res.modelPanicWhere = fmt.Sprintf("ActionSpec(%s).Gen", specName)
		res.modelPanicStack = stack
		return drawnStep[S, M]{}, rebindModelPanic
	}

	var act Action[S, M]
	var replayOK bool
	if pval, stack, ok := guardRecover(func() {
		replayOK = tape.ReplayChoices(ds.genChoices, ds.genSchema, ds.limits, func(rawSrc any) {
			hs := rawSrc.(*homun.Source)
			act = hs.Draw(actGen)
		})
	}); ok {
		res.modelPanic = pval
		res.modelPanicWhere = fmt.Sprintf("ActionSpec(%s).Draw", specName)
		res.modelPanicStack = stack
		return drawnStep[S, M]{}, rebindModelPanic
	}
	if !replayOK {
		return drawnStep[S, M]{}, rebindMismatch
	}
	if act == nil {
		res.modelPanic = fmt.Sprintf("ActionSpec(%s).Gen returned nil Action", specName)
		res.modelPanicWhere = fmt.Sprintf("ActionSpec(%s).Gen", specName)
		return drawnStep[S, M]{}, rebindModelPanic
	}

	var actDesc string
	if pval, stack, ok := guardRecover(func() { actDesc = act.String() }); ok {
		res.modelPanic = pval
		res.modelPanicWhere = fmt.Sprintf("ActionSpec(%s).String", specName)
		res.modelPanicStack = stack
		return drawnStep[S, M]{}, rebindModelPanic
	}

	var preOK bool
	if pval, stack, ok := guardRecover(func() { preOK = act.Pre(model) }); ok {
		res.modelPanic = pval
		res.modelPanicWhere = actDesc + ".Pre"
		res.modelPanicStack = stack
		return drawnStep[S, M]{}, rebindModelPanic
	}
	if !preOK {
		return drawnStep[S, M]{}, rebindPreFalse
	}
	return drawnStep[S, M]{
		specIdx:    ds.specIdx,
		specName:   specName,
		genChoices: ds.genChoices,
		genSchema:  ds.genSchema,
		limits:     ds.limits,
		act:        act,
		actDesc:    actDesc,
		preOK:      true,
	}, rebindOK
}

func execPrefixStep[S any, M any](
	cfg ParallelConfig[S, M],
	sut S,
	model *M,
	ds drawnStep[S, M],
	res *parallelAttempt[M],
) (stop bool) {
	var obs Observation[M]
	if pval, stack, ok := guardRecover(func() { obs = ds.act.Invoke(sut) }); ok {
		if rmp, isRulePanic := pval.(ruleModelPanic); isRulePanic {
			res.modelPanic = rmp.val
			res.modelPanicWhere = rmp.where
			res.modelPanicStack = rmp.stack
			return true
		}
		res.sutPanic = pval
		res.sutPanicDesc = ds.actDesc
		res.sutPanicStack = stack
		return true
	}
	if obs == nil {
		res.modelPanic = "nil Observation returned from Invoke"
		res.modelPanicWhere = ds.actDesc + ".Invoke"
		return true
	}
	if ic, ok := obs.(indeterminateChecker); ok && ic.isIndeterminate() {
		res.prefixIndeterminate = true
		return true
	}
	var obsDesc string
	if pval, stack, ok := guardRecover(func() { obsDesc = obs.String() }); ok {
		res.modelPanic = pval
		res.modelPanicWhere = ds.actDesc + ".Observation.String"
		res.modelPanicStack = stack
		return true
	}
	stepDesc := formatStep(ds.actDesc, obsDesc)
	res.prefixLogs = append(res.prefixLogs, fmt.Sprintf("  %d. %s", len(res.prefixLogs)+1, stepDesc))

	var stepErr error
	if pval, stack, ok := guardRecover(func() { stepErr = obs.Step(model) }); ok {
		res.modelPanic = pval
		res.modelPanicWhere = stepDesc + ".Step"
		res.modelPanicStack = stack
		return true
	}
	if stepErr != nil {
		res.prefixSpecErr = stepErr
		res.prefixSpecName = ds.specName
		res.prefixStepDesc = stepDesc
		return true
	}
	if cfg.CheckInvariant != nil {
		var invErr error
		if pval, stack, ok := guardRecover(func() { invErr = cfg.CheckInvariant(sut, *model) }); ok {
			res.modelPanic = pval
			res.modelPanicWhere = "CheckInvariant(prefix)"
			res.modelPanicStack = stack
			return true
		}
		if invErr != nil {
			res.prefixInvErr = invErr
			return true
		}
	}
	return false
}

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
		var abortDone chan hookRunOutcome
		if cfg.AbortSUT != nil {
			abortDone = make(chan hookRunOutcome, 1)
			go func() {
				completed := false
				defer func() {
					if !completed {
						abortDone <- hookRunOutcome{goexit: true}
					}
				}()
				if pval, _, ok := guardRecover(func() { cfg.AbortSUT(sut) }); ok {
					completed = true
					abortDone <- hookRunOutcome{panicVal: pval}
					return
				}
				completed = true
				abortDone <- hookRunOutcome{}
			}()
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
			res.linRes = linearize.Check(res.ops, linearize.Config[M]{
				InitModel:  prefixModel,
				CloneModel: cfg.CloneModel,
				EqualModel: cfg.EqualModel,
				HashModel:  cfg.HashModel,
				MaxNodes:   cfg.MaxLinearizeNodes,
				Timeout:    cfg.LinearizeTimeout,
				FinalCheck: res.finalCheck,
			})
			res.linChecked = true
		}
		return
	}

	// Legacy live-SUT CheckInvariant path (must run before CloseSUT while sut is alive).
	if cfg.CheckInvariant != nil || !inSyncTest {
		linCfg := linearize.Config[M]{
			InitModel:  prefixModel,
			CloneModel: cfg.CloneModel,
			EqualModel: cfg.EqualModel,
			HashModel:  cfg.HashModel,
			MaxNodes:   cfg.MaxLinearizeNodes,
			Timeout:    cfg.LinearizeTimeout,
		}
		if inSyncTest {
			linCfg.Timeout = -1
		}
		if cfg.CheckInvariant != nil {
			linCfg.FinalCheck = func(finalM M) error {
				return cfg.CheckInvariant(sut, finalM)
			}
		}
		res.linRes = linearize.Check(res.ops, linCfg)
		res.linChecked = true
	}
}

func isBubbleDeadlock(r any) bool {
	if r == nil {
		return false
	}
	typeName := fmt.Sprintf("%T", r)
	if strings.Contains(typeName, "synctestDeadlockError") {
		return true
	}
	msg := fmt.Sprint(r)
	return strings.Contains(msg, "all goroutines in bubble") && strings.Contains(msg, "deadlock")
}

func guardRecover(fn func()) (panicVal any, trimmedStack string, panicked bool) {
	defer func() {
		if r := recover(); r != nil {
			panicked = true
			panicVal = r
			trimmedStack = trimStack(string(debug.Stack()))
		}
	}()
	fn()
	return nil, "", false
}

func trimStack(raw string) string {
	stack := tape.TrimPanicStack(raw)
	lines := strings.Split(stack, "\n")
	if len(lines) > 8 {
		lines = lines[:8]
	}
	return strings.Join(lines, "\n")
}

func formatPrefixLogs(logs []string) string {
	if len(logs) == 0 {
		return "  (none)"
	}
	return strings.Join(logs, "\n")
}
