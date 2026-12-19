package sim

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"math/bits"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun/internal/collections"
)

const (
	clockRateBasePPM    = 1_000_000
	clockMinRatePPM     = 100_000    // 0.10x minimum drift rate
	clockMaxRatePPM     = 10_000_000 // 10.0x maximum drift rate
	defaultClockTraceSz = 512
)

// ErrClockClosed is returned by NodeClock.SleepContext when the parent Clock is closed.
var ErrClockClosed = errors.New("sim: virtual clock closed")

// ClockConfig configures a per-node virtual Clock cluster inside a testing/synctest bubble.
type ClockConfig struct {
	// Nodes lists the participating cluster node IDs (required, non-empty; sorted & deduplicated).
	Nodes []NodeID

	// BaseTime sets the initial true wall-clock timestamp at construction (defaults to the
	// synctest bubble's time.Now().Round(0) when zero).
	BaseTime time.Time

	// InitialOffsets optionally sets initial per-node wall-clock skew relative to BaseTime.
	// Keys must be present in Nodes (panics otherwise).
	InitialOffsets map[NodeID]time.Duration

	// InitialRates optionally sets initial per-node clock drift rates in [0.1, 10.0]
	// (0 defaults to 1.0). Keys must be present in Nodes (panics otherwise).
	InitialRates map[NodeID]float64

	// MaxTraceEvents caps retained chronological clock trace events (default 512).
	MaxTraceEvents int
}

// ClockStats summarizes clock fault injection and timer activity across a Clock cluster.
type ClockStats struct {
	RateChanges   int
	WallJumps     int
	MonoJumps     int
	Resets        int
	TimersCreated int
	TimersFired   int
	NoOps         int
}

// ClockTraceEvent records a single driver-initiated clock fault or reset event.
type ClockTraceEvent struct {
	At     time.Duration
	Node   NodeID
	Kind   string
	Detail string
}

type nodeClockState struct {
	parent *Clock
	id     NodeID

	mu         sync.Mutex
	anchorTrue time.Time
	anchorMono time.Duration
	anchorWall time.Time
	fracPPM    uint64 // exact sub-nanosecond remainder in [0, clockRateBasePPM)
	ratePPM    int64
	closed     bool
	nextTimer  uint64
	timers     map[*Timer]struct{}
	tickers    map[*Ticker]struct{}
}

// Clock manages independent per-node virtual clocks (wall-clock skew, drift rate, NTP
// forward/backward wall jumps, and monotonic jumps) layered cleanly over Go 1.27's single
// testing/synctest virtual-time bubble.
//
// Driver mutation methods (SetRate, JumpWall, JumpMono, ResetNode, ResetAll) must be called
// sequentially from the bubble root goroutine; node goroutines may concurrently read Now(),
// Mono(), create/stop/reset Timers, and call Sleep() / SleepContext() on their *NodeClock.
type Clock struct {
	nodes          []NodeID
	startTrue      time.Time
	baseWall       time.Time
	maxTraceEvents int

	// byID is populated once in NewClock and never mutated afterwards.
	byID map[NodeID]*nodeClockState

	driverActive  atomic.Bool
	timersCreated atomic.Int64
	timersFired   atomic.Int64

	closeOnce sync.Once
	closedCh  chan struct{}

	mu           sync.Mutex
	stats        ClockStats
	traceRing    collections.RingBuffer[ClockTraceEvent]
	droppedTrace int
}

// NewClock constructs a deterministic per-node virtual Clock cluster inside an active
// testing/synctest bubble (homun.SyncTest or testing/synctest.Test). Panics if called outside
// a synctest bubble or if cfg is invalid.
func NewClock(cfg ClockConfig) *Clock {
	if len(cfg.Nodes) == 0 {
		panic("sim.NewClock: Nodes must be non-empty")
	}
	if cfg.MaxTraceEvents < 0 {
		panic("sim.NewClock: MaxTraceEvents must not be negative")
	}
	nodes := canonicalNodes("sim.NewClock: Nodes", cfg.Nodes)
	verifyInBubble("sim.NewClock")

	maxTrace := cfg.MaxTraceEvents
	if maxTrace == 0 {
		maxTrace = defaultClockTraceSz
	}
	nowTrue := time.Now()
	baseWall := cfg.BaseTime
	if baseWall.IsZero() {
		baseWall = nowTrue.Round(0)
	} else {
		baseWall = baseWall.Round(0)
	}

	c := &Clock{
		nodes:          nodes,
		startTrue:      nowTrue,
		baseWall:       baseWall,
		maxTraceEvents: maxTrace,
		byID:           make(map[NodeID]*nodeClockState, len(nodes)),
		closedCh:       make(chan struct{}),
	}
	for _, id := range nodes {
		c.byID[id] = &nodeClockState{
			parent:     c,
			id:         id,
			anchorTrue: nowTrue,
			anchorMono: 0,
			anchorWall: baseWall,
			ratePPM:    clockRateBasePPM,
			timers:     make(map[*Timer]struct{}),
			tickers:    make(map[*Ticker]struct{}),
		}
	}
	for id, off := range cfg.InitialOffsets {
		st, ok := c.byID[id]
		if !ok {
			panic(fmt.Sprintf("sim.NewClock: InitialOffsets contains unknown NodeID %q", id))
		}
		st.anchorWall = st.anchorWall.Add(off).Round(0)
	}
	for id, rate := range cfg.InitialRates {
		st, ok := c.byID[id]
		if !ok {
			panic(fmt.Sprintf("sim.NewClock: InitialRates contains unknown NodeID %q", id))
		}
		if rate == 0 {
			continue
		}
		st.ratePPM = mustRateToPPM("sim.NewClock", rate)
	}
	return c
}

