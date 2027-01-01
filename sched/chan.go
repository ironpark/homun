package sched

import (
	"context"
	randv2 "math/rand/v2"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/ironpark/homun/internal/goregistry"
)

// Go spawns fn as a tracked child goroutine under the active controlled scheduler,
// inheriting any active per-goroutine sim.NodeEnv binding.
// Outside an active sched.Run bubble, Go executes `go fn()` directly (still propagating
// any active sim.NodeEnv binding).
func Go(fn func()) {
	if fn == nil {
		panic("sched.Go: fn must not be nil")
	}
	parentNode, _ := goregistry.LookupNode()
	s, w, active := lookupCurrent("Go")
	if !active {
		if parentNode != nil {
			go func() {
				_, pop := goregistry.PushNode(parentNode)
				defer pop()
				fn()
			}()
			return
		}
		go fn()
		return
	}
	if w == nil {
		runtime.Goexit()
	}
	pc := captureUserPC()
	w.ensureToken(pc)

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	childIdx := w.childCount
	w.childCount++
	childPath := make([]int, len(w.path)+1)
	copy(childPath, w.path)
	childPath[len(w.path)] = childIdx
	s.spawnWorkerLocked(childPath, fn, nil, parentNode)
	s.mu.Unlock()

	// Yield a preemption point right after spawning so the scheduler can choose whether
	// parent or newly spawned child runs next.
	w.parkRunnable("go_spawn", pc)
}

// Tracked wraps fn so that even if invoked via an external spawner (e.g. errgroup.Group.Go
// or context.AfterFunc) inside a controlled bubble, the closure executes as a tracked child
// goroutine with a unique deterministic spawn path and inherits the sim.NodeEnv active when
// Tracked was constructed.
//
// Each invocation of the returned wrapper receives a distinct child path, always unblocks
// cleanly on scheduler abort, and falls back directly to fn() (still preserving the captured
// sim.NodeEnv) if called outside sched.Run or after Run finishes.
func Tracked(fn func()) func() {
	if fn == nil {
		panic("sched.Tracked: fn must not be nil")
	}
	parentNode, _ := goregistry.LookupNode()
	s, w, active := lookupCurrent("Tracked")
	if !active || w == nil {
		if parentNode == nil {
			return fn
		}
		return func() {
			_, pop := goregistry.PushNode(parentNode)
			defer pop()
			fn()
		}
	}
	pc := captureUserPC()
	w.ensureToken(pc)

	s.mu.Lock()
	baseIdx := w.childCount
	w.childCount++
	basePath := make([]int, len(w.path)+1)
	copy(basePath, w.path)
	basePath[len(w.path)] = baseIdx
	s.mu.Unlock()

	var invokeSeq atomic.Int64
	return func() {
		callIdx := int(invokeSeq.Add(1) - 1)
		childPath := make([]int, len(basePath)+1)
		copy(childPath, basePath)
		childPath[len(basePath)] = callIdx

		done := make(chan struct{})
		var closeOnce sync.Once
		closeDone := func() { closeOnce.Do(func() { close(done) }) }

		s.mu.Lock()
		if s.aborted {
			s.mu.Unlock()
			return
		}
		if s.finished {
			s.mu.Unlock()
			if parentNode != nil {
				_, pop := goregistry.PushNode(parentNode)
				defer pop()
			}
			fn()
			return
		}
		s.spawnWorkerLocked(childPath, fn, closeDone, parentNode)
		s.mu.Unlock()

		// If invoked synchronously from an already-tracked worker in this scheduler, wait
		// with cooperative native-block tracking and abort responsiveness. Use goregistry.Lookup
		// directly so external spawners (the intended callers of Tracked) are not flagged untracked.
		if val, _, ok := goregistry.Lookup(); ok {
			if cw, isW := val.(*worker); isW && cw != nil && cw.sched == s {
				callPC := captureUserPC()
				cw.enterNativeBlock(callPC)
				select {
				case <-done:
				case <-s.abortCh:
					panic(schedAbortSignal{})
				}
				cw.leaveNativeBlock("tracked_wait", callPC)
				return
			}
		}

		select {
		case <-done:
		case <-s.abortCh:
		}
	}
}

// AfterFunc wraps context.AfterFunc so the callback f executes as a tracked child
// goroutine under the active controlled scheduler. Passing f == nil preserves stdlib
// context.AfterFunc semantics (panics only if/when ctx is canceled before stop is called).
func AfterFunc(ctx context.Context, f func()) (stop func() bool) {
	if f == nil {
		return context.AfterFunc(ctx, nil)
	}
	return context.AfterFunc(ctx, Tracked(f))
}

