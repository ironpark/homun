package sched

import (
	"context"
	"fmt"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/internal/collections"
	"github.com/ironpark/homun/internal/goregistry"
	"github.com/ironpark/homun/internal/tape"
)

const (
	defaultPCTDepth        = 2
	defaultMaxSteps        = 10_000
	defaultMaxVirtualTime  = time.Hour
	defaultWatchdogTimeout = 10 * time.Second
	defaultMaxTraceEvents  = 256
	maxSafeProbeDuration   = time.Duration(1 << 62) // < math.MaxInt64 (Go 1.27 synctest safe)
)

// Failure signature IDs for controlled concurrency failures (distinct IDs prevent shrinker bug-swapping).
const (
	FailureDeadlock       = "sched:deadlock"
	FailureMaxSteps       = "sched:max_steps"
	FailureMaxVirtualTime = "sched:max_virtual_time"
	FailureLeak           = "sched:leak"
	FailureUntracked      = "sched:untracked"
	FailureSharedLock     = "sched:shared_lock"
	FailureUnlockUnlocked = "sched:unlock_of_unlocked"
	FailureStuck          = "sched:stuck"
	FailureLockOrder      = "sched:lock_order"
)

// Config configures a controlled concurrency run executed via Run.
type Config struct {
	// PCTDepth bounds the maximum number of deletable PCT priority-change points drawn
	// upfront from the Choice-Tape. Default 0 selects defaultPCTDepth (2); set < 0 to
	// disable priority drops; clamped to 8.
	PCTDepth int

	// MaxSteps caps total scheduling dispatches per run (default 10_000).
	// Exceeding MaxSteps fails loudly with FailureMaxSteps ("sched:max_steps").
	MaxSteps int

	// MaxVirtualTime caps total virtual bubble time across timer wakes (default 1h).
	// Exceeding MaxVirtualTime fails loudly with FailureMaxVirtualTime.
	MaxVirtualTime time.Duration

	// WatchdogTimeout sets a progress-based real-time safety bound started outside the
	// synctest bubble to diagnose hangs caused by uninstrumented non-durable blocking
	// (e.g. raw stdlib sync.Mutex held across a callback). Tracks real wall-clock stall
	// duration since the last coordinator step increment so healthy slow runs do not trip it.
	// Default 10s; set < 0 to disable.
	WatchdogTimeout time.Duration

	// MaxTraceEvents caps retained scheduling events in Report.Trace (default 256).
	MaxTraceEvents int

	// DetectLockOrder enables opt-in Goodlock potential lock-order inversion detection across
	// Mutex and RWMutex acquisitions. Warnings are populated in Report.LockOrderWarnings and
	// included in exported traces. Default false.
	DetectLockOrder bool

	// FailOnLockOrder fails a clean run with FailureLockOrder when any Goodlock lock-order
	// warning is detected. Implies DetectLockOrder. Default false.
	FailOnLockOrder bool

	// onWatchdog is an internal test hook invoked instead of panicking on watchdog expiry.
	onWatchdog func(msg string)
}

// Event describes a single scheduling step or synchronization transition in Report.Trace.
type Event struct {
	Step       int
	Worker     string
	PrevWorker string
	Kind       string
	Preempted  bool
	LockID     string
	Location   string
	Detail     string
}

// WorkerInfo summarizes a tracked worker goroutine's state at the end (or failure point) of Run.
type WorkerInfo struct {
	Path      string
	Priority  int
	State     string
	WaitingOn string
	Location  string
}

// Report summarizes a controlled concurrency run.
type Report struct {
	Steps             int
	Preemptions       int
	Goroutines        int
	Deadlock          bool
	DeadlockCycle     []string
	PCTDepth          int
	Schedule          Schedule
	Workers           []WorkerInfo
	Trace             []Event
	OmittedEvents     int
	LockOrderWarnings []LockOrderWarning
}

type workerState uint8

const (
	stateSpawning workerState = iota
	stateRunnable
	stateRunning
	stateBlockedLock
	stateBlockedRWL
	stateBlockedWG
	stateBlockedOnce
	stateBlockedCond
	stateBlockedNative
	stateExited
)

type resumeAction uint8

const (
	tokenResume resumeAction = iota + 1
	tokenAbort
)

type schedAbortSignal struct{}

type rawEvent struct {
	step       int
	worker     string
	prevWorker string
	kind       string
	preempted  bool
	lockID     string
	pc         uintptr
	detail     string
}

type rawWorkerInfo struct {
	path      string
	priority  int
	state     string
	waitingOn string
	pc        uintptr
}

type frozenSnapshot struct {
	captured      bool
	steps         int
	preemptions   int
	goroutines    int
	deadlock      bool
	deadlockCycle []string
	omittedEvents int
	rawWorkers    []rawWorkerInfo
	rawEvents     []rawEvent
	lockEdges     map[lockEdgeKey][]lockEdgeWitness
}

type worker struct {
	sched      *Scheduler
	path       []int
	pathStr    string
	childCount int
	priority   int
	state      workerState
	resumeCh   chan resumeAction
	lastPC     uintptr
	gid        uint64
	unbind     func()
	unbindNode func()

	selectCount  int
	atomicStreak int

	waitingLock any // *Mutex, *RWMutex, *WaitGroup, or *Once
	waitingRead bool
	waitWGGen   uint64

	heldMutexes   map[*Mutex]struct{}
	heldRWWrite   map[*RWMutex]struct{}
	heldRWReadCnt map[*RWMutex]int
	heldOrder     []heldLock
}

