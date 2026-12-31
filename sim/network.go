// Package sim provides deterministic simulation testing (DST) primitives built on
// Go 1.27's testing/synctest virtual-time bubbles and homun's Choice-Tape engine.
//
// Core design principles:
//   - Pull/step-driven typed message network (Network[M]) with zero background packet timers.
//   - Quiescent sealing: Send() buffers messages with per-link sequence numbers; after
//     synctest.Wait() settles all bubble goroutines, the driver canonically sorts and seals
//     newly sent messages by (SentAt, fromIdx, toIdx, LinkSeq), eliminating Go runtime
//     same-timestamp timer randomization so Choice-Tape shrinking and strict homun.Replay
//     remain deterministic.
//   - Single-driver discipline: driver methods (Settle, Advance, Deliver, DeliverDue, Drop,
//     Duplicate, Cut, Heal, Partition, Isolate, HealAll, SetDelay, ClearDelays, Crash,
//     Restart) must be called sequentially from the bubble root goroutine; node goroutines
//     and callbacks may call Send or Endpoint.Send concurrently.
//   - 100% Go 1.27 standard library only (zero external dependencies).
package sim

import (
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing/synctest"
	"time"

	"github.com/ironpark/homun/internal/collections"
	"github.com/ironpark/homun/internal/goregistry"
	"github.com/ironpark/homun/internal/tracesite"
	"github.com/ironpark/homun/internal/valfmt"
)

const (
	defaultMaxPending     = 4096
	defaultMaxTraceEvents = 512
)

// NodeID identifies a simulated cluster node or endpoint.
type NodeID string

// Envelope wraps a single sealed in-flight message on a Network.
type Envelope[M any] struct {
	ID      uint64    // Monotonic deterministic ID assigned on quiescent seal (1, 2, ...).
	From    NodeID    // Sender node ID.
	To      NodeID    // Recipient node ID.
	LinkSeq uint64    // Per-(From, To) monotonic sequence number (preserved across Restart).
	Copy    uint64    // 0 for original sends; >=1 for duplicated envelopes.
	DupOf   uint64    // Original Envelope.ID when Copy > 0.
	Payload M         // Message payload (cloned via Config.Clone when configured).
	SentAt  time.Time // Bubble virtual timestamp when Send was called.
	ReadyAt time.Time // Earliest bubble virtual timestamp when envelope may be delivered.
}

// Config configures a simulated deterministic Network[M].
type Config[M any] struct {
	// Nodes lists the fixed node IDs participating in the simulation (required, non-empty;
	// sorted and deduplicated on construction).
	Nodes []NodeID

	// Deliver delivers a single sealed envelope to its recipient on the driver goroutine
	// outside Network's internal lock (required; panics if nil).
	//
	// Deliver must not call driver methods (Deliver/Advance/Settle/Crash/Restart) or block
	// indefinitely; it may enqueue work on a bubbled channel or call Send/Endpoint.Send.
	Deliver func(env Envelope[M])

	// Clone optionally deep-copies M on Send, Duplicate, Pending/Deliverable snapshots, and
	// Deliver so sender/receiver mutations never alias in-flight or duplicated payloads.
	// When nil, M must be an immutable value type.
	Clone func(M) M

	// OnCrash is optionally invoked by Crash(id) outside Network's lock after marking id
	// crashed and dropping pending envelopes destined to id. OnCrash MUST stop and join all
	// goroutines belonging to the crashed node before returning.
	OnCrash func(id NodeID)

	// OnRestart is optionally invoked by Restart(id) outside Network's lock after marking id
	// alive so the node can boot from durable state.
	OnRestart func(id NodeID)

	// MaxPending caps queued in-flight envelopes (default 4096). Enforced deterministically
	// during quiescent sealing so runaway retry loops cannot exhaust memory.
	MaxPending int

	// MaxTraceEvents caps retained chronological trace events (default 512).
	// Before Settle(), each active directional link buffers at most MaxTraceEvents
	// immediate drop events in a per-link tail ring (O(active_links * MaxTraceEvents)).
	MaxTraceEvents int
}

// Stats summarizes message and fault activity observed by a Network.
// Use Stats in AfterStep for t.Cover / t.Target to verify non-vacuous fault injection.
type Stats struct {
	Sent           int
	Delivered      int
	Dropped        int
	DroppedCut     int
	DroppedCrashed int
	DroppedFull    int
	Duplicated     int
	Cuts           int
	Heals          int
	Crashes        int
	Restarts       int
	Advances       int
	NoOps          int
}