// TimeAfterFunc wraps stdlib time.AfterFunc so non-nil callbacks execute as tracked child
// goroutines under the active controlled scheduler (preserving sim.NodeEnv inheritance too).
// Passing f == nil preserves Go 1.27 stdlib time.AfterFunc semantics (safe to Stop before fire).
func TimeAfterFunc(d time.Duration, f func()) *time.Timer {
	if f == nil {
		return time.AfterFunc(d, nil)
	}
	return time.AfterFunc(d, Tracked(f))
}

// Point introduces an explicit cooperative preemption point in a controlled sched.Run.
// Outside an active sched.Run bubble, Point is a fast single-atomic-load no-op (~1ns).
func Point() {
	_, w, active := lookupCurrent("Point")
	if !active || w == nil {
		return
	}
	pc := captureUserPC()
	w.parkRunnable("point", pc)
}

// Yield yields execution and demotes the calling worker's PCT priority below all current
// priorities so spin/polling loops cannot starve lower-priority workers into false max_steps.
// Outside an active sched.Run bubble, Yield delegates directly to runtime.Gosched().
func Yield() {
	s, w, active := lookupCurrent("Yield")
	if !active {
		runtime.Gosched()
		return
	}
	if w == nil {
		return
	}
	pc := captureUserPC()
	w.ensureToken(pc)

	s.mu.Lock()
	w.priority = s.nextDropPrio
	s.nextDropPrio--
	s.mu.Unlock()

	w.parkRunnable("yield", pc)
}

// Recv receives a single value from ch with controlled pre/post preemption hooks and
// abortable teardown. If the worker wakes spontaneously (without holding the execution token),
// Recv parks the worker before returning v to the caller so subsequent expressions cannot race.
func Recv[T any](ch <-chan T) T {
	v, _ := Recv2(ch)
	return v
}

// Recv2 performs a comma-ok receive from ch with controlled pre/post preemption hooks and
// abortable teardown.
func Recv2[T any](ch <-chan T) (T, bool) {
	s, w, active := lookupCurrent("Recv")
	if !active {
		v, ok := <-ch
		return v, ok
	}
	if w == nil {
		runtime.Goexit()
	}
	pc := captureUserPC()
	w.ensureToken(pc)
	w.parkRunnable("recv_pre", pc)

	w.enterNativeBlock(pc)
	var (
		v  T
		ok bool
	)
	select {
	case v, ok = <-ch:
	case <-s.abortCh:
		panic(schedAbortSignal{})
	}
	w.leaveNativeBlock("recv_post", pc)
	return v, ok
}

// Recv2Like performs a comma-ok receive from ch, returning ok with the defined ~bool type B
// inferred from a pointer witness (*B, e.g. &ok or (*Flag)(nil)) without reading *witness.
// Used by AST-injected comma-ok receives targeting defined ~bool variables (`type Flag bool`).
func Recv2Like[T any, B ~bool](ch <-chan T, _ *B) (T, B) {
	v, ok := Recv2(ch)
	return v, B(ok)
}

// Send sends v on ch with controlled pre/post preemption hooks and abortable teardown.
func Send[T any](ch chan<- T, v T) {
	s, w, active := lookupCurrent("Send")
	if !active {
		ch <- v
		return
	}
	if w == nil {
		runtime.Goexit()
	}
	pc := captureUserPC()
	w.ensureToken(pc)
	w.parkRunnable("send_pre", pc)

	w.enterNativeBlock(pc)
	completed := false
	defer func() {
		if !completed {
			// If `ch <- v` panicked (e.g. send on closed channel woken by another worker's
			// close(ch)) and user code recovers/defers it, reacquire the single-worker token
			// first so user recovery never runs concurrently with the closer.
			s.mu.Lock()
			aborted := s.aborted
			hasToken := s.tokenHolder == w
			if hasToken && w.state == stateBlockedNative {
				w.state = stateRunning
			}
			s.mu.Unlock()
			if !aborted && !hasToken {
				w.ensureToken(pc)
			}
		}
	}()
	select {
	case ch <- v:
		completed = true
	case <-s.abortCh:
		completed = true
		panic(schedAbortSignal{})
	}
	w.leaveNativeBlock("send_post", pc)
}

// SendTo returns a single-argument send closure for ch so generic type inference resolves T
// solely from ch's element type, preserving Go's normal assignability rules for v (e.g.
// concrete values sent on interface-typed channels such as `chan error` or `chan any`).
//
// Evaluation order matches `ch <- v`: calling SendTo(ch) evaluates ch first without parking,
// then invoking the returned closure evaluates v and performs the controlled send.
func SendTo[T any](ch chan<- T) func(T) {
	return func(v T) {
		Send(ch, v)
	}
}