func mustRateToPPM(op string, rate float64) int64 {
	if math.IsNaN(rate) || math.IsInf(rate, 0) {
		panic(fmt.Sprintf("%s: clock rate must be finite, got %v", op, rate))
	}
	if rate < 0.1 || rate > 10.0 {
		panic(fmt.Sprintf("%s: clock rate %.6f out of supported range [0.1, 10.0]", op, rate))
	}
	ppm := max(int64(math.Round(rate*clockRateBasePPM)), clockMinRatePPM)
	if ppm > clockMaxRatePPM {
		ppm = clockMaxRatePPM
	}
	return ppm
}

func (c *Clock) enterDriver(op string) {
	if !c.driverActive.CompareAndSwap(false, true) {
		panic(fmt.Sprintf("sim.Clock.%s: concurrent or re-entrant driver call", op))
	}
}

func (c *Clock) exitDriver() {
	c.driverActive.Store(false)
}

func (c *Clock) mustNode(op string, id NodeID) *nodeClockState {
	st, ok := c.byID[id]
	if !ok {
		panic(fmt.Sprintf("sim.Clock.%s: unknown NodeID %q", op, id))
	}
	return st
}

// Nodes returns a copy of the canonical sorted node list.
func (c *Clock) Nodes() []NodeID {
	out := make([]NodeID, len(c.nodes))
	copy(out, c.nodes)
	return out
}

// Node returns the per-node *NodeClock handle for id.
func (c *Clock) Node(id NodeID) *NodeClock {
	return &NodeClock{st: c.mustNode("Node", id)}
}

// Now returns node id's current virtual wall-clock timestamp (stripped of Go's hidden bubble
// monotonic reading so wall-clock arithmetic faithfully reflects skew, drift, and JumpWall).
func (c *Clock) Now(id NodeID) time.Time {
	return c.Node(id).Now()
}

// Mono returns node id's current virtual monotonic elapsed duration since NewClock.
// Immune to JumpWall; advances monotonically with drift rate and JumpMono.
func (c *Clock) Mono(id NodeID) time.Duration {
	return c.Node(id).Mono()
}

// Rate returns node id's current drift rate multiplier (1.0 = normal speed).
func (c *Clock) Rate(id NodeID) float64 {
	st := c.mustNode("Rate", id)
	st.mu.Lock()
	ppm := st.ratePPM
	st.mu.Unlock()
	return float64(ppm) / float64(clockRateBasePPM)
}

// WallSkew returns node id's wall-clock offset relative to the true bubble wall clock.
func (c *Clock) WallSkew(id NodeID) time.Duration {
	nowTrue := time.Now()
	trueWall := c.baseWall.Add(nowTrue.Sub(c.startTrue)).Round(0)
	st := c.mustNode("WallSkew", id)
	st.mu.Lock()
	nodeWall := st.nowLocked(nowTrue)
	st.mu.Unlock()
	return nodeWall.Sub(trueWall)
}

// SetRate changes node id's clock drift rate to rate (in [0.1, 10.0]), settling the bubble
// first and deterministically re-arming all active timers on id with the new rate.
func (c *Clock) SetRate(id NodeID, rate float64) {
	_ = c.setRate(id, rate)
}

func (c *Clock) setRate(id NodeID, rate float64) bool {
	st := c.mustNode("SetRate", id)
	ppm := mustRateToPPM("sim.Clock.SetRate", rate)

	c.enterDriver("SetRate")
	defer c.exitDriver()
	synctest.Wait()

	nowTrue := time.Now()
	st.mu.Lock()
	if st.closed || st.ratePPM == ppm {
		st.mu.Unlock()
		return false
	}
	st.reanchorLocked(nowTrue)
	st.ratePPM = ppm
	fired, deferredFns := st.rearmTimersLocked(nowTrue)
	tkFired := st.rearmTickersLocked(nowTrue)
	st.mu.Unlock()
	runDeferredAfterFuncs(deferredFns)

	if fired > 0 || tkFired > 0 {
		synctest.Wait()
	}
	c.recordEvent(nowTrue.Sub(c.startTrue), id, "RATE", fmt.Sprintf("%.3fx", float64(ppm)/clockRateBasePPM), func(s *ClockStats) {
		s.RateChanges++
	})
	return true
}

