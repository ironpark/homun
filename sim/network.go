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
	"cmp"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing/synctest"
	"time"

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

// TraceKind classifies an entry in Network's chronological trace.
type TraceKind string

const (
	EventSend        TraceKind = "SEND"
	EventDeliver     TraceKind = "DELIVER"
	EventDrop        TraceKind = "DROP"
	EventDropCut     TraceKind = "DROP_CUT"
	EventDropCrashed TraceKind = "DROP_CRASH"
	EventDropFull    TraceKind = "DROP_FULL"
	EventDuplicate   TraceKind = "DUP"
	EventCut         TraceKind = "CUT"
	EventHeal        TraceKind = "HEAL"
	EventDelay       TraceKind = "DELAY"
	EventCrash       TraceKind = "CRASH"
	EventRestart     TraceKind = "RESTART"
	EventAdvance     TraceKind = "ADVANCE"
)

// TraceEvent records one chronologically ordered simulation event.
type TraceEvent struct {
	At      time.Duration
	Kind    TraceKind
	ID      uint64
	DupOf   uint64
	From    NodeID
	To      NodeID
	LinkSeq uint64
	Detail  string
}

type linkKey struct {
	from int
	to   int
}

type unsealedEnv[M any] struct {
	fromIdx int
	toIdx   int
	linkSeq uint64
	payload M
	detail  string
	sentAt  time.Time
	readyAt time.Time
}

type unsealedEvent struct {
	at      time.Time
	fromIdx int
	toIdx   int
	linkSeq uint64
	dropOrd uint64
	kind    TraceKind
	detail  string
}

type unsealedDropRing struct {
	buf  []unsealedEvent
	head int
	seq  uint64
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
	trace           []TraceEvent
	traceHead       int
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

	nodes := make([]NodeID, len(cfg.Nodes))
	copy(nodes, cfg.Nodes)
	for _, id := range nodes {
		if id == "" {
			panic("sim.New: Config.Nodes must not contain empty NodeID")
		}
	}
	slices.Sort(nodes)
	nodes = slices.Compact(nodes)

	verifyInBubble()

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
	links := make([][2]NodeID, 0, len(nodes)*(len(nodes)-1))
	for i, a := range nodes {
		for j, b := range nodes {
			if i != j {
				links = append(links, [2]NodeID{a, b})
			}
		}
	}

	return &Network[M]{
		nodes:           nodes,
		nodeIdx:         nodeIdx,
		links:           links,
		deliver:         cfg.Deliver,
		clone:           cfg.Clone,
		onCrash:         cfg.OnCrash,
		onRestart:       cfg.OnRestart,
		maxPending:      maxPending,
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

func verifyInBubble() {
	defer func() {
		if r := recover(); r != nil {
			msg := fmt.Sprint(r)
			if strings.Contains(msg, "bubble") {
				panic("sim.New: must be called inside homun.SyncTest or testing/synctest.Test")
			}
			panic(r)
		}
	}()
	synctest.Wait()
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
		at:      at,
		fromIdx: fromIdx,
		toIdx:   toIdx,
		linkSeq: linkSeq,
		dropOrd: ring.seq,
		kind:    kind,
		detail:  detail,
	}
	if len(ring.buf) < n.maxTraceEvents {
		ring.buf = append(ring.buf, ev)
		return
	}
	ring.buf[ring.head] = ev
	ring.head++
	if ring.head == n.maxTraceEvents {
		ring.head = 0
	}
	n.droppedTrace++
}

func (n *Network[M]) sendInternal(from, to NodeID, payload M, checkGen bool, gen uint64) bool {
	fromIdx := n.mustNodeIdx("Send", from)
	toIdx := n.mustNodeIdx("Send", to)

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
		fromIdx: fromIdx,
		toIdx:   toIdx,
		linkSeq: seq,
		payload: cloned,
		detail:  detail,
		sentAt:  now,
		readyAt: readyAt,
	})
	return true
}

func (n *Network[M]) appendTraceLocked(ev TraceEvent) {
	if len(n.trace) < n.maxTraceEvents {
		n.trace = append(n.trace, ev)
		return
	}
	n.trace[n.traceHead] = ev
	n.traceHead++
	if n.traceHead == n.maxTraceEvents {
		n.traceHead = 0
	}
	n.droppedTrace++
}