// Scheduler coordinates deterministic 1-token goroutine execution inside a synctest bubble.
type Scheduler struct {
	bubbleID uint64
	plan     Schedule
	cfg      Config

	mu             sync.Mutex
	workers        []*worker
	rootWorker     *worker
	tokenHolder    *worker
	lastDispatched *worker
	nextDropPrio   int
	changeCursor   int
	changeSteps    []int
	steps          int
	preemptions    int
	aborted        bool
	finished       bool
	draining       bool

	// Bubble-local abort channel closed during abortAndDrain (and on normal exit) so
	// sched.Recv/Send/Sleep and Tracked unwind cleanly without leaking blocked goroutines.
	abortCh   chan struct{}
	abortOnce sync.Once

	// Per-run synchronization primitive models (keeps sync primitives zero-value safe).
	mutexModels map[*Mutex]*mutexModel
	rwModels    map[*RWMutex]*rwModel
	wgModels    map[*WaitGroup]*wgModel
	onceModels  map[*Once]*onceModel
	condModels  map[*Cond]*condModel
	poolModels  map[*Pool]*poolModel
	nextMutexID int
	nextRWID    int
	nextWGID    int
	nextOnceID  int
	nextCondID  int

	// Goodlock lock-order dependency graph (populated when cfg.DetectLockOrder is true).
	lockEdges map[lockEdgeKey][]lockEdgeWitness

	// Failure / panic capture from workers or untracked goroutines.
	workerPanic     bool
	workerPanicVal  any
	untrackedFailID string
	untrackedMsg    string

	// Signaling channel for spontaneous wakes (timers, native channels, ctx.Done, exits).
	anyArrival chan struct{}

	traceRing     collections.RingBuffer[rawEvent]
	omittedEvents int
	traceFrozen   bool
	frozen        frozenSnapshot
}

// failingSchedRuns tracks *homun.T instances that already attached a failing "sched" trace
// section in the current iteration so a later passing sched.Run does not overwrite it.
var failingSchedRuns sync.Map // map[*homun.T]struct{}

// activeBubbles maps Go 1.27 synctest bubble ID -> *Scheduler so goroutines inside a
// controlled bubble can be checked for untracked access without global single-run locks.
var (
	activeBubbles     sync.Map // map[uint64]*Scheduler
	activeBubbleCount atomic.Int64
)

// globalLockMu serializes atomic physical TryLock/Unlock + per-bubble ownership tracking
// across concurrent WithWorkers bubbles, eliminating TOCTOU windows and multi-bubble RLock
// overwrite bugs.
var (
	globalLockMu     sync.Mutex
	globalLockOwners = make(map[any]map[uint64]int) // lockPtr -> bubbleID -> hold count
)

func trackGlobalLockAcquireLocked(lockPtr any, bubbleID uint64) {
	m := globalLockOwners[lockPtr]
	if m == nil {
		m = make(map[uint64]int, 1)
		globalLockOwners[lockPtr] = m
	}
	m[bubbleID]++
}

func trackGlobalLockReleaseLocked(lockPtr any, bubbleID uint64) {
	m := globalLockOwners[lockPtr]
	if m == nil {
		return
	}
	if m[bubbleID] <= 1 {
		delete(m, bubbleID)
	} else {
		m[bubbleID]--
	}
	if len(m) == 0 {
		delete(globalLockOwners, lockPtr)
	}
}

func ownedByOtherBubbleLocked(lockPtr any, bubbleID uint64) bool {
	m := globalLockOwners[lockPtr]
	for bid, cnt := range m {
		if bid != bubbleID && cnt > 0 {
			return true
		}
	}
	return false
}

func lookupSchedulerForBubble(bubbleID uint64) (*Scheduler, bool) {
	if bubbleID == 0 {
		return nil, false
	}
	v, ok := activeBubbles.Load(bubbleID)
	if !ok {
		return nil, false
	}
	return v.(*Scheduler), true
}

func isSchedInternalFunc(fn string) bool {
	if fn == "" {
		return true
	}
	if strings.HasPrefix(fn, "runtime.") {
		return true
	}
	if after, ok := strings.CutPrefix(fn, "github.com/ironpark/homun/sched."); ok {
		if !strings.HasPrefix(after, "Test") && !strings.HasPrefix(after, "Example") {
			return true
		}
	}
	if strings.HasPrefix(fn, "github.com/ironpark/homun/inject/") ||
		strings.HasPrefix(fn, "github.com/ironpark/homun/internal/") {
		return true
	}
	return false
}

// captureUserPC captures the first caller PC outside github.com/ironpark/homun/sched and
// inject/* shims so deadlock dumps, traces, and untracked errors always cite user code.
func captureUserPC() uintptr {
	var pcs [10]uintptr
	n := runtime.Callers(2, pcs[:])
	if n == 0 {
		return 0
	}
	frames := runtime.CallersFrames(pcs[:n])
	for {
		f, more := frames.Next()
		if !isSchedInternalFunc(f.Function) {
			// runtime.CallersFrames.Next() decrements f.PC by 1 from the return PC;
			// add 1 back so symbolizePC's CallersFrames call decodes the exact same frame
			// instead of double-decrementing back into an inlined sched wrapper.
			return f.PC + 1
		}
		if !more {
			break
		}
	}
	return pcs[0]
}

func symbolizePC(pc uintptr) string {
	if pc == 0 {
		return ""
	}
	// Pass a trailing sentinel element so Go 1.27's CallersFrames unwinds inlined frames
	// (a 1-element slice stops after popping the sole entry without expanding inlines).
	frames := runtime.CallersFrames([]uintptr{pc, 0})
	var chosen runtime.Frame
	for {
		f, more := frames.Next()
		if f.File != "" && chosen.File == "" {
			chosen = f
		}
		// Skip inlined sched/inject frames that share the same physical PC as the user caller.
		if f.File != "" && !isSchedInternalFunc(f.Function) {
			chosen = f
			break
		}
		if !more {
			break
		}
	}
	if chosen.File == "" {
		return ""
	}
	file := chosen.File
	if idx := strings.LastIndex(file, "/"); idx > 0 {
		if prev := strings.LastIndex(file[:idx], "/"); prev >= 0 {
			file = file[prev+1:]
		}
	}
	return fmt.Sprintf("%s:%d", file, chosen.Line)
}