// JumpWall applies a forward or backward NTP wall-clock step jump of delta to node id.
// Only Now() changes; Mono(), fracPPM, and active monotonic Timers are completely untouched
// (exposing bugs that misuse wall-clock Now() for leases, timeouts, or elapsed-time checks).
func (c *Clock) JumpWall(id NodeID, delta time.Duration) {
	st := c.mustNode("JumpWall", id)

	c.enterDriver("JumpWall")
	defer c.exitDriver()
	synctest.Wait()

	if delta == 0 {
		return
	}
	nowTrue := time.Now()
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	// Shift anchorWall directly without re-anchoring anchorTrue/anchorMono/fracPPM so
	// JumpWall is guaranteed to have zero effect on Mono() or monotonic timers.
	st.anchorWall = st.anchorWall.Add(delta).Round(0)
	st.mu.Unlock()

	c.recordEvent(nowTrue.Sub(c.startTrue), id, "JUMP_WALL", formatSignedDuration(delta), func(s *ClockStats) {
		s.WallJumps++
	})
}

// JumpMono advances node id's monotonic clock AND wall clock forward by delta (>= 0),
// immediately firing any active timers whose local deadline is now reached, settling woken
// goroutines via synctest.Wait(), and shortening remaining timers accordingly (models sudden
// VM resume / clock catch-up). Panics if delta < 0.
func (c *Clock) JumpMono(id NodeID, delta time.Duration) {
	if delta < 0 {
		panic("sim.Clock.JumpMono: delta must not be negative (use JumpWall for backward wall jumps)")
	}
	st := c.mustNode("JumpMono", id)

	c.enterDriver("JumpMono")
	defer c.exitDriver()
	synctest.Wait()

	if delta == 0 {
		return
	}
	nowTrue := time.Now()
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	st.reanchorLocked(nowTrue)
	st.anchorMono = addDurationSat(st.anchorMono, delta)
	st.anchorWall = st.anchorWall.Add(delta).Round(0)
	fired, deferredFns := st.rearmTimersLocked(nowTrue)
	tkFired := st.rearmTickersLocked(nowTrue)
	st.mu.Unlock()
	runDeferredAfterFuncs(deferredFns)

	if fired > 0 || tkFired > 0 {
		synctest.Wait()
	}
	c.recordEvent(nowTrue.Sub(c.startTrue), id, "JUMP_MONO", formatSignedDuration(delta), func(s *ClockStats) {
		s.MonoJumps++
	})
}

// ResetNode restores node id's drift rate to 1.0x and aligns its wall clock to the true
// bubble wall clock, re-arming active timers cleanly.
func (c *Clock) ResetNode(id NodeID) {
	_ = c.resetNode(id)
}

func (c *Clock) resetNode(id NodeID) bool {
	st := c.mustNode("ResetNode", id)

	c.enterDriver("ResetNode")
	defer c.exitDriver()
	synctest.Wait()

	nowTrue := time.Now()
	trueWall := c.baseWall.Add(nowTrue.Sub(c.startTrue)).Round(0)
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return false
	}
	st.reanchorLocked(nowTrue)
	if st.ratePPM == clockRateBasePPM && st.anchorWall.Equal(trueWall) {
		st.mu.Unlock()
		return false
	}
	st.ratePPM = clockRateBasePPM
	st.anchorWall = trueWall
	fired, deferredFns := st.rearmTimersLocked(nowTrue)
	tkFired := st.rearmTickersLocked(nowTrue)
	st.mu.Unlock()
	runDeferredAfterFuncs(deferredFns)

	if fired > 0 || tkFired > 0 {
		synctest.Wait()
	}
	c.recordEvent(nowTrue.Sub(c.startTrue), id, "RESET", "1.000x skew=0s", func(s *ClockStats) {
		s.Resets++
	})
	return true
}

// ResetAll restores every node's drift rate to 1.0x and wall clock to the true bubble wall clock.
func (c *Clock) ResetAll() {
	_ = c.resetAll()
}

func (c *Clock) resetAll() bool {
	c.enterDriver("ResetAll")
	defer c.exitDriver()
	synctest.Wait()

	nowTrue := time.Now()
	trueWall := c.baseWall.Add(nowTrue.Sub(c.startTrue)).Round(0)
	anyChanged := false
	totalFired := 0
	var deferredFns []func()
	for _, id := range c.nodes {
		st := c.byID[id]
		st.mu.Lock()
		if !st.closed {
			st.reanchorLocked(nowTrue)
			if st.ratePPM != clockRateBasePPM || !st.anchorWall.Equal(trueWall) {
				st.ratePPM = clockRateBasePPM
				st.anchorWall = trueWall
				fired, fns := st.rearmTimersLocked(nowTrue)
				totalFired += fired
				totalFired += st.rearmTickersLocked(nowTrue)
				deferredFns = append(deferredFns, fns...)
				anyChanged = true
			}
		}
		st.mu.Unlock()
	}
	runDeferredAfterFuncs(deferredFns)
	if totalFired > 0 {
		synctest.Wait()
	}
	if anyChanged {
		c.recordEvent(nowTrue.Sub(c.startTrue), "", "RESET_ALL", "1.000x skew=0s", func(s *ClockStats) {
			s.Resets++
		})
	}
	return anyChanged
}

// Stats returns a snapshot of clock fault and timer statistics.
func (c *Clock) Stats() ClockStats {
	c.mu.Lock()
	st := c.stats
	c.mu.Unlock()
	st.TimersCreated = int(c.timersCreated.Load())
	st.TimersFired = int(c.timersFired.Load())
	return st
}

