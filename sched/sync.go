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
	id      string
	owner   *worker
	waiters []*worker
}

func (s *Scheduler) getMutexModelLocked(m *Mutex) *mutexModel {
	lm, ok := s.mutexModels[m]
	if !ok {
		var id string
		if !s.aborted && !s.traceFrozen {
			s.nextMutexID++
			id = fmt.Sprintf("M%d", s.nextMutexID)
		}
		lm = &mutexModel{id: id}
		s.mutexModels[m] = lm
	}
	return lm
}

func (s *Scheduler) tryAcquirePhysicalMutexLocked(m *Mutex, pc uintptr, op string) bool {
	globalLockMu.Lock()
	if m.mu.TryLock() {
		trackGlobalLockAcquireLocked(m, s.bubbleID)
		globalLockMu.Unlock()
		return true
	}
	otherBubble := ownedByOtherBubbleLocked(m, s.bubbleID)
	globalLockMu.Unlock()

	if otherBubble {
		s.recordViolationLocked(
			FailureSharedLock,
			pc,
			fmt.Sprintf("sched: %s contended across parallel WithWorkers bubbles (use homun.WithWorkers(1) for tests sharing package-level locks)", op),
		)
	} else {
		s.recordUntrackedLocked(pc, op+" (held by untracked goroutine)")
	}
	return false
}

func (s *Scheduler) reportUnlockWithNoLocalOwner(lockPtr any, pc uintptr, op string) {
	globalLockMu.Lock()
	otherBubble := ownedByOtherBubbleLocked(lockPtr, s.bubbleID)
	globalLockMu.Unlock()

	if otherBubble {
		s.recordViolation(
			FailureSharedLock,
			pc,
			fmt.Sprintf("sched: %s called on lock owned by another parallel WithWorkers bubble (use homun.WithWorkers(1) for tests sharing package-level locks)", op),
		)
		return
	}
	s.recordViolation(
		FailureUnlockUnlocked,
		pc,
		fmt.Sprintf("sched: %s of unlocked lock", op),
	)
}

