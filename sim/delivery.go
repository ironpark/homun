package sim

import (
	"cmp"
	"slices"
	"testing/synctest"
	"time"
)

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
						Location: ev.location,
						At:       ev.at.Sub(n.startAt),
						Kind:     ev.kind,
						From:     n.nodes[ev.fromIdx],
						To:       n.nodes[ev.toIdx],
						LinkSeq:  ev.linkSeq,
						Detail:   ev.detail,
					},
				})
			}
			ring.ring.ForEach(appendEv)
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
						Location: u.location,
						At:       u.sentAt.Sub(n.startAt),
						Kind:     EventDropCrashed,
						From:     n.nodes[u.fromIdx],
						To:       n.nodes[u.toIdx],
						LinkSeq:  u.linkSeq,
						Detail:   u.detail,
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
						Location: u.location,
						At:       u.sentAt.Sub(n.startAt),
						Kind:     EventDropFull,
						ID:       id,
						From:     n.nodes[u.fromIdx],
						To:       n.nodes[u.toIdx],
						LinkSeq:  u.linkSeq,
						Detail:   u.detail,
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
					Location: u.location,
					At:       u.sentAt.Sub(n.startAt),
					Kind:     EventSend,
					ID:       id,
					From:     n.nodes[u.fromIdx],
					To:       n.nodes[u.toIdx],
					LinkSeq:  u.linkSeq,
					Detail:   u.detail,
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

func (n *Network[M]) snapshotPending(filter func(e sealedEnv[M], now time.Time) bool) []Envelope[M] {
	n.mu.Lock()
	var raw []sealedEnv[M]
	if filter == nil {
		raw = slices.Clone(n.pending)
	} else {
		now := time.Now()
		for _, e := range n.pending {
			if filter(e, now) {
				raw = append(raw, e)
			}
		}
	}
	n.mu.Unlock()

	out := make([]Envelope[M], len(raw))
	for i, e := range raw {
		out[i] = n.toEnvelope(e, true)
	}
	return out
}

// Pending returns a deterministic snapshot of all sealed in-flight envelopes ordered by
// (ReadyAt, SentAt, From, To, LinkSeq, Copy). Call Settle() first to seal newly sent messages.
func (n *Network[M]) Pending() []Envelope[M] {
	return n.snapshotPending(nil)
}

// Deliverable returns a deterministic snapshot of sealed envelopes currently eligible for
// delivery (ReadyAt <= time.Now(), recipient alive, and link not cut). Call Settle() first
// to seal newly sent messages.
func (n *Network[M]) Deliverable() []Envelope[M] {
	return n.snapshotPending(func(e sealedEnv[M], now time.Time) bool {
		return n.isDeliverableLocked(e, now)
	})
}

// PendingOnLink returns sealed in-flight envelopes on link (from, to) in canonical order.
// Call Settle() first to seal newly sent messages.
func (n *Network[M]) PendingOnLink(from, to NodeID) []Envelope[M] {
	fromIdx := n.mustNodeIdx("PendingOnLink", from)
	toIdx := n.mustNodeIdx("PendingOnLink", to)
	return n.snapshotPending(func(e sealedEnv[M], _ time.Time) bool {
		return e.fromIdx == fromIdx && e.toIdx == toIdx
	})
}

// DeliverableOnLink returns sealed envelopes currently eligible for delivery on link (from, to)
// in canonical order. Call Settle() first to seal newly sent messages.
func (n *Network[M]) DeliverableOnLink(from, to NodeID) []Envelope[M] {
	fromIdx := n.mustNodeIdx("DeliverableOnLink", from)
	toIdx := n.mustNodeIdx("DeliverableOnLink", to)
	return n.snapshotPending(func(e sealedEnv[M], now time.Time) bool {
		return e.fromIdx == fromIdx && e.toIdx == toIdx && n.isDeliverableLocked(e, now)
	})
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
	rootID := orig.id
	if orig.dupOf != 0 {
		rootID = orig.dupOf
	}
	if len(n.pending) >= n.maxPending {
		n.stats.DroppedFull++
		n.appendTraceLocked(TraceEvent{
			At:      now.Sub(n.startAt),
			Kind:    EventDropFull,
			DupOf:   rootID,
			From:    n.nodes[orig.fromIdx],
			To:      n.nodes[orig.toIdx],
			LinkSeq: orig.linkSeq,
			Detail:  orig.detail,
		})
		n.mu.Unlock()
		return Envelope[M]{}, false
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

const defaultPumpMaxSteps = 1000

// DeliverAll settles the network and delivers all currently deliverable envelopes
// (including cascades emitted by delivery handlers) up to maxSteps envelopes
// (defaults to 1000 when maxSteps <= 0). Returns the total number of delivered envelopes.
func (n *Network[M]) DeliverAll(maxSteps int) int {
	if maxSteps <= 0 {
		maxSteps = defaultPumpMaxSteps
	}
	delivered, _ := n.DeliverDue(maxSteps)
	return delivered
}

func (n *Network[M]) hasFuturePending(now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for _, e := range n.pending {
		if e.readyAt.After(now) {
			return true
		}
	}
	return false
}

func (n *Network[M]) findFirstDeliverable(allow func(Envelope[M]) bool) uint64 {
	n.mu.Lock()
	now := time.Now()
	var cands []sealedEnv[M]
	for _, e := range n.pending {
		if n.isDeliverableLocked(e, now) {
			cands = append(cands, e)
		}
	}
	n.mu.Unlock()

	for _, e := range cands {
		if allow(n.toEnvelope(e, true)) {
			return e.id
		}
	}
	return 0
}

// Pump repeatedly settles and delivers due envelopes, advancing virtual time by idleStep
// whenever no envelope is currently deliverable, until until() returns true, no further
// progress can be made, or maxSteps iterations have run (defaults to 1000 when maxSteps <= 0).
// Returns the total number of delivered envelopes.
func (n *Network[M]) Pump(maxSteps int, idleStep time.Duration, until func() bool) int {
	if maxSteps <= 0 {
		maxSteps = defaultPumpMaxSteps
	}
	n.Settle()
	delivered := 0
	for step := range maxSteps {
		if until != nil && until() {
			return delivered
		}
		if cnt, _ := n.DeliverDue(1); cnt > 0 {
			delivered += cnt
			continue
		}
		if idleStep <= 0 {
			break
		}
		if until == nil && !n.hasFuturePending(time.Now()) {
			break
		}
		if step+1 < maxSteps {
			n.Advance(idleStep)
		}
	}
	return delivered
}

// PumpFiltered behaves like Pump, except it only delivers currently deliverable envelopes
// for which allow returns true (or any deliverable envelope when allow == nil).
// Filtered-out envelopes remain pending on the network. Returns the total number of
// delivered envelopes.
func (n *Network[M]) PumpFiltered(maxSteps int, idleStep time.Duration, allow func(Envelope[M]) bool, until func() bool) int {
	if allow == nil {
		return n.Pump(maxSteps, idleStep, until)
	}
	if maxSteps <= 0 {
		maxSteps = defaultPumpMaxSteps
	}
	n.Settle()
	delivered := 0
	for step := range maxSteps {
		if until != nil && until() {
			return delivered
		}
		targetID := n.findFirstDeliverable(allow)
		if targetID != 0 {
			if _, ok := n.Deliver(targetID); ok {
				delivered++
			}
			continue
		}
		if idleStep <= 0 {
			break
		}
		if until == nil && !n.hasFuturePending(time.Now()) {
			break
		}
		if step+1 < maxSteps {
			n.Advance(idleStep)
		}
	}
	return delivered
}