// Trace returns a snapshot of retained chronological clock trace events.
func (c *Clock) Trace() []ClockTraceEvent {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.traceRing.Snapshot()
}

func (c *Clock) recordNoOp() {
	c.mu.Lock()
	c.stats.NoOps++
	c.mu.Unlock()
}

func (c *Clock) recordEvent(at time.Duration, node NodeID, kind, detail string, update func(*ClockStats)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if update != nil {
		update(&c.stats)
	}
	ev := ClockTraceEvent{
		At:     at,
		Node:   node,
		Kind:   kind,
		Detail: detail,
	}
	if c.traceRing.Push(ev, c.maxTraceEvents) {
		c.droppedTrace++
	}
}

// FormatTrace renders a bounded, address-free chronological trace of clock fault events.
func (c *Clock) FormatTrace() string {
	c.mu.Lock()
	events := c.traceRing.Snapshot()
	dropped := c.droppedTrace
	c.mu.Unlock()

	var b strings.Builder
	b.WriteString("sim.Clock trace:\n")
	if dropped > 0 {
		fmt.Fprintf(&b, "  ... (%d earlier clock events omitted)\n", dropped)
	}
	if len(events) == 0 {
		b.WriteString("  (no clock fault events)\n")
		return b.String()
	}
	for _, ev := range events {
		if ev.Node != "" {
			fmt.Fprintf(&b, "  [t=%s] %s %s %s\n", ev.At, ev.Kind, sanitizeTraceToken(string(ev.Node)), ev.Detail)
		} else {
			fmt.Fprintf(&b, "  [t=%s] %s %s\n", ev.At, ev.Kind, ev.Detail)
		}
	}
	return b.String()
}

// Close stops all active timers across every node and unblocks any SleepContext calls with
// ErrClockClosed. Callers using uninterruptible NodeClock.Sleep must stop/join those goroutines
// (or prefer SleepContext) before Close so the synctest bubble exits cleanly.
// Safe to call multiple times (for example, inside CloseSUT or t.Cleanup).
func (c *Clock) Close() {
	for _, id := range c.nodes {
		st := c.byID[id]
		st.mu.Lock()
		st.closed = true
		for tm := range st.timers {
			tm.active = false
			tm.gen++
			if tm.inner != nil {
				tm.inner.Stop()
				tm.inner = nil
			}
		}
		clear(st.timers)
		for tk := range st.tickers {
			tk.cancelCurrentLocked()
		}
		clear(st.tickers)
		st.mu.Unlock()
	}
	// Close closedCh AFTER marking every node closed so goroutines woken from SleepContext
	// observe st.closed == true immediately on any subsequent check.
	c.closeOnce.Do(func() {
		close(c.closedCh)
	})
}

func formatSignedDuration(d time.Duration) string {
	if d > 0 {
		return "+" + d.String()
	}
	return d.String()
}

// addDurationSat adds two non-negative durations, saturating at math.MaxInt64 on overflow.
func addDurationSat(a, b time.Duration) time.Duration {
	if a < 0 {
		a = 0
	}
	if b <= 0 {
		return a
	}
	if a > time.Duration(math.MaxInt64)-b {
		return time.Duration(math.MaxInt64)
	}
	return a + b
}

// scaleTrueToLocalFrac computes (floor((trueDelta*ratePPM + fracPPM)/1e6), remainder)
// using exact 128-bit integer arithmetic so repeated re-anchoring loses zero sub-nanosecond time.
func scaleTrueToLocalFrac(trueDelta time.Duration, ratePPM int64, fracPPM uint64) (time.Duration, uint64) {
	if trueDelta <= 0 || ratePPM <= 0 {
		return 0, fracPPM
	}
	hi, lo := bits.Mul64(uint64(trueDelta), uint64(ratePPM))
	lo, carry := bits.Add64(lo, fracPPM, 0)
	hi += carry
	if hi >= clockRateBasePPM {
		return time.Duration(math.MaxInt64), 0
	}
	q, r := bits.Div64(hi, lo, clockRateBasePPM)
	if q > math.MaxInt64 {
		return time.Duration(math.MaxInt64), 0
	}
	return time.Duration(q), r
}

