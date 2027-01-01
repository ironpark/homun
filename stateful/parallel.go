package stateful

import (
	"context"
	"fmt"
	"math"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/linearize"
	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/testhook"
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
	Consistency       ConsistencyModel            // Optional consistency model (default ConsistencyLinearizable).
}

func (cfg ParallelConfig[S, M]) useSyncTest() bool {
	return cfg.UseSyncTest || cfg.Config.UseSyncTest
}

func (cfg ParallelConfig[S, M]) hashModel() func(M) uint64 {
	if cfg.HashModel != nil {
		return cfg.HashModel
	}
	return cfg.Config.HashModel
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
	if len(cfg.Config.Liveness) > 0 {
		panic("stateful: ParallelConfig does not support Config.Liveness")
	}
	if cfg.Config.CheckOnError != nil {
		panic("stateful: ParallelConfig does not support Config.CheckOnError")
	}
	vc := validateConfig(cfg.Config)
	for i, spec := range cfg.Config.Actions {
		if spec.seqOnly {
			panic(fmt.Sprintf("stateful: ActionSpec[%d] (%q) is sequential-only (SeqRule/StaticSeqRule) and cannot be used with RunParallel; use Rule/StaticRule instead", i, spec.Name))
		}
	}
	if cfg.Config.Final != nil {
		panic("stateful: ParallelConfig does not support Config.Final (use ParallelConfig.FinalSnapshot instead)")
	}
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
	if cfg.Consistency > ConsistencyCausal {
		panic(fmt.Sprintf("stateful: unknown ParallelConfig.Consistency %d", cfg.Consistency))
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
	initFailID          string
	initFailMsg         string
	initFailPanic       any
	initFailStack       string
	workerGoexit        bool
	bubbleDeadlock      string
	workerTimeout       string
	abortPanic          any
	abortIncomplete     bool
	skipClose           bool
	closePanic          any
	closeGoexit         bool
	closeBlocked        bool
	closeErr            error
	cleanupPanic        any
	cleanupPanicStack   string
	cleanupErrs         []any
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

func (c ParallelConfig[S, M]) linearizeConfig(initModel M, finalCheck func(M) error, timeout time.Duration) linearize.Config[M] {
	return linearize.Config[M]{
		InitModel:   initModel,
		CloneModel:  c.CloneModel,
		EqualModel:  c.EqualModel,
		HashModel:   c.hashModel(),
		MaxNodes:    c.MaxLinearizeNodes,
		Timeout:     timeout,
		FinalCheck:  finalCheck,
		Consistency: c.Consistency.toLinearize(),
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
			initTape     capturedInitTape
			prefixPlan   []drawnStep[S, M]
			workerPlans  [][]drawnStep[S, M]
			attempt0     parallelAttempt[M]
			activeState0 *workerRunState[M]
			ctrlSignal   any
			abortScope0  atomic.Pointer[func()]
		)
		defer func() {
			if p := abortScope0.Load(); p != nil {
				(*p)()
			}
		}()

		runAttempt0 := func(inSyncTest bool, bubbleCtx context.Context) {
			var (
				sut      S
				sutReady bool
			)
			var finishScope func() (cleanupErrs []any, panicked bool, panicVal any, panicLoc string, panicStack string)
			if inSyncTest || cfg.Init != nil {
				baseCtx := bubbleCtx
				if baseCtx == nil {
					baseCtx = context.Background()
				}
				var abort func()
				finishScope, abort = testhook.EnterAttemptScope(t, baseCtx)
				abortScope0.Store(&abort)
			}
			defer func() {
				if finishScope != nil {
					cleanupErrs, panicked, panicVal, _, panicStack := finishScope()
					if len(cleanupErrs) > 0 {
						attempt0.cleanupErrs = append(attempt0.cleanupErrs, cleanupErrs...)
					}
					if panicked && attempt0.cleanupPanic == nil {
						attempt0.cleanupPanic = panicVal
						attempt0.cleanupPanicStack = panicStack
					}
				}
			}()
			defer func() {
				if sutReady {
					if finishScope != nil && testhook.CancelContext != nil {
						testhook.CancelContext(t)
					}
					closeSUTSafe(cfg.CloseSUT, cfg.CloseSUTErr, sut, inSyncTest, attempt0.workerTimeout != "", vpc.attemptTimeout, &attempt0)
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

			var model M
			if cfg.Init != nil {
				var ts *tape.Source
				t.Repeat(1, 1, func(s *homun.Source, _ int) bool {
					if tape.UnwrapSource != nil {
						ts = tape.UnwrapSource(s)
					}
					return true
				})
				startChoice := 0
				startSpan := 0
				if ts != nil {
					startChoice = ts.ChoiceLen()
					startSpan = ts.SpanLen()
				}
				if pval, stack, ok := guardRecover(func() { sut, model = cfg.Init(t) }); ok {
					if tape.IsControlSignal(pval) {
						panic(pval)
					}
					attempt0.sutPanic = pval
					attempt0.sutPanicDesc = "Config.Init"
					attempt0.sutPanicStack = stack
					return
				}
				sutReady = true
				if t.Failed() {
					return
				}
				if ts != nil {
					initTape = captureInitTape(ts, startChoice, startSpan)
				}
			} else {
				if pval, stack, ok := guardRecover(func() { sut = cfg.NewSUT() }); ok {
					attempt0.sutPanic = pval
					attempt0.sutPanicDesc = "Config.NewSUT"
					attempt0.sutPanicStack = stack
					return
				}
				sutReady = true

				if pval, stack, ok := guardRecover(func() { model = cfg.NewModel() }); ok {
					attempt0.modelPanic = pval
					attempt0.modelPanicWhere = "Config.NewModel"
					attempt0.modelPanicStack = stack
					return
				}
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
			runInSyncTestBubble(outerT, &activeState0, &attempt0, func(bubbleCtx context.Context) {
				runAttempt0(true, bubbleCtx)
			})
		} else {
			runAttempt0(false, nil)
		}
		if p := abortScope0.Load(); p != nil {
			(*p)()
		}
		if ctrlSignal != nil {
			// If a discard/skip control signal (e.g. Assume(false)) triggered teardown and CloseSUT/CloseSUTErr
			// panicked, Goexited, blocked, or errored, report the teardown failure rather than discarding it.
			// Primary FailNow / Overrun signals keep precedence while logging teardown context.
			_, isFailNow := ctrlSignal.(tape.FailNowSignal)
			_, isOverrun := ctrlSignal.(tape.OverrunSignal)
			if !isFailNow && !isOverrun {
				reportCloseFailure(t, &attempt0, false, nil)
			} else {
				logSecondaryTeardown(t, &attempt0)
			}
			panic(ctrlSignal)
		}
		if t.Failed() && !hasPrimaryAttemptFailure(&attempt0) {
			logSecondaryTeardown(t, &attempt0)
			return
		}

		allUnknown := true
		handleAttempt := func(attemptIdx int, res *parallelAttempt[M]) {
			// Check CloseSUT teardown failures BEFORE prefixIndeterminate early return so a
			// CloseSUT panic/Goexit/deadlock is never swallowed as a discard.
			if res.prefixIndeterminate || res.rebindFailed {
				reportCloseFailure(t, res, false, nil)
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
			if !res.linChecked && !hasAttemptFailure(res) {
				res.linRes = linearize.Check(res.ops, cfg.linearizeConfig(res.prefixModel, res.finalCheck, cfg.LinearizeTimeout))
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
			if res.closeErr != nil {
				closeSuffix += fmt.Sprintf("\nCloseSUTErr failed: %s", safeErrString(res.closeErr))
			}
			if res.cleanupPanic != nil {
				closeSuffix += fmt.Sprintf("\nCleanup panic: %v", res.cleanupPanic)
			}
			if len(res.cleanupErrs) > 1 {
				closeSuffix += fmt.Sprintf("\nAdditional cleanup panics: %v", res.cleanupErrs[1:])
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
			if res.initFailPanic != nil || res.initFailMsg != "" {
				if res.initFailID != "" {
					t.FailureID(res.initFailID)
				} else {
					t.FailureID("stateful:parallel:init_fail")
				}
				if res.initFailPanic != nil {
					if res.initFailMsg != "" {
						t.Fatalf("stateful parallel Config.Init failed during retry: %s\npanic: %v\n%s%s",
							res.initFailMsg, res.initFailPanic, res.initFailStack, closeSuffix)
					}
					t.Fatalf("stateful parallel Config.Init/cleanup panicked during retry: %v\n%s%s",
						res.initFailPanic, res.initFailStack, closeSuffix)
				}
				t.Fatalf("stateful parallel Config.Init failed during retry: %s%s", res.initFailMsg, closeSuffix)
			}
			if res.initInvErr != nil {
				if id, ok := homun.FailureIDOf(res.initInvErr); ok {
					t.FailureID(id)
				} else {
					t.FailureID("stateful:parallel:invariant:init")
				}
				t.Fatalf("stateful parallel initial invariant violation: %v%s", res.initInvErr, closeSuffix)
			}
			if res.prefixSpecErr != nil {
				if id, ok := homun.FailureIDOf(res.prefixSpecErr); ok {
					t.FailureID(id)
				} else {
					t.FailureID(fmt.Sprintf("stateful:parallel:prefix_spec:%s", res.prefixSpecName))
				}
				t.Fatalf("stateful parallel prefix spec violation (%s): %v\nprefix:\n%s%s",
					res.prefixStepDesc, res.prefixSpecErr, formatPrefixLogs(res.prefixLogs), closeSuffix)
			}
			if res.prefixInvErr != nil {
				if id, ok := homun.FailureIDOf(res.prefixInvErr); ok {
					t.FailureID(id)
				} else {
					t.FailureID("stateful:parallel:prefix_invariant")
				}
				t.Fatalf("stateful parallel prefix invariant violation: %v\nprefix:\n%s%s",
					res.prefixInvErr, formatPrefixLogs(res.prefixLogs), closeSuffix)
			}
			reportCloseFailure(t, res, true, attachTimeline)
			if res.linRes.ModelPanic != nil {
				attachTimeline(res)
				t.FailureID("stateful:parallel:model_panic")
				if res.linRes.ModelPanicOp < 0 && res.linRes.Reason != "" {
					t.Fatalf("stateful parallel %s\ntimeline:\n%s",
						res.linRes.Reason, linearize.FormatTimeline(res.ops))
				}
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
				if id, ok := homun.FailureIDOf(res.linRes.FinalErr); ok {
					t.FailureID(id)
				} else {
					t.FailureID("stateful:parallel:non_linearizable")
				}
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
					runInSyncTestBubble(outerT, &activeState, &res, func(bubbleCtx context.Context) {
						runParallelReplayAttempt(cfg, vpc.vc, vpc.attemptTimeout, initTape, prefixPlan, workerPlans, true, bubbleCtx, &activeState, &res)
					})
				} else {
					runParallelReplayAttempt(cfg, vpc.vc, vpc.attemptTimeout, initTape, prefixPlan, workerPlans, false, nil, &activeState, &res)
				}
				handleAttempt(attempt, &res)
			}
		}

		// Never count an all-Unknown plan as a passing check!
		if allUnknown {
			t.Assume(false)
		}

		// Record action execution labels on the main property goroutine (never from workers).
		executed := make([]bool, len(vpc.vc.names))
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
		if tape.RecordStatefulMeta != nil {
			tape.RecordStatefulMeta(t, tape.StatefulRunMeta{
				Actions:        vpc.vc.names,
				Executed:       executed,
				HasTransitions: false,
			})
		}
	}
}