func (n *Network[M]) snapshotTraceLocked() []TraceEvent {
	if len(n.trace) == 0 {
		return nil
	}
	out := make([]TraceEvent, len(n.trace))
	if n.traceHead == 0 {
		copy(out, n.trace)
	} else {
		k := copy(out, n.trace[n.traceHead:])
		copy(out[k:], n.trace[:n.traceHead])
	}
	return out
}

func envRootID[M any](e sealedEnv[M]) uint64 {
	if e.dupOf != 0 {
		return e.dupOf
	}
	return e.id
}

func (n *Network[M]) pruneCopySeqLocked(rootID uint64) {
	if _, tracked := n.copySeq[rootID]; !tracked {
		return
	}
	for _, e := range n.pending {
		if envRootID(e) == rootID {
			return
		}
	}
	delete(n.copySeq, rootID)
}

func (n *Network[M]) pruneAllCopySeqLocked() {
	if len(n.copySeq) == 0 {
		return
	}
	if len(n.pending) == 0 {
		clear(n.copySeq)
		return
	}
	live := make(map[uint64]struct{}, len(n.copySeq))
	for _, e := range n.pending {
		r := envRootID(e)
		if _, tracked := n.copySeq[r]; tracked {
			live[r] = struct{}{}
		}
	}
	for r := range n.copySeq {
		if _, ok := live[r]; !ok {
			delete(n.copySeq, r)
		}
	}
}

func (n *Network[M]) sealLocked() {
	if len(n.unsealedDrops) == 0 && len(n.unsealed) == 0 {
		return
	}

	type pendingTrace struct {
		at      time.Time
		fromIdx int
		toIdx   int
		linkSeq uint64
		dropOrd uint64
		ev      TraceEvent
	}
	var merged []pendingTrace

	if len(n.unsealedDrops) > 0 {
		for _, ring := range n.unsealedDrops {
			appendEv := func(ev unsealedEvent) {
				merged = append(merged, pendingTrace{
					at:      ev.at,
					fromIdx: ev.fromIdx,
					toIdx:   ev.toIdx,
					linkSeq: ev.linkSeq,
					dropOrd: ev.dropOrd,
					ev: TraceEvent{
						At:      ev.at.Sub(n.startAt),
						Kind:    ev.kind,
						From:    n.nodes[ev.fromIdx],
						To:      n.nodes[ev.toIdx],
						LinkSeq: ev.linkSeq,
						Detail:  ev.detail,
					},
				})
			}
			for _, ev := range ring.buf[ring.head:] {
				appendEv(ev)
			}
			for _, ev := range ring.buf[:ring.head] {
				appendEv(ev)
			}
		}
		clear(n.unsealedDrops)
	}

	if len(n.unsealed) > 0 {
		// Canonical sort by (SentAt, fromIdx, toIdx, linkSeq) erases Go runtime timer tie-break order.
		slices.SortFunc(n.unsealed, func(a, b unsealedEnv[M]) int {
			if c := a.sentAt.Compare(b.sentAt); c != 0 {
				return c
			}
			if c := cmp.Compare(a.fromIdx, b.fromIdx); c != 0 {
				return c
			}
			if c := cmp.Compare(a.toIdx, b.toIdx); c != 0 {
				return c
			}
			return cmp.Compare(a.linkSeq, b.linkSeq)
		})

		for _, u := range n.unsealed {
			if n.crashed[u.fromIdx] || n.crashed[u.toIdx] {
				n.stats.DroppedCrashed++
				merged = append(merged, pendingTrace{
					at:      u.sentAt,
					fromIdx: u.fromIdx,
					toIdx:   u.toIdx,
					linkSeq: u.linkSeq,
					ev: TraceEvent{
						At:      u.sentAt.Sub(n.startAt),
						Kind:    EventDropCrashed,
						From:    n.nodes[u.fromIdx],
						To:      n.nodes[u.toIdx],
						LinkSeq: u.linkSeq,
						Detail:  u.detail,
					},
				})
				continue
			}
			n.nextID++
			id := n.nextID
			if len(n.pending) >= n.maxPending {
				n.stats.DroppedFull++
				merged = append(merged, pendingTrace{
					at:      u.sentAt,
					fromIdx: u.fromIdx,
					toIdx:   u.toIdx,
					linkSeq: u.linkSeq,
					ev: TraceEvent{
						At:      u.sentAt.Sub(n.startAt),
						Kind:    EventDropFull,
						ID:      id,
						From:    n.nodes[u.fromIdx],
						To:      n.nodes[u.toIdx],
						LinkSeq: u.linkSeq,
						Detail:  u.detail,
					},
				})
				continue
			}
			n.stats.Sent++
			n.pending = append(n.pending, sealedEnv[M]{
				id:      id,
				fromIdx: u.fromIdx,
				toIdx:   u.toIdx,
				linkSeq: u.linkSeq,
				copyNum: 0,
				payload: u.payload,
				detail:  u.detail,
				sentAt:  u.sentAt,
				readyAt: u.readyAt,
			})
			merged = append(merged, pendingTrace{
				at:      u.sentAt,
				fromIdx: u.fromIdx,
				toIdx:   u.toIdx,
				linkSeq: u.linkSeq,
				ev: TraceEvent{
					At:      u.sentAt.Sub(n.startAt),
					Kind:    EventSend,
					ID:      id,
					From:    n.nodes[u.fromIdx],
					To:      n.nodes[u.toIdx],
					LinkSeq: u.linkSeq,
					Detail:  u.detail,
				},
			})
		}
		clear(n.unsealed)
		n.unsealed = n.unsealed[:0]
		clear(n.unsealedPerLink)
		n.sortPendingLocked()
	}

	// Merge SEND and DROP_* trace events chronologically before applying the ring cap.
	slices.SortFunc(merged, func(a, b pendingTrace) int {
		if c := a.at.Compare(b.at); c != 0 {
			return c
		}
		if c := cmp.Compare(a.fromIdx, b.fromIdx); c != 0 {
			return c
		}
		if c := cmp.Compare(a.toIdx, b.toIdx); c != 0 {
			return c
		}
		if c := cmp.Compare(a.linkSeq, b.linkSeq); c != 0 {
			return c
		}
		if c := cmp.Compare(a.dropOrd, b.dropOrd); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ev.Kind, b.ev.Kind); c != 0 {
			return c
		}
		if c := cmp.Compare(a.ev.ID, b.ev.ID); c != 0 {
			return c
		}
		return cmp.Compare(a.ev.Detail, b.ev.Detail)
	})
	for _, m := range merged {
		n.appendTraceLocked(m.ev)
	}
}