// scaleLocalToTrueCeil computes ceil((localDelta*1e6 - fracPPM) / ratePPM) using exact 128-bit
// arithmetic so a timer armed for trueDelay never fires before local Mono() reaches deadlineMono.
func scaleLocalToTrueCeil(localDelta time.Duration, ratePPM int64, fracPPM uint64) time.Duration {
	if localDelta <= 0 || ratePPM <= 0 {
		return 0
	}
	hi, lo := bits.Mul64(uint64(localDelta), clockRateBasePPM)
	if fracPPM > 0 {
		var borrow uint64
		lo, borrow = bits.Sub64(lo, fracPPM, 0)
		hi -= borrow
	}
	denom := uint64(ratePPM)
	if hi >= denom {
		return time.Duration(math.MaxInt64)
	}
	q, r := bits.Div64(hi, lo, denom)
	if r != 0 && q < math.MaxInt64 {
		q++
	}
	if q > math.MaxInt64 {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(q)
}

func (st *nodeClockState) monoFracLocked(nowTrue time.Time) (time.Duration, uint64) {
	dt := nowTrue.Sub(st.anchorTrue)
	if dt <= 0 {
		return st.anchorMono, st.fracPPM
	}
	localDelta, curFrac := scaleTrueToLocalFrac(dt, st.ratePPM, st.fracPPM)
	return addDurationSat(st.anchorMono, localDelta), curFrac
}

func (st *nodeClockState) monoLocked(nowTrue time.Time) time.Duration {
	m, _ := st.monoFracLocked(nowTrue)
	return m
}

func (st *nodeClockState) nowLocked(nowTrue time.Time) time.Time {
	dt := nowTrue.Sub(st.anchorTrue)
	if dt <= 0 {
		return st.anchorWall
	}
	localDelta, _ := scaleTrueToLocalFrac(dt, st.ratePPM, st.fracPPM)
	return st.anchorWall.Add(localDelta).Round(0)
}

func (st *nodeClockState) reanchorLocked(nowTrue time.Time) {
	dt := nowTrue.Sub(st.anchorTrue)
	if dt <= 0 {
		return
	}
	localDelta, newFrac := scaleTrueToLocalFrac(dt, st.ratePPM, st.fracPPM)
	st.anchorTrue = nowTrue
	st.anchorMono = addDurationSat(st.anchorMono, localDelta)
	st.anchorWall = st.anchorWall.Add(localDelta).Round(0)
	st.fracPPM = newFrac
}

func (st *nodeClockState) rearmTimersLocked(nowTrue time.Time) (int, []func()) {
	if len(st.timers) == 0 {
		return 0, nil
	}
	// Deterministic ordering by timer creation ID avoids map-iteration order sensitivity.
	active := make([]*Timer, 0, len(st.timers))
	for tm := range st.timers {
		active = append(active, tm)
	}
	slices.SortFunc(active, func(a, b *Timer) int {
		return cmp.Compare(a.id, b.id)
	})

	curMono := st.monoLocked(nowTrue)
	curWall := st.nowLocked(nowTrue)
	fired := 0
	var deferredFns []func()
	for _, tm := range active {
		if !tm.active {
			delete(st.timers, tm)
			continue
		}
		if tm.inner != nil {
			tm.inner.Stop()
			tm.inner = nil
		}
		tm.gen++
		if tm.neverFire {
			continue
		}
		if curMono >= tm.deadlineMono {
			if fn := tm.commitFireLocked(curWall); fn != nil {
				deferredFns = append(deferredFns, fn)
			}
			fired++
			continue
		}
		rem := tm.deadlineMono - curMono
		trueDelay := scaleLocalToTrueCeil(rem, st.ratePPM, st.fracPPM)
		if shouldNeverFireTrueDelay(nowTrue, trueDelay) {
			tm.deadlineMono = time.Duration(math.MaxInt64)
			tm.neverFire = true
			continue
		}
		gen := tm.gen
		tm.inner = time.AfterFunc(trueDelay, func() {
			tm.onFire(gen)
		})
	}
	return fired, deferredFns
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
		if tk.neverFire {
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
		trueDelay := scaleLocalToTrueCeil(rem, st.ratePPM, curFrac)
		if shouldNeverFireTrueDelay(nowTrue, trueDelay) {
			tk.deadlineMono = time.Duration(math.MaxInt64)
			tk.neverFire = true
			continue
		}
		tk.inner = time.AfterFunc(trueDelay, func() {
			tk.onFire(gen)
		})
	}
	return fired
}

func (st *nodeClockState) wallForMonoLocked(curMono, targetMono time.Duration, nowTrue time.Time) time.Time {
	curWall := st.nowLocked(nowTrue)
	if targetMono == curMono {
		return curWall
	}
	return curWall.Add(targetMono - curMono).Round(0)
}

func runDeferredAfterFuncs(fns []func()) {
	for _, fn := range fns {
		f := fn
		go f()
	}
}

// NodeClock is a single node's deterministic virtual clock handle.
// Inject a small local interface in production code so production packages never import sim.
type NodeClock struct {
	st *nodeClockState
}

// ID returns the node ID bound to this NodeClock.
func (nc *NodeClock) ID() NodeID { return nc.st.id }

// Now returns the node's current virtual wall-clock timestamp (stripped of Go's hidden
// monotonic reading so wall-clock comparisons accurately reflect skew and JumpWall).
func (nc *NodeClock) Now() time.Time {
	nowTrue := time.Now()
	nc.st.mu.Lock()
	w := nc.st.nowLocked(nowTrue)
	nc.st.mu.Unlock()
	return w
}

// Mono returns the node's current virtual monotonic elapsed duration since NewClock.
func (nc *NodeClock) Mono() time.Duration {
	nowTrue := time.Now()
	nc.st.mu.Lock()
	m := nc.st.monoLocked(nowTrue)
	nc.st.mu.Unlock()
	return m
}

// SinceMono returns the node's monotonic elapsed duration since a previous Mono() reading.
func (nc *NodeClock) SinceMono(start time.Duration) time.Duration {
	return nc.Mono() - start
}

// NewTimer creates a deterministic monotonic Timer bound to this node's virtual clock rate.
// When SetRate or JumpMono alters the node's clock, active timers automatically adjust.
func (nc *NodeClock) NewTimer(d time.Duration) *Timer {
	nowTrue := time.Now()
	st := nc.st

	st.mu.Lock()
	defer st.mu.Unlock()

	st.nextTimer++
	tm := &Timer{
		st: st,
		id: st.nextTimer,
		ch: make(chan time.Time, 1),
	}
	if st.closed {
		return tm
	}
	st.parent.timersCreated.Add(1)
	if d <= 0 {
		curWall := st.nowLocked(nowTrue)
		st.parent.timersFired.Add(1)
		tm.ch <- curWall
		return tm
	}
	curMono, curFrac := st.monoFracLocked(nowTrue)
	tm.active = true
	tm.gen = 1
	if d == time.Duration(math.MaxInt64) || curMono > time.Duration(math.MaxInt64)-d {
		// Saturated max-duration sentinel: stay armed without overflowing int64 or firing early.
		tm.deadlineMono = time.Duration(math.MaxInt64)
		tm.neverFire = true
		st.timers[tm] = struct{}{}
		return tm
	}
	trueDelay := scaleLocalToTrueCeil(d, st.ratePPM, curFrac)
	if shouldNeverFireTrueDelay(nowTrue, trueDelay) {
		tm.deadlineMono = time.Duration(math.MaxInt64)
		tm.neverFire = true
		st.timers[tm] = struct{}{}
		return tm
	}
	tm.deadlineMono = curMono + d
	st.timers[tm] = struct{}{}
	gen := tm.gen
	tm.inner = time.AfterFunc(trueDelay, func() {
		tm.onFire(gen)
	})
	return tm
}

// After waits for local monotonic duration d to elapse on this node and sends the node's
// wall-clock time on the returned channel.
func (nc *NodeClock) After(d time.Duration) <-chan time.Time {
	return nc.NewTimer(d).C()
}

// Sleep blocks the calling goroutine for local monotonic duration d on this node.
// Like time.Sleep, Sleep is uninterruptible: callers must ensure goroutines in Sleep finish
// before Clock.Close() (or prefer SleepContext for cancellable worker loops). Panics if
// called after Clock.Close() to prevent silent synctest bubble deadlocks.
func (nc *NodeClock) Sleep(d time.Duration) {
	if d <= 0 {
		return
	}
	nc.st.mu.Lock()
	closed := nc.st.closed
	nc.st.mu.Unlock()
	if closed {
		panic("sim.NodeClock.Sleep: clock is closed")
	}
	tm := nc.NewTimer(d)
	<-tm.C()
}

// SleepContext blocks until local monotonic duration d elapses on this node, ctx is cancelled,
// or the parent Clock is closed (returning ErrClockClosed).
func (nc *NodeClock) SleepContext(ctx context.Context, d time.Duration) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case <-nc.st.parent.closedCh:
		return ErrClockClosed
	default:
	}
	if d <= 0 {
		return nil
	}
	tm := nc.NewTimer(d)
	select {
	case <-tm.C():
		return nil
	case <-ctx.Done():
		tm.Stop()
		return ctx.Err()
	case <-nc.st.parent.closedCh:
		tm.Stop()
		return ErrClockClosed
	}
}