type linkKey struct {
	from int
	to   int
}

type unsealedEnv[M any] struct {
	location string
	fromIdx  int
	toIdx    int
	linkSeq  uint64
	payload  M
	detail   string
	sentAt   time.Time
	readyAt  time.Time
}

type unsealedEvent struct {
	location string
	at       time.Time
	fromIdx  int
	toIdx    int
	linkSeq  uint64
	dropOrd  uint64
	kind     TraceKind
	detail   string
}

type sealedEnv[M any] struct {
	id      uint64
	fromIdx int
	toIdx   int
	linkSeq uint64
	copyNum uint64
	dupOf   uint64
	payload M
	detail  string
	sentAt  time.Time
	readyAt time.Time
}

// Network is a deterministic, step-driven virtual message network designed for Go 1.27
// testing/synctest bubbles.
type Network[M any] struct {
	nodes          []NodeID
	nodeIdx        map[NodeID]int
	links          [][2]NodeID
	deliver        func(Envelope[M])
	clone          func(M) M
	onCrash        func(NodeID)
	onRestart      func(NodeID)
	maxPending     int
	traceSites     tracesite.Recorder
	maxTraceEvents int
	startAt        time.Time

	driverActive atomic.Bool

	mu              sync.Mutex
	nextID          uint64
	nodeGen         []uint64
	crashed         []bool
	cut             map[linkKey]bool
	delay           map[linkKey]time.Duration
	linkSeq         map[linkKey]uint64
	copySeq         map[uint64]uint64
	unsealed        []unsealedEnv[M]
	unsealedPerLink map[linkKey]int
	unsealedDrops   map[linkKey]*unsealedDropRing
	pending         []sealedEnv[M]
	traceRing       collections.RingBuffer[TraceEvent]
	droppedTrace    int
	stats           Stats
}

// Endpoint binds a sender NodeID to a specific node incarnation generation.
// When Crash(id) runs, all previously issued Endpoint(id) handles are invalidated so
// stale goroutines from an earlier incarnation cannot emit ghost messages after Restart(id).
type Endpoint[M any] struct {
	net *Network[M]
	id  NodeID
	gen uint64
}

// New creates a deterministic Network[M] inside an active testing/synctest bubble
// (homun.SyncTest or testing/synctest.Test). It invokes synctest.Wait() once to verify
// the active bubble (blocking until any other goroutines in the bubble are durably
// blocked) and panics if called outside a synctest bubble or if cfg is invalid.
// Config.Deliver and Config.Clone are invoked without holding Network's mutex.
func New[M any](cfg Config[M]) *Network[M] {
	if len(cfg.Nodes) == 0 {
		panic("sim.New: Config.Nodes must be non-empty")
	}
	if cfg.Deliver == nil {
		panic("sim.New: Config.Deliver must not be nil")
	}
	if cfg.MaxPending < 0 {
		panic("sim.New: Config.MaxPending must not be negative")
	}
	if cfg.MaxTraceEvents < 0 {
		panic("sim.New: Config.MaxTraceEvents must not be negative")
	}

	nodes := canonicalNodes("sim.New: Config.Nodes", cfg.Nodes)
	verifyInBubble("sim.New")

	maxPending := cfg.MaxPending
	if maxPending == 0 {
		maxPending = defaultMaxPending
	}
	maxTrace := cfg.MaxTraceEvents
	if maxTrace == 0 {
		maxTrace = defaultMaxTraceEvents
	}

	nodeIdx := make(map[NodeID]int, len(nodes))
	for i, id := range nodes {
		nodeIdx[id] = i
	}
	links := canonicalLinks(nodes)

	return &Network[M]{
		nodes:           nodes,
		nodeIdx:         nodeIdx,
		links:           links,
		deliver:         cfg.Deliver,
		clone:           cfg.Clone,
		onCrash:         cfg.OnCrash,
		onRestart:       cfg.OnRestart,
		maxPending:      maxPending,
		traceSites:      tracesite.New(),
		maxTraceEvents:  maxTrace,
		startAt:         time.Now(),
		nodeGen:         make([]uint64, len(nodes)),
		crashed:         make([]bool, len(nodes)),
		cut:             make(map[linkKey]bool),
		delay:           make(map[linkKey]time.Duration),
		linkSeq:         make(map[linkKey]uint64),
		copySeq:         make(map[uint64]uint64),
		unsealedPerLink: make(map[linkKey]int),
		unsealedDrops:   make(map[linkKey]*unsealedDropRing),
	}
}

