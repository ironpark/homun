package e2e_test

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
)

// ============================================================================
// End-to-End Example 3: Deterministic Simulation Testing (DST) of a 3-Node
// Mini-Raft Leader-Lease Replicated KV Cluster on Go 1.27 testing/synctest + homun/sim
//
// Demonstrates:
//   - homun.SyncTest(t, stateful.Property(cfg)) + sim.Network[dstMsg] + sim.Actions
//   - sim.Config.Clone deep-copying replicated log slices (Entries []dstLogEntry)
//   - Real time.NewTicker heartbeats (100ms) and staggered election timeouts (600/850/1100ms)
//     running at microseconds-per-run on Go 1.27 virtual time
//   - Textbook Raft Figure 2 log replication (PrevLogIndex/PrevLogTerm, nextIndex/matchIndex,
//     §5.4.1 (LastLogTerm, LastLogIndex) election check, §5.4.2 current-term commit rule +
//     leader no-op barrier, §6.4 follower durable lease promises, §8 linearizable lease reads)
//   - Catching a realistic distributed systems bug: extending a leader read lease from
//     heartbeat ACK receipt time (time.Now()) instead of heartbeat SEND time (req.SentAt),
//     allowing a delayed ACK after an asymmetric partition/delay to grant a stale leader
//     an overlapping read lease and serve stale linearizability-violating reads!
// ============================================================================

const (
	dstHeartbeatInterval = 100 * time.Millisecond
	dstLeaseDuration     = 500 * time.Millisecond // strictly < min election timeout (600ms)
)

type dstLogEntry struct {
	Term int
	Val  int  // Client write value (> 0); 0 when NoOp is true.
	NoOp bool // Current-term leader barrier entry (Raft §5.4.2 / §8).
}

type dstMsgKind string

const (
	msgVoteReq       dstMsgKind = "VoteReq"
	msgVoteResp      dstMsgKind = "VoteResp"
	msgAppendEntries dstMsgKind = "AppendEntries"
	msgAppendResp    dstMsgKind = "AppendResp"
)

type dstMsg struct {
	Kind         dstMsgKind
	Term         int
	Round        int           // > 0 on heartbeat rounds that may extend a leader lease.
	ReqSentAt    time.Time     // Leader virtual send timestamp for send-time lease calculation.
	LastLogIndex int           // VoteReq
	LastLogTerm  int           // VoteReq
	Granted      bool          // VoteResp
	PrevLogIndex int           // AppendEntries / echoed in AppendResp
	PrevLogTerm  int           // AppendEntries
	Entries      []dstLogEntry // AppendEntries (deep-cloned via sim.Config.Clone)
	LeaderCommit int           // AppendEntries
	Success      bool          // AppendResp
	MatchIndex   int           // AppendResp
}

type nodeRole uint8

const (
	roleFollower nodeRole = iota
	roleCandidate
	roleLeader
)

type dstNode struct {
	id              sim.NodeID
	idx             int
	peers           []sim.NodeID
	electionTimeout time.Duration
	bugAckTimeLease bool
	cluster         *dstCluster

	mu sync.Mutex // Short lock only; never held across channel waits or sleeps!
	// Durable state (persisted across Crash/Restart):
	term              int
	votedFor          sim.NodeID
	log               []dstLogEntry // 1-based; log[0] is dummy {Term: 0}.
	commitIndex       int
	leasePromiseUntil time.Time  // Raft §6.4: refuse votes/heartbeats to another leader until this instant.
	leasePromisedTo   sim.NodeID // Leader to whom leasePromiseUntil was granted.

	// Volatile state (reset on Crash/Restart):
	role           nodeRole
	lastHeard      time.Time
	leaseUntil     time.Time
	termStartIndex int // Index of current leader's term barrier no-op (0 for initial empty boot).
	votesGot       map[sim.NodeID]bool
	hbRound        int
	hbAcks         map[int]map[sim.NodeID]bool
	nextIndex      map[sim.NodeID]int
	matchIndex     map[sim.NodeID]int

	// Incarnation lifecycle:
	ep    *sim.Endpoint[dstMsg]
	inbox chan sim.Envelope[dstMsg]
	stop  chan struct{}
	done  chan struct{}
}

type dstCluster struct {
	net             *sim.Network[dstMsg]
	nodes           map[sim.NodeID]*dstNode
	nodeIDs         []sim.NodeID
	bugAckTimeLease bool

	histMu            sync.Mutex
	maxCommitted      int                 // Highest log index committed by a quorum.
	clientCommits     int                 // Count of non-NoOp client entries committed.
	committedLog      map[int]dstLogEntry // State Machine Safety ground truth per log index.
	commitConflictErr string
	logSafetyErr      string
	staleReadErr      string
	dualLeaseErr      string
}

func newDSTCluster(bugAckTimeLease bool) *dstCluster {
	ids := []sim.NodeID{"n0", "n1", "n2"}
	c := &dstCluster{
		nodes:           make(map[sim.NodeID]*dstNode, len(ids)),
		nodeIDs:         ids,
		bugAckTimeLease: bugAckTimeLease,
		committedLog:    make(map[int]dstLogEntry),
	}
	c.net = sim.New(sim.Config[dstMsg]{
		Nodes: ids,
		Clone: func(m dstMsg) dstMsg {
			if len(m.Entries) > 0 {
				m.Entries = slices.Clone(m.Entries)
			}
			return m
		},
		Deliver: func(env sim.Envelope[dstMsg]) {
			n := c.nodes[env.To]
			n.mu.Lock()
			inbox := n.inbox
			n.mu.Unlock()
			if inbox != nil {
				// Buffered inbox avoids blocking the driver; Settle() waits for node processing.
				inbox <- env
			}
		},
		OnCrash: func(id sim.NodeID) {
			c.nodes[id].crash()
		},
		OnRestart: func(id sim.NodeID) {
			c.nodes[id].start()
		},
	})

	electionTimeouts := []time.Duration{
		850 * time.Millisecond,
		600 * time.Millisecond,
		1100 * time.Millisecond,
	}
	for i, id := range ids {
		peers := make([]sim.NodeID, 0, len(ids)-1)
		for _, other := range ids {
			if other != id {
				peers = append(peers, other)
			}
		}
		c.nodes[id] = &dstNode{
			id:              id,
			idx:             i,
			peers:           peers,
			electionTimeout: electionTimeouts[i],
			bugAckTimeLease: bugAckTimeLease,
			cluster:         c,
			term:            1,
			log:             []dstLogEntry{{Term: 0}},
		}
	}

	// Boot all nodes; elect n0 as initial term-1 leader so cluster starts ready for client writes.
	now := time.Now().UTC()
	for _, id := range ids {
		n := c.nodes[id]
		n.mu.Lock()
		n.lastHeard = now
		if id == "n0" {
			n.role = roleLeader
			n.votedFor = "n0"
			n.termStartIndex = 0
			n.hbAcks = make(map[int]map[sim.NodeID]bool)
			n.nextIndex = make(map[sim.NodeID]int, len(n.peers))
			n.matchIndex = make(map[sim.NodeID]int, len(n.peers))
			for _, peer := range n.peers {
				n.nextIndex[peer] = 1
			}
		}
		n.mu.Unlock()
		n.start()
	}
	c.nodes["n0"].onHeartbeatTick()
	c.net.Settle()
	return c
}