// AfterFunc waits for local monotonic duration d to elapse on this node and then calls f
// in its own goroutine, matching stdlib time.AfterFunc. The returned *Timer has C() == nil.
// If f is nil, firing panics in the spawned goroutine (matching Go 1.27 stdlib); calling Stop
// before expiry cancels safely. Note: direct NodeClock.AfterFunc does not inherit sim.NodeEnv
// automatically (use inject/time.AfterFunc or wrap f with sim.BindFunc / sched.Tracked).
func (nc *NodeClock) AfterFunc(d time.Duration, f func()) *Timer {
	nowTrue := time.Now()
	st := nc.st

	st.mu.Lock()
	st.nextTimer++
	tm := &Timer{
		st:          st,
		id:          st.nextTimer,
		isAfterFunc: true,
		afterFn:     f,
	}
	if st.closed {
		st.mu.Unlock()
		return tm
	}
	st.parent.timersCreated.Add(1)
	if d <= 0 {
		tm.active = false
		st.parent.timersFired.Add(1)
		fn := tm.afterFn
		st.mu.Unlock()
		go func() { fn() }()
		return tm
	}
	curMono, curFrac := st.monoFracLocked(nowTrue)
	tm.active = true
	tm.gen = 1
	if d == time.Duration(math.MaxInt64) || curMono > time.Duration(math.MaxInt64)-d {
		tm.deadlineMono = time.Duration(math.MaxInt64)
		tm.neverFire = true
		st.timers[tm] = struct{}{}
		st.mu.Unlock()
		return tm
	}
	trueDelay := scaleLocalToTrueCeil(d, st.ratePPM, curFrac)
	if shouldNeverFireTrueDelay(nowTrue, trueDelay) {
		tm.deadlineMono = time.Duration(math.MaxInt64)
		tm.neverFire = true
		st.timers[tm] = struct{}{}
		st.mu.Unlock()
		return tm
	}
	tm.deadlineMono = curMono + d
	st.timers[tm] = struct{}{}
	gen := tm.gen
	tm.inner = time.AfterFunc(trueDelay, func() {
		tm.onFire(gen)
	})
	st.mu.Unlock()
	return tm
}