// Lock acquires m.
func (m *Mutex) Lock() {
	s, w, active := lookupCurrent("Mutex.Lock")
	if !active {
		m.mu.Lock()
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
	lockID := s.getMutexModelLocked(m).id
	s.mu.Unlock()
	w.parkRunnableWithLock("lock_pre", lockID, pc)

	recordedLockDep := false
	for {
		s.mu.Lock()
		if s.aborted {
			s.mu.Unlock()
			panic(schedAbortSignal{})
		}
		lm := s.getMutexModelLocked(m)
		if !recordedLockDep {
			s.recordLockOrderAttemptLocked(w, m, lm.id, true, pc)
			recordedLockDep = true
		}
		if lm.owner == nil {
			if !s.tryAcquirePhysicalMutexLocked(m, pc, "Mutex.Lock") {
				s.mu.Unlock()
				panic(schedAbortSignal{})
			}
			lm.owner = w
			w.heldMutexes[m] = struct{}{}
			if s.cfg.DetectLockOrder {
				w.addHeldLock(m, lm.id, true, pc)
			}
			w.lastPC = pc
			w.waitingLock = nil
			s.recordTraceWithLockLocked(w.pathStr, "lock", lm.id, pc)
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
		s.recordTraceWithLockLocked(w.pathStr, "block_lock", lm.id, pc)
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

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	lockID := s.getMutexModelLocked(m).id
	s.mu.Unlock()
	w.parkRunnableWithLock("trylock_pre", lockID, pc)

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
	if !s.tryAcquirePhysicalMutexLocked(m, pc, "Mutex.TryLock") {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	lm.owner = w
	w.heldMutexes[m] = struct{}{}
	if s.cfg.DetectLockOrder {
		w.addHeldLock(m, lm.id, true, pc)
	}
	w.lastPC = pc
	s.recordTraceWithLockLocked(w.pathStr, "trylock", lm.id, pc)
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
		return
	}
	pc := captureUserPC()

	s.mu.Lock()
	if s.aborted {
		if lm, ok := s.mutexModels[m]; ok && lm.owner != nil {
			lm.owner.removeHeldLock(m, true)
			delete(lm.owner.heldMutexes, m)
			lm.owner = nil
			globalLockMu.Lock()
			trackGlobalLockReleaseLocked(m, s.bubbleID)
			m.mu.Unlock()
			globalLockMu.Unlock()
			s.wakeAllLocked(lm.waiters)
			lm.waiters = nil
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
		s.reportUnlockWithNoLocalOwner(m, pc, "Mutex.Unlock")
		panic(schedAbortSignal{})
	}
	lm.owner.removeHeldLock(m, true)
	delete(lm.owner.heldMutexes, m)
	lm.owner = nil
	lockID := lm.id
	globalLockMu.Lock()
	trackGlobalLockReleaseLocked(m, s.bubbleID)
	m.mu.Unlock()
	globalLockMu.Unlock()
	s.wakeAllLocked(lm.waiters)
	lm.waiters = nil
	s.recordTraceWithLockLocked(w.pathStr, "unlock", lockID, pc)
	s.mu.Unlock()

	w.parkRunnableWithLock("unlock_post", lockID, pc)
}

// RWMutex is a zero-value-safe controlled reader/writer mutual exclusion lock modeling
// Go's writer-pending fairness and reader-cohort handoff semantics (sync/rwmutex.go) so
// recursive-RLock deadlocks are faithfully detected without reader starvation or barging.
type RWMutex struct {
	mu sync.RWMutex
}

type rwModel struct {
	id             string
	writer         *worker
	readers        map[*worker]int
	readerCohort   map[*worker]struct{} // readers admitted by writer Unlock; bypass writerWaiters check
	writerWaiters  []*worker
	readerWaiters  []*worker
	writerReserved bool // prevents new readers from barging ahead of woken writer waiters
}

func (s *Scheduler) getRWModelLocked(rw *RWMutex) *rwModel {
	rm, ok := s.rwModels[rw]
	if !ok {
		var id string
		if !s.aborted && !s.traceFrozen {
			s.nextRWID++
			id = fmt.Sprintf("RW%d", s.nextRWID)
		}
		rm = &rwModel{
			id:           id,
			readers:      make(map[*worker]int),
			readerCohort: make(map[*worker]struct{}),
		}
		s.rwModels[rw] = rm
	}
	return rm
}

func (s *Scheduler) tryAcquirePhysicalRWWriteLocked(rw *RWMutex, pc uintptr, op string) bool {
	globalLockMu.Lock()
	if rw.mu.TryLock() {
		trackGlobalLockAcquireLocked(rw, s.bubbleID)
		globalLockMu.Unlock()
		return true
	}
	otherBubble := ownedByOtherBubbleLocked(rw, s.bubbleID)
	globalLockMu.Unlock()

	if otherBubble {
		s.recordViolationLocked(
			FailureSharedLock,
			pc,
			fmt.Sprintf("sched: %s contended across parallel WithWorkers bubbles (use homun.WithWorkers(1) for tests sharing package-level locks)", op),
		)
	} else {
		s.recordUntrackedLocked(pc, op+" (held by untracked goroutine)")
	}
	return false
}

func (s *Scheduler) tryAcquirePhysicalRWReadLocked(rw *RWMutex, pc uintptr, op string) bool {
	globalLockMu.Lock()
	if rw.mu.TryRLock() {
		trackGlobalLockAcquireLocked(rw, s.bubbleID)
		globalLockMu.Unlock()
		return true
	}
	otherBubble := ownedByOtherBubbleLocked(rw, s.bubbleID)
	globalLockMu.Unlock()

	if otherBubble {
		s.recordViolationLocked(
			FailureSharedLock,
			pc,
			fmt.Sprintf("sched: %s contended across parallel WithWorkers bubbles (use homun.WithWorkers(1) for tests sharing package-level locks)", op),
		)
	} else {
		s.recordUntrackedLocked(pc, op+" (held by untracked goroutine)")
	}
	return false
}

// wakeRWAfterWriteUnlockLocked mirrors Go 1.27 sync/rwmutex.go:208-219: when a writer
// releases the lock, queued readers are admitted as a cohort (preventing writer starvation
// even when additional writers are also queued in writerWaiters). Otherwise queued writers
// are woken with writerReserved=true so new readers cannot barge.
func (s *Scheduler) wakeRWAfterWriteUnlockLocked(rm *rwModel) {
	if rm.writer != nil {
		return
	}
	if len(rm.readerWaiters) > 0 {
		rm.writerReserved = false
		for _, rw := range rm.readerWaiters {
			rm.readerCohort[rw] = struct{}{}
		}
		s.wakeAllLocked(rm.readerWaiters)
		rm.readerWaiters = nil
		return
	}
	if len(rm.readers) == 0 && len(rm.readerCohort) == 0 && len(rm.writerWaiters) > 0 {
		rm.writerReserved = true
		s.wakeAllLocked(rm.writerWaiters)
		rm.writerWaiters = nil
	}
}

// wakeRWAfterLastRUnlockLocked wakes queued writers (with writerReserved=true to prevent
// reader barging) once all active and admitted-cohort readers have finished.
func (s *Scheduler) wakeRWAfterLastRUnlockLocked(rm *rwModel) {
	if rm.writer != nil || len(rm.readers) > 0 || len(rm.readerCohort) > 0 {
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
		for _, rw := range rm.readerWaiters {
			rm.readerCohort[rw] = struct{}{}
		}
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

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	lockID := s.getRWModelLocked(rw).id
	s.mu.Unlock()
	w.parkRunnableWithLock("rwlock_pre", lockID, pc)

	recordedLockDep := false
	for {
		s.mu.Lock()
		if s.aborted {
			s.mu.Unlock()
			panic(schedAbortSignal{})
		}
		rm := s.getRWModelLocked(rw)
		if !recordedLockDep {
			s.recordLockOrderAttemptLocked(w, rw, rm.id, true, pc)
			recordedLockDep = true
		}
		if rm.writer == nil && len(rm.readers) == 0 && len(rm.readerCohort) == 0 {
			if !s.tryAcquirePhysicalRWWriteLocked(rw, pc, "RWMutex.Lock") {
				s.mu.Unlock()
				panic(schedAbortSignal{})
			}
			rm.writer = w
			rm.writerReserved = false
			w.heldRWWrite[rw] = struct{}{}
			if s.cfg.DetectLockOrder {
				w.addHeldLock(rw, rm.id, true, pc)
			}
			w.lastPC = pc
			w.waitingLock = nil
			w.waitingRead = false
			s.recordTraceWithLockLocked(w.pathStr, "rwlock", rm.id, pc)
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
		s.recordTraceWithLockLocked(w.pathStr, "block_rwlock", rm.id, pc)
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

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	lockID := s.getRWModelLocked(rw).id
	s.mu.Unlock()
	w.parkRunnableWithLock("rwtrylock_pre", lockID, pc)

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	rm := s.getRWModelLocked(rw)
	if rm.writer != nil || len(rm.readers) > 0 || len(rm.readerCohort) > 0 {
		s.mu.Unlock()
		return false
	}
	if !s.tryAcquirePhysicalRWWriteLocked(rw, pc, "RWMutex.TryLock") {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	rm.writer = w
	rm.writerReserved = false
	w.heldRWWrite[rw] = struct{}{}
	if s.cfg.DetectLockOrder {
		w.addHeldLock(rw, rm.id, true, pc)
	}
	w.lastPC = pc
	s.recordTraceWithLockLocked(w.pathStr, "rwtrylock", rm.id, pc)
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
			rm.writer.removeHeldLock(rw, true)
			delete(rm.writer.heldRWWrite, rw)
			rm.writer = nil
			globalLockMu.Lock()
			trackGlobalLockReleaseLocked(rw, s.bubbleID)
			rw.mu.Unlock()
			globalLockMu.Unlock()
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
		s.reportUnlockWithNoLocalOwner(rw, pc, "RWMutex.Unlock")
		panic(schedAbortSignal{})
	}
	rm.writer.removeHeldLock(rw, true)
	delete(rm.writer.heldRWWrite, rw)
	rm.writer = nil
	lockID := rm.id
	globalLockMu.Lock()
	trackGlobalLockReleaseLocked(rw, s.bubbleID)
	rw.mu.Unlock()
	globalLockMu.Unlock()
	s.wakeRWAfterWriteUnlockLocked(rm)
	s.recordTraceWithLockLocked(w.pathStr, "rwunlock", lockID, pc)
	s.mu.Unlock()

	w.parkRunnableWithLock("rwunlock_post", lockID, pc)
}

// RLock acquires rw for reading. Blocks when a writer holds rw, is pending, or is reserved,
// unless w was admitted as part of a reader cohort woken by a writer's Unlock.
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

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	lockID := s.getRWModelLocked(rw).id
	s.mu.Unlock()
	w.parkRunnableWithLock("rlock_pre", lockID, pc)

	recordedLockDep := false
	for {
		s.mu.Lock()
		if s.aborted {
			s.mu.Unlock()
			panic(schedAbortSignal{})
		}
		rm := s.getRWModelLocked(rw)
		if !recordedLockDep {
			s.recordLockOrderAttemptLocked(w, rw, rm.id, false, pc)
			recordedLockDep = true
		}
		_, inCohort := rm.readerCohort[w]
		if rm.writer == nil && (inCohort || (len(rm.writerWaiters) == 0 && !rm.writerReserved)) {
			if !s.tryAcquirePhysicalRWReadLocked(rw, pc, "RWMutex.RLock") {
				s.mu.Unlock()
				panic(schedAbortSignal{})
			}
			delete(rm.readerCohort, w)
			rm.readers[w]++
			w.heldRWReadCnt[rw]++
			if s.cfg.DetectLockOrder {
				w.addHeldLock(rw, rm.id, false, pc)
			}
			w.lastPC = pc
			w.waitingLock = nil
			w.waitingRead = false
			s.recordTraceWithLockLocked(w.pathStr, "rlock", rm.id, pc)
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
		s.recordTraceWithLockLocked(w.pathStr, "block_rlock", rm.id, pc)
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

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	lockID := s.getRWModelLocked(rw).id
	s.mu.Unlock()
	w.parkRunnableWithLock("rtrylock_pre", lockID, pc)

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
	if !s.tryAcquirePhysicalRWReadLocked(rw, pc, "RWMutex.TryRLock") {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	rm.readers[w]++
	w.heldRWReadCnt[rw]++
	if s.cfg.DetectLockOrder {
		w.addHeldLock(rw, rm.id, false, pc)
	}
	w.lastPC = pc
	s.recordTraceWithLockLocked(w.pathStr, "rtrylock", rm.id, pc)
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
	holder.removeHeldLock(rw, false)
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
			globalLockMu.Lock()
			trackGlobalLockReleaseLocked(rw, s.bubbleID)
			rw.mu.RUnlock()
			globalLockMu.Unlock()
			if len(rm.readers) == 0 {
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
		s.reportUnlockWithNoLocalOwner(rw, pc, "RWMutex.RUnlock")
		panic(schedAbortSignal{})
	}
	lockID := rm.id
	globalLockMu.Lock()
	trackGlobalLockReleaseLocked(rw, s.bubbleID)
	rw.mu.RUnlock()
	globalLockMu.Unlock()
	if len(rm.readers) == 0 {
		s.wakeRWAfterLastRUnlockLocked(rm)
	}
	s.recordTraceWithLockLocked(w.pathStr, "runlock", lockID, pc)
	s.mu.Unlock()

	w.parkRunnableWithLock("runlock_post", lockID, pc)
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

func (s *Scheduler) wakeAllLocked(waiters []*worker) {
	woke := false
	for _, w := range waiters {
		if w.state == stateBlockedLock || w.state == stateBlockedRWL || w.state == stateBlockedWG || w.state == stateBlockedOnce || w.state == stateBlockedCond {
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
	if slices.Contains(ws, w) {
		return ws
	}
	return append(ws, w)
}

// detectWaitForDeadlockLocked checks the exact wait-for graph over modeled Mutex, RWMutex,
// and Once primitives for any cycle. Returns a descriptive cycle string and canonical closed
// worker path slice rotated to start at the minimum numeric path when found.
func (s *Scheduler) detectWaitForDeadlockLocked() (string, []string) {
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
					out = slices.Clone(rm.writerWaiters)
				} else {
					for r := range rm.readers {
						out = append(out, r)
					}
				}
				slices.SortFunc(out, func(a, b *worker) int {
					return comparePath(a.path, b.path)
				})
				return out
			}
		case *Once:
			if om := s.onceModels[obj]; om != nil && om.running != nil {
				return []*worker{om.running}
			}
		}
		return nil
	}

	var dfs func(u *worker) (string, []string)
	dfs = func(u *worker) (string, []string) {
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
				cyc := stack[start:]
				minIdx := 0
				for i := 1; i < len(cyc); i++ {
					if comparePath(cyc[i].path, cyc[minIdx].path) < 0 {
						minIdx = i
					}
				}
				cycle := make([]string, len(cyc)+1)
				parts := make([]string, len(cyc)+1)
				for i := range len(cyc) {
					w := cyc[(minIdx+i)%len(cyc)]
					cycle[i] = w.pathStr
					parts[i] = "worker[" + w.pathStr + "]"
				}
				cycle[len(cyc)] = cyc[minIdx].pathStr
				parts[len(cyc)] = "worker[" + cyc[minIdx].pathStr + "]"
				return "lock wait-for cycle: " + strings.Join(parts, " -> "), cycle
			}
			if color[v] == unvisited {
				if msg, cyc := dfs(v); msg != "" {
					return msg, cyc
				}
			}
		}
		stack = stack[:len(stack)-1]
		color[u] = visited
		return "", nil
	}

	ws := slices.Clone(s.workers)
	slices.SortFunc(ws, func(a, b *worker) int { return comparePath(a.path, b.path) })
	for _, w := range ws {
		if w.state != stateExited && color[w] == unvisited {
			if msg, cyc := dfs(w); msg != "" {
				return msg, cyc
			}
		}
	}
	return "", nil
}
