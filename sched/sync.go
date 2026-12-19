package sched

import (
	"fmt"
	"runtime"
	"sync"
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
