package sched

import (
	"fmt"
	"slices"
	"strings"
)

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

// sweepResidualLocksLocked unlocks any physical sync.Mutex/sync.RWMutex/Once and releases
// Cond bubble ownership still held by this Scheduler at teardown (e.g. locks left held by a
// worker that exited without unlocking or by an unabortable native-blocked worker) so
// package-level primitives can be cleanly reused across sequential runs.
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
			var totalReads int
			for r, cnt := range rm.readers {
				r.removeAllHeldLock(rw, false)
				delete(r.heldRWReadCnt, rw)
				totalReads += cnt
			}
			clear(rm.readers)
			globalLockMu.Lock()
			for range totalReads {
				trackGlobalLockReleaseLocked(rw, s.bubbleID)
				rw.mu.RUnlock()
			}
			globalLockMu.Unlock()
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
	for c, cm := range s.condModels {
		if cm.owned {
			cm.owned = false
			globalLockMu.Lock()
			trackGlobalLockReleaseLocked(c, s.bubbleID)
			globalLockMu.Unlock()
		}
	}
	if len(s.mapModels) > 0 {
		globalLockMu.Lock()
		for m := range s.mapModels {
			trackGlobalLockReleaseLocked(m, s.bubbleID)
		}
		globalLockMu.Unlock()
		clear(s.mapModels)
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