func (n *Network[M]) sortPendingLocked() {
	slices.SortFunc(n.pending, func(a, b sealedEnv[M]) int {
		if c := a.readyAt.Compare(b.readyAt); c != 0 {
			return c
		}
		if c := a.sentAt.Compare(b.sentAt); c != 0 {
			return c
		}
		if c := cmp.Compare(a.fromIdx, b.fromIdx); c != 0 {
			return c
		}
		if c := cmp.Compare(a.toIdx, b.toIdx); c != 0 {
			return c
		}
		if c := cmp.Compare(a.linkSeq, b.linkSeq); c != 0 {
			return c
		}
		return cmp.Compare(a.copyNum, b.copyNum)
	})
}

func (n *Network[M]) isDeliverableLocked(e sealedEnv[M], now time.Time) bool {
	if e.readyAt.After(now) {
		return false
	}
	if n.crashed[e.toIdx] {
		return false
	}
	if n.cut[linkKey{from: e.fromIdx, to: e.toIdx}] {
		return false
	}
	return true
}

func (n *Network[M]) toEnvelope(e sealedEnv[M], clonePayload bool) Envelope[M] {
	p := e.payload
	if clonePayload {
		p = n.clonePayload(p)
	}
	return Envelope[M]{
		ID:      e.id,
		From:    n.nodes[e.fromIdx],
		To:      n.nodes[e.toIdx],
		LinkSeq: e.linkSeq,
		Copy:    e.copyNum,
		DupOf:   e.dupOf,
		Payload: p,
		SentAt:  e.sentAt,
		ReadyAt: e.readyAt,
	}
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

// Pending returns a deterministic snapshot of all sealed in-flight envelopes ordered by
// (ReadyAt, SentAt, From, To, LinkSeq, Copy). Call Settle() first to seal newly sent messages.
func (n *Network[M]) Pending() []Envelope[M] {
	n.mu.Lock()
	raw := slices.Clone(n.pending)
	n.mu.Unlock()

	out := make([]Envelope[M], len(raw))
	for i, e := range raw {
		out[i] = n.toEnvelope(e, true)
	}
	return out
}

// Deliverable returns a deterministic snapshot of sealed envelopes currently eligible for
// delivery (ReadyAt <= time.Now(), recipient alive, and link not cut). Call Settle() first
// to seal newly sent messages.
func (n *Network[M]) Deliverable() []Envelope[M] {
	n.mu.Lock()
	now := time.Now()
	var raw []sealedEnv[M]
	for _, e := range n.pending {
		if n.isDeliverableLocked(e, now) {
			raw = append(raw, e)
		}
	}
	n.mu.Unlock()

	out := make([]Envelope[M], len(raw))
	for i, e := range raw {
		out[i] = n.toEnvelope(e, true)
	}
	return out
}

// PendingOnLink returns sealed in-flight envelopes on link (from, to) in canonical order.
// Call Settle() first to seal newly sent messages.
func (n *Network[M]) PendingOnLink(from, to NodeID) []Envelope[M] {
	fromIdx := n.mustNodeIdx("PendingOnLink", from)
	toIdx := n.mustNodeIdx("PendingOnLink", to)

	n.mu.Lock()
	var raw []sealedEnv[M]
	for _, e := range n.pending {
		if e.fromIdx == fromIdx && e.toIdx == toIdx {
			raw = append(raw, e)
		}
	}
	n.mu.Unlock()

	out := make([]Envelope[M], len(raw))
	for i, e := range raw {
		out[i] = n.toEnvelope(e, true)
	}
	return out
}

// DeliverableOnLink returns sealed envelopes currently eligible for delivery on link (from, to)
// in canonical order. Call Settle() first to seal newly sent messages.
func (n *Network[M]) DeliverableOnLink(from, to NodeID) []Envelope[M] {
	fromIdx := n.mustNodeIdx("DeliverableOnLink", from)
	toIdx := n.mustNodeIdx("DeliverableOnLink", to)

	n.mu.Lock()
	now := time.Now()
	var raw []sealedEnv[M]
	for _, e := range n.pending {
		if e.fromIdx == fromIdx && e.toIdx == toIdx && n.isDeliverableLocked(e, now) {
			raw = append(raw, e)
		}
	}
	n.mu.Unlock()

	out := make([]Envelope[M], len(raw))
	for i, e := range raw {
		out[i] = n.toEnvelope(e, true)
	}
	return out
}

// Deliver delivers the sealed envelope with the given ID if it is currently deliverable,
// invokes Config.Deliver outside Network's lock, and settles the bubble afterwards.
func (n *Network[M]) Deliver(id uint64) (Envelope[M], bool) {
	n.enterDriver("Deliver")
	defer n.exitDriver()

	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	now := time.Now()
	pos := -1
	for i, e := range n.pending {
		if e.id == id {
			if n.isDeliverableLocked(e, now) {
				pos = i
			}
			break
		}
	}
	if pos < 0 {
		n.mu.Unlock()
		return Envelope[M]{}, false
	}
	e := n.pending[pos]
	n.pending = slices.Delete(n.pending, pos, pos+1)
	n.pruneCopySeqLocked(envRootID(e))
	n.stats.Delivered++
	n.appendTraceLocked(TraceEvent{
		At:      now.Sub(n.startAt),
		Kind:    EventDeliver,
		ID:      e.id,
		DupOf:   e.dupOf,
		From:    n.nodes[e.fromIdx],
		To:      n.nodes[e.toIdx],
		LinkSeq: e.linkSeq,
		Detail:  e.detail,
	})
	n.mu.Unlock()

	handlerEnv := n.toEnvelope(e, true)
	retEnv := n.toEnvelope(e, true)
	n.deliver(handlerEnv)

	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	n.mu.Unlock()
	return retEnv, true
}

// DeliverDue delivers up to limit currently deliverable envelopes in canonical order,
// settling the bubble after EVERY individual delivery so handlers observe deterministic
// interleavings. limit must be > 0 (panics otherwise).
//
// Returns the number of envelopes delivered and whether more deliverable envelopes remain.
func (n *Network[M]) DeliverDue(limit int) (delivered int, more bool) {
	if limit <= 0 {
		panic("sim.Network.DeliverDue: limit must be positive")
	}
	n.enterDriver("DeliverDue")
	defer n.exitDriver()

	for delivered < limit {
		synctest.Wait()
		n.mu.Lock()
		n.sealLocked()
		now := time.Now()
		pos := -1
		for i, e := range n.pending {
			if n.isDeliverableLocked(e, now) {
				pos = i
				break
			}
		}
		if pos < 0 {
			n.mu.Unlock()
			return delivered, false
		}
		e := n.pending[pos]
		n.pending = slices.Delete(n.pending, pos, pos+1)
		n.pruneCopySeqLocked(envRootID(e))
		n.stats.Delivered++
		n.appendTraceLocked(TraceEvent{
			At:      now.Sub(n.startAt),
			Kind:    EventDeliver,
			ID:      e.id,
			DupOf:   e.dupOf,
			From:    n.nodes[e.fromIdx],
			To:      n.nodes[e.toIdx],
			LinkSeq: e.linkSeq,
			Detail:  e.detail,
		})
		n.mu.Unlock()

		n.deliver(n.toEnvelope(e, true))
		delivered++
	}

	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	now := time.Now()
	for _, e := range n.pending {
		if n.isDeliverableLocked(e, now) {
			more = true
			break
		}
	}
	n.mu.Unlock()
	return delivered, more
}

// Drop removes the sealed pending envelope with the given ID without delivering it.
func (n *Network[M]) Drop(id uint64) (Envelope[M], bool) {
	n.enterDriver("Drop")
	defer n.exitDriver()

	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	pos := -1
	for i, e := range n.pending {
		if e.id == id {
			pos = i
			break
		}
	}
	if pos < 0 {
		n.mu.Unlock()
		return Envelope[M]{}, false
	}
	e := n.pending[pos]
	n.pending = slices.Delete(n.pending, pos, pos+1)
	n.pruneCopySeqLocked(envRootID(e))
	n.stats.Dropped++
	n.appendTraceLocked(TraceEvent{
		At:      time.Now().Sub(n.startAt),
		Kind:    EventDrop,
		ID:      e.id,
		DupOf:   e.dupOf,
		From:    n.nodes[e.fromIdx],
		To:      n.nodes[e.toIdx],
		LinkSeq: e.linkSeq,
		Detail:  e.detail,
	})
	n.mu.Unlock()
	return n.toEnvelope(e, true), true
}

// Duplicate clones the sealed pending envelope with the given ID, preserving its original
// (SentAt, ReadyAt, From, To, LinkSeq) while assigning a fresh monotonic ID and incremented
// Copy counter so it sorts directly after the original.
func (n *Network[M]) Duplicate(id uint64) (Envelope[M], bool) {
	n.enterDriver("Duplicate")
	defer n.exitDriver()

	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	pos := -1
	for i, e := range n.pending {
		if e.id == id {
			pos = i
			break
		}
	}
	if pos < 0 {
		n.mu.Unlock()
		return Envelope[M]{}, false
	}
	orig := n.pending[pos]
	n.mu.Unlock()

	clonedPayload := n.clonePayload(orig.payload)

	n.mu.Lock()
	now := time.Now()
	if len(n.pending) >= n.maxPending {
		n.stats.DroppedFull++
		n.appendTraceLocked(TraceEvent{
			At:      now.Sub(n.startAt),
			Kind:    EventDropFull,
			DupOf:   orig.id,
			From:    n.nodes[orig.fromIdx],
			To:      n.nodes[orig.toIdx],
			LinkSeq: orig.linkSeq,
			Detail:  orig.detail,
		})
		n.mu.Unlock()
		return Envelope[M]{}, false
	}
	rootID := orig.id
	if orig.dupOf != 0 {
		rootID = orig.dupOf
	}
	n.copySeq[rootID]++
	copyNum := n.copySeq[rootID]
	n.nextID++
	dupID := n.nextID
	dup := sealedEnv[M]{
		id:      dupID,
		fromIdx: orig.fromIdx,
		toIdx:   orig.toIdx,
		linkSeq: orig.linkSeq,
		copyNum: copyNum,
		dupOf:   rootID,
		payload: clonedPayload,
		detail:  orig.detail,
		sentAt:  orig.sentAt,
		readyAt: orig.readyAt,
	}
	n.pending = append(n.pending, dup)
	n.sortPendingLocked()
	n.stats.Duplicated++
	n.appendTraceLocked(TraceEvent{
		At:      now.Sub(n.startAt),
		Kind:    EventDuplicate,
		ID:      dup.id,
		DupOf:   dup.dupOf,
		From:    n.nodes[dup.fromIdx],
		To:      n.nodes[dup.toIdx],
		LinkSeq: dup.linkSeq,
		Detail:  dup.detail,
	})
	n.mu.Unlock()
	return n.toEnvelope(dup, true), true
}

// Cut asymmetrically cuts link from -> to. Messages sent while cut are dropped immediately;
// messages sent before Cut remain queued and become deliverable again after Heal.
func (n *Network[M]) Cut(from, to NodeID) {
	n.enterDriver("Cut")
	defer n.exitDriver()

	fromIdx := n.mustNodeIdx("Cut", from)
	toIdx := n.mustNodeIdx("Cut", to)
	if fromIdx == toIdx {
		return
	}
	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	lk := linkKey{from: fromIdx, to: toIdx}
	if !n.cut[lk] {
		n.cut[lk] = true
		n.stats.Cuts++
		n.appendTraceLocked(TraceEvent{
			At:   time.Now().Sub(n.startAt),
			Kind: EventCut,
			From: from,
			To:   to,
		})
	}
	n.mu.Unlock()
}

// Heal restores a previously cut directional link from -> to. Link delays are preserved.
func (n *Network[M]) Heal(from, to NodeID) {
	n.enterDriver("Heal")
	defer n.exitDriver()

	fromIdx := n.mustNodeIdx("Heal", from)
	toIdx := n.mustNodeIdx("Heal", to)
	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	lk := linkKey{from: fromIdx, to: toIdx}
	if n.cut[lk] {
		delete(n.cut, lk)
		n.stats.Heals++
		n.appendTraceLocked(TraceEvent{
			At:   time.Now().Sub(n.startAt),
			Kind: EventHeal,
			From: from,
			To:   to,
		})
	}
	n.mu.Unlock()
}

// Partition symmetrically cuts all links between groupA and groupB in both directions.
func (n *Network[M]) Partition(groupA, groupB []NodeID) {
	n.enterDriver("Partition")
	defer n.exitDriver()

	aIdx := make([]int, len(groupA))
	for i, id := range groupA {
		aIdx[i] = n.mustNodeIdx("Partition", id)
	}
	bIdx := make([]int, len(groupB))
	for i, id := range groupB {
		bIdx[i] = n.mustNodeIdx("Partition", id)
	}
	slices.Sort(aIdx)
	aIdx = slices.Compact(aIdx)
	slices.Sort(bIdx)
	bIdx = slices.Compact(bIdx)

	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	now := time.Now().Sub(n.startAt)
	for _, a := range aIdx {
		for _, b := range bIdx {
			if a == b {
				continue
			}
			for _, lk := range []linkKey{{a, b}, {b, a}} {
				if !n.cut[lk] {
					n.cut[lk] = true
					n.stats.Cuts++
					n.appendTraceLocked(TraceEvent{
						At:   now,
						Kind: EventCut,
						From: n.nodes[lk.from],
						To:   n.nodes[lk.to],
					})
				}
			}
		}
	}
	n.mu.Unlock()
}

// Isolate symmetrically cuts all links between id and every other node.
func (n *Network[M]) Isolate(id NodeID) {
	idx := n.mustNodeIdx("Isolate", id)
	others := make([]NodeID, 0, len(n.nodes)-1)
	for i, other := range n.nodes {
		if i != idx {
			others = append(others, other)
		}
	}
	n.Partition([]NodeID{id}, others)
}

// HealAll clears every active link cut. Link delays configured via SetDelay are preserved;
// call ClearDelays to reset delays.
func (n *Network[M]) HealAll() {
	n.enterDriver("HealAll")
	defer n.exitDriver()

	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	if len(n.cut) > 0 {
		keys := make([]linkKey, 0, len(n.cut))
		for k := range n.cut {
			keys = append(keys, k)
		}
		slices.SortFunc(keys, func(a, b linkKey) int {
			if c := cmp.Compare(a.from, b.from); c != 0 {
				return c
			}
			return cmp.Compare(a.to, b.to)
		})
		clear(n.cut)
		now := time.Now().Sub(n.startAt)
		for _, lk := range keys {
			n.stats.Heals++
			n.appendTraceLocked(TraceEvent{
				At:   now,
				Kind: EventHeal,
				From: n.nodes[lk.from],
				To:   n.nodes[lk.to],
			})
		}
	}
	n.mu.Unlock()
}

// SetDelay sets the deterministic propagation delay applied to future sends on from -> to.
// Negative durations panic.
func (n *Network[M]) SetDelay(from, to NodeID, d time.Duration) {
	if d < 0 {
		panic("sim.Network.SetDelay: delay must not be negative")
	}
	n.enterDriver("SetDelay")
	defer n.exitDriver()

	fromIdx := n.mustNodeIdx("SetDelay", from)
	toIdx := n.mustNodeIdx("SetDelay", to)
	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	lk := linkKey{from: fromIdx, to: toIdx}
	if n.delay[lk] != d {
		if d == 0 {
			delete(n.delay, lk)
		} else {
			n.delay[lk] = d
		}
		n.appendTraceLocked(TraceEvent{
			At:     time.Now().Sub(n.startAt),
			Kind:   EventDelay,
			From:   from,
			To:     to,
			Detail: d.String(),
		})
	}
	n.mu.Unlock()
}

// ClearDelays resets all per-link propagation delays back to 0.
func (n *Network[M]) ClearDelays() {
	n.enterDriver("ClearDelays")
	defer n.exitDriver()

	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	if len(n.delay) > 0 {
		clear(n.delay)
		n.appendTraceLocked(TraceEvent{
			At:     time.Now().Sub(n.startAt),
			Kind:   EventDelay,
			Detail: "clear",
		})
	}
	n.mu.Unlock()
}

// Crash marks id crashed, invalidates existing Endpoint(id) handles, drops all pending
// envelopes destined to id (while leaving already-sent envelopes from id in flight), invokes
// Config.OnCrash(id) outside Network's lock, and settles the bubble. No-op if already crashed.
func (n *Network[M]) Crash(id NodeID) {
	n.enterDriver("Crash")
	defer n.exitDriver()

	idx := n.mustNodeIdx("Crash", id)
	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	if n.crashed[idx] {
		n.mu.Unlock()
		return
	}
	n.crashed[idx] = true
	n.nodeGen[idx]++
	now := time.Now().Sub(n.startAt)

	kept := n.pending[:0]
	for _, e := range n.pending {
		if e.toIdx == idx {
			n.stats.DroppedCrashed++
			n.appendTraceLocked(TraceEvent{
				At:      now,
				Kind:    EventDropCrashed,
				ID:      e.id,
				DupOf:   e.dupOf,
				From:    n.nodes[e.fromIdx],
				To:      n.nodes[e.toIdx],
				LinkSeq: e.linkSeq,
				Detail:  e.detail,
			})
			continue
		}
		kept = append(kept, e)
	}
	clear(n.pending[len(kept):])
	n.pending = kept
	n.pruneAllCopySeqLocked()
	n.stats.Crashes++
	n.appendTraceLocked(TraceEvent{
		At:   now,
		Kind: EventCrash,
		From: id,
	})
	n.mu.Unlock()

	if n.onCrash != nil {
		n.onCrash(id)
	}
	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	n.mu.Unlock()
}

// Restart marks a crashed node alive, invokes Config.OnRestart(id) outside Network's lock,
// and settles the bubble. No-op if the node is not crashed.
func (n *Network[M]) Restart(id NodeID) {
	n.enterDriver("Restart")
	defer n.exitDriver()

	idx := n.mustNodeIdx("Restart", id)
	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	if !n.crashed[idx] {
		n.mu.Unlock()
		return
	}
	n.crashed[idx] = false
	n.stats.Restarts++
	n.appendTraceLocked(TraceEvent{
		At:   time.Now().Sub(n.startAt),
		Kind: EventRestart,
		From: id,
	})
	n.mu.Unlock()

	if n.onRestart != nil {
		n.onRestart(id)
	}
	synctest.Wait()
	n.mu.Lock()
	n.sealLocked()
	n.mu.Unlock()
}

// Nodes returns a defensive copy of the sorted node list.
func (n *Network[M]) Nodes() []NodeID {
	return slices.Clone(n.nodes)
}

// Links returns a defensive copy of all canonical directional links (from, to) with from != to.
func (n *Network[M]) Links() [][2]NodeID {
	return slices.Clone(n.links)
}

// IsCrashed reports whether id is currently crashed.
func (n *Network[M]) IsCrashed(id NodeID) bool {
	idx := n.mustNodeIdx("IsCrashed", id)
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.crashed[idx]
}

// CrashedCount returns the number of currently crashed nodes.
func (n *Network[M]) CrashedCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	count := 0
	for _, c := range n.crashed {
		if c {
			count++
		}
	}
	return count
}