func normalizeConfig(cfg Config) Config {
	if cfg.PCTDepth == 0 {
		cfg.PCTDepth = defaultPCTDepth
	} else if cfg.PCTDepth < 0 {
		cfg.PCTDepth = 0
	} else if cfg.PCTDepth > 8 {
		cfg.PCTDepth = 8
	}
	if cfg.MaxSteps <= 0 {
		cfg.MaxSteps = defaultMaxSteps
	}
	if cfg.MaxVirtualTime <= 0 {
		cfg.MaxVirtualTime = defaultMaxVirtualTime
	}
	if cfg.WatchdogTimeout == 0 {
		cfg.WatchdogTimeout = defaultWatchdogTimeout
	}
	if cfg.MaxTraceEvents <= 0 {
		cfg.MaxTraceEvents = defaultMaxTraceEvents
	}
	if cfg.FailOnLockOrder {
		cfg.DetectLockOrder = true
	}
	return cfg
}

// Run executes fn under a deterministic 1-token controlled concurrency scheduler driven by
// t's Choice-Tape inside a Go 1.27 testing/synctest bubble.
//
// Inside fn (and goroutines spawned via sched.Go / sched.WaitGroup.Go / sched.Tracked):
//   - Only one tracked goroutine holds the execution token at a time.
//   - Channels, timers, and WaitGroups used inside fn should be created inside fn so they
//     belong to the synctest bubble and are durably blocking.
//   - Do not call synctest.Wait() or homun.Advance() from inside fn (the coordinator owns Wait).
//   - Controlled synchronization primitives (sched.Mutex, sched.RWMutex, sched.WaitGroup,
//     sched.Once), cooperative channel/sleep helpers (sched.Recv, sched.Recv2, sched.Send,
//     sched.Sleep), sched.Point, and sched.Yield hand control to the coordinator.
//   - When fn returns, the bubble-scoped ctx passed to fn is canceled and background workers
//     (including context.AfterFunc callbacks wrapped with sched.Tracked) are drained; any
//     still-blocked worker after drain fails with FailureLeak ("sched:leak").
//   - Exact lock/WaitGroup/channel deadlocks fail immediately with FailureDeadlock
//     ("sched:deadlock") and symbolized user call sites.
//
// Panics if t is nil, fn is nil, or Run is nested inside an already active synctest bubble.
func Run(t *homun.T, cfg Config, fn func(ctx context.Context)) Report {
	if t == nil {
		panic("sched.Run: t must not be nil")
	}
	if fn == nil {
		panic("sched.Run: fn must not be nil")
	}
	if goregistry.CurrentInfo().BubbleID != 0 {
		panic("sched.Run: cannot nest inside an active synctest bubble (call sched.Run directly inside homun.Check, not inside homun.SyncTest)")
	}

	cfg = normalizeConfig(cfg)
	plan := t.Draw("sched:plan", GenSchedule(cfg.PCTDepth))
	rootNode, _ := goregistry.LookupNode()

	// Progress-based real-time watchdog started OUTSIDE the synctest bubble.
	// IMPORTANT: never read time.Now() inside the synctest bubble for watchdog comparison
	// (bubble time starts at 2000-01-01!). The coordinator only bumps an atomic progress
	// counter; the watchdog goroutine tracks exclusively real wall-clock time outside.
	var progressSeq atomic.Uint64
	watchdogStop := make(chan struct{})
	if cfg.WatchdogTimeout > 0 {
		timeout := cfg.WatchdogTimeout
		onWatchdog := cfg.onWatchdog
		planStr := plan.String()
		pollInterval := min(max(timeout/4, 10*time.Millisecond), 250*time.Millisecond)
		go func() {
			tk := time.NewTicker(pollInterval)
			defer tk.Stop()
			lastSeq := progressSeq.Load()
			lastRealChange := time.Now()
			for {
				select {
				case <-watchdogStop:
					return
				case now := <-tk.C:
					curSeq := progressSeq.Load()
					if curSeq != lastSeq {
						lastSeq = curSeq
						lastRealChange = now
						continue
					}
					if now.Sub(lastRealChange) >= timeout {
						buf := make([]byte, 64*1024)
						n := runtime.Stack(buf, true)
						msg := fmt.Sprintf("%s: watchdog timeout after %v without scheduler progress (%s)\n%s",
							FailureStuck, timeout, planStr, string(buf[:n]))
						if onWatchdog != nil {
							onWatchdog(msg)
							return
						}
						panic(msg)
					}
				}
			}
		}()
		defer close(watchdogStop)
	}

	var rep Report

	failedBefore := t.Failed()
	_, alreadyHadFailingSched := failingSchedRuns.Load(t)
	markFailingSched := false
	defer func() {
		if markFailingSched {
			if _, loaded := failingSchedRuns.LoadOrStore(t, struct{}{}); !loaded {
				t.Cleanup(func() { failingSchedRuns.Delete(t) })
			}
		}
	}()

	homun.SyncTest(t, func(bt *homun.T) {
		bubbleInfo := goregistry.CurrentInfo()
		if bubbleInfo.BubbleID == 0 {
			panic("sched.Run: internal error: expected non-zero synctest bubble ID inside homun.SyncTest")
		}

		// Sort PCT change steps once upfront for deterministic trigger matching.
		changeSteps := make([]int, len(plan.Changes))
		for i, cp := range plan.Changes {
			changeSteps[i] = cp.Step
		}
		slices.Sort(changeSteps)

		s := &Scheduler{
			bubbleID:     bubbleInfo.BubbleID,
			plan:         plan,
			cfg:          cfg,
			nextDropPrio: -1,
			changeSteps:  changeSteps,
			abortCh:      make(chan struct{}),
			mutexModels:  make(map[*Mutex]*mutexModel),
			rwModels:     make(map[*RWMutex]*rwModel),
			wgModels:     make(map[*WaitGroup]*wgModel),
			onceModels:   make(map[*Once]*onceModel),
			condModels:   make(map[*Cond]*condModel),
			poolModels:   make(map[*Pool]*poolModel),
			anyArrival:   make(chan struct{}, 1),
		}
		progressSeq.Add(1)

		activeBubbles.Store(s.bubbleID, s)
		activeBubbleCount.Add(1)
		defer func() {
			s.mu.Lock()
			s.finished = true
			s.sweepResidualLocksLocked()
			s.mu.Unlock()
			s.abortOnce.Do(func() { close(s.abortCh) })
			activeBubbles.Delete(s.bubbleID)
			activeBubbleCount.Add(-1)
		}()

		runCtx, cancelRun := context.WithCancel(bt.Context())
		defer cancelRun()

		bubbleStart := time.Now()

		// Spawn root worker [0].
		s.mu.Lock()
		root := s.spawnWorkerLocked([]int{0}, func() {
			fn(runCtx)
		}, nil, rootNode)
		s.rootWorker = root
		s.mu.Unlock()

		// Wait until root worker has registered its rtGid and parked at entry.
		synctest.Wait()

		var (
			failID         string
			failMsg        string
			rethrowPanic   bool
			rethrowVal     any
			deadlockDetail string
		)

		for {
			progressSeq.Add(1)
			s.mu.Lock()

			// 1. Check untracked goroutine or cross-bubble shared-lock violation.
			if s.untrackedMsg != "" {
				failID = s.untrackedFailID
				if failID == "" {
					failID = FailureUntracked
				}
				failMsg = s.untrackedMsg
				s.freezeSnapshotLocked(false, nil)
				s.mu.Unlock()
				s.abortAndDrain(cancelRun)
				break
			}

			// 2. Check worker panic / homun failure signal.
			if s.workerPanic {
				rethrowPanic = true
				rethrowVal = s.workerPanicVal
				s.freezeSnapshotLocked(false, nil)
				s.mu.Unlock()
				s.abortAndDrain(cancelRun)
				break
			}

			// 3. Enforce virtual-time budget BEFORE checking liveCount == 0 so a root that
			// calls raw time.Sleep(>MaxVirtualTime) and returns immediately is still caught.
			if elapsed := time.Since(bubbleStart); elapsed > cfg.MaxVirtualTime {
				if s.draining {
					failID = FailureLeak
					failMsg = fmt.Sprintf("sched: leaked goroutine(s) exceeded MaxVirtualTime (%v) during teardown\n%s", cfg.MaxVirtualTime, s.formatWorkerDumpLocked())
				} else {
					failID = FailureMaxVirtualTime
					failMsg = fmt.Sprintf("sched: exceeded MaxVirtualTime (%v; elapsed %v)\n%s", cfg.MaxVirtualTime, elapsed, s.formatWorkerDumpLocked())
				}
				s.freezeSnapshotLocked(false, nil)
				s.mu.Unlock()
				s.abortAndDrain(cancelRun)
				break
			}

			// 4. Cancel runCtx once root exits BEFORE terminating on liveCount == 0 so any
			// context.AfterFunc(ctx, sched.Tracked(...)) callbacks execute and drain cleanly
			// under the coordinator rather than firing during deferred cleanup after exit.
			if s.rootWorker.state == stateExited && !s.draining {
				s.draining = true
				s.mu.Unlock()
				cancelRun()
				synctest.Wait()
				continue
			}

			liveCount := s.countLiveWorkersLocked()
			if liveCount == 0 {
				s.freezeSnapshotLocked(false, nil)
				s.finished = true
				s.mu.Unlock()
				s.abortOnce.Do(func() { close(s.abortCh) })
				break
			}

			// 5. Collect runnable workers sorted strictly by deterministic spawn path.
			runnable := s.collectRunnableSortedLocked()
			if len(runnable) == 0 {
				// Always run the finite 1<<62 virtual-time probe before declaring deadlock so
				// pending bubble timers (e.g. time.AfterFunc(d, sched.Tracked(wg.Done)) or a
				// sleeping cross-goroutine unlocker) get a chance to fire in 0 real time!
				// If no timer exists in the bubble, Go's synctest advances instantly to +1<<62
				// and probeFired becomes true in 0 real nanoseconds.
				select {
				case <-s.anyArrival:
				default:
				}
				s.mu.Unlock()

				tm := time.NewTimer(maxSafeProbeDuration)
				probeFired := false
				select {
				case <-s.anyArrival:
					tm.Stop()
				case <-tm.C:
					probeFired = true
				}
				// Second synctest.Wait() settles all same-instant timer wakes into parked arrivals.
				synctest.Wait()

				if probeFired {
					s.mu.Lock()
					if s.countLiveWorkersLocked() > 0 && len(s.collectRunnableSortedLocked()) == 0 {
						reason, cycle := s.detectWaitForDeadlockLocked()
						if reason == "" {
							reason = fmt.Sprintf("all %d live goroutine(s) blocked, no pending timers", s.countLiveWorkersLocked())
						}
						if s.draining {
							failID = FailureLeak
							failMsg = fmt.Sprintf("sched: leaked goroutine(s) remain blocked after root returned (%s)\n%s", reason, s.formatWorkerDumpLocked())
							s.freezeSnapshotLocked(false, nil)
						} else {
							failID = FailureDeadlock
							deadlockDetail = fmt.Sprintf("sched: deadlock detected (%s)\n%s", reason, s.formatWorkerDumpLocked())
							s.freezeSnapshotLocked(true, cycle)
						}
						s.mu.Unlock()
						s.abortAndDrain(cancelRun)
						break
					}
					s.mu.Unlock()
				}
				continue
			}

			// 6. Enforce MaxSteps budget.
			if s.steps >= cfg.MaxSteps {
				if s.draining {
					failID = FailureLeak
					failMsg = fmt.Sprintf("sched: leaked goroutine(s) did not exit within MaxSteps (%d)\n%s", cfg.MaxSteps, s.formatWorkerDumpLocked())
				} else {
					failID = FailureMaxSteps
					failMsg = fmt.Sprintf("sched: exceeded MaxSteps (%d) (possible livelock)\n%s", cfg.MaxSteps, s.formatWorkerDumpLocked())
				}
				s.freezeSnapshotLocked(false, nil)
				s.mu.Unlock()
				s.abortAndDrain(cancelRun)
				break
			}

			s.steps++

			// 7. Apply PCT priority-change point(s) at this step.
			for s.changeCursor < len(s.changeSteps) && s.changeSteps[s.changeCursor] < s.steps {
				s.changeCursor++
			}
			for s.changeCursor < len(s.changeSteps) && s.changeSteps[s.changeCursor] == s.steps {
				if len(runnable) > 1 {
					top := s.pickHighestPriorityLocked(runnable)
					top.priority = s.nextDropPrio
					s.nextDropPrio--
				}
				s.changeCursor++
			}

			// 8. Pick highest-priority runnable worker (tie-break by lexicographic spawn path).
			chosen := s.pickHighestPriorityLocked(runnable)
			if s.lastDispatched == nil {
				s.recordTraceFullLocked(rawEvent{
					step:       s.steps,
					worker:     chosen.pathStr,
					prevWorker: "",
					kind:       "switch",
					preempted:  false,
					pc:         chosen.lastPC,
				})
			} else if s.lastDispatched != chosen {
				// Count voluntary preemptions (when the previous worker was still runnable).
				preempted := s.lastDispatched.state == stateRunnable
				if preempted {
					s.preemptions++
				}
				s.recordTraceFullLocked(rawEvent{
					step:       s.steps,
					worker:     chosen.pathStr,
					prevWorker: s.lastDispatched.pathStr,
					kind:       "switch",
					preempted:  preempted,
					pc:         chosen.lastPC,
				})
			}
			s.lastDispatched = chosen
			s.tokenHolder = chosen
			chosen.state = stateRunning
			ch := chosen.resumeCh
			s.mu.Unlock()

			// 9. Dispatch execution token and wait for bubble quiescence.
			ch <- tokenResume
			synctest.Wait()

			s.mu.Lock()
			s.tokenHolder = nil
			s.mu.Unlock()
		}

		// Finalize report from the pre-abort frozen snapshot.
		rep = s.finalizeReport(plan)

		lockOrderFail := cfg.FailOnLockOrder && len(rep.LockOrderWarnings) > 0 &&
			!rethrowPanic && deadlockDetail == "" && failID == "" && !bt.Failed()
		thisRunFailed := rethrowPanic || deadlockDetail != "" || failID != "" || lockOrderFail || (!failedBefore && bt.Failed())
		if thisRunFailed {
			markFailingSched = true
		}
		// Automatically attach a frozen "sched" trace section before rethrow/Fatalf,
		// preserving the first failing sched.Run section if multiple runs execute in one iteration.
		if !alreadyHadFailingSched {
			rep.AttachTrace(bt, "")
		}

		// Emit failure/panic INSIDE homun.SyncTest's callback (after abortAndDrain) so even if
		// an unabortable raw <-ch worker triggers a teardown bubble deadlock, homun.SyncTest
		// preserves our exact FailureID & worker dump while setting synctestDeadlocked=true
		// to enforce maxSyncTestDeadlockShrinks.
		if rethrowPanic {
			panic(rethrowVal)
		}
		if deadlockDetail != "" {
			bt.FailureID(FailureDeadlock)
			bt.Fatalf("%s", deadlockDetail)
		}
		if failID != "" {
			bt.FailureID(failID)
			bt.Fatalf("%s", failMsg)
		}
		if lockOrderFail {
			bt.FailureID(FailureLockOrder + ":" + minCanonicalLockOrderSitePair(rep.LockOrderWarnings))
			bt.Fatalf("%s", formatLockOrderWarnings(rep.LockOrderWarnings))
		}
	})

	return rep
}