func verifyInBubble(caller string) {
	// Inspect the goroutine header bubble ID rather than calling synctest.Wait(), which
	// panics with "wait already in progress" if constructed inside a sched.Run worker.
	if goregistry.CurrentInfo().BubbleID == 0 {
		panic(caller + ": must be called inside homun.SyncTest or testing/synctest.Test")
	}
}

func (n *Network[M]) enterDriver(op string) {
	if !n.driverActive.CompareAndSwap(false, true) {
		panic(fmt.Sprintf("sim.Network.%s: concurrent or re-entrant driver call (driver methods must run sequentially on the bubble root goroutine; callbacks may only call Send/Endpoint.Send)", op))
	}
}

func (n *Network[M]) exitDriver() {
	n.driverActive.Store(false)
}

func (n *Network[M]) mustNodeIdx(op string, id NodeID) int {
	idx, ok := n.nodeIdx[id]
	if !ok {
		panic(fmt.Sprintf("sim.Network.%s: unknown NodeID %q", op, id))
	}
	return idx
}

func (n *Network[M]) clonePayload(p M) M {
	if n.clone != nil {
		return n.clone(p)
	}
	return p
}

// Elapsed returns the simulation's virtual elapsed duration since sim.New was called.
// Safe to call lock-free from driver actions, Config.Deliver callbacks, and HistoryConfig.Now
// inside the active testing/synctest bubble (never call after the bubble exits).
func (n *Network[M]) Elapsed() time.Duration {
	return time.Since(n.startAt)
}

// Endpoint returns a generation-bound sending handle for id.
// Call Endpoint(id) when booting or restarting a node so stale goroutines from an earlier
// incarnation cannot emit messages after Crash(id) + Restart(id).
func (n *Network[M]) Endpoint(id NodeID) *Endpoint[M] {
	idx := n.mustNodeIdx("Endpoint", id)
	n.mu.Lock()
	gen := n.nodeGen[idx]
	n.mu.Unlock()
	return &Endpoint[M]{net: n, id: id, gen: gen}
}

// ID returns the endpoint's NodeID.
func (e *Endpoint[M]) ID() NodeID { return e.id }

// Send enqueues payload from this endpoint's node to to, rejecting sends from stale
// post-crash incarnations. Returns false immediately if the endpoint is stale, either
// node is crashed, link (e.ID(), to) is cut, or the link's unsealed buffer has reached
// MaxPending.
//
// Determinism note: avoid concurrent goroutines sending on the exact same (from, to)
// directional link at the same virtual timestamp, as their LinkSeq order would depend
// on goroutine scheduling; use one event-loop goroutine per node.
func (e *Endpoint[M]) Send(to NodeID, payload M) bool {
	return e.net.sendInternal(e.id, to, payload, true, e.gen)
}

// Send enqueues payload from from to to. Safe to call concurrently from any node goroutine
// or synchronously from Config.Deliver. Returns false if the message was immediately dropped
// because either endpoint is crashed, link (from, to) is currently cut, or the link's
// unsealed buffer has reached MaxPending.
//
// Global Envelope.ID assignment and SEND trace recording occur canonically on the next
// quiescent Settle() so same-timestamp concurrent timer wakeups across distinct links
// remain deterministic. Concurrent sends to the exact same (from, to) link at the same
// virtual timestamp produce scheduling-dependent LinkSeq ordering; use one event-loop
// goroutine per node.
func (n *Network[M]) Send(from, to NodeID, payload M) bool {
	return n.sendInternal(from, to, payload, false, 0)
}

func (n *Network[M]) recordUnsealedDropLocked(at time.Time, fromIdx, toIdx int, linkSeq uint64, kind TraceKind, detail string) {
	lk := linkKey{from: fromIdx, to: toIdx}
	ring := n.unsealedDrops[lk]
	if ring == nil {
		ring = &unsealedDropRing{}
		n.unsealedDrops[lk] = ring
	}
	ring.seq++
	ev := unsealedEvent{
		location: n.traceSites.Location(),
		at:       at,
		fromIdx:  fromIdx,
		toIdx:    toIdx,
		linkSeq:  linkSeq,
		dropOrd:  ring.seq,
		kind:     kind,
		detail:   detail,
	}
	if ring.ring.Push(ev, n.maxTraceEvents) {
		n.droppedTrace++
	}
}