func (n *dstNode) lastLogIndexLocked() int {
	return len(n.log) - 1
}

func (n *dstNode) lastLogTermLocked() int {
	return n.log[len(n.log)-1].Term
}

func (n *dstNode) latestCommittedClientValLocked() int {
	for i := n.commitIndex; i >= 1; i-- {
		if !n.log[i].NoOp {
			return n.log[i].Val
		}
	}
	return 0
}

func (n *dstNode) start() {
	n.mu.Lock()
	if n.stop != nil {
		n.mu.Unlock()
		return
	}
	ep := n.cluster.net.Endpoint(n.id)
	inbox := make(chan sim.Envelope[dstMsg], 128)
	stop := make(chan struct{})
	done := make(chan struct{})
	n.ep = ep
	n.inbox = inbox
	n.stop = stop
	n.done = done
	n.lastHeard = time.Now().UTC()
	if n.role != roleLeader {
		n.role = roleFollower
		n.leaseUntil = time.Time{}
		n.termStartIndex = 0
		n.votesGot = nil
		n.hbAcks = make(map[int]map[sim.NodeID]bool)
		n.nextIndex = make(map[sim.NodeID]int, len(n.peers))
		n.matchIndex = make(map[sim.NodeID]int, len(n.peers))
	}
	n.mu.Unlock()

	go n.loop(inbox, stop, done)
}

func (n *dstNode) crash() {
	n.mu.Lock()
	stop := n.stop
	done := n.done
	n.stop = nil
	n.done = nil
	n.inbox = nil
	n.ep = nil
	// Reset volatile state; durable state (term, votedFor, log, commitIndex, leasePromise*) survives.
	n.role = roleFollower
	n.leaseUntil = time.Time{}
	n.termStartIndex = 0
	n.votesGot = nil
	n.hbAcks = nil
	n.nextIndex = nil
	n.matchIndex = nil
	n.mu.Unlock()

	if stop != nil {
		close(stop)
		<-done
	}
}

func (c *dstCluster) close() {
	for _, id := range c.nodeIDs {
		c.nodes[id].crash()
	}
}

func (n *dstNode) loop(inbox chan sim.Envelope[dstMsg], stop, done chan struct{}) {
	defer close(done)
	// Staggered intervals (coprime/offset) avoid same-instant intra-node select ties.
	hbTicker := time.NewTicker(dstHeartbeatInterval)
	defer hbTicker.Stop()
	elTicker := time.NewTicker(n.electionTimeout)
	defer elTicker.Stop()

	for {
		select {
		case <-stop:
			return
		case env := <-inbox:
			n.handleMessage(env)
		case <-hbTicker.C:
			n.onHeartbeatTick()
		case <-elTicker.C:
			n.onElectionTick()
		}
	}
}

type outboundAE struct {
	peer sim.NodeID
	msg  dstMsg
}

func (n *dstNode) buildAppendEntriesLocked(round int, sentAt time.Time) []outboundAE {
	out := make([]outboundAE, 0, len(n.peers))
	for _, peer := range n.peers {
		nextIdx := n.nextIndex[peer]
		if nextIdx < 1 {
			nextIdx = 1
		}
		if nextIdx > len(n.log) {
			nextIdx = len(n.log)
		}
		prevIdx := nextIdx - 1
		prevTerm := n.log[prevIdx].Term
		var entries []dstLogEntry
		if nextIdx < len(n.log) {
			entries = slices.Clone(n.log[nextIdx:])
		}
		out = append(out, outboundAE{
			peer: peer,
			msg: dstMsg{
				Kind:         msgAppendEntries,
				Term:         n.term,
				Round:        round,
				ReqSentAt:    sentAt,
				PrevLogIndex: prevIdx,
				PrevLogTerm:  prevTerm,
				Entries:      entries,
				LeaderCommit: n.commitIndex,
			},
		})
	}
	return out
}