func (s *Scheduler) spawnWorkerLocked(path []int, fn func(), onExit func(), parentNode any) *worker {
	pCopy := slices.Clone(path)
	prio := s.plan.Priorities[hashSpawnPath(pCopy)]
	spawnPC := captureUserPC()
	w := &worker{
		sched:         s,
		path:          pCopy,
		pathStr:       formatPath(pCopy),
		priority:      prio,
		state:         stateSpawning,
		resumeCh:      make(chan resumeAction, 1),
		lastPC:        spawnPC,
		heldMutexes:   make(map[*Mutex]struct{}),
		heldRWWrite:   make(map[*RWMutex]struct{}),
		heldRWReadCnt: make(map[*RWMutex]int),
	}
	s.workers = append(s.workers, w)
	s.recordTraceLocked(w.pathStr, "spawn", spawnPC)

	go func() {
		info, unbind := goregistry.Bind(w)
		var unbindNode func()
		if parentNode != nil {
			_, unbindNode = goregistry.PushNode(parentNode)
		}
		s.mu.Lock()
		w.gid = info.GID
		w.unbind = unbind
		w.unbindNode = unbindNode
		s.mu.Unlock()

		defer func() {
			r := recover()
			s.mu.Lock()
			aborted := s.aborted
			s.mu.Unlock()

			// Only release locks owned by w on panic or abort unwind. On normal worker exit,
			// preserve held locks so legal cross-goroutine unlock handoffs work and forgotten
			// unlocks are caught (residual locks are swept at run teardown).
			if r != nil || aborted {
				w.releaseAllHeldLocks()
			}
			if unbindNode != nil {
				unbindNode()
			}
			goregistry.DeleteNodeByGID(info.GID)
			unbind()
			if onExit != nil {
				onExit()
			}

			s.mu.Lock()
			w.state = stateExited
			w.waitingLock = nil
			w.waitingRead = false
			if s.tokenHolder == w {
				s.tokenHolder = nil
			}
			if r != nil {
				if _, isAbort := r.(schedAbortSignal); !isAbort {
					if !s.workerPanic {
						s.workerPanic = true
						s.workerPanicVal = captureWorkerPanic(r)
					}
				}
			}
			s.recordTraceLocked(w.pathStr, "exit", 0)
			// Signal arrival so a coordinator parked on a timer probe sees worker exit/panic immediately.
			s.signalArrivalLocked()
			s.mu.Unlock()
		}()

		// Park at entry until coordinator dispatches our first execution token.
		s.mu.Lock()
		if s.aborted {
			s.mu.Unlock()
			return
		}
		w.state = stateRunnable
		s.signalArrivalLocked()
		s.mu.Unlock()

		act := <-w.resumeCh
		if act == tokenAbort {
			return
		}
		fn()
	}()
	return w
}

