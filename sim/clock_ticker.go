package sim

import (
	"cmp"
	"math"
	"slices"
	"time"
)

// Ticker holds an unbuffered channel that delivers phase-aligned virtual clock ticks.
// Matches Go 1.23+/1.27 time.Ticker semantics: len(C()) == 0, cap(C()) == 0, Stop and Reset
// cancel any pending tick without closing C(), and slow consumers never cause tick bursts.
// Call Stop() or Clock.Close() before exiting a testing/synctest bubble.
type Ticker struct {
	st           *nodeClockState
	id           uint64
	ch           chan time.Time
	period       time.Duration
	active       bool
	neverFire    bool
	delivering   bool
	gen          uint64
	deadlineMono time.Duration
	inner        *time.Timer
	cancelCh     chan struct{}
	doneCh       chan struct{}
}

// NewTicker returns a new deterministic Ticker whose unbuffered C() channel delivers
// phase-aligned virtual wall-clock ticks every period d (> 0). Because C() is unbuffered
// and the ticker only re-arms after a tick is received, an unread ticker never spins or
// defeats synctest/sched deadlock detection. Call Stop() or Clock.Close() before bubble exit.
// Panics if d <= 0 (matching stdlib time.NewTicker).
// Tickers created after Clock.Close() never fire (C() stays open and never delivers).
func (nc *NodeClock) NewTicker(d time.Duration) *Ticker {
	if d <= 0 {
		panic("non-positive interval for NewTicker")
	}
	nowTrue := time.Now()
	st := nc.st

	st.mu.Lock()
	defer st.mu.Unlock()

	st.nextTimer++
	tk := &Ticker{
		st:       st,
		id:       st.nextTimer,
		ch:       make(chan time.Time),
		period:   d,
		cancelCh: make(chan struct{}),
	}
	if st.closed {
		return tk
	}
	tk.active = true
	tk.gen = 1
	st.tickers[tk] = struct{}{}
	tk.armPeriodLocked(nowTrue, d)
	return tk
}

// C returns the unbuffered channel on which virtual wall-clock ticks are delivered.
func (tk *Ticker) C() <-chan time.Time { return tk.ch }

func (tk *Ticker) armPeriodLocked(nowTrue time.Time, d time.Duration) {
	st := tk.st
	curMono, curFrac := st.monoFracLocked(nowTrue)
	if d == time.Duration(math.MaxInt64) || curMono > time.Duration(math.MaxInt64)-d {
		tk.deadlineMono = time.Duration(math.MaxInt64)
		tk.neverFire = true
		return
	}
	gen := tk.gen
	// Preserve real deadlineMono even if scaled trueDelay overflows at a slow drift rate,
	// so a later SetRate speedup can re-arm it instead of latching neverFire permanently.
	tk.deadlineMono = curMono + d
	inner, neverFire := armAfterFuncLocked(st, nowTrue, d, curFrac, func() {
		tk.onFire(gen)
	})
	tk.neverFire = neverFire
	tk.inner = inner
	if !neverFire {
		st.parent.timersCreated.Add(1)
	}
}

func (tk *Ticker) cancelCurrentLocked() chan struct{} {
	tk.active = false
	tk.neverFire = false
	tk.delivering = false
	tk.gen++
	if tk.inner != nil {
		tk.inner.Stop()
		tk.inner = nil
	}
	if tk.cancelCh != nil {
		close(tk.cancelCh)
		tk.cancelCh = nil
	}
	// Keep tk.doneCh non-nil until deliverAndRearm clears it before closing, so concurrent
	// Stop/Reset callers all wait for the same in-flight delivery goroutine to exit.
	return tk.doneCh
}

// Stop turns off the ticker. After Stop, no more ticks will be delivered; C() is not closed.
// Waits for any in-flight delivery goroutine to exit before returning so no stale tick can
// race with a subsequent receive. Safe to call on a zero or stopped Ticker (no-op).
func (tk *Ticker) Stop() {
	if tk == nil || tk.st == nil {
		return
	}
	st := tk.st
	st.mu.Lock()
	done := tk.cancelCurrentLocked()
	delete(st.tickers, tk)
	st.mu.Unlock()
	if done != nil {
		<-done
	}
}

// Reset stops the ticker and resets its period to d (> 0). Panics if d <= 0 or tk is nil/zero.
// Waits for any in-flight delivery goroutine to exit before returning so no stale tick arrives.
func (tk *Ticker) Reset(d time.Duration) {
	if d <= 0 {
		panic("non-positive interval for Ticker.Reset")
	}
	if tk == nil || tk.st == nil {
		panic("time: Reset called on uninitialized Ticker")
	}
	st := tk.st
	st.mu.Lock()
	done := tk.cancelCurrentLocked()
	myGen := tk.gen
	st.mu.Unlock()
	if done != nil {
		<-done
	}

	nowTrue := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	if tk.gen != myGen {
		return
	}
	tk.period = d
	if st.closed {
		delete(st.tickers, tk)
		return
	}
	tk.cancelCh = make(chan struct{})
	tk.active = true
	st.tickers[tk] = struct{}{}
	tk.armPeriodLocked(nowTrue, d)
}