func (n *dstNode) onHeartbeatTick() {
	n.mu.Lock()
	if n.role != roleLeader || n.ep == nil {
		n.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	n.hbRound++
	round := n.hbRound
	if n.hbAcks == nil {
		n.hbAcks = make(map[int]map[sim.NodeID]bool)
	}
	n.hbAcks[round] = map[sim.NodeID]bool{n.id: true}
	ep := n.ep
	msgs := n.buildAppendEntriesLocked(round, now)
	n.mu.Unlock()

	for _, o := range msgs {
		ep.Send(o.peer, o.msg)
	}
}

func (n *dstNode) onElectionTick() {
	n.mu.Lock()
	if n.role == roleLeader || n.ep == nil {
		n.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	if now.Sub(n.lastHeard) < n.electionTimeout {
		n.mu.Unlock()
		return
	}
	n.term++
	n.role = roleCandidate
	n.votedFor = n.id
	n.lastHeard = now
	n.leaseUntil = time.Time{}
	n.votesGot = map[sim.NodeID]bool{n.id: true}
	msg := dstMsg{
		Kind:         msgVoteReq,
		Term:         n.term,
		LastLogIndex: n.lastLogIndexLocked(),
		LastLogTerm:  n.lastLogTermLocked(),
	}
	ep := n.ep
	n.mu.Unlock()

	for _, peer := range n.peers {
		ep.Send(peer, msg)
	}
}

func (n *dstNode) handleMessage(env sim.Envelope[dstMsg]) {
	m := env.Payload
	var (
		replyTo       sim.NodeID
		reply         *dstMsg
		ep            *sim.Endpoint[dstMsg]
		leaseExtended bool
		becameLeader  bool
	)

	n.mu.Lock()
	now := time.Now().UTC()
	ep = n.ep

	// Follower durable lease promise (Raft §6.4 leader stickiness): while this node's prior
	// heartbeat ACK could still keep an earlier leader's send-time lease alive, ignore
	// VoteReq and AppendEntries from any other leader (persisted across Crash/Restart).
	if now.Before(n.leasePromiseUntil) && env.From != n.leasePromisedTo {
		if m.Kind == msgVoteReq || m.Kind == msgAppendEntries {
			n.mu.Unlock()
			return
		}
	}

	if m.Term > n.term {
		n.term = m.Term
		n.votedFor = ""
		n.role = roleFollower
		n.leaseUntil = time.Time{}
		n.termStartIndex = 0
	}

	switch m.Kind {
	case msgVoteReq:
		granted := false
		// Raft §5.4.1 up-to-date log check: compare (LastLogTerm, LastLogIndex).
		myLastTerm := n.lastLogTermLocked()
		myLastIdx := n.lastLogIndexLocked()
		upToDate := m.LastLogTerm > myLastTerm || (m.LastLogTerm == myLastTerm && m.LastLogIndex >= myLastIdx)
		if m.Term == n.term && (n.votedFor == "" || n.votedFor == env.From) && upToDate {
			n.votedFor = env.From
			n.lastHeard = now
			granted = true
		}
		replyTo = env.From
		reply = &dstMsg{Kind: msgVoteResp, Term: n.term, Granted: granted}

	case msgVoteResp:
		if n.role == roleCandidate && m.Term == n.term && m.Granted {
			n.votesGot[env.From] = true
			if len(n.votesGot) >= 2 {
				n.role = roleLeader
				n.lastHeard = now
				n.leaseUntil = time.Time{}
				// Raft §5.4.2 / §8: append a current-term no-op barrier entry on election so
				// committing it via majority replication safely commits any prior-term entries
				// and establishes linearizable read safety for this term.
				n.log = append(n.log, dstLogEntry{Term: n.term, NoOp: true})
				n.termStartIndex = n.lastLogIndexLocked()
				n.hbAcks = make(map[int]map[sim.NodeID]bool)
				n.nextIndex = make(map[sim.NodeID]int, len(n.peers))
				n.matchIndex = make(map[sim.NodeID]int, len(n.peers))
				for _, peer := range n.peers {
					n.nextIndex[peer] = n.termStartIndex
					n.matchIndex[peer] = 0
				}
				becameLeader = true
			}
		}

	case msgAppendEntries:
		if m.Term == n.term {
			n.role = roleFollower
			n.lastHeard = now
			if m.Round > 0 {
				// Promise not to vote for or ACK another leader while this leader's lease could be live.
				// Because m.ReqSentAt <= now, now + dstLeaseDuration >= m.ReqSentAt + dstLeaseDuration.
				promise := now.Add(dstLeaseDuration)
				if promise.After(n.leasePromiseUntil) || n.leasePromisedTo == env.From {
					n.leasePromiseUntil = promise
					n.leasePromisedTo = env.From
				}
			}

			// Raft Figure 2 Rule 2: reply false if log doesn't contain an entry at PrevLogIndex
			// whose term matches PrevLogTerm.
			if m.PrevLogIndex > n.lastLogIndexLocked() || n.log[m.PrevLogIndex].Term != m.PrevLogTerm {
				replyTo = env.From
				reply = &dstMsg{
					Kind:         msgAppendResp,
					Term:         n.term,
					Round:        m.Round,
					ReqSentAt:    m.ReqSentAt,
					PrevLogIndex: m.PrevLogIndex,
					Success:      false,
				}
				break
			}

			// Raft Figure 2 Rules 3–4: truncate only on conflicting term at the same index,
			// then append any new entries not already in the log.
			for i, entry := range m.Entries {
				idx := m.PrevLogIndex + 1 + i
				if idx <= n.lastLogIndexLocked() {
					if n.log[idx].Term != entry.Term {
						if idx <= n.commitIndex {
							n.cluster.recordLogSafetyErr(fmt.Sprintf("node %s attempted to truncate committed index %d (commitIndex=%d)", n.id, idx, n.commitIndex))
						}
						n.log = append(n.log[:idx], m.Entries[i:]...)
						break
					}
				} else {
					n.log = append(n.log, m.Entries[i:]...)
					break
				}
			}

			// Raft Figure 2 Rule 5: advance commitIndex bounded by index of last new entry.
			lastNew := m.PrevLogIndex + len(m.Entries)
			if m.LeaderCommit > n.commitIndex {
				newCommit := min(m.LeaderCommit, lastNew)
				if newCommit > n.commitIndex {
					n.commitIndex = newCommit
				}
			}

			replyTo = env.From
			reply = &dstMsg{
				Kind:         msgAppendResp,
				Term:         n.term,
				Round:        m.Round,
				ReqSentAt:    m.ReqSentAt,
				PrevLogIndex: m.PrevLogIndex,
				Success:      true,
				MatchIndex:   lastNew,
			}
		}

	case msgAppendResp:
		if n.role == roleLeader && m.Term == n.term {
			// 1. Lease ACK tracking (on heartbeat rounds).
			if m.Round > 0 {
				if acks := n.hbAcks[m.Round]; acks != nil {
					acks[env.From] = true
					if len(acks) >= 2 {
						var newLease time.Time
						if n.bugAckTimeLease {
							// BUG: extends lease from ACK receipt time instead of heartbeat send time!
							// A delayed ACK after an asymmetric partition/delay lets a deposed leader
							// believe its lease is still valid after a new leader has been elected.
							newLease = now.Add(dstLeaseDuration)
						} else {
							// FIX: anchor lease strictly to the heartbeat SEND timestamp.
							newLease = m.ReqSentAt.Add(dstLeaseDuration)
						}
						if newLease.After(n.leaseUntil) {
							n.leaseUntil = newLease
							leaseExtended = true
						}
					}
				}
			}

			// 2. Raft Figure 2 Leader replication & current-term commit rule (§5.4.2).
			if m.Success {
				if m.MatchIndex > n.matchIndex[env.From] {
					n.matchIndex[env.From] = m.MatchIndex
				}
				if n.nextIndex[env.From] < n.matchIndex[env.From]+1 {
					n.nextIndex[env.From] = n.matchIndex[env.From] + 1
				}
				for idx := n.lastLogIndexLocked(); idx > n.commitIndex; idx-- {
					// Raft §5.4.2: a leader may ONLY advance commitIndex by counting replicas
					// of an entry from its CURRENT term (n.log[idx].Term == n.term).
					if n.log[idx].Term != n.term {
						continue
					}
					replicated := 1 // self
					for _, peer := range n.peers {
						if n.matchIndex[peer] >= idx {
							replicated++
						}
					}
					if replicated >= 2 {
						oldCommit := n.commitIndex
						n.commitIndex = idx
						for cIdx := oldCommit + 1; cIdx <= idx; cIdx++ {
							n.cluster.recordCommit(cIdx, n.log[cIdx])
						}
						break
					}
				}
			} else {
				// Back off nextIndex only for rejections matching current nextIndex, never below matchIndex+1.
				minNext := n.matchIndex[env.From] + 1
				if n.nextIndex[env.From] == m.PrevLogIndex+1 && n.nextIndex[env.From] > minNext {
					n.nextIndex[env.From]--
				}
			}
		}
	}
	n.mu.Unlock()

	if leaseExtended {
		n.cluster.observeDualLease()
	}
	if becameLeader {
		n.onHeartbeatTick()
	}
	if reply != nil && ep != nil {
		ep.Send(replyTo, *reply)
	}
}

func (c *dstCluster) observeDualLease() {
	now := time.Now()
	var holders []string
	for _, id := range c.nodeIDs {
		if c.net.IsCrashed(id) {
			continue
		}
		n := c.nodes[id]
		n.mu.Lock()
		if n.role == roleLeader && now.Before(n.leaseUntil) {
			holders = append(holders, fmt.Sprintf("%s(term=%d,leaseUntil=+%s)", id, n.term, n.leaseUntil.Sub(now)))
		}
		n.mu.Unlock()
	}
	if len(holders) > 1 {
		c.histMu.Lock()
		if c.dualLeaseErr == "" {
			c.dualLeaseErr = fmt.Sprintf("split-brain dual active read leases: %s", strings.Join(holders, ", "))
		}
		c.histMu.Unlock()
	}
}

func (c *dstCluster) recordLogSafetyErr(msg string) {
	c.histMu.Lock()
	if c.logSafetyErr == "" {
		c.logSafetyErr = msg
	}
	c.histMu.Unlock()
}

func (c *dstCluster) recordCommit(idx int, entry dstLogEntry) {
	c.histMu.Lock()
	defer c.histMu.Unlock()
	if prev, ok := c.committedLog[idx]; ok && prev != entry {
		if c.commitConflictErr == "" {
			c.commitConflictErr = fmt.Sprintf("conflicting committed entry at index=%d: existing %+v, new %+v", idx, prev, entry)
		}
		return
	}
	if idx > c.maxCommitted {
		c.maxCommitted = idx
	}
	if _, existed := c.committedLog[idx]; !existed && !entry.NoOp {
		c.clientCommits++
	}
	c.committedLog[idx] = entry
}

func (c *dstCluster) submitWrite(id sim.NodeID, val int) string {
	if c.net.IsCrashed(id) {
		return "crashed"
	}
	n := c.nodes[id]
	n.mu.Lock()
	if n.role != roleLeader || n.ep == nil {
		n.mu.Unlock()
		return "not_leader"
	}
	n.log = append(n.log, dstLogEntry{Term: n.term, Val: val})
	idx := n.lastLogIndexLocked()
	ep := n.ep
	msgs := n.buildAppendEntriesLocked(0, time.Time{})
	n.mu.Unlock()

	for _, o := range msgs {
		ep.Send(o.peer, o.msg)
	}
	c.net.Settle()
	return fmt.Sprintf("proposed(idx=%d,val=%d)", idx, val)
}

func (c *dstCluster) leaseRead(id sim.NodeID) string {
	if c.net.IsCrashed(id) {
		return "crashed"
	}
	n := c.nodes[id]
	n.mu.Lock()
	now := time.Now()
	// Raft §8: a leader may serve linearizable lease reads only while its lease is active
	// AND it has committed at least its current-term barrier entry (termStartIndex).
	if n.role != roleLeader || !now.Before(n.leaseUntil) || n.commitIndex < n.termStartIndex {
		n.mu.Unlock()
		return "no_lease"
	}
	gotCommit := n.commitIndex
	gotVal := n.latestCommittedClientValLocked()
	gotPrefix := slices.Clone(n.log[1 : gotCommit+1])
	term := n.term
	n.mu.Unlock()

	c.histMu.Lock()
	wantMinCommit := c.maxCommitted
	if gotCommit < wantMinCommit && c.staleReadErr == "" {
		c.staleReadErr = fmt.Sprintf("stale leader lease read on %s (term %d): got commitIndex=%d val=%d, cluster already committed index=%d",
			id, term, gotCommit, gotVal, wantMinCommit)
	}
	for i, entry := range gotPrefix {
		idx := i + 1
		if want, ok := c.committedLog[idx]; ok && entry != want && c.staleReadErr == "" {
			c.staleReadErr = fmt.Sprintf("corrupted committed log on %s (term %d): index=%d got %+v want %+v",
				id, term, idx, entry, want)
			break
		}
	}
	c.histMu.Unlock()
	return fmt.Sprintf("read(commit=%d,val=%d)", gotCommit, gotVal)
}

func (c *dstCluster) checkSafety() error {
	now := time.Now()
	activeLeases := 0
	var leaseHolders []string

	c.histMu.Lock()
	committedCopy := make(map[int]dstLogEntry, len(c.committedLog))
	for k, v := range c.committedLog {
		committedCopy[k] = v
	}
	dual := c.dualLeaseErr
	conflict := c.commitConflictErr
	logErr := c.logSafetyErr
	stale := c.staleReadErr
	c.histMu.Unlock()

	for _, id := range c.nodeIDs {
		if c.net.IsCrashed(id) {
			continue
		}
		n := c.nodes[id]
		n.mu.Lock()
		if n.role == roleLeader && now.Before(n.leaseUntil) {
			activeLeases++
			leaseHolders = append(leaseHolders, fmt.Sprintf("%s(term=%d,leaseUntil=+%s)", id, n.term, n.leaseUntil.Sub(now)))
		}
		// State Machine Safety / Log Matching check on every live node's committed prefix.
		if n.commitIndex > n.lastLogIndexLocked() {
			n.mu.Unlock()
			return fmt.Errorf("node %s commitIndex=%d exceeds log length=%d\n--- network trace ---\n%s",
				id, n.commitIndex, n.lastLogIndexLocked(), c.net.FormatTrace())
		}
		for idx := 1; idx <= n.commitIndex; idx++ {
			if want, ok := committedCopy[idx]; ok && n.log[idx] != want {
				got := n.log[idx]
				term := n.term
				n.mu.Unlock()
				return fmt.Errorf("state machine safety violation on %s (term %d): committed index=%d got %+v want %+v\n--- network trace ---\n%s",
					id, term, idx, got, want, c.net.FormatTrace())
			}
		}
		n.mu.Unlock()
	}
	if activeLeases > 1 {
		return fmt.Errorf("split-brain dual active read leases: %s\n--- network trace ---\n%s",
			strings.Join(leaseHolders, ", "), c.net.FormatTrace())
	}
	if dual != "" {
		return fmt.Errorf("%s\n--- network trace ---\n%s", dual, c.net.FormatTrace())
	}
	if conflict != "" {
		return fmt.Errorf("%s\n--- network trace ---\n%s", conflict, c.net.FormatTrace())
	}
	if logErr != "" {
		return fmt.Errorf("%s\n--- network trace ---\n%s", logErr, c.net.FormatTrace())
	}
	if stale != "" {
		return fmt.Errorf("%s\n--- network trace ---\n%s", stale, c.net.FormatTrace())
	}
	return nil
}

func buildDSTClusterConfig(bugAckTimeLease bool) stateful.Config[*dstCluster, struct{}] {
	ids := []sim.NodeID{"n0", "n1", "n2"}
	faults := sim.DefaultFaultConfig(ids, 200*time.Millisecond)
	faults.DelayStep = 400 * time.Millisecond
	faults.MaxDelayTicks = 3
	faults.SetDelayWeight = 5
	faults.DeliverDueWeight = 12
	faults.DeliverBatch = 6
	faults.DeliverLinkWeight = 4
	faults.IsolateNodeWeight = 5
	faults.HealAllWeight = 4
	faults.AdvanceWeight = 10
	faults.MaxTicks = 3
	faults.CrashNodeWeight = 1
	faults.RestartNodeWeight = 1

	actions := sim.Actions[*dstCluster, struct{}, dstMsg](func(c *dstCluster) *sim.Network[dstMsg] {
		return c.net
	}, faults)

	type writeArg struct {
		NodeIdx int
		Val     int
	}
	actions = append(actions,
		stateful.StaticRule(
			"ClientWrite",
			4,
			homun.Custom(func(s *homun.Source) writeArg {
				return writeArg{
					NodeIdx: s.Draw(gen.IntRange(0, len(ids)-1)),
					Val:     s.Draw(gen.IntRange(1, 50)),
				}
			}),
			func(c *dstCluster, arg writeArg) string {
				return c.submitWrite(ids[arg.NodeIdx], arg.Val)
			},
			func(_ *struct{}, _ writeArg, _ string) error { return nil },
			stateful.RuleOpts[struct{}, writeArg]{
				Format: func(arg writeArg) string {
					return fmt.Sprintf("ClientWrite(%s, %d)", ids[arg.NodeIdx], arg.Val)
				},
			},
		),
		stateful.StaticRule(
			"ClientLeaseRead",
			3,
			gen.IntRange(0, len(ids)-1),
			func(c *dstCluster, idx int) string {
				return c.leaseRead(ids[idx])
			},
			func(_ *struct{}, _ int, _ string) error { return nil },
			stateful.RuleOpts[struct{}, int]{
				Format: func(idx int) string {
					return fmt.Sprintf("ClientLeaseRead(%s)", ids[idx])
				},
			},
		),
	)

	return stateful.Config[*dstCluster, struct{}]{
		MaxSteps: 120,
		NewSUT: func() *dstCluster {
			return newDSTCluster(bugAckTimeLease)
		},
		CloseSUT: func(c *dstCluster) {
			c.close()
		},
		NewModel: func() struct{} { return struct{}{} },
		CheckInvariant: func(c *dstCluster, _ struct{}) error {
			return c.checkSafety()
		},
		AfterStep: func(t *homun.T, c *dstCluster, _ struct{}) {
			c.net.AttachTrace(t, "Mini-Raft Leader-Lease KV")
			st := c.net.Stats()
			c.histMu.Lock()
			clientCommits := c.clientCommits
			c.histMu.Unlock()
			maxTerm := 0
			leaderCount := 0
			for _, id := range c.nodeIDs {
				n := c.nodes[id]
				n.mu.Lock()
				if n.term > maxTerm {
					maxTerm = n.term
				}
				if !c.net.IsCrashed(id) && n.role == roleLeader {
					leaderCount++
				}
				n.mu.Unlock()
			}
			t.TargetNamed("client_commits", float64(clientCommits))
			t.TargetNamed("max_term", float64(maxTerm))
			t.TargetNamed("leaders", float64(leaderCount))
			t.Classify("dst:had_commit", clientCommits > 0)
			t.Classify("dst:had_failover", maxTerm > 1)
			t.Classify("dst:dual_leaders", leaderCount > 1)
			t.Classify("dst:had_fault", st.Cuts > 0 || st.Dropped > 0 || st.Crashes > 0)
		},
		Actions: actions,
	}
}

func sanitizedDSTSubprocessEnv(extra ...string) []string {
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "CI=") || strings.HasPrefix(kv, "HOMUN_") {
			continue
		}
		env = append(env, kv)
	}
	return append(env, extra...)
}

