package sched

import (
	"cmp"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"unsafe"
)

// Cond is a zero-copy-safe controlled condition variable matching sync.Cond.
// Outside an active sched.Run bubble it delegates to sync.Cond through a forwarding Locker
// that reads c.L dynamically on each Lock/Unlock (avoiding snapshotting nil c.L in once.Do).
// Inside sched.Run it maintains a deterministic FIFO waiter queue modeled per-run on the
// scheduler with full abort handling, copy checking, and homun ui visibility ("C1"...).
//
// When using a raw stdlib sync.Mutex (instead of sched.Mutex) as L inside sched.Run, note that
// aborting Wait unwinds without re-locking L, so a deferred raw Mutex.Unlock may trigger a
// runtime fatal. Prefer sched.Mutex / sched.RWMutex (or -inject=sched).
type Cond struct {
	L sync.Locker

	checker       condCopyChecker
	once          sync.Once
	stdCond       sync.Cond
	outsideActive atomic.Int64
}

type condCopyChecker uintptr

func (cc *condCopyChecker) check() {
	ptr := (*uintptr)(cc)
	self := uintptr(unsafe.Pointer(cc))
	if atomic.LoadUintptr(ptr) != self &&
		!atomic.CompareAndSwapUintptr(ptr, 0, self) &&
		atomic.LoadUintptr(ptr) != self {
		panic("sync.Cond is copied")
	}
}

type condLocker struct {
	c *Cond
}

func (l condLocker) Lock()   { l.c.L.Lock() }
func (l condLocker) Unlock() { l.c.L.Unlock() }

type condWaiter struct {
	w        *worker
	signaled bool
}

type condModel struct {
	id      string
	waiters []*condWaiter
	owned   bool
}

// NewCond returns a new Cond with Locker l (matching sync.NewCond).
func NewCond(l sync.Locker) *Cond {
	return &Cond{L: l}
}

func (c *Cond) initStd() {
	c.once.Do(func() {
		c.stdCond.L = condLocker{c: c}
	})
}

// recordOutsideUntracked records FailureUntracked on s from a goroutine running outside
// s's synctest bubble. Unlike recordUntracked, it must NOT call s.signalArrivalLocked()
// because s.anyArrival is a synctest-bubble channel and sending on it from outside the
// bubble triggers a Go runtime fatal error.
func (s *scheduler) recordOutsideUntracked(pc uintptr, op string) {
	s.mu.Lock()
	if s.untrackedMsg == "" {
		s.untrackedFailID = FailureUntracked
		msg := fmt.Sprintf("sched: goroutine outside controlled bubble called %s", op)
		if loc := symbolizePC(pc); loc != "" {
			s.untrackedMsg = fmt.Sprintf("%s at %s", msg, loc)
		} else {
			s.untrackedMsg = msg
		}
	}
	s.mu.Unlock()
}

func (c *Cond) enterOutside(op string) (cleanup func(), conflict bool) {
	c.outsideActive.Add(1)
	if activeBubbleCount.Load() > 0 {
		globalLockMu.Lock()
		var ownerBubble uint64
		for bid, cnt := range globalLockOwners[c] {
			if cnt > 0 {
				ownerBubble = bid
				break
			}
		}
		globalLockMu.Unlock()
		if ownerBubble != 0 {
			if ownerSched, ok := lookupSchedulerForBubble(ownerBubble); ok && ownerSched != nil {
				ownerSched.recordOutsideUntracked(captureUserPC(), op+" (used concurrently outside sched.Run)")
				c.outsideActive.Add(-1)
				return nil, true
			}
		}
	}
	return func() {
		c.outsideActive.Add(-1)
	}, false
}

// claimCondLocked claims bubble ownership of c in globalLockOwners while preserving the
// strict s.mu -> globalLockMu lock order. If another active WithWorkers bubble owns c,
// it records FailureSharedLock and returns (nil, false).
func (s *scheduler) claimCondLocked(c *Cond, pc uintptr, op string) (*condModel, bool) {
	if s.aborted || s.finished {
		return nil, false
	}
	if cm, ok := s.condModels[c]; ok && cm.owned {
		return cm, true
	}
	globalLockMu.Lock()
	if ownedByOtherBubbleLocked(c, s.bubbleID) {
		globalLockMu.Unlock()
		s.recordViolationLocked(
			FailureSharedLock,
			pc,
			fmt.Sprintf("sched: %s contended across parallel WithWorkers bubbles (use homun.WithWorkers(1) for tests sharing package-level Conds)", op),
		)
		return nil, false
	}
	if c.outsideActive.Load() > 0 {
		globalLockMu.Unlock()
		s.recordViolationLocked(
			FailureUntracked,
			pc,
			fmt.Sprintf("sched: %s accessed concurrently from a goroutine outside sched.Run", op),
		)
		return nil, false
	}
	trackGlobalLockAcquireLocked(c, s.bubbleID)
	globalLockMu.Unlock()

	cm, ok := s.condModels[c]
	if !ok {
		var id string
		if !s.aborted && !s.traceFrozen {
			s.nextCondID++
			id = fmt.Sprintf("C%d", s.nextCondID)
		}
		cm = &condModel{id: id}
		s.condModels[c] = cm
	}
	cm.owned = true
	return cm, true
}

