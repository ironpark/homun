package sched

import (
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
)

// Mutex is a zero-value-safe controlled mutual exclusion lock.
// Outside an active sched.Run bubble it delegates directly to sync.Mutex; inside a controlled
// bubble its ownership and waiter queue are modeled per-run by the Scheduler so contention
// is durably blocked in synctest and scheduled deterministically via Choice-Tape PCT.
type Mutex struct {
	mu sync.Mutex
}

type mutexModel struct {
	owner   *worker
	waiters []*worker
}

func (s *Scheduler) getMutexModelLocked(m *Mutex) *mutexModel {
	lm, ok := s.mutexModels[m]
	if !ok {
		lm = &mutexModel{}
		s.mutexModels[m] = lm
	}
	return lm
}

func (s *Scheduler) reportPhysicalLockContention(lockPtr any, pc uintptr, op string) {
	if ownerBubble, ok := globalLockOwners.Load(lockPtr); ok && ownerBubble.(uint64) != s.bubbleID {
		s.recordViolation(
			FailureSharedLock,
			pc,
			fmt.Sprintf("sched: %s contended across parallel WithWorkers bubbles (use homun.WithWorkers(1) for tests sharing package-level locks)", op),
		)
		return
	}
	s.recordUntracked(pc, op+" (held by untracked goroutine)")
}

// Lock acquires m.
func (m *Mutex) Lock() {
	s, w, active := lookupCurrent("Mutex.Lock")
	if !active {
		m.mu.Lock()
		return
	}
	if w == nil {
		// Untracked goroutine inside controlled bubble: exit cleanly without blocking synctest.Wait().
		runtime.Goexit()
	}
	pc := captureUserPC()
	w.ensureToken(pc)
	w.parkRunnable("lock_pre", pc)

	for {
		s.mu.Lock()
		if s.aborted {
			s.mu.Unlock()
			panic(schedAbortSignal{})
		}
		lm := s.getMutexModelLocked(m)
		if lm.owner == nil {
			if !m.mu.TryLock() {
				s.mu.Unlock()
				s.reportPhysicalLockContention(m, pc, "Mutex.Lock")
				panic(schedAbortSignal{})
			}
			globalLockOwners.Store(m, s.bubbleID)
			lm.owner = w
			w.heldMutexes[m] = struct{}{}
			w.waitingLock = nil
			s.recordTraceLocked(w.pathStr, "lock", pc)
			s.mu.Unlock()
			return
		}
		w.lastPC = pc
		w.state = stateBlockedLock
		w.waitingLock = m
		lm.waiters = appendUniqueWorker(lm.waiters, w)
		if s.tokenHolder == w {
			s.tokenHolder = nil
		}
		s.recordTraceLocked(w.pathStr, "block_lock", pc)
		ch := w.resumeCh
		s.mu.Unlock()

		if act := <-ch; act == tokenAbort {
			panic(schedAbortSignal{})
		}
	}
}

// TryLock tries to acquire m without blocking and reports whether it succeeded.
func (m *Mutex) TryLock() bool {
	s, w, active := lookupCurrent("Mutex.TryLock")
	if !active {
		return m.mu.TryLock()
	}
	if w == nil {
		runtime.Goexit()
	}
	pc := captureUserPC()
	w.ensureToken(pc)
	w.parkRunnable("trylock_pre", pc)

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	lm := s.getMutexModelLocked(m)
	if lm.owner != nil {
		s.mu.Unlock()
		return false
	}
	if !m.mu.TryLock() {
		s.mu.Unlock()
		s.reportPhysicalLockContention(m, pc, "Mutex.TryLock")
		panic(schedAbortSignal{})
	}
	globalLockOwners.Store(m, s.bubbleID)
	lm.owner = w
	w.heldMutexes[m] = struct{}{}
	s.recordTraceLocked(w.pathStr, "trylock", pc)
	s.mu.Unlock()
	return true
}