func dstDeliverKind(c *dstCluster, from, to sim.NodeID, kind dstMsgKind) bool {
	c.net.Settle()
	for _, env := range c.net.DeliverableOnLink(from, to) {
		if env.Payload.Kind == kind {
			_, ok := c.net.Deliver(env.ID)
			return ok
		}
	}
	return false
}

func dstDropKind(c *dstCluster, from, to sim.NodeID, kind dstMsgKind) {
	c.net.Settle()
	for _, env := range c.net.PendingOnLink(from, to) {
		if env.Payload.Kind == kind {
			c.net.Drop(env.ID)
		}
	}
}

func dstNodeRole(c *dstCluster, id sim.NodeID) nodeRole {
	n := c.nodes[id]
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.role
}

func dstNodeTerm(c *dstCluster, id sim.NodeID) int {
	n := c.nodes[id]
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.term
}

// TestE2EDSTLeaderLeaseKVPasses verifies that the mini-Raft log-slice cluster (send-time
// leases + follower durable lease promises + Raft §5.4.1/§5.4.2/§8 rules) preserves
// single-lease, state-machine, and linearizable-read safety across directed regression
// schedules and randomized DST under -race.
func TestE2EDSTLeaderLeaseKVPasses(t *testing.T) {
	// 1. Direct regression for Raft §6.4 follower durable lease promise:
	//    while n2 holds an active lease promise to n0, n1 starting term 2 must NOT obtain
	//    a dual overlapping read lease.
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			c := newDSTCluster(false)
			ht.Cleanup(c.close)

			c.net.Cut("n0", "n1")
			c.net.Cut("n1", "n0")
			c.net.Advance(600 * time.Millisecond)
			c.net.Advance(200 * time.Millisecond)
			for range 6 {
				_, _ = c.net.DeliverDue(6)
			}
			if err := c.checkSafety(); err != nil {
				ht.Fatalf("fixed cluster violated safety on directed dual-lease schedule: %v", err)
			}
		})
	}, homun.WithChecks(1), homun.WithSeed(1), homun.WithNoCache())

	// 1b. Direct regression for Raft §5.4.1 (LastLogTerm, LastLogIndex) vote check:
	//     n0 holds uncommitted (idx=1, term=1, val=11); n1 elects term 2 with n2 and commits
	//     index 1 (term-2 no-op) + index 2 (term=2, val=22); n0 also appends a second term-1
	//     entry so n0 and n2 have EQUAL lastLogIndex=2 (n0 lastLogTerm=1 < n2 lastLogTerm=2).
	//     When n0 requests votes in a FRESH term 3 (clearing n2.votedFor), n2 MUST reject n0
	//     strictly because of the LastLogTerm comparison!
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			c := newDSTCluster(false)
			ht.Cleanup(c.close)

			dstDropKind(c, "n0", "n1", msgAppendEntries)
			dstDropKind(c, "n0", "n2", msgAppendEntries)
			c.net.Isolate("n0")
			if res := c.submitWrite("n0", 11); res != "proposed(idx=1,val=11)" {
				ht.Fatalf("expected n0 to propose idx=1 val=11, got %q", res)
			}
			if res := c.submitWrite("n0", 12); res != "proposed(idx=2,val=12)" {
				ht.Fatalf("expected n0 to propose idx=2 val=12, got %q", res)
			}
			// Crash & restart n0 while still isolated at t=0 so its 850ms timer ticks to term 2 at t=850ms.
			c.net.Crash("n0")
			c.net.Restart("n0")

			// t=800ms: n1 elects term 2 with n2 (appending term-2 no-op at idx=1), then commits client write at idx=2.
			c.net.Advance(800 * time.Millisecond)
			if !dstDeliverKind(c, "n1", "n2", msgVoteReq) || !dstDeliverKind(c, "n2", "n1", msgVoteResp) {
				ht.Fatalf("expected n1 to receive term-2 vote from n2")
			}
			if dstNodeRole(c, "n1") != roleLeader || dstNodeTerm(c, "n1") != 2 {
				ht.Fatalf("expected n1 to become term-2 leader, got role=%d term=%d", dstNodeRole(c, "n1"), dstNodeTerm(c, "n1"))
			}
			// Replicate term-2 no-op (idx=1) and commit it.
			if !dstDeliverKind(c, "n1", "n2", msgAppendEntries) || !dstDeliverKind(c, "n2", "n1", msgAppendResp) {
				ht.Fatalf("expected n1->n2 no-op replication")
			}
			if res := c.submitWrite("n1", 22); res != "proposed(idx=2,val=22)" {
				ht.Fatalf("expected n1 to propose idx=2 val=22, got %q", res)
			}
			if !dstDeliverKind(c, "n1", "n2", msgAppendEntries) || !dstDeliverKind(c, "n2", "n1", msgAppendResp) {
				ht.Fatalf("expected n2 to replicate idx=2 val=22")
			}
			c.histMu.Lock()
			got2 := c.committedLog[2]
			c.histMu.Unlock()
			if got2 != (dstLogEntry{Term: 2, Val: 22}) {
				ht.Fatalf("expected committedLog[2]={Term:2 Val:22}, got %+v", got2)
			}

			// t=900ms: n0 reaches term 2 (t=850ms); deliver one n1->n2 heartbeat refreshing n2.lastHeard=900ms.
			c.net.Advance(100 * time.Millisecond)
			dstDeliverKind(c, "n1", "n2", msgAppendEntries)
			c.net.Crash("n1")
			c.net.HealAll()
			dstDropKind(c, "n0", "n2", msgVoteReq)

			// t=1750ms: n0 reaches term 3 (at t=1700ms), while n2 is still term 2 (timeout at t=2000ms)
			// and n2's lease promise expired at t=1400ms.
			c.net.Advance(850 * time.Millisecond)
			if dstNodeTerm(c, "n0") != 3 || dstNodeTerm(c, "n2") != 2 {
				ht.Fatalf("expected n0 term=3 and n2 term=2, got n0=%d n2=%d", dstNodeTerm(c, "n0"), dstNodeTerm(c, "n2"))
			}
			if !dstDeliverKind(c, "n0", "n2", msgVoteReq) || !dstDeliverKind(c, "n2", "n0", msgVoteResp) {
				ht.Fatalf("expected term-3 VoteReq/VoteResp between n0 and n2")
			}
			// Verify n2 stepped up from term 2 to term 3 (clearing votedFor) yet still rejected n0!
			if dstNodeTerm(c, "n2") != 3 {
				ht.Fatalf("expected n2 to step up to term 3, got %d", dstNodeTerm(c, "n2"))
			}
			if dstNodeRole(c, "n0") == roleLeader {
				ht.Fatalf("stale n0 (lastLogTerm=1, lastLogIndex=2) must NOT win term-3 election over n2 (lastLogTerm=2, lastLogIndex=2)")
			}
			if err := c.checkSafety(); err != nil {
				ht.Fatalf("fixed cluster violated Raft §5.4.1 safety: %v", err)
			}
		})
	}, homun.WithChecks(1), homun.WithSeed(1), homun.WithNoCache())

	// 1c. Direct regression for Raft §5.4.2 Figure 8 (current-term commit rule + no-op barrier):
	//     n0 holds uncommitted (idx=1, term=1, val=11); n1 wins term 2 with n2, appends (idx=1, term=2, NoOp)
	//     and (idx=2, term=2, val=22) only on n1, then crashes. n0 wins term 3 with n2 (appending term-3 no-op
	//     at idx=2), replicates BOTH idx=1 (term=1, val=11) and idx=2 (term=3, NoOp) to n2, commits them, and
	//     serves read(val=11). When n1 restarts and requests term-4 votes from n0 (n2 isolated), n0 MUST reject
	//     n1 because n0 has (lastLogTerm=3, lastLogIndex=2) > n1 (lastLogTerm=2, lastLogIndex=2).
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			c := newDSTCluster(false)
			ht.Cleanup(c.close)

			dstDropKind(c, "n0", "n1", msgAppendEntries)
			dstDropKind(c, "n0", "n2", msgAppendEntries)
			c.net.Isolate("n0")
			if res := c.submitWrite("n0", 11); res != "proposed(idx=1,val=11)" {
				ht.Fatalf("expected n0 to propose idx=1 val=11, got %q", res)
			}
			c.net.Crash("n0")
			c.net.Restart("n0")

			// n1 wins term 2 from n2, keeps term-2 entries only on n1, then crashes.
			c.net.Advance(800 * time.Millisecond)
			if !dstDeliverKind(c, "n1", "n2", msgVoteReq) || !dstDeliverKind(c, "n2", "n1", msgVoteResp) {
				ht.Fatalf("expected n1 to win term 2 from n2")
			}
			if dstNodeRole(c, "n1") != roleLeader {
				ht.Fatalf("expected n1 to be term-2 leader")
			}
			if res := c.submitWrite("n1", 22); res != "proposed(idx=2,val=22)" {
				ht.Fatalf("expected n1 to propose idx=2 val=22, got %q", res)
			}
			c.net.Crash("n1")

			// HealAll: n0 (restarted at t=0, timeout 850ms) starts term 2 at t=850ms and term 3 at t=1700ms,
			// before n2 (lastHeard=800ms, timeout 1100ms) times out at t=1900ms.
			c.net.HealAll()
			c.net.Advance(100 * time.Millisecond) // t=900ms: n0 sent term-2 VoteReq; drop it.
			dstDropKind(c, "n0", "n2", msgVoteReq)
			c.net.Advance(850 * time.Millisecond) // t=1750ms < 1900ms: n0 sent term-3 VoteReq while n2 is still term 2.
			if dstNodeTerm(c, "n0") != 3 {
				ht.Fatalf("expected n0 to be candidate in term 3, got term=%d", dstNodeTerm(c, "n0"))
			}
			if !dstDeliverKind(c, "n0", "n2", msgVoteReq) || !dstDeliverKind(c, "n2", "n0", msgVoteResp) {
				ht.Fatalf("expected n0<->n2 term-3 VoteReq/VoteResp")
			}
			if dstNodeRole(c, "n0") != roleLeader || dstNodeTerm(c, "n0") != 3 {
				ht.Fatalf("expected n0 to win term 3 from n2, got role=%d term=%d", dstNodeRole(c, "n0"), dstNodeTerm(c, "n0"))
			}
			// First RTT: n0 has nextIndex["n2"]=2 (PrevLogIndex=1) while n2 has empty log -> backoff (Success=false).
			// Even though n0 receives a heartbeat ACK granting a lease, Raft §8 forbids serving leaseRead
			// until n0 commits its current-term barrier entry (commitIndex >= termStartIndex).
			dstDeliverKind(c, "n0", "n2", msgAppendEntries)
			dstDeliverKind(c, "n2", "n0", msgAppendResp)
			if got := c.leaseRead("n0"); got != "no_lease" {
				ht.Fatalf("expected n0 leaseRead to return no_lease before barrier commit (§8), got %q", got)
			}
			c.net.Advance(100 * time.Millisecond)

			// Second RTT replicates [{term=1, val=11}, {term=3, NoOp}] to n2 and commits through termStartIndex.
			for range 2 {
				dstDeliverKind(c, "n0", "n2", msgAppendEntries)
				dstDeliverKind(c, "n2", "n0", msgAppendResp)
				c.net.Advance(100 * time.Millisecond)
			}
			if got := c.leaseRead("n0"); !strings.Contains(got, "val=11)") {
				ht.Fatalf("expected n0 leaseRead to observe committed val=11, got %q", got)
			}

			// Isolate n2, restart n1 (lastLogTerm=2, lastLogIndex=2), drop n0->n1 AppendEntries,
			// advance past n0's lease window and let n1 request term-4 votes from n0.
			c.net.Isolate("n2")
			c.net.Restart("n1")
			dstDropKind(c, "n0", "n1", msgAppendEntries)
			c.net.Advance(650 * time.Millisecond) // n1 term 3
			dstDropKind(c, "n1", "n0", msgVoteReq)
			dstDropKind(c, "n0", "n1", msgAppendEntries)
			c.net.Advance(650 * time.Millisecond) // n1 term 4 (> n0.term=3)
			dstDropKind(c, "n0", "n1", msgAppendEntries)
			if dstNodeTerm(c, "n1") < 4 {
				ht.Fatalf("expected n1 to reach term >= 4, got %d", dstNodeTerm(c, "n1"))
			}
			if !dstDeliverKind(c, "n1", "n0", msgVoteReq) || !dstDeliverKind(c, "n0", "n1", msgVoteResp) {
				ht.Fatalf("expected n1<->n0 term-4 VoteReq/VoteResp")
			}
			if dstNodeTerm(c, "n0") < 4 {
				ht.Fatalf("expected n0 to step up to term >= 4, got %d", dstNodeTerm(c, "n0"))
			}
			if dstNodeRole(c, "n1") == roleLeader {
				ht.Fatalf("n1 (uncommitted term-2 log) must NOT win election over n0 (committed term-3 barrier log)")
			}
			c.histMu.Lock()
			got1 := c.committedLog[1]
			c.histMu.Unlock()
			if got1 != (dstLogEntry{Term: 1, Val: 11}) {
				ht.Fatalf("expected committedLog[1]={Term:1 Val:11}, got %+v", got1)
			}
			if err := c.checkSafety(); err != nil {
				ht.Fatalf("fixed cluster violated Raft §5.4.2 safety: %v", err)
			}
		})
	}, homun.WithChecks(1), homun.WithSeed(1), homun.WithNoCache())

	// 1d. Direct regression for Raft Figure 2 Rule 2 (PrevLogIndex gap & PrevLogTerm mismatch):
	//     Delivering an AppendEntries with either a PrevLogIndex gap (> follower's lastLogIndex)
	//     or a conflicting PrevLogTerm MUST return Success=false and leave n0.commitIndex unchanged.
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			c := newDSTCluster(false)
			ht.Cleanup(c.close)

			c.net.Isolate("n1")
			dstDropKind(c, "n0", "n2", msgAppendEntries)
			if res := c.submitWrite("n0", 11); res != "proposed(idx=1,val=11)" {
				ht.Fatalf("expected idx=1, got %q", res)
			}
			if !dstDeliverKind(c, "n0", "n2", msgAppendEntries) || !dstDeliverKind(c, "n2", "n0", msgAppendResp) {
				ht.Fatalf("expected idx=1 replication on n0<->n2")
			}
			if res := c.submitWrite("n0", 22); res != "proposed(idx=2,val=22)" {
				ht.Fatalf("expected idx=2, got %q", res)
			}
			if !dstDeliverKind(c, "n0", "n2", msgAppendEntries) || !dstDeliverKind(c, "n2", "n0", msgAppendResp) {
				ht.Fatalf("expected idx=2 replication on n0<->n2")
			}
			// Propose an uncommitted idx=3 on n0 (drop its AE) so n0.lastLogIndex()=3 > n0.commitIndex=2;
			// subsequent rejected AppendResp messages must NOT advance n0.commitIndex or n0.matchIndex["n2"].
			if res := c.submitWrite("n0", 33); res != "proposed(idx=3,val=33)" {
				ht.Fatalf("expected idx=3, got %q", res)
			}
			dstDropKind(c, "n0", "n2", msgAppendEntries)

			// Case A: PrevLogIndex=3 exceeds n2's lastLogIndex=2 (gap rejection).
			c.net.Send("n0", "n2", dstMsg{
				Kind:         msgAppendEntries,
				Term:         1,
				PrevLogIndex: 3,
				PrevLogTerm:  1,
				Entries:      []dstLogEntry{{Term: 1, Val: 44}},
			})
			c.net.Settle()
			for _, env := range c.net.DeliverableOnLink("n0", "n2") {
				if env.Payload.Kind == msgAppendEntries && env.Payload.PrevLogIndex == 3 {
					c.net.Deliver(env.ID)
					break
				}
			}
			c.net.Settle()
			var gapResp *sim.Envelope[dstMsg]
			for _, env := range c.net.DeliverableOnLink("n2", "n0") {
				if env.Payload.Kind == msgAppendResp && env.Payload.PrevLogIndex == 3 {
					e := env
					gapResp = &e
					c.net.Deliver(env.ID)
					break
				}
			}
			if gapResp == nil || gapResp.Payload.Success {
				ht.Fatalf("expected follower n2 to reject gap AppendEntries(PrevLogIndex=3) with Success=false, got %+v", gapResp)
			}

			// Case B: PrevLogIndex=2 matches length but PrevLogTerm=99 conflicts with n2.log[2].Term=1.
			c.net.Send("n0", "n2", dstMsg{
				Kind:         msgAppendEntries,
				Term:         1,
				PrevLogIndex: 2,
				PrevLogTerm:  99,
				Entries:      []dstLogEntry{{Term: 1, Val: 55}},
			})
			c.net.Settle()
			for _, env := range c.net.DeliverableOnLink("n0", "n2") {
				if env.Payload.Kind == msgAppendEntries && env.Payload.PrevLogTerm == 99 {
					c.net.Deliver(env.ID)
					break
				}
			}
			c.net.Settle()
			var termResp *sim.Envelope[dstMsg]
			for _, env := range c.net.DeliverableOnLink("n2", "n0") {
				if env.Payload.Kind == msgAppendResp && env.Payload.PrevLogIndex == 2 {
					e := env
					termResp = &e
					c.net.Deliver(env.ID)
					break
				}
			}
			if termResp == nil || termResp.Payload.Success {
				ht.Fatalf("expected follower n2 to reject PrevLogTerm mismatch with Success=false, got %+v", termResp)
			}

			c.nodes["n0"].mu.Lock()
			gotCommit := c.nodes["n0"].commitIndex
			gotMatch := c.nodes["n0"].matchIndex["n2"]
			c.nodes["n0"].mu.Unlock()
			c.nodes["n2"].mu.Lock()
			n2LogLen := c.nodes["n2"].lastLogIndexLocked()
			c.nodes["n2"].mu.Unlock()
			if gotCommit != 2 || gotMatch != 2 || n2LogLen != 2 {
				ht.Fatalf("expected n0.commitIndex=2, matchIndex[n2]=2, n2.lastLogIndex=2 after rejections; got commit=%d match=%d n2Len=%d",
					gotCommit, gotMatch, n2LogLen)
			}
			if err := c.checkSafety(); err != nil {
				ht.Fatalf("unexpected safety error: %v", err)
			}
		})
	}, homun.WithChecks(1), homun.WithSeed(1), homun.WithNoCache())

	// 2. Randomized DST over 120 checks verifying non-vacuous client commits & faults and 0 safety violations.
	cfg := buildDSTClusterConfig(false)
	baseAfter := cfg.AfterStep
	cfg.AfterStep = func(ht *homun.T, c *dstCluster, m struct{}) {
		baseAfter(ht, c, m)
		st := c.net.Stats()
		c.histMu.Lock()
		clientCommits := c.clientCommits
		c.histMu.Unlock()
		ht.Cover("dst:had_commit", 5.0, clientCommits > 0)
		ht.Cover("dst:had_fault", 50.0, st.Cuts > 0 || st.Dropped > 0 || st.Crashes > 0)
	}
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, stateful.Property(cfg))
	}, homun.WithChecks(120), homun.WithSeed(17), homun.WithNoCache(), homun.WithPropID("e2e_dst_leader_lease_passes"))
}

