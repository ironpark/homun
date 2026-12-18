package sim

import (
	"cmp"
	"slices"
	"testing/synctest"
	"time"
)

// Cut asymmetrically cuts link from -> to. Messages sent while cut are dropped immediately;
// messages sent before Cut remain queued and become deliverable again after Heal.
func (n *Network[M]) Cut(from, to NodeID) {
	fromIdx := n.mustNodeIdx("Cut", from)
	toIdx := n.mustNodeIdx("Cut", to)
	if fromIdx == toIdx {
		return
	}
	n.withSettledLock("Cut", func() {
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
	})
}

// Heal restores a previously cut directional link from -> to. Link delays are preserved.
func (n *Network[M]) Heal(from, to NodeID) {
	fromIdx := n.mustNodeIdx("Heal", from)
	toIdx := n.mustNodeIdx("Heal", to)
	n.withSettledLock("Heal", func() {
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
	})
}

// Partition symmetrically cuts all links between groupA and groupB in both directions.
func (n *Network[M]) Partition(groupA, groupB []NodeID) {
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

	n.withSettledLock("Partition", func() {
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
	})
}

// isIsolated reports whether all links between id and every other node are currently cut.
func (n *Network[M]) isIsolated(id NodeID) bool {
	idx := n.mustNodeIdx("isIsolated", id)
	n.mu.Lock()
	defer n.mu.Unlock()
	for i := range n.nodes {
		if i == idx {
			continue
		}
		if !n.cut[linkKey{from: idx, to: i}] || !n.cut[linkKey{from: i, to: idx}] {
			return false
		}
	}
	return true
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
	n.withSettledLock("HealAll", func() {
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
	})
}

// SetDelay sets the deterministic propagation delay applied to future sends on from -> to.
// Negative durations panic.
func (n *Network[M]) SetDelay(from, to NodeID, d time.Duration) {
	if d < 0 {
		panic("sim.Network.SetDelay: delay must not be negative")
	}
	fromIdx := n.mustNodeIdx("SetDelay", from)
	toIdx := n.mustNodeIdx("SetDelay", to)
	n.withSettledLock("SetDelay", func() {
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
	})
}

// ClearDelays resets all per-link propagation delays back to 0.
func (n *Network[M]) ClearDelays() {
	n.withSettledLock("ClearDelays", func() {
		if len(n.delay) > 0 {
			clear(n.delay)
			n.appendTraceLocked(TraceEvent{
				At:     time.Now().Sub(n.startAt),
				Kind:   EventDelay,
				Detail: "clear",
			})
		}
	})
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