func (n *Network[M]) sendInternal(from, to NodeID, payload M, checkGen bool, gen uint64) bool {
	fromIdx := n.mustNodeIdx("Send", from)
	toIdx := n.mustNodeIdx("Send", to)

	if checkGen {
		n.mu.Lock()
		stale := n.nodeGen[fromIdx] != gen
		n.mu.Unlock()
		if stale {
			return false
		}
	}

	cloned := n.clonePayload(payload)
	detail := valfmt.Format(cloned)

	n.mu.Lock()
	defer n.mu.Unlock()

	if checkGen && n.nodeGen[fromIdx] != gen {
		return false
	}
	now := time.Now()
	if n.crashed[fromIdx] || n.crashed[toIdx] {
		n.stats.DroppedCrashed++
		n.recordUnsealedDropLocked(now, fromIdx, toIdx, 0, EventDropCrashed, detail)
		return false
	}
	lk := linkKey{from: fromIdx, to: toIdx}
	if n.cut[lk] {
		n.stats.DroppedCut++
		n.recordUnsealedDropLocked(now, fromIdx, toIdx, 0, EventDropCut, detail)
		return false
	}

	n.linkSeq[lk]++
	seq := n.linkSeq[lk]
	// Per-link unsealed cap (maxPending per directional link) bounds memory against
	// runaway retry bursts WITHOUT introducing cross-link arrival-order nondeterminism:
	// sealLocked still canonically orders all links before enforcing global MaxPending.
	if n.unsealedPerLink[lk] >= n.maxPending {
		n.stats.DroppedFull++
		n.recordUnsealedDropLocked(now, fromIdx, toIdx, seq, EventDropFull, detail)
		return false
	}
	n.unsealedPerLink[lk]++
	readyAt := now.Add(n.delay[lk])
	n.unsealed = append(n.unsealed, unsealedEnv[M]{
		location: n.traceSites.Location(),
		fromIdx:  fromIdx,
		toIdx:    toIdx,
		linkSeq:  seq,
		payload:  cloned,
		detail:   detail,
		sentAt:   now,
		readyAt:  readyAt,
	})
	return true
}

func canonicalNodes(caller string, raw []NodeID) []NodeID {
	nodes := make([]NodeID, len(raw))
	copy(nodes, raw)
	for _, id := range nodes {
		if id == "" {
			panic(caller + " must not contain empty NodeID")
		}
	}
	slices.Sort(nodes)
	return slices.Compact(nodes)
}

func canonicalLinks(nodes []NodeID) [][2]NodeID {
	links := make([][2]NodeID, 0, len(nodes)*(max(len(nodes)-1, 0)))
	for i, a := range nodes {
		for j, b := range nodes {
			if i != j {
				links = append(links, [2]NodeID{a, b})
			}
		}
	}
	return links
}

func (n *Network[M]) withSettledLock(op string, fn func()) {
	n.enterDriver(op)
	defer n.exitDriver()

	synctest.Wait()
	n.mu.Lock()
	defer n.mu.Unlock()
	n.sealLocked()
	fn()
}

// Settle blocks until all other goroutines in the synctest bubble are durably blocked,
// then canonically seals all newly buffered sends and events.
func (n *Network[M]) Settle() {
	n.enterDriver("Settle")
	defer n.exitDriver()

	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	n.mu.Unlock()
}

// Advance advances the synctest bubble's virtual clock by d (via synctest.Sleep) and
// canonically seals any messages emitted by waking timers/tickers. If d <= 0, Advance
// settles without advancing time.
func (n *Network[M]) Advance(d time.Duration) {
	n.enterDriver("Advance")
	defer n.exitDriver()

	if d <= 0 {
		synctest.Wait()
		n.mu.Lock()
		n.sealLocked()
		n.mu.Unlock()
		return
	}
	synctest.Sleep(d)
	n.mu.Lock()
	n.sealLocked()
	n.stats.Advances++
	n.appendTraceLocked(TraceEvent{
		At:     time.Now().Sub(n.startAt),
		Kind:   EventAdvance,
		Detail: d.String(),
	})
	n.mu.Unlock()
}