// NewTicker returns a new deterministic Ticker whose unbuffered C() channel delivers
// phase-aligned virtual wall-clock ticks every period d (> 0). Because C() is unbuffered
// and the ticker only re-arms after a tick is received, an unread ticker never spins or
// defeats synctest/sched deadlock detection. Call Stop() or Clock.Close() before bubble exit.
// Panics if d <= 0 (matching stdlib time.NewTicker).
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
	curMono, curFrac := st.monoFracLocked(nowTrue)
	tk.active = true
	tk.gen = 1
	st.tickers[tk] = struct{}{}
	if d == time.Duration(math.MaxInt64) || curMono > time.Duration(math.MaxInt64)-d {
		tk.deadlineMono = time.Duration(math.MaxInt64)
		tk.neverFire = true
		return tk
	}
	trueDelay := scaleLocalToTrueCeil(d, st.ratePPM, curFrac)
	if shouldNeverFireTrueDelay(nowTrue, trueDelay) {
		tk.deadlineMono = time.Duration(math.MaxInt64)
		tk.neverFire = true
		return tk
	}
	st.parent.timersCreated.Add(1)
	tk.deadlineMono = curMono + d
	gen := tk.gen
	tk.inner = time.AfterFunc(trueDelay, func() {
		tk.onFire(gen)
	})
	return tk
}

// Timer is a deterministic per-node virtual monotonic timer created by NodeClock.NewTimer
// or NodeClock.AfterFunc.
type Timer struct {
	st           *nodeClockState
	id           uint64
	ch           chan time.Time
	isAfterFunc  bool
	afterFn      func()
	active       bool
	neverFire    bool
	gen          uint64
	deadlineMono time.Duration
	inner        *time.Timer
}

// C returns the channel on which the node's wall-clock timestamp is delivered when Timer expires.
// Returns nil for timers created by NodeClock.AfterFunc.
func (tm *Timer) C() <-chan time.Time { return tm.ch }

// commitFireLocked finalizes a single generation-checked timer expiration while holding st.mu.
// For AfterFunc timers it returns the callback to invoke after releasing st.mu (even if nil,
// signaled by shouldCall=true); for channel timers it performs a non-blocking send.
func (tm *Timer) commitFireLocked(curWall time.Time) func() {
	st := tm.st
	tm.active = false
	tm.inner = nil
	delete(st.timers, tm)
	st.parent.timersFired.Add(1)
	if tm.isAfterFunc {
		fn := tm.afterFn
		return func() { fn() }
	}
	select {
	case tm.ch <- curWall:
	default:
	}
	return nil
}

// Stop prevents Timer from firing and drains any unread tick from C(), matching Go 1.23+
// time.Timer.Stop semantics. Returns true if the call stopped an active timer.
func (tm *Timer) Stop() bool {
	st := tm.st
	st.mu.Lock()
	defer st.mu.Unlock()

	wasActive := tm.active
	tm.active = false
	tm.neverFire = false
	tm.gen++
	if tm.inner != nil {
		tm.inner.Stop()
		tm.inner = nil
	}
	drained := false
	if !tm.isAfterFunc && tm.ch != nil {
		select {
		case <-tm.ch:
			drained = true
		default:
		}
	}
	delete(st.timers, tm)
	return wasActive || drained
}

// Reset changes Timer to expire after local monotonic duration d. Returns true if the timer
// had been active or had an unread buffered tick, false if it had already been read or stopped.
func (tm *Timer) Reset(d time.Duration) bool {
	nowTrue := time.Now()
	st := tm.st

	st.mu.Lock()
	wasActive := tm.active
	if tm.inner != nil {
		tm.inner.Stop()
		tm.inner = nil
	}
	drained := false
	if !tm.isAfterFunc && tm.ch != nil {
		select {
		case <-tm.ch:
			drained = true
		default:
		}
	}
	wasActive = wasActive || drained
	tm.gen++
	tm.neverFire = false
	if st.closed {
		tm.active = false
		delete(st.timers, tm)
		st.mu.Unlock()
		return wasActive
	}
	if d <= 0 {
		tm.active = false
		delete(st.timers, tm)
		curWall := st.nowLocked(nowTrue)
		st.parent.timersFired.Add(1)
		if tm.isAfterFunc {
			fn := tm.afterFn
			st.mu.Unlock()
			go func() { fn() }()
			return wasActive
		}
		select {
		case tm.ch <- curWall:
		default:
		}
		st.mu.Unlock()
		return wasActive
	}
	curMono, curFrac := st.monoFracLocked(nowTrue)
	tm.active = true
	if d == time.Duration(math.MaxInt64) || curMono > time.Duration(math.MaxInt64)-d {
		tm.deadlineMono = time.Duration(math.MaxInt64)
		tm.neverFire = true
		st.timers[tm] = struct{}{}
		st.mu.Unlock()
		return wasActive
	}
	trueDelay := scaleLocalToTrueCeil(d, st.ratePPM, curFrac)
	if shouldNeverFireTrueDelay(nowTrue, trueDelay) {
		tm.deadlineMono = time.Duration(math.MaxInt64)
		tm.neverFire = true
		st.timers[tm] = struct{}{}
		st.mu.Unlock()
		return wasActive
	}
	tm.deadlineMono = curMono + d
	st.timers[tm] = struct{}{}
	gen := tm.gen
	tm.inner = time.AfterFunc(trueDelay, func() {
		tm.onFire(gen)
	})
	st.mu.Unlock()
	return wasActive
}

