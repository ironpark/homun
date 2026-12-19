package sched

import (
	"fmt"
	"runtime"
	"sync"
	"sync/atomic"
)

// WaitGroup is a zero-value-safe controlled WaitGroup.
type WaitGroup struct {
	wg sync.WaitGroup
}

type wgModel struct {
	id      string
	counter int
	gen     uint64
	waiters []*worker
}

func (s *Scheduler) getWGModelLocked(wg *WaitGroup) *wgModel {
	wm, ok := s.wgModels[wg]
	if !ok {
		var id string
		if !s.aborted && !s.traceFrozen {
			s.nextWGID++
			id = fmt.Sprintf("WG%d", s.nextWGID)
		}
		wm = &wgModel{id: id}
		s.wgModels[wg] = wm
	}
	return wm
}

// Add adds delta, which may be negative, to the WaitGroup counter.
func (wg *WaitGroup) Add(delta int) {
	s, w, active := lookupCurrent("WaitGroup.Add")
	if !active {
		wg.wg.Add(delta)
		return
	}
	if w == nil {
		return
	}
	pc := captureUserPC()

	s.mu.Lock()
	if s.aborted {
		if wm, ok := s.wgModels[wg]; ok {
			wm.counter += delta
			if wm.counter <= 0 {
				wm.gen++
				s.wakeAllLocked(wm.waiters)
				wm.waiters = nil
			}
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	w.ensureToken(pc)

	s.mu.Lock()
	wm := s.getWGModelLocked(wg)
	wgID := wm.id
	w.atomicStreak = 0
	wm.counter += delta
	if wm.counter < 0 {
		s.mu.Unlock()
		panic("sync: negative WaitGroup counter")
	}
	woke := false
	if wm.counter == 0 && len(wm.waiters) > 0 {
		wm.gen++
		s.wakeAllLocked(wm.waiters)
		wm.waiters = nil
		woke = true
	}
	s.mu.Unlock()

	if woke || delta < 0 {
		w.parkRunnableWithLock("wg_done", wgID, pc)
	}
}

// Done decrements the WaitGroup counter by one.
func (wg *WaitGroup) Done() {
	wg.Add(-1)
}

// Wait blocks until the WaitGroup counter is zero.
func (wg *WaitGroup) Wait() {
	s, w, active := lookupCurrent("WaitGroup.Wait")
	if !active {
		wg.wg.Wait()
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
	w.atomicStreak = 0
	wm := s.getWGModelLocked(wg)
	if wm.counter == 0 {
		w.waitingLock = nil
		s.mu.Unlock()
		return
	}
	waitGen := wm.gen
	s.mu.Unlock()

	for {
		s.mu.Lock()
		if s.aborted {
			s.mu.Unlock()
			panic(schedAbortSignal{})
		}
		wm = s.getWGModelLocked(wg)
		if wm.counter == 0 || wm.gen != waitGen {
			w.waitingLock = nil
			s.mu.Unlock()
			return
		}
		w.lastPC = pc
		w.state = stateBlockedWG
		w.waitingLock = wg
		w.waitWGGen = waitGen
		wm.waiters = appendUniqueWorker(wm.waiters, w)
		if s.tokenHolder == w {
			s.tokenHolder = nil
		}
		s.recordTraceWithLockLocked(w.pathStr, "block_wg", wm.id, pc)
		ch := w.resumeCh
		s.mu.Unlock()

		if act := <-ch; act == tokenAbort {
			panic(schedAbortSignal{})
		}
	}
}

// Go calls f in a new tracked goroutine (inheriting any active sim.NodeEnv) and
// adds/removes it from wg (matching Go 1.25+ sync.WaitGroup.Go).
func (wg *WaitGroup) Go(f func()) {
	wg.Add(1)
	Go(func() {
		defer wg.Done()
		f()
	})
}

// Once is a zero-value-safe controlled sync.Once whose completion persists across
// controlled and uncontrolled calls, with cross-bubble mutual exclusion via execMu.
type Once struct {
	done   atomic.Uint32
	execMu sync.Mutex
}

type onceModel struct {
	id      string
	running *worker
	waiters []*worker
}

func (s *Scheduler) getOnceModelLocked(o *Once) *onceModel {
	om, ok := s.onceModels[o]
	if !ok {
		var id string
		if !s.aborted && !s.traceFrozen {
			s.nextOnceID++
			id = fmt.Sprintf("O%d", s.nextOnceID)
		}
		om = &onceModel{id: id}
		s.onceModels[o] = om
	}
	return om
}

// Do calls the function f if and only if Do is being called for the first time for this instance of Once.
func (o *Once) Do(f func()) {
	if o.done.Load() == 1 {
		return
	}
	s, w, active := lookupCurrent("Once.Do")
	if !active {
		o.execMu.Lock()
		defer o.execMu.Unlock()
		if o.done.Load() == 0 {
			defer o.done.Store(1)
			f()
		}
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
	onceID := s.getOnceModelLocked(o).id
	s.mu.Unlock()
	w.parkRunnableWithLock("once_pre", onceID, pc)

	for {
		if o.done.Load() == 1 {
			return
		}
		s.mu.Lock()
		if s.aborted {
			s.mu.Unlock()
			panic(schedAbortSignal{})
		}
		om := s.getOnceModelLocked(o)
		if o.done.Load() == 1 {
			w.waitingLock = nil
			s.mu.Unlock()
			return
		}
		if om.running == nil {
			globalLockMu.Lock()
			if !o.execMu.TryLock() {
				otherBubble := ownedByOtherBubbleLocked(o, s.bubbleID)
				globalLockMu.Unlock()
				s.mu.Unlock()
				if otherBubble {
					s.recordViolation(
						FailureSharedLock,
						pc,
						"sched: Once.Do contended across parallel WithWorkers bubbles (use homun.WithWorkers(1) for tests sharing package-level Once)",
					)
				} else {
					s.recordUntracked(pc, "Once.Do (running in untracked goroutine)")
				}
				panic(schedAbortSignal{})
			}
			// Re-check done after acquiring execMu in case another bubble finished just before TryLock.
			if o.done.Load() == 1 {
				o.execMu.Unlock()
				globalLockMu.Unlock()
				w.waitingLock = nil
				s.mu.Unlock()
				return
			}
			trackGlobalLockAcquireLocked(o, s.bubbleID)
			globalLockMu.Unlock()

			om.running = w
			w.waitingLock = nil
			s.mu.Unlock()

			defer func() {
				r := recover()
				_, isAbort := r.(schedAbortSignal)
				if !isAbort {
					o.done.Store(1)
				}
				s.mu.Lock()
				if om.running == w {
					om.running = nil
					globalLockMu.Lock()
					trackGlobalLockReleaseLocked(o, s.bubbleID)
					o.execMu.Unlock()
					globalLockMu.Unlock()
				}
				s.wakeAllLocked(om.waiters)
				om.waiters = nil
				s.signalArrivalLocked()
				s.mu.Unlock()
				if r != nil {
					panic(r)
				}
			}()
			f()
			return
		}
		w.lastPC = pc
		w.state = stateBlockedOnce
		w.waitingLock = o
		om.waiters = appendUniqueWorker(om.waiters, w)
		if s.tokenHolder == w {
			s.tokenHolder = nil
		}
		s.recordTraceWithLockLocked(w.pathStr, "block_once", om.id, pc)
		ch := w.resumeCh
		s.mu.Unlock()

		if act := <-ch; act == tokenAbort {
			panic(schedAbortSignal{})
		}
	}
}

// OnceFunc returns a function that invokes f only once (matching sync.OnceFunc).
func OnceFunc(f func()) func() {
	var (
		once  Once
		valid bool
		p     any
	)
	g := func() {
		defer func() {
			p = recover()
			if !valid {
				panic(p)
			}
		}()
		f()
		f = nil
		valid = true
	}
	return func() {
		once.Do(g)
		if !valid {
			panic(p)
		}
	}
}

// OnceValue returns a function that invokes f only once and returns the value returned by f.
func OnceValue[T any](f func() T) func() T {
	var (
		once   Once
		valid  bool
		p      any
		result T
	)
	g := func() {
		defer func() {
			p = recover()
			if !valid {
				panic(p)
			}
		}()
		result = f()
		f = nil
		valid = true
	}
	return func() T {
		once.Do(g)
		if !valid {
			panic(p)
		}
		return result
	}
}

// OnceValues returns a function that invokes f only once and returns the values returned by f.
func OnceValues[T1, T2 any](f func() (T1, T2)) func() (T1, T2) {
	var (
		once  Once
		valid bool
		p     any
		r1    T1
		r2    T2
	)
	g := func() {
		defer func() {
			p = recover()
			if !valid {
				panic(p)
			}
		}()
		r1, r2 = f()
		f = nil
		valid = true
	}
	return func() (T1, T2) {
		once.Do(g)
		if !valid {
			panic(p)
		}
		return r1, r2
	}
}