func captureWorkerPanic(r any) any {
	if tape.IsControlSignal(r) {
		return r
	}
	return tape.CapturedPanicSignal{
		Val:       r,
		PanicType: fmt.Sprintf("%T", r),
		Location:  symbolizePC(captureUserPC()),
		Stack:     tape.TrimPanicStack(string(debug.Stack())),
	}
}

func (s *Scheduler) abortAndDrain(cancelRun context.CancelFunc) {
	s.mu.Lock()
	s.aborted = true
	s.mu.Unlock()

	s.abortOnce.Do(func() { close(s.abortCh) })
	cancelRun()
	// Settle any goroutines woken by abortCh / cancelRun before unwinding parked workers.
	synctest.Wait()

	for step := 0; ; step++ {
		s.mu.Lock()
		maxIter := len(s.workers)*4 + 16
		if step >= maxIter {
			s.mu.Unlock()
			break
		}
		var target *worker
		for _, w := range s.workers {
			switch w.state {
			case stateRunnable, stateBlockedLock, stateBlockedRWL, stateBlockedWG, stateBlockedOnce, stateBlockedCond:
				if target == nil || comparePath(w.path, target.path) < 0 {
					target = w
				}
			}
		}
		if target == nil {
			s.mu.Unlock()
			break
		}
		target.state = stateRunning
		ch := target.resumeCh
		s.mu.Unlock()

		ch <- tokenAbort
		synctest.Wait()
	}

	// Cleanly sweep any locks still held by unabortable raw-blocked workers and unbind
	// their goregistry entries (both sched and node maps) so outer/package-level locks
	// and active counts never leak.
	s.mu.Lock()
	s.finished = true
	s.sweepResidualLocksLocked()
	var unbinds []func()
	var leakedGIDs []uint64
	for _, w := range s.workers {
		if w.state != stateExited {
			if w.unbindNode != nil {
				unbinds = append(unbinds, w.unbindNode)
			}
			if w.gid != 0 {
				leakedGIDs = append(leakedGIDs, w.gid)
			}
			if w.unbind != nil {
				unbinds = append(unbinds, w.unbind)
			}
		}
	}
	s.mu.Unlock()
	for _, ub := range unbinds {
		ub()
	}
	for _, gid := range leakedGIDs {
		goregistry.DeleteNodeByGID(gid)
	}
}