// Wait atomically unlocks c.L, suspends execution until Signal/Broadcast wakes the caller,
// and re-locks c.L before returning.
func (c *Cond) Wait() {
	c.checker.check()
	s, w, active := lookupCurrent("Cond.Wait")
	if !active {
		cleanup, conflict := c.enterOutside("Cond.Wait")
		if conflict {
			panic("sched: Cond.Wait called outside sched.Run while Cond is owned by an active bubble")
		}
		defer cleanup()
		c.initStd()
		c.stdCond.Wait()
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
	cm, ok := s.claimCondLocked(c, pc, "Cond.Wait")
	if !ok {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	condID := cm.id
	s.mu.Unlock()

	// Pre-point before waiter registration allows unlocked-predicate lost-wakeup bugs to surface.
	w.parkRunnableWithLock("cond_wait_pre", condID, pc)

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	cm, ok = s.claimCondLocked(c, pc, "Cond.Wait")
	if !ok {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	cw := &condWaiter{w: w}
	cm.waiters = append(cm.waiters, cw)
	s.mu.Unlock()

	// Ensure waiter cleanup if c.L.Unlock() or ensureToken panics/unwinds before blocking.
	registered := true
	defer func() {
		if registered {
			s.mu.Lock()
			cm.waiters = slices.DeleteFunc(cm.waiters, func(x *condWaiter) bool { return x == cw })
			s.mu.Unlock()
		}
	}()

	// Release c.L strictly without holding s.mu. If another worker calls Signal/Broadcast
	// during Unlock, cw.signaled is latched so we never miss the wakeup.
	c.L.Unlock()

	w.ensureToken(pc)

	s.mu.Lock()
	if s.aborted {
		registered = false
		cm.waiters = slices.DeleteFunc(cm.waiters, func(x *condWaiter) bool { return x == cw })
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	if !cw.signaled {
		w.lastPC = pc
		w.state = stateBlockedCond
		w.waitingLock = c
		if s.tokenHolder == w {
			s.tokenHolder = nil
		}
		s.recordTraceWithLockLocked(w.pathStr, "block_cond", cm.id, pc)
		ch := w.resumeCh
		s.mu.Unlock()

		if act := <-ch; act == tokenAbort {
			registered = false
			s.mu.Lock()
			cm.waiters = slices.DeleteFunc(cm.waiters, func(x *condWaiter) bool { return x == cw })
			s.mu.Unlock()
			panic(schedAbortSignal{})
		}
		registered = false
	} else {
		registered = false
		s.mu.Unlock()
	}

	c.L.Lock()
}

// Signal wakes one waiter in FIFO order (matching sync.Cond.Signal semantics).
func (c *Cond) Signal() {
	c.checker.check()
	s, w, active := lookupCurrent("Cond.Signal")
	if !active {
		cleanup, conflict := c.enterOutside("Cond.Signal")
		if conflict {
			panic("sched: Cond.Signal called outside sched.Run while Cond is owned by an active bubble")
		}
		defer cleanup()
		c.initStd()
		c.stdCond.Signal()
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
		return
	}
	cm, ok := s.claimCondLocked(c, pc, "Cond.Signal")
	if !ok {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	condID := cm.id
	s.mu.Unlock()

	w.parkRunnableWithLock("cond_signal_pre", condID, pc)

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		return
	}
	cm, ok = s.claimCondLocked(c, pc, "Cond.Signal")
	if !ok {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	s.recordTraceWithLockLocked(w.pathStr, "cond_signal", cm.id, pc)
	if len(cm.waiters) > 0 {
		cw := cm.waiters[0]
		cm.waiters[0] = nil
		cm.waiters = cm.waiters[1:]
		if len(cm.waiters) == 0 {
			cm.waiters = nil
		}
		cw.signaled = true
		if cw.w.state == stateBlockedCond && cw.w.waitingLock == c {
			cw.w.state = stateRunnable
			cw.w.waitingLock = nil
			s.signalArrivalLocked()
		}
	}
	s.mu.Unlock()
}

// Broadcast wakes all waiters waiting on c (matching sync.Cond.Broadcast semantics).
func (c *Cond) Broadcast() {
	c.checker.check()
	s, w, active := lookupCurrent("Cond.Broadcast")
	if !active {
		cleanup, conflict := c.enterOutside("Cond.Broadcast")
		if conflict {
			panic("sched: Cond.Broadcast called outside sched.Run while Cond is owned by an active bubble")
		}
		defer cleanup()
		c.initStd()
		c.stdCond.Broadcast()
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
		return
	}
	cm, ok := s.claimCondLocked(c, pc, "Cond.Broadcast")
	if !ok {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	condID := cm.id
	s.mu.Unlock()

	w.parkRunnableWithLock("cond_broadcast_pre", condID, pc)

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		return
	}
	cm, ok = s.claimCondLocked(c, pc, "Cond.Broadcast")
	if !ok {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	s.recordTraceWithLockLocked(w.pathStr, "cond_broadcast", cm.id, pc)
	woke := false
	for _, cw := range cm.waiters {
		cw.signaled = true
		if cw.w.state == stateBlockedCond && cw.w.waitingLock == c {
			cw.w.state = stateRunnable
			cw.w.waitingLock = nil
			woke = true
		}
	}
	cm.waiters = nil
	if woke {
		s.signalArrivalLocked()
	}
	s.mu.Unlock()
}

// Map is a controlled, insertion-order-deterministic drop-in replacement for Go 1.27's sync.Map.
// It owns its backing storage so values remain consistent across bubble boundaries while
// maintaining strict insertion ordinals so Range never depends on randomized Go map hashing
// or pointer addresses (and visits NaN keys reliably, matching sync.Map.Range).
type Map struct {
	mu      sync.Mutex
	entries map[any]*mapEntry
	nextSeq uint64
}

type mapEntry struct {
	key     any
	seq     uint64
	val     any
	deleted bool
}

func (m *Map) ensureInitLocked() {
	if m.entries == nil {
		m.entries = make(map[any]*mapEntry)
	}
}

func (m *Map) mapPoint(op string, atomicOp bool) {
	s, w, active := lookupCurrent(op)
	if !active {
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
	if !s.finished {
		if _, claimed := s.mapModels[m]; !claimed {
			globalLockMu.Lock()
			if ownedByOtherBubbleLocked(m, s.bubbleID) {
				globalLockMu.Unlock()
				s.recordViolationLocked(
					FailureSharedLock,
					pc,
					fmt.Sprintf("sched: %s contended across parallel WithWorkers bubbles (use homun.WithWorkers(1) for tests sharing package-level Maps)", op),
				)
				s.mu.Unlock()
				return
			}
			trackGlobalLockAcquireLocked(m, s.bubbleID)
			globalLockMu.Unlock()
			s.mapModels[m] = struct{}{}
		}
	}
	s.mu.Unlock()
	if atomicOp {
		w.atomicPoint(pc)
	} else {
		w.parkRunnable("point", pc)
	}
}

// Load returns the value stored in the map for a key, or nil if no value is present.
func (m *Map) Load(key any) (value any, ok bool) {
	m.mapPoint("Map.Load", true)
	m.mu.Lock()
	defer m.mu.Unlock()
	e, exists := m.entries[key]
	if !exists {
		return nil, false
	}
	return e.val, true
}

// Store sets the value for a key.
func (m *Map) Store(key, value any) {
	m.mapPoint("Map.Store", false)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureInitLocked()
	if cur, exists := m.entries[key]; exists {
		cur.val = value
		return
	}
	m.nextSeq++
	m.entries[key] = &mapEntry{key: key, seq: m.nextSeq, val: value}
}

// Clear deletes all entries, resulting in an empty Map.
func (m *Map) Clear() {
	m.mapPoint("Map.Clear", false)
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.entries {
		e.deleted = true
	}
	clear(m.entries)
}

// LoadOrStore returns the existing value for key if present; otherwise stores and returns value.
func (m *Map) LoadOrStore(key, value any) (actual any, loaded bool) {
	m.mapPoint("Map.LoadOrStore", true)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureInitLocked()
	if cur, exists := m.entries[key]; exists {
		return cur.val, true
	}
	m.nextSeq++
	m.entries[key] = &mapEntry{key: key, seq: m.nextSeq, val: value}
	return value, false
}

// LoadAndDelete deletes the value for key, returning the previous value if any.
func (m *Map) LoadAndDelete(key any) (value any, loaded bool) {
	m.mapPoint("Map.LoadAndDelete", true)
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, exists := m.entries[key]
	if !exists {
		return nil, false
	}
	cur.deleted = true
	delete(m.entries, key)
	return cur.val, true
}

// Delete deletes the value for a key.
func (m *Map) Delete(key any) {
	m.mapPoint("Map.Delete", true)
	m.mu.Lock()
	defer m.mu.Unlock()
	if cur, exists := m.entries[key]; exists {
		cur.deleted = true
		delete(m.entries, key)
	}
}

// Swap swaps the value for a key and returns the previous value if any.
func (m *Map) Swap(key, value any) (previous any, loaded bool) {
	m.mapPoint("Map.Swap", true)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ensureInitLocked()
	if cur, exists := m.entries[key]; exists {
		prev := cur.val
		cur.val = value
		return prev, true
	}
	m.nextSeq++
	m.entries[key] = &mapEntry{key: key, seq: m.nextSeq, val: value}
	return nil, false
}

// CompareAndSwap swaps the old and new values for key if the value stored equals old.
func (m *Map) CompareAndSwap(key, old, new any) (swapped bool) {
	m.mapPoint("Map.CompareAndSwap", true)
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, exists := m.entries[key]
	if exists && cur.val == old {
		cur.val = new
		return true
	}
	return false
}

// CompareAndDelete deletes the entry for key if its value is equal to old.
func (m *Map) CompareAndDelete(key, old any) (deleted bool) {
	m.mapPoint("Map.CompareAndDelete", true)
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, exists := m.entries[key]
	if exists && cur.val == old {
		cur.deleted = true
		delete(m.entries, key)
		return true
	}
	return false
}

// Range calls f sequentially for each key and value present in the map.
// Keys are visited in deterministic insertion order (including NaN keys) without holding m.mu across f.
func (m *Map) Range(f func(key, value any) bool) {
	m.mapPoint("Map.Range", false)
	m.mu.Lock()
	snap := make([]*mapEntry, 0, len(m.entries))
	for _, e := range m.entries {
		snap = append(snap, e)
	}
	m.mu.Unlock()

	slices.SortFunc(snap, func(a, b *mapEntry) int {
		return cmp.Compare(a.seq, b.seq)
	})
	for _, e := range snap {
		m.mu.Lock()
		deleted := e.deleted
		val := e.val
		m.mu.Unlock()
		if deleted {
			continue
		}
		if !f(e.key, val) {
			break
		}
	}
}

// Pool is a controlled drop-in replacement for sync.Pool.
// Outside sched.Run it delegates to sync.Pool (calling p.New unlocked when Get returns nil).
// Inside sched.Run it uses a deterministic per-run LIFO slice (zero GC eviction, nil ignored,
// popped slots cleared, post-Put and pre-Get scheduling points, zero Choice-Tape consumption).
type Pool struct {
	New func() any
	std sync.Pool
}

type poolModel struct {
	items []any
}

func (s *scheduler) getPoolModelLocked(p *Pool) *poolModel {
	pm, ok := s.poolModels[p]
	if !ok {
		pm = &poolModel{}
		s.poolModels[p] = pm
	}
	return pm
}

// Put adds x to the pool (ignoring nil, matching sync.Pool.Put).
func (p *Pool) Put(x any) {
	s, w, active := lookupCurrent("Pool.Put")
	if !active {
		p.std.Put(x)
		return
	}
	if w == nil {
		runtime.Goexit()
	}
	if x == nil {
		return
	}
	pc := captureUserPC()
	w.ensureToken(pc)

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	pm := s.getPoolModelLocked(p)
	pm.items = append(pm.items, x)
	s.mu.Unlock()

	// Post-Put point exposes use-after-Put bugs where a caller continues mutating x.
	w.parkRunnable("pool_put", pc)
}

// Get removes and returns an arbitrary item from the pool (LIFO inside sched.Run), or calls
// p.New if the pool is empty and p.New != nil.
func (p *Pool) Get() any {
	s, w, active := lookupCurrent("Pool.Get")
	if !active {
		if v := p.std.Get(); v != nil {
			return v
		}
		if newFn := p.New; newFn != nil {
			return newFn()
		}
		return nil
	}
	if w == nil {
		runtime.Goexit()
	}
	pc := captureUserPC()
	w.ensureToken(pc)
	w.parkRunnable("pool_get", pc)

	s.mu.Lock()
	if s.aborted {
		s.mu.Unlock()
		panic(schedAbortSignal{})
	}
	pm := s.getPoolModelLocked(p)
	if n := len(pm.items); n > 0 {
		v := pm.items[n-1]
		pm.items[n-1] = nil
		pm.items = pm.items[:n-1]
		s.mu.Unlock()
		return v
	}
	newFn := p.New
	s.mu.Unlock()
	if newFn != nil {
		return newFn()
	}
	return nil
}