// TestE2EDSTLeaderLeaseKVCatchesAckTimeBug verifies that extending read leases from ACK
// receipt time (time.Now()) instead of heartbeat send time is automatically discovered by
// randomized DST (homun.SyncTest + stateful.Property + sim.Actions), shrunk cleanly to a
// converged minimal counterexample (NOT flaky), and strictly reproduced via homun.Replay.
func TestE2EDSTLeaderLeaseKVCatchesAckTimeBug(t *testing.T) {
	if os.Getenv("HOMUN_E2E_DST_BUGGY_SUBPROC") == "1" {
		cfg := buildDSTClusterConfig(true)
		homun.Check(t, func(ht *homun.T) {
			homun.SyncTest(ht, stateful.Property(cfg))
		}, homun.WithChecks(400), homun.WithSeed(4), homun.WithNoCache(), homun.WithPropID("e2e_dst_leader_lease_buggy"))
		return
	}
	if tok := os.Getenv("HOMUN_E2E_DST_REPLAY_BUGGY"); tok != "" {
		cfg := buildDSTClusterConfig(true)
		homun.Replay(t, tok, func(ht *homun.T) {
			homun.SyncTest(ht, stateful.Property(cfg))
		}, homun.WithPropID("e2e_dst_leader_lease_buggy"))
		return
	}

	// 1. Run randomized DST against the buggy cluster in a sanitized subprocess and capture the shrunk report.
	//    Also verify HOMUN_TRACE_JSON + HOMUN_HTML_TIMELINE export valid artifacts once on final shrunk failure.
	traceDir := t.TempDir()
	traceJSONPath := traceDir + "/dst_buggy.json"
	cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestE2EDSTLeaderLeaseKVCatchesAckTimeBug$")
	cmd.Env = sanitizedDSTSubprocessEnv(
		"HOMUN_E2E_DST_BUGGY_SUBPROC=1",
		"HOMUN_TRACE_JSON="+traceJSONPath,
		"HOMUN_HTML_TIMELINE="+traceDir,
		"CI=true",
	)
	outBytes, err := cmd.CombinedOutput()
	out := string(outBytes)
	if err == nil {
		t.Fatalf("expected randomized DST to catch buggy ack-time lease cluster, but subprocess passed:\n%s", out)
	}
	if rawJSON, jErr := os.ReadFile(traceJSONPath); jErr != nil {
		t.Fatalf("expected HOMUN_TRACE_JSON file %s to be written: %v\noutput:\n%s", traceJSONPath, jErr, out)
	} else if !strings.Contains(string(rawJSON), `"kind": "dst"`) || !strings.Contains(string(rawJSON), `"replay_token": "v1:`) || !strings.Contains(string(rawJSON), "split-brain") {
		t.Fatalf("unexpected HOMUN_TRACE_JSON payload:\n%s", string(rawJSON))
	}
	wantKind := ""
	switch {
	case strings.Contains(out, "split-brain"):
		wantKind = "split-brain"
	case strings.Contains(out, "stale leader lease read"):
		wantKind = "stale leader lease read"
	default:
		t.Fatalf("expected split-brain or stale leader read failure, got:\n%s", out)
	}
	if !strings.Contains(out, "status=converged") {
		t.Fatalf("expected converged shrinking status, got:\n%s", out)
	}
	if !strings.Contains(out, "network trace") {
		t.Fatalf("expected chronological network trace in failure report:\n%s", out)
	}

	tokRe := regexp.MustCompile(`v1:[0-9a-f]+:[0-9]+:[0-9a-f]+:[0-9a-f]*`)
	tok := tokRe.FindString(out)
	if tok == "" {
		t.Fatalf("expected v1: replay token in failure report:\n%s", out)
	}

	// 2. Strict Replay of the exact shrunk token MUST reproduce the exact same safety violation class.
	repBug := exec.Command(os.Args[0], "-test.v", "-test.run=^TestE2EDSTLeaderLeaseKVCatchesAckTimeBug$")
	repBug.Env = sanitizedDSTSubprocessEnv("HOMUN_E2E_DST_REPLAY_BUGGY="+tok, "CI=true")
	repOutBytes, repErr := repBug.CombinedOutput()
	repOut := string(repOutBytes)
	if repErr == nil {
		t.Fatalf("expected strict Replay of %s to reproduce buggy cluster failure, but passed:\n%s", tok, repOut)
	}
	if !strings.Contains(repOut, wantKind) {
		t.Fatalf("expected strict Replay to fail with %q (matching original), got:\n%s", wantKind, repOut)
	}

	// 3. Strict Replay of the exact SAME token MUST PASS against the fixed cluster!
	fixedCfg := buildDSTClusterConfig(false)
	homun.Replay(t, tok, func(ht *homun.T) {
		homun.SyncTest(ht, stateful.Property(fixedCfg))
	}, homun.WithPropID("e2e_dst_leader_lease_buggy"))
}