func (s *Scheduler) countLiveWorkersLocked() int {
	n := 0
	for _, w := range s.workers {
		if w.state != stateExited {
			n++
		}
	}
	return n
}

func (s *Scheduler) collectRunnableSortedLocked() []*worker {
	var out []*worker
	for _, w := range s.workers {
		if w.state == stateRunnable {
			out = append(out, w)
		}
	}
	slices.SortFunc(out, func(a, b *worker) int {
		return comparePath(a.path, b.path)
	})
	return out
}

func (s *Scheduler) pickHighestPriorityLocked(runnable []*worker) *worker {
	best := runnable[0]
	for _, w := range runnable[1:] {
		if w.priority > best.priority {
			best = w
		}
	}
	return best
}

func (s *Scheduler) signalArrivalLocked() {
	select {
	case s.anyArrival <- struct{}{}:
	default:
	}
}

func (s *Scheduler) lockIDOfLocked(obj any) string {
	switch x := obj.(type) {
	case *Mutex:
		if lm := s.mutexModels[x]; lm != nil {
			return lm.id
		}
	case *RWMutex:
		if rm := s.rwModels[x]; rm != nil {
			return rm.id
		}
	case *WaitGroup:
		if wm := s.wgModels[x]; wm != nil {
			return wm.id
		}
	case *Once:
		if om := s.onceModels[x]; om != nil {
			return om.id
		}
	case *Cond:
		if cm := s.condModels[x]; cm != nil {
			return cm.id
		}
	}
	return ""
}

func (s *Scheduler) freezeSnapshotLocked(deadlock bool, cycle []string) {
	if s.frozen.captured {
		return
	}
	s.traceFrozen = true
	ws := slices.Clone(s.workers)
	slices.SortFunc(ws, func(a, b *worker) int { return comparePath(a.path, b.path) })
	rawWorkers := make([]rawWorkerInfo, len(ws))
	for i, w := range ws {
		rawWorkers[i] = rawWorkerInfo{
			path:      w.pathStr,
			priority:  w.priority,
			state:     w.state.traceState(),
			waitingOn: s.lockIDOfLocked(w.waitingLock),
			pc:        w.lastPC,
		}
	}
	s.frozen = frozenSnapshot{
		captured:      true,
		steps:         s.steps,
		preemptions:   s.preemptions,
		goroutines:    len(s.workers),
		deadlock:      deadlock,
		deadlockCycle: slices.Clone(cycle),
		omittedEvents: s.omittedEvents,
		rawWorkers:    rawWorkers,
		rawEvents:     s.traceRing.Snapshot(),
		lockEdges:     cloneLockEdgesLocked(s.lockEdges),
	}
}