// IsCut reports whether directional link from -> to is currently cut.
func (n *Network[M]) IsCut(from, to NodeID) bool {
	fromIdx := n.mustNodeIdx("IsCut", from)
	toIdx := n.mustNodeIdx("IsCut", to)
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.cut[linkKey{from: fromIdx, to: toIdx}]
}

// Delay returns the configured propagation delay on directional link from -> to.
func (n *Network[M]) Delay(from, to NodeID) time.Duration {
	fromIdx := n.mustNodeIdx("Delay", from)
	toIdx := n.mustNodeIdx("Delay", to)
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.delay[linkKey{from: fromIdx, to: toIdx}]
}

// Stats returns a snapshot of sealed network activity counters. Call Settle() first to
// include newly emitted messages.
func (n *Network[M]) Stats() Stats {
	n.mu.Lock()
	s := n.stats
	n.mu.Unlock()
	return s
}

func (n *Network[M]) recordNoOp() {
	n.mu.Lock()
	n.stats.NoOps++
	n.mu.Unlock()
}

func (n *Network[M]) hasAnyCut() bool {
	n.mu.Lock()
	has := len(n.cut) > 0
	n.mu.Unlock()
	return has
}

// Trace returns a defensive copy of the retained sealed chronological trace events.
// Call Settle() first to flush newly emitted messages.
func (n *Network[M]) Trace() []TraceEvent {
	n.mu.Lock()
	out := n.snapshotTraceLocked()
	n.mu.Unlock()
	return out
}