// Sleep sleeps for virtual duration d with controlled pre/post arrival handling and
// abortable teardown.
func Sleep(d time.Duration) {
	s, w, active := lookupCurrent("Sleep")
	if !active {
		time.Sleep(d)
		return
	}
	if w == nil {
		runtime.Goexit()
	}
	pc := captureUserPC()
	w.ensureToken(pc)
	w.parkRunnable("sleep_pre", pc)

	if d <= 0 {
		return
	}
	w.enterNativeBlock(pc)
	tm := time.NewTimer(d)
	select {
	case <-tm.C:
	case <-s.abortCh:
		tm.Stop()
		panic(schedAbortSignal{})
	}
	w.leaveNativeBlock("sleep_post", pc)
}

// SelectStart returns a deterministic starting case index in [0, n) for multi-ready
// select lowering inside sched.Run, or a fair random index via math/rand/v2 outside
// sched.Run. Consumes zero Choice-Tape draws and introduces zero scheduling steps.
func SelectStart(n int) int {
	if n <= 1 {
		return 0
	}
	s, w, active := lookupCurrent("SelectStart")
	if !active {
		return randv2.IntN(n)
	}
	if w == nil {
		runtime.Goexit()
	}
	slot := hashSpawnPath(w.path) % len(s.plan.Priorities)
	s.mu.Lock()
	start := (int(s.plan.Priorities[slot]) + w.selectCount) % n
	if start < 0 {
		start += n
	}
	w.selectCount++
	s.mu.Unlock()
	return start
}

// Zero returns the zero value of ch's element type T.
// Used by AST select lowering to declare receive temporaries without spelling unnameable types.
func Zero[T any](<-chan T) T {
	var zero T
	return zero
}

// ValFor returns a curried identity function typed to ch's element type T so untyped
// constants, nil literals, and shift expressions type-check identically to `ch <- v`.
func ValFor[T any](chan<- T) func(T) T {
	return func(v T) T { return v }
}

// Active reports whether the current goroutine is executing inside an active sched.Run bubble.
// Used by AST select lowering so selects outside sched.Run execute a single native Go select
// with zero polling overhead or nil-gap bias.
func Active() bool {
	_, _, active := lookupCurrent("Active")
	return active
}

// AsRecv converts any receive-capable channel (including distinct defined channel types) to an
// unnamed `<-chan T` so AST select lowering can compare same-direction aliased channels cleanly.
func AsRecv[T any](ch <-chan T) <-chan T { return ch }

// AsSend converts any send-capable channel (including distinct defined channel types) to an
// unnamed `chan<- T` so AST select lowering can compare same-direction aliased channels cleanly.
func AsSend[T any](ch chan<- T) chan<- T { return ch }

// SelectEnterBlock transitions the calling worker into native blocking mode prior to a
// lowered multi-comm blocking `select`. The returned abortCh closes if the scheduler aborts,
// and the returned leave callback must be deferred so normal wakes and send-on-closed-channel
// panic unwinds both reacquire the single-worker execution token before returning to user code.
func SelectEnterBlock() (abortCh <-chan struct{}, leave func()) {
	s, w, active := lookupCurrent("SelectEnterBlock")
	if !active || w == nil {
		return nil, func() {}
	}
	pc := captureUserPC()
	w.ensureToken(pc)
	w.enterNativeBlock(pc)
	return s.abortCh, func() {
		s.mu.Lock()
		aborted := s.aborted
		hasToken := s.tokenHolder == w
		if hasToken && w.state == stateBlockedNative {
			w.state = stateRunning
		}
		s.mu.Unlock()
		if !aborted && !hasToken {
			w.ensureToken(pc)
		}
	}
}

// SelectAbort unwinds a lowered blocking `select` when SelectEnterBlock's abortCh closes.
func SelectAbort() {
	panic(schedAbortSignal{})
}

func (w *worker) enterNativeBlock(pc uintptr) {
	s := w.sched
	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	w.atomicStreak = 0
	w.lastPC = pc
	w.state = stateBlockedNative
	s.mu.Unlock()
}

func (w *worker) leaveNativeBlock(kind string, pc uintptr) {
	s := w.sched
	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	if s.tokenHolder == w {
		w.state = stateRunning
		s.mu.Unlock()
		w.parkRunnable(kind, pc)
		return
	}
	w.lastPC = pc
	w.state = stateRunnable
	s.signalArrivalLocked()
	s.recordTraceLocked(w.pathStr, "arrival_"+kind, pc)
	ch := w.resumeCh
	s.mu.Unlock()

	if act := <-ch; act == tokenAbort {
		panic(schedAbortSignal{})
	}
}