func (s *Scheduler) finalizeReport(plan Schedule) Report {
	s.mu.Lock()
	if !s.frozen.captured {
		s.freezeSnapshotLocked(false, nil)
	}
	snap := s.frozen
	s.mu.Unlock()

	rep := Report{
		Steps:         snap.steps,
		Preemptions:   snap.preemptions,
		Goroutines:    snap.goroutines,
		Deadlock:      snap.deadlock,
		DeadlockCycle: slices.Clone(snap.deadlockCycle),
		PCTDepth:      s.cfg.PCTDepth,
		Schedule:      plan,
		OmittedEvents: snap.omittedEvents,
	}
	if len(snap.rawWorkers) > 0 {
		rep.Workers = make([]WorkerInfo, len(snap.rawWorkers))
		for i, rw := range snap.rawWorkers {
			rep.Workers[i] = WorkerInfo{
				Path:      rw.path,
				Priority:  rw.priority,
				State:     rw.state,
				WaitingOn: rw.waitingOn,
				Location:  symbolizePC(rw.pc),
			}
		}
	}
	if len(snap.rawEvents) > 0 {
		rep.Trace = make([]Event, len(snap.rawEvents))
		for i, ev := range snap.rawEvents {
			rep.Trace[i] = Event{
				Step:       ev.step,
				Worker:     ev.worker,
				PrevWorker: ev.prevWorker,
				Kind:       ev.kind,
				Preempted:  ev.preempted,
				LockID:     ev.lockID,
				Location:   symbolizePC(ev.pc),
				Detail:     ev.detail,
			}
		}
	}
	if len(snap.lockEdges) > 0 {
		rep.LockOrderWarnings = computeLockOrderWarnings(snap.lockEdges)
	}
	return rep
}

func (s *Scheduler) recordTraceFullLocked(ev rawEvent) {
	if s.aborted || s.traceFrozen {
		return
	}
	if s.traceRing.Push(ev, s.cfg.MaxTraceEvents) {
		s.omittedEvents++
	}
}

func (s *Scheduler) recordTraceLocked(workerPath, kind string, pc uintptr) {
	s.recordTraceFullLocked(rawEvent{
		step:   s.steps,
		worker: workerPath,
		kind:   kind,
		pc:     pc,
	})
}

func (s *Scheduler) recordTraceWithLockLocked(workerPath, kind, lockID string, pc uintptr) {
	s.recordTraceFullLocked(rawEvent{
		step:   s.steps,
		worker: workerPath,
		kind:   kind,
		lockID: lockID,
		pc:     pc,
	})
}

func (s *Scheduler) recordViolationLocked(failID string, pc uintptr, msg string) {
	if s.untrackedMsg == "" {
		s.untrackedFailID = failID
		loc := symbolizePC(pc)
		if loc != "" {
			s.untrackedMsg = fmt.Sprintf("%s at %s", msg, loc)
		} else {
			s.untrackedMsg = msg
		}
		s.signalArrivalLocked()
	}
}

func (s *Scheduler) recordViolation(failID string, pc uintptr, msg string) {
	s.mu.Lock()
	s.recordViolationLocked(failID, pc, msg)
	s.mu.Unlock()
}

func (s *Scheduler) recordUntrackedLocked(pc uintptr, op string) {
	s.recordViolationLocked(
		FailureUntracked,
		pc,
		fmt.Sprintf("sched: untracked goroutine inside controlled bubble called %s (spawn goroutines via sched.Go / sched.WaitGroup.Go / sched.Tracked)", op),
	)
}

func (s *Scheduler) recordUntracked(pc uintptr, op string) {
	s.mu.Lock()
	s.recordUntrackedLocked(pc, op)
	s.mu.Unlock()
}

// lookupCurrent returns the active (*Scheduler, *worker) for the calling goroutine.
// Returns (nil, nil, false) when no controlled scheduler is active or the goroutine is
// outside any active controlled bubble (clean passthrough).
// If the goroutine is inside an active controlled bubble WITHOUT being tracked, it records
// FailureUntracked on that bubble's Scheduler and returns (sched, nil, true); callers MUST
// NOT fall through to blocking stdlib operations when active && w == nil.
func lookupCurrent(op string) (*Scheduler, *worker, bool) {
	if !goregistry.Active() && activeBubbleCount.Load() == 0 {
		return nil, nil, false
	}
	val, info, ok := goregistry.Lookup()
	if ok {
		if w, isWorker := val.(*worker); isWorker && w != nil {
			return w.sched, w, true
		}
	}
	if info.BubbleID != 0 {
		if s, exists := lookupSchedulerForBubble(info.BubbleID); exists {
			s.recordUntracked(captureUserPC(), op)
			return s, nil, true
		}
	}
	return nil, nil, false
}

// parkRunnable transitions w to stateRunnable, parks on w.resumeCh, and panics with
// schedAbortSignal if the coordinator aborts the run.
func (w *worker) parkRunnable(kind string, pc uintptr) {
	w.parkRunnableWithLock(kind, "", pc)
}

func (w *worker) parkRunnableWithLock(kind, lockID string, pc uintptr) {
	s := w.sched
	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	w.atomicStreak = 0
	w.lastPC = pc
	w.state = stateRunnable
	if s.tokenHolder == w {
		s.tokenHolder = nil
	} else {
		s.signalArrivalLocked()
	}
	s.recordTraceWithLockLocked(w.pathStr, kind, lockID, pc)
	ch := w.resumeCh
	s.mu.Unlock()

	if act := <-ch; act == tokenAbort {
		panic(schedAbortSignal{})
	}
}

// ensureToken guarantees w holds the coordinator's execution token before mutating any
// scheduler model state. If w was woken spontaneously without the token, it records arrival
// and parks until explicitly dispatched.
func (w *worker) ensureToken(pc uintptr) {
	s := w.sched
	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	if s.tokenHolder == w {
		s.mu.Unlock()
		return
	}
	w.lastPC = pc
	w.state = stateRunnable
	s.signalArrivalLocked()
	s.recordTraceLocked(w.pathStr, "arrival", pc)
	ch := w.resumeCh
	s.mu.Unlock()

	if act := <-ch; act == tokenAbort {
		panic(schedAbortSignal{})
	}
}