func sanitizeTraceToken(s string) string {
	needsEscape := false
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			needsEscape = true
			break
		}
	}
	if !needsEscape {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\r':
			if i+1 < len(s) && s[i+1] == '\n' {
				i++
				b.WriteString(`\n`)
			} else {
				b.WriteString(`\r`)
			}
		case c == '\n':
			b.WriteString(`\n`)
		case c == '\t':
			b.WriteString(`\t`)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, `\x%02x`, c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// TraceSnapshot is a serializable snapshot of a sealed Network trace (homun.trace.v1)
// consumable by external visualizers such as `homun ui`.
type TraceSnapshot struct {
	SchemaVersion int          `json:"schema_version"`
	Kind          string       `json:"kind"`
	Title         string       `json:"title,omitempty"`
	Failure       string       `json:"failure,omitempty"`
	ReplayToken   string       `json:"replay_token,omitempty"`
	Nodes         []NodeID     `json:"nodes"`
	Stats         Stats        `json:"stats"`
	Events        []TraceEvent `json:"events"`
	OmittedEvents int          `json:"omitted_events,omitempty"`
}

// TraceSnapshot returns a defensive, serializable snapshot of the sealed trace and stats.
// Call Settle() first to flush newly emitted messages.
func (n *Network[M]) TraceSnapshot() TraceSnapshot {
	n.mu.Lock()
	events := n.snapshotTraceLocked()
	dropped := n.droppedTrace
	stats := n.stats
	n.mu.Unlock()
	return TraceSnapshot{
		SchemaVersion: 1,
		Kind:          "dst",
		Nodes:         slices.Clone(n.nodes),
		Stats:         stats,
		Events:        events,
		OmittedEvents: dropped,
	}
}

// MarshalTraceJSON encodes TraceSnapshot as indented UTF-8 JSON (homun.trace.v1).
func (n *Network[M]) MarshalTraceJSON() ([]byte, error) {
	return json.MarshalIndent(n.TraceSnapshot(), "", "  ")
}

// FormatTrace renders a concise, deterministic, address-free chronological trace suitable
// for counterexample failure reports. Call Settle() first to flush newly emitted messages.
func (n *Network[M]) FormatTrace() string {
	n.mu.Lock()
	events := n.snapshotTraceLocked()
	dropped := n.droppedTrace
	n.mu.Unlock()

	var b strings.Builder
	if dropped > 0 {
		fmt.Fprintf(&b, "... (%d trace events omitted)\n", dropped)
	}
	if len(events) == 0 {
		b.WriteString("(empty network trace)")
		return b.String()
	}
	for i, ev := range events {
		if i > 0 {
			b.WriteByte('\n')
		}
		fmt.Fprintf(&b, "+%-8s %-10s", ev.At.String(), string(ev.Kind))
		if ev.ID > 0 {
			fmt.Fprintf(&b, " #%d", ev.ID)
		}
		if ev.DupOf > 0 {
			fmt.Fprintf(&b, "(dup #%d)", ev.DupOf)
		}
		from := sanitizeTraceToken(string(ev.From))
		to := sanitizeTraceToken(string(ev.To))
		if from != "" && to != "" {
			if ev.LinkSeq > 0 {
				fmt.Fprintf(&b, " %s->%s#%d", from, to, ev.LinkSeq)
			} else {
				fmt.Fprintf(&b, " %s->%s", from, to)
			}
		} else if from != "" {
			fmt.Fprintf(&b, " %s", from)
		}
		if ev.Detail != "" {
			fmt.Fprintf(&b, " %s", sanitizeTraceToken(ev.Detail))
		}
	}
	return b.String()
}