func (tk *Ticker) onFire(gen uint64) {
	nowTrue := time.Now()
	st := tk.st
	st.mu.Lock()
	if !tk.active || tk.neverFire || tk.gen != gen || st.closed || tk.delivering {
		st.mu.Unlock()
		return
	}
	curMono, curFrac := st.monoFracLocked(nowTrue)
	if curMono < tk.deadlineMono {
		rem := tk.deadlineMono - curMono
		tk.inner, tk.neverFire = armAfterFuncLocked(st, nowTrue, rem, curFrac, func() {
			tk.onFire(gen)
		})
		st.mu.Unlock()
		return
	}
	tk.inner = nil
	tk.delivering = true
	schedWall := st.wallForMonoLocked(curMono, tk.deadlineMono, nowTrue)
	cancelCh := tk.cancelCh
	doneCh := make(chan struct{})
	tk.doneCh = doneCh
	st.mu.Unlock()

	tk.deliverAndRearm(gen, schedWall, cancelCh, doneCh)
}

func (tk *Ticker) deliverAndRearm(gen uint64, schedWall time.Time, cancelCh <-chan struct{}, doneCh chan struct{}) {
	st := tk.st
	defer func() {
		st.mu.Lock()
		if tk.doneCh == doneCh {
			tk.doneCh = nil
		}
		st.mu.Unlock()
		close(doneCh)
	}()
	// Pre-check cancellation/close before the blocking select so a stale tick cannot win
	// a simultaneous ready tie when Stop/Reset/Close ran before this goroutine started.
	select {
	case <-cancelCh:
		return
	case <-st.parent.closedCh:
		return
	default:
	}
	// Block durably on unbuffered tk.ch so an unread ticker never spins or defeats
	// synctest/sched deadlock detection. Closing cancelCh (Stop/Reset) or closedCh
	// (Clock.Close) unwinds this goroutine immediately; Stop/Reset wait on doneCh.
	select {
	case tk.ch <- schedWall:
	case <-cancelCh:
		return
	case <-st.parent.closedCh:
		return
	}

	nowTrue := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	if !tk.active || tk.gen != gen || st.closed {
		return
	}
	tk.delivering = false
	if tk.doneCh == doneCh {
		tk.doneCh = nil
	}
	st.parent.timersFired.Add(1)
	curMono, curFrac := st.monoFracLocked(nowTrue)
	nextDeadline, neverFire := advanceGridDeadline(tk.deadlineMono, curMono, tk.period)
	tk.deadlineMono = nextDeadline
	tk.neverFire = neverFire
	if neverFire {
		return
	}
	rem := tk.deadlineMono - curMono
	inner, overflow := armAfterFuncLocked(st, nowTrue, rem, curFrac, func() {
		tk.onFire(gen)
	})
	tk.neverFire = overflow
	if overflow {
		return
	}
	st.parent.timersCreated.Add(1)
	tk.inner = inner
}

func (st *nodeClockState) rearmTickersLocked(nowTrue time.Time) int {
	if len(st.tickers) == 0 {
		return 0
	}
	active := make([]*Ticker, 0, len(st.tickers))
	for tk := range st.tickers {
		active = append(active, tk)
	}
	slices.SortFunc(active, func(a, b *Ticker) int {
		return cmp.Compare(a.id, b.id)
	})

	curMono, curFrac := st.monoFracLocked(nowTrue)
	fired := 0
	for _, tk := range active {
		if !tk.active || tk.period <= 0 {
			delete(st.tickers, tk)
			continue
		}
		if tk.delivering {
			// An earlier tick is already parked awaiting a receiver on unbuffered C().
			// Do not spawn a duplicate delivery goroutine or burst.
			continue
		}
		if tk.inner != nil {
			tk.inner.Stop()
			tk.inner = nil
		}
		tk.gen++
		if tk.neverFire && tk.deadlineMono == time.Duration(math.MaxInt64) {
			continue
		}
		gen := tk.gen
		if curMono >= tk.deadlineMono {
			schedWall := st.wallForMonoLocked(curMono, tk.deadlineMono, nowTrue)
			tk.delivering = true
			cancelCh := tk.cancelCh
			doneCh := make(chan struct{})
			tk.doneCh = doneCh
			fired++
			go tk.deliverAndRearm(gen, schedWall, cancelCh, doneCh)
			continue
		}
		rem := tk.deadlineMono - curMono
		tk.inner, tk.neverFire = armAfterFuncLocked(st, nowTrue, rem, curFrac, func() {
			tk.onFire(gen)
		})
	}
	return fired
}

// advanceGridDeadline advances deadline strictly past curMono on the original phase grid:
// deadline + period * (1 + (curMono - deadline)/period), saturating safely on int64 overflow.
func advanceGridDeadline(deadline, curMono, period time.Duration) (time.Duration, bool) {
	if period <= 0 {
		return time.Duration(math.MaxInt64), true
	}
	if curMono < deadline {
		return deadline, false
	}
	steps := (curMono - deadline) / period
	maxSteps := (time.Duration(math.MaxInt64) - deadline) / period
	if steps >= maxSteps {
		return time.Duration(math.MaxInt64), true
	}
	return deadline + (steps+1)*period, false
}