func (w *worker) releaseAllHeldLocks() {
	s := w.sched
	s.mu.Lock()
	defer s.mu.Unlock()

	for m := range w.heldMutexes {
		if lm, ok := s.mutexModels[m]; ok && lm.owner == w {
			w.removeHeldLock(m, true)
			lm.owner = nil
			globalLockMu.Lock()
			trackGlobalLockReleaseLocked(m, s.bubbleID)
			m.mu.Unlock()
			globalLockMu.Unlock()
			s.wakeAllLocked(lm.waiters)
			lm.waiters = nil
		}
		delete(w.heldMutexes, m)
	}
	for rw := range w.heldRWWrite {
		if rm, ok := s.rwModels[rw]; ok && rm.writer == w {
			w.removeHeldLock(rw, true)
			rm.writer = nil
			globalLockMu.Lock()
			trackGlobalLockReleaseLocked(rw, s.bubbleID)
			rw.mu.Unlock()
			globalLockMu.Unlock()
			s.wakeRWAfterWriteUnlockLocked(rm)
		}
		delete(w.heldRWWrite, rw)
	}
	for rw, cnt := range w.heldRWReadCnt {
		w.removeAllHeldLock(rw, false)
		if rm, ok := s.rwModels[rw]; ok {
			delete(rm.readerCohort, w)
			if cur := rm.readers[w]; cur > 0 {
				delete(rm.readers, w)
				globalLockMu.Lock()
				for range cur {
					trackGlobalLockReleaseLocked(rw, s.bubbleID)
					rw.mu.RUnlock()
				}
				globalLockMu.Unlock()
				if len(rm.readers) == 0 {
					s.wakeRWAfterLastRUnlockLocked(rm)
				}
			}
		} else {
			globalLockMu.Lock()
			for range cnt {
				trackGlobalLockReleaseLocked(rw, s.bubbleID)
				rw.mu.RUnlock()
			}
			globalLockMu.Unlock()
		}
		delete(w.heldRWReadCnt, rw)
	}
	w.heldOrder = nil
	// Remove w from any readerCohort it may have been admitted to before abort.
	for _, rm := range s.rwModels {
		if _, in := rm.readerCohort[w]; in {
			delete(rm.readerCohort, w)
			if len(rm.readers) == 0 && len(rm.readerCohort) == 0 {
				s.wakeRWAfterLastRUnlockLocked(rm)
			}
		}
	}
}

// sweepResidualLocksLocked unlocks any physical sync.Mutex/sync.RWMutex/Once still owned by
// this Scheduler at teardown (e.g. locks left held by a worker that exited without unlocking
// or by an unabortable native-blocked worker) so package-level locks never stay locked across runs.
func (s *Scheduler) sweepResidualLocksLocked() {
	for m, lm := range s.mutexModels {
		if lm.owner != nil {
			lm.owner.removeHeldLock(m, true)
			delete(lm.owner.heldMutexes, m)
			lm.owner = nil
			globalLockMu.Lock()
			trackGlobalLockReleaseLocked(m, s.bubbleID)
			m.mu.Unlock()
			globalLockMu.Unlock()
		}
	}
	for rw, rm := range s.rwModels {
		if rm.writer != nil {
			rm.writer.removeHeldLock(rw, true)
			delete(rm.writer.heldRWWrite, rw)
			rm.writer = nil
			globalLockMu.Lock()
			trackGlobalLockReleaseLocked(rw, s.bubbleID)
			rw.mu.Unlock()
			globalLockMu.Unlock()
		}
		if len(rm.readers) > 0 {
			globalLockMu.Lock()
			for r, cnt := range rm.readers {
				r.removeAllHeldLock(rw, false)
				delete(r.heldRWReadCnt, rw)
				for range cnt {
					trackGlobalLockReleaseLocked(rw, s.bubbleID)
					rw.mu.RUnlock()
				}
			}
			globalLockMu.Unlock()
			clear(rm.readers)
		}
		clear(rm.readerCohort)
	}
	for o, om := range s.onceModels {
		if om.running != nil {
			om.running = nil
			globalLockMu.Lock()
			trackGlobalLockReleaseLocked(o, s.bubbleID)
			o.execMu.Unlock()
			globalLockMu.Unlock()
		}
	}
}

func (s *Scheduler) formatWorkerDumpLocked() string {
	ws := slices.Clone(s.workers)
	slices.SortFunc(ws, func(a, b *worker) int { return comparePath(a.path, b.path) })
	var b strings.Builder
	for _, w := range ws {
		if w.state == stateExited {
			continue
		}
		loc := symbolizePC(w.lastPC)
		if loc == "" {
			loc = "<unknown>"
		}
		fmt.Fprintf(&b, "  worker[%s] state=%s prio=%d at %s\n", w.pathStr, w.state.String(), w.priority, loc)
	}
	return strings.TrimRight(b.String(), "\n")
}

func (st workerState) traceState() string {
	switch st {
	case stateSpawning:
		return "spawning"
	case stateRunnable:
		return "runnable"
	case stateRunning:
		return "running"
	case stateBlockedLock:
		return "blocked_lock"
	case stateBlockedRWL:
		return "blocked_rwl"
	case stateBlockedWG:
		return "blocked_wg"
	case stateBlockedOnce:
		return "blocked_once"
	case stateBlockedCond:
		return "blocked_cond"
	case stateBlockedNative:
		return "blocked_native"
	case stateExited:
		return "exited"
	default:
		return "unknown"
	}
}

func (st workerState) String() string {
	switch st {
	case stateSpawning:
		return "spawning"
	case stateRunnable:
		return "runnable"
	case stateRunning:
		return "running"
	case stateBlockedLock:
		return "blocked(Mutex)"
	case stateBlockedRWL:
		return "blocked(RWMutex)"
	case stateBlockedWG:
		return "blocked(WaitGroup)"
	case stateBlockedOnce:
		return "blocked(Once)"
	case stateBlockedCond:
		return "blocked(Cond)"
	case stateBlockedNative:
		return "blocked(native)"
	case stateExited:
		return "exited"
	default:
		return "unknown"
	}
}
