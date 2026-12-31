package sched

const atomicSpinDemoteThreshold = 16

// AtomicPoint introduces a cooperative preemption point before a sync/atomic operation
// inside sched.Run. Outside an active sched.Run bubble, AtomicPoint is a fast single-load
// no-op (~1ns).
//
// If the same worker hits AtomicPoint 16 consecutive times without executing any non-atomic
// scheduling event (lock, channel, spawn, yield, sleep, or explicit Point), AtomicPoint
// demotes the worker's PCT priority like Yield so spin-wait loops (e.g. `for !flag.Load() {}`)
// cannot livelock against lower-priority writers.
func AtomicPoint() {
	_, w, active := lookupCurrent("AtomicPoint")
	if !active || w == nil {
		return
	}
	w.atomicPoint(captureUserPC())
}

func (w *worker) atomicPoint(pc uintptr) {
	s := w.sched
	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	w.atomicStreak++
	kind := "atomic_point"
	if w.atomicStreak >= atomicSpinDemoteThreshold {
		w.atomicStreak = 0
		w.priority = s.nextDropPrio
		s.nextDropPrio--
		kind = "atomic_yield"
	}
	w.lastPC = pc
	w.state = stateRunnable
	if s.tokenHolder == w {
		s.tokenHolder = nil
	} else {
		s.signalArrivalLocked()
	}
	s.recordTraceLocked(w.pathStr, kind, pc)
	ch := w.resumeCh
	s.mu.Unlock()

	if act := <-ch; act == tokenAbort {
		panic(schedAbortSignal{})
	}
}

// Wrap0R wraps a zero-argument, single-result atomic function/method value so AtomicPoint
// executes once immediately before invoking fn.
func Wrap0R[R any](fn func() R) func() R {
	return func() R {
		AtomicPoint()
		return fn()
	}
}

// Wrap1V wraps a single-argument, void-result atomic function/method value so AtomicPoint
// executes once immediately before invoking fn.
func Wrap1V[A1 any](fn func(A1)) func(A1) {
	return func(a1 A1) {
		AtomicPoint()
		fn(a1)
	}
}

// Wrap1R wraps a single-argument, single-result atomic function/method value so AtomicPoint
// executes once immediately before invoking fn.
func Wrap1R[A1, R any](fn func(A1) R) func(A1) R {
	return func(a1 A1) R {
		AtomicPoint()
		return fn(a1)
	}
}

// Wrap2V wraps a two-argument, void-result atomic function/method value so AtomicPoint
// executes once immediately before invoking fn.
func Wrap2V[A1, A2 any](fn func(A1, A2)) func(A1, A2) {
	return func(a1 A1, a2 A2) {
		AtomicPoint()
		fn(a1, a2)
	}
}

// Wrap2R wraps a two-argument, single-result atomic function/method value so AtomicPoint
// executes once immediately before invoking fn.
func Wrap2R[A1, A2, R any](fn func(A1, A2) R) func(A1, A2) R {
	return func(a1 A1, a2 A2) R {
		AtomicPoint()
		return fn(a1, a2)
	}
}

// Wrap3R wraps a three-argument, single-result atomic function/method value so AtomicPoint
// executes once immediately before invoking fn.
func Wrap3R[A1, A2, A3, R any](fn func(A1, A2, A3) R) func(A1, A2, A3) R {
	return func(a1 A1, a2 A2, a3 A3) R {
		AtomicPoint()
		return fn(a1, a2, a3)
	}
}