// Unlock releases m.
func (m *Mutex) Unlock() {
	s, w, active := lookupCurrent("Mutex.Unlock")
	if !active {
		m.mu.Unlock()
		return
	}
	if w == nil {
		// Untracked goroutine inside controlled bubble: do not call raw m.mu.Unlock().
		return
	}
	pc := captureUserPC()

	s.mu.Lock()
	if s.aborted {
		if lm, ok := s.mutexModels[m]; ok && lm.owner != nil {
			delete(lm.owner.heldMutexes, m)
			lm.owner = nil
			globalLockOwners.Delete(m)
			s.wakeAllLocked(lm.waiters)
			lm.waiters = nil
			m.mu.Unlock()
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	w.ensureToken(pc)

	s.mu.Lock()
	lm := s.getMutexModelLocked(m)
	if lm.owner == nil {
		s.mu.Unlock()
		// Let stdlib panic with "sync: unlock of unlocked mutex".
		m.mu.Unlock()
		return
	}
	delete(lm.owner.heldMutexes, m)
	lm.owner = nil
	globalLockOwners.Delete(m)
	m.mu.Unlock()
	s.wakeAllLocked(lm.waiters)
	lm.waiters = nil
	s.recordTraceLocked(w.pathStr, "unlock", pc)
	s.mu.Unlock()

	w.parkRunnable("unlock_post", pc)
}

// RWMutex is a zero-value-safe controlled reader/writer mutual exclusion lock modeling
// Go's writer-pending fairness and reader-cohort wake semantics (sync/rwmutex.go) so
// recursive-RLock deadlocks are faithfully detected without reader starvation or barging.
type RWMutex struct {
	mu sync.RWMutex
}

type rwModel struct {
	writer         *worker
	readers        map[*worker]int
	writerWaiters  []*worker
	readerWaiters  []*worker
	writerReserved bool // prevents new readers from barging ahead of woken writer waiters
}

func (s *Scheduler) getRWModelLocked(rw *RWMutex) *rwModel {
	rm, ok := s.rwModels[rw]
	if !ok {
		rm = &rwModel{readers: make(map[*worker]int)}
		s.rwModels[rw] = rm
	}
	return rm
}

// wakeRWAfterWriteUnlockLocked mirrors Go 1.27 sync/rwmutex.go:208-219: when a writer
// releases the lock, queued readers are unblocked first (preventing writer starvation);
// otherwise queued writers are woken with writerReserved=true so new readers cannot barge.
func (s *Scheduler) wakeRWAfterWriteUnlockLocked(rm *rwModel) {
	if rm.writer != nil {
		return
	}
	if len(rm.readerWaiters) > 0 {
		rm.writerReserved = false
		s.wakeAllLocked(rm.readerWaiters)
		rm.readerWaiters = nil
		return
	}
	if len(rm.readers) == 0 && len(rm.writerWaiters) > 0 {
		rm.writerReserved = true
		s.wakeAllLocked(rm.writerWaiters)
		rm.writerWaiters = nil
	}
}

// wakeRWAfterLastRUnlockLocked wakes queued writers (with writerReserved=true to prevent
// reader barging) once the last active reader exits.
func (s *Scheduler) wakeRWAfterLastRUnlockLocked(rm *rwModel) {
	if rm.writer != nil || len(rm.readers) > 0 {
		return
	}
	if len(rm.writerWaiters) > 0 {
		rm.writerReserved = true
		s.wakeAllLocked(rm.writerWaiters)
		rm.writerWaiters = nil
		return
	}
	if len(rm.readerWaiters) > 0 {
		rm.writerReserved = false
		s.wakeAllLocked(rm.readerWaiters)
		rm.readerWaiters = nil
	}
}

// Lock acquires rw for writing.
func (rw *RWMutex) Lock() {
	s, w, active := lookupCurrent("RWMutex.Lock")
	if !active {
		rw.mu.Lock()
		return
	}
	if w == nil {
		runtime.Goexit()
	}
	pc := captureUserPC()
	w.ensureToken(pc)
	w.parkRunnable("rwlock_pre", pc)

	for {
		s.mu.Lock()
		if s.aborted {
			s.mu.Unlock()
			panic(schedAbortSignal{})
		}
		rm := s.getRWModelLocked(rw)
		if rm.writer == nil && len(rm.readers) == 0 {
			if !rw.mu.TryLock() {
				s.mu.Unlock()
				s.reportPhysicalLockContention(rw, pc, "RWMutex.Lock")
				panic(schedAbortSignal{})
			}
			globalLockOwners.Store(rw, s.bubbleID)
			rm.writer = w
			rm.writerReserved = false
			w.heldRWWrite[rw] = struct{}{}
			w.waitingLock = nil
			w.waitingRead = false
			s.recordTraceLocked(w.pathStr, "rwlock", pc)
			s.mu.Unlock()
			return
		}
		w.lastPC = pc
		w.state = stateBlockedRWL
		w.waitingLock = rw
		w.waitingRead = false
		rm.writerWaiters = appendUniqueWorker(rm.writerWaiters, w)
		if s.tokenHolder == w {
			s.tokenHolder = nil
		}
		s.recordTraceLocked(w.pathStr, "block_rwlock", pc)
		ch := w.resumeCh
		s.mu.Unlock()

		if act := <-ch; act == tokenAbort {
			panic(schedAbortSignal{})
		}
	}
}

// TryLock tries to acquire rw for writing without blocking.
func (rw *RWMutex) TryLock() bool {
	s, w, active := lookupCurrent("RWMutex.TryLock")
	if !active {
		return rw.mu.TryLock()
	}
	if w == nil {
		runtime.Goexit()
	}
	pc := captureUserPC()
	w.ensureToken(pc)
	w.parkRunnable("rwtrylock_pre", pc)

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	rm := s.getRWModelLocked(rw)
	if rm.writer != nil || len(rm.readers) > 0 {
		s.mu.Unlock()
		return false
	}
	if !rw.mu.TryLock() {
		s.mu.Unlock()
		s.reportPhysicalLockContention(rw, pc, "RWMutex.TryLock")
		panic(schedAbortSignal{})
	}
	globalLockOwners.Store(rw, s.bubbleID)
	rm.writer = w
	rm.writerReserved = false
	w.heldRWWrite[rw] = struct{}{}
	s.mu.Unlock()
	return true
}

// Unlock releases rw from writing.
func (rw *RWMutex) Unlock() {
	s, w, active := lookupCurrent("RWMutex.Unlock")
	if !active {
		rw.mu.Unlock()
		return
	}
	if w == nil {
		return
	}
	pc := captureUserPC()

	s.mu.Lock()
	if s.aborted {
		if rm, ok := s.rwModels[rw]; ok && rm.writer != nil {
			delete(rm.writer.heldRWWrite, rw)
			rm.writer = nil
			globalLockOwners.Delete(rw)
			rw.mu.Unlock()
			s.wakeRWAfterWriteUnlockLocked(rm)
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	w.ensureToken(pc)

	s.mu.Lock()
	rm := s.getRWModelLocked(rw)
	if rm.writer == nil {
		s.mu.Unlock()
		rw.mu.Unlock()
		return
	}
	delete(rm.writer.heldRWWrite, rw)
	rm.writer = nil
	globalLockOwners.Delete(rw)
	rw.mu.Unlock()
	s.wakeRWAfterWriteUnlockLocked(rm)
	s.recordTraceLocked(w.pathStr, "rwunlock", pc)
	s.mu.Unlock()

	w.parkRunnable("rwunlock_post", pc)
}

// RLock acquires rw for reading. Blocks when a writer holds rw, is pending, or is reserved.
func (rw *RWMutex) RLock() {
	s, w, active := lookupCurrent("RWMutex.RLock")
	if !active {
		rw.mu.RLock()
		return
	}
	if w == nil {
		runtime.Goexit()
	}
	pc := captureUserPC()
	w.ensureToken(pc)
	w.parkRunnable("rlock_pre", pc)

	for {
		s.mu.Lock()
		if s.aborted {
			s.mu.Unlock()
			panic(schedAbortSignal{})
		}
		rm := s.getRWModelLocked(rw)
		if rm.writer == nil && len(rm.writerWaiters) == 0 && !rm.writerReserved {
			if !rw.mu.TryRLock() {
				s.mu.Unlock()
				s.reportPhysicalLockContention(rw, pc, "RWMutex.RLock")
				panic(schedAbortSignal{})
			}
			globalLockOwners.Store(rw, s.bubbleID)
			rm.readers[w]++
			w.heldRWReadCnt[rw]++
			w.waitingLock = nil
			w.waitingRead = false
			s.recordTraceLocked(w.pathStr, "rlock", pc)
			s.mu.Unlock()
			return
		}
		w.lastPC = pc
		w.state = stateBlockedRWL
		w.waitingLock = rw
		w.waitingRead = true
		rm.readerWaiters = appendUniqueWorker(rm.readerWaiters, w)
		if s.tokenHolder == w {
			s.tokenHolder = nil
		}
		s.recordTraceLocked(w.pathStr, "block_rlock", pc)
		ch := w.resumeCh
		s.mu.Unlock()

		if act := <-ch; act == tokenAbort {
			panic(schedAbortSignal{})
		}
	}
}

// TryRLock tries to acquire rw for reading without blocking.
func (rw *RWMutex) TryRLock() bool {
	s, w, active := lookupCurrent("RWMutex.TryRLock")
	if !active {
		return rw.mu.TryRLock()
	}
	if w == nil {
		runtime.Goexit()
	}
	pc := captureUserPC()
	w.ensureToken(pc)
	w.parkRunnable("rtrylock_pre", pc)

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	rm := s.getRWModelLocked(rw)
	if rm.writer != nil || len(rm.writerWaiters) > 0 || rm.writerReserved {
		s.mu.Unlock()
		return false
	}
	if !rw.mu.TryRLock() {
		s.mu.Unlock()
		s.reportPhysicalLockContention(rw, pc, "RWMutex.TryRLock")
		panic(schedAbortSignal{})
	}
	globalLockOwners.Store(rw, s.bubbleID)
	rm.readers[w]++
	w.heldRWReadCnt[rw]++
	s.mu.Unlock()
	return true
}

func releaseOneReaderLocked(rm *rwModel, rw *RWMutex, w *worker) bool {
	var holder *worker
	if rm.readers[w] > 0 {
		holder = w
	} else {
		for rwHolder := range rm.readers {
			if holder == nil || comparePath(rwHolder.path, holder.path) < 0 {
				holder = rwHolder
			}
		}
	}
	if holder == nil {
		return false
	}
	rm.readers[holder]--
	if rm.readers[holder] == 0 {
		delete(rm.readers, holder)
	}
	holder.heldRWReadCnt[rw]--
	if holder.heldRWReadCnt[rw] <= 0 {
		delete(holder.heldRWReadCnt, rw)
	}
	return true
}

// RUnlock releases a single RLock acquisition on rw.
func (rw *RWMutex) RUnlock() {
	s, w, active := lookupCurrent("RWMutex.RUnlock")
	if !active {
		rw.mu.RUnlock()
		return
	}
	if w == nil {
		return
	}
	pc := captureUserPC()

	s.mu.Lock()
	if s.aborted {
		if rm, ok := s.rwModels[rw]; ok && releaseOneReaderLocked(rm, rw, w) {
			rw.mu.RUnlock()
			if len(rm.readers) == 0 {
				globalLockOwners.Delete(rw)
				s.wakeRWAfterLastRUnlockLocked(rm)
			}
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	w.ensureToken(pc)

	s.mu.Lock()
	rm := s.getRWModelLocked(rw)
	if !releaseOneReaderLocked(rm, rw, w) {
		s.mu.Unlock()
		rw.mu.RUnlock()
		return
	}
	rw.mu.RUnlock()
	if len(rm.readers) == 0 {
		globalLockOwners.Delete(rw)
		s.wakeRWAfterLastRUnlockLocked(rm)
	}
	s.recordTraceLocked(w.pathStr, "runlock", pc)
	s.mu.Unlock()

	w.parkRunnable("runlock_post", pc)
}

// RLocker returns a sync.Locker interface that implements Lock and Unlock by calling rw.RLock and rw.RUnlock.
func (rw *RWMutex) RLocker() sync.Locker {
	return (*rlocker)(rw)
}

type rlocker RWMutex

func (r *rlocker) Lock()   { (*RWMutex)(r).RLock() }
func (r *rlocker) Unlock() { (*RWMutex)(r).RUnlock() }

// WaitGroup is a zero-value-safe controlled WaitGroup.
type WaitGroup struct {
	wg sync.WaitGroup
}

type wgModel struct {
	counter int
	gen     uint64
	waiters []*worker
}

func (s *Scheduler) getWGModelLocked(wg *WaitGroup) *wgModel {
	wm, ok := s.wgModels[wg]
	if !ok {
		wm = &wgModel{}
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
		wm := s.getWGModelLocked(wg)
		wm.counter += delta
		if wm.counter <= 0 {
			wm.gen++
			s.wakeAllLocked(wm.waiters)
			wm.waiters = nil
		}
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()

	w.ensureToken(pc)

	s.mu.Lock()
	wm := s.getWGModelLocked(wg)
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
		w.parkRunnable("wg_done", pc)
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
		s.recordTraceLocked(w.pathStr, "block_wg", pc)
		ch := w.resumeCh
		s.mu.Unlock()

		if act := <-ch; act == tokenAbort {
			panic(schedAbortSignal{})
		}
	}
}

// Go calls f in a new tracked goroutine and adds/removes it from wg (matching Go 1.25+ sync.WaitGroup.Go).
func (wg *WaitGroup) Go(f func()) {
	wg.Add(1)
	Go(func() {
		defer wg.Done()
		f()
	})
}

// Once is a zero-value-safe controlled sync.Once whose completion persists across
// controlled and uncontrolled calls.
type Once struct {
	done atomic.Uint32
	once sync.Once
}

type onceModel struct {
	running *worker
	waiters []*worker
}

func (s *Scheduler) getOnceModelLocked(o *Once) *onceModel {
	om, ok := s.onceModels[o]
	if !ok {
		om = &onceModel{}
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
		o.once.Do(func() {
			defer o.done.Store(1)
			f()
		})
		return
	}
	if w == nil {
		runtime.Goexit()
	}
	pc := captureUserPC()
	w.ensureToken(pc)
	w.parkRunnable("once_pre", pc)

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
			om.running = w
			w.waitingLock = nil
			s.mu.Unlock()

			completed := false
			defer func() {
				r := recover()
				_, isAbort := r.(schedAbortSignal)
				if !isAbort {
					// Mark durable completion even on user panic (matching sync.Once),
					// but never mark done if aborted mid-init by the scheduler.
					o.done.Store(1)
					completed = true
				}
				_ = completed
				s.mu.Lock()
				om.running = nil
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
		s.recordTraceLocked(w.pathStr, "block_once", pc)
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

func (s *Scheduler) wakeAllLocked(waiters []*worker) {
	woke := false
	for _, w := range waiters {
		if w.state == stateBlockedLock || w.state == stateBlockedRWL || w.state == stateBlockedWG || w.state == stateBlockedOnce {
			w.state = stateRunnable
			w.waitingLock = nil
			w.waitingRead = false
			woke = true
		}
	}
	if woke {
		s.signalArrivalLocked()
	}
}

func appendUniqueWorker(ws []*worker, w *worker) []*worker {
	for _, existing := range ws {
		if existing == w {
			return ws
		}
	}
	return append(ws, w)
}

// detectWaitForDeadlockLocked checks the exact wait-for graph over modeled Mutex, RWMutex,
// and Once primitives for any cycle. Returns a descriptive cycle string when found.
func (s *Scheduler) detectWaitForDeadlockLocked() string {
	const (
		unvisited = 0
		visiting  = 1
		visited   = 2
	)
	color := make(map[*worker]int, len(s.workers))
	var stack []*worker

	blockersOf := func(w *worker) []*worker {
		if w.waitingLock == nil {
			return nil
		}
		switch obj := w.waitingLock.(type) {
		case *Mutex:
			if lm := s.mutexModels[obj]; lm != nil && lm.owner != nil {
				return []*worker{lm.owner}
			}
		case *RWMutex:
			if rm := s.rwModels[obj]; rm != nil {
				if rm.writer != nil {
					return []*worker{rm.writer}
				}
				var out []*worker
				if w.waitingRead && len(rm.writerWaiters) > 0 {
					out = append(out, rm.writerWaiters...)
				} else {
					for r := range rm.readers {
						out = append(out, r)
					}
					slices.SortFunc(out, func(a, b *worker) int {
						return comparePath(a.path, b.path)
					})
				}
				return out
			}
		case *Once:
			if om := s.onceModels[obj]; om != nil && om.running != nil {
				return []*worker{om.running}
			}
		}
		return nil
	}

	var dfs func(u *worker) string
	dfs = func(u *worker) string {
		color[u] = visiting
		stack = append(stack, u)
		for _, v := range blockersOf(u) {
			if color[v] == visiting {
				start := 0
				for i, x := range stack {
					if x == v {
						start = i
						break
					}
				}
				var parts []string
				for _, x := range stack[start:] {
					parts = append(parts, "worker["+x.pathStr+"]")
				}
				parts = append(parts, "worker["+v.pathStr+"]")
				return "lock wait-for cycle: " + strings.Join(parts, " -> ")
			}
			if color[v] == unvisited {
				if msg := dfs(v); msg != "" {
					return msg
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[u] = visited
		return ""
	}

	for _, w := range s.workers {
		if w.state != stateExited && color[w] == unvisited {
			if msg := dfs(w); msg != "" {
				return msg
			}
		}
	}
	return ""
}