func (tm *Timer) onFire(gen uint64) {
	nowTrue := time.Now()
	st := tm.st
	st.mu.Lock()
	if !tm.active || tm.neverFire || tm.gen != gen || st.closed {
		st.mu.Unlock()
		return
	}
	curMono, curFrac := st.monoFracLocked(nowTrue)
	if curMono < tm.deadlineMono {
		// Re-arm for remaining local duration (e.g. if rate slowed right before callback).
		rem := tm.deadlineMono - curMono
		trueDelay := scaleLocalToTrueCeil(rem, st.ratePPM, curFrac)
		if shouldNeverFireTrueDelay(nowTrue, trueDelay) {
			tm.deadlineMono = time.Duration(math.MaxInt64)
			tm.neverFire = true
			st.mu.Unlock()
			return
		}
		tm.inner = time.AfterFunc(trueDelay, func() {
			tm.onFire(gen)
		})
		st.mu.Unlock()
		return
	}
	curWall := st.nowLocked(nowTrue)
	fn := tm.commitFireLocked(curWall)
	st.mu.Unlock()
	if fn != nil {
		// Already running on stdlib time.AfterFunc's dedicated goroutine; invoke directly.
		fn()
	}
}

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

// C returns the unbuffered channel on which virtual wall-clock ticks are delivered.
func (tk *Ticker) C() <-chan time.Time { return tk.ch }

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
	done := tk.doneCh
	tk.doneCh = nil
	return done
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
	nowTrue := time.Now()
	st := tk.st
	st.mu.Lock()
	done := tk.cancelCurrentLocked()
	myGen := tk.gen
	st.mu.Unlock()
	if done != nil {
		<-done
	}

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
	curMono, curFrac := st.monoFracLocked(nowTrue)
	tk.active = true
	st.tickers[tk] = struct{}{}
	if d == time.Duration(math.MaxInt64) || curMono > time.Duration(math.MaxInt64)-d {
		tk.deadlineMono = time.Duration(math.MaxInt64)
		tk.neverFire = true
		return
	}
	trueDelay := scaleLocalToTrueCeil(d, st.ratePPM, curFrac)
	if shouldNeverFireTrueDelay(nowTrue, trueDelay) {
		tk.deadlineMono = time.Duration(math.MaxInt64)
		tk.neverFire = true
		return
	}
	st.parent.timersCreated.Add(1)
	tk.deadlineMono = curMono + d
	gen := tk.gen
	tk.inner = time.AfterFunc(trueDelay, func() {
		tk.onFire(gen)
	})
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
		trueDelay := scaleLocalToTrueCeil(rem, st.ratePPM, curFrac)
		if shouldNeverFireTrueDelay(nowTrue, trueDelay) {
			tk.deadlineMono = time.Duration(math.MaxInt64)
			tk.neverFire = true
			st.mu.Unlock()
			return
		}
		tk.inner = time.AfterFunc(trueDelay, func() {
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
	defer close(doneCh)
	st := tk.st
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
	tk.doneCh = nil
	st.parent.timersFired.Add(1)
	curMono, curFrac := st.monoFracLocked(nowTrue)
	nextDeadline, neverFire := advanceGridDeadline(tk.deadlineMono, curMono, tk.period)
	tk.deadlineMono = nextDeadline
	tk.neverFire = neverFire
	if neverFire {
		return
	}
	rem := tk.deadlineMono - curMono
	trueDelay := scaleLocalToTrueCeil(rem, st.ratePPM, curFrac)
	if shouldNeverFireTrueDelay(nowTrue, trueDelay) {
		tk.deadlineMono = time.Duration(math.MaxInt64)
		tk.neverFire = true
		return
	}
	st.parent.timersCreated.Add(1)
	tk.inner = time.AfterFunc(trueDelay, func() {
		tk.onFire(gen)
	})
}

// shouldNeverFireTrueDelay reports whether adding trueDelay to nowTrue would overflow Go's
// int64 timer deadline inside testing/synctest (where time.when clamps negative now+d back
// to math.MaxInt64, causing an infinite re-arm spin).
func shouldNeverFireTrueDelay(nowTrue time.Time, trueDelay time.Duration) bool {
	if trueDelay >= time.Duration(math.MaxInt64) {
		return true
	}
	const nsPerSec int64 = 1_000_000_000
	const maxUnixSec = int64(math.MaxInt64) / nsPerSec
	const maxUnixNsec = int64(math.MaxInt64) % nsPerSec
	sec := nowTrue.Unix()
	if sec < 0 {
		return false
	}
	if sec > maxUnixSec || (sec == maxUnixSec && int64(nowTrue.Nanosecond()) > maxUnixNsec) {
		return true
	}
	return nowTrue.UnixNano() > math.MaxInt64-int64(trueDelay)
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
