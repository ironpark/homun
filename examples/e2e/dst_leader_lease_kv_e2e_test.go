package e2e_test

import (
	"fmt"
	"os"
	"os/exec"
	"regexp"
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
// Leader-Lease Replicated KV Cluster on Go 1.27 testing/synctest + homun/sim
//
// Demonstrates:
//   - homun.SyncTest(t, stateful.Property(cfg)) + sim.Network[clusterMsg] + sim.Actions
//   - Real time.NewTicker heartbeats (100ms) and staggered election timeouts (600/850/1100ms)
//     running at microseconds-per-run on Go 1.27 virtual time
//   - Follower durable lease promises (Raft §6.4 leader stickiness) ensuring no follower votes
//     for or ACKs a second leader while a prior leader's send-time lease window could still be live
//   - Asynchronous client workload (SubmitWrite / LeaseRead) + history-based safety
//     invariants verified at every quiescent step (zero ObserveIndeterminate discards)
//   - Catching a realistic distributed systems bug: extending a leader read lease from
//     heartbeat ACK receipt time (time.Now()) instead of heartbeat SEND time (req.SentAt),
//     allowing a delayed ACK after an asymmetric partition/delay to grant a stale leader
//     an overlapping read lease and serve stale linearizability-violating reads!
// ============================================================================

const (
	dstHeartbeatInterval = 100 * time.Millisecond
	dstLeaseDuration     = 500 * time.Millisecond // strictly < min election timeout (600ms)
)

type dstMsgKind string

const (
	msgVoteReq   dstMsgKind = "VoteReq"
	msgVoteResp  dstMsgKind = "VoteResp"
	msgHeartbeat dstMsgKind = "HB"
	msgHBAck     dstMsgKind = "HBAck"
	msgAppendReq dstMsgKind = "Append"
	msgAppendAck dstMsgKind = "AppendAck"
)

type dstMsg struct {
	Kind         dstMsgKind
	Term         int
	LogTerm      int
	Round        int
	ReqSentAt    time.Time
	Seq          int
	Val          int
	CommittedSeq int
	CommittedVal int
	Granted      bool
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
	logSeq            int
	logTerm           int
	logVal            int
	committedSeq      int
	committedVal      int
	leasePromiseUntil time.Time  // Follower promise: refuse votes/ACKs to another leader until this virtual instant.
	leasePromisedTo   sim.NodeID // Leader to whom leasePromiseUntil was granted.

	// Volatile state (reset on Crash/Restart):
	role          nodeRole
	lastHeard     time.Time
	leaseUntil    time.Time
	votesGot      map[sim.NodeID]bool
	hbRound       int
	hbAcks        map[int]map[sim.NodeID]bool
	hbSentAt      map[int]time.Time
	nextWriteSeq  int
	pendingWrites map[int]int                 // seq -> val
	appendAcks    map[int]map[sim.NodeID]bool // seq -> acked peers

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
	maxCommitted      int // Highest seq acknowledged as committed by a quorum.
	committedVals     map[int]int
	commitConflictErr string
	staleReadErr      string
	dualLeaseErr      string
}

func newDSTCluster(bugAckTimeLease bool) *dstCluster {
	ids := []sim.NodeID{"n0", "n1", "n2"}
	c := &dstCluster{
		nodes:           make(map[sim.NodeID]*dstNode, len(ids)),
		nodeIDs:         ids,
		bugAckTimeLease: bugAckTimeLease,
		committedVals:   make(map[int]int),
	}
	c.net = sim.New(sim.Config[dstMsg]{
		Nodes: ids,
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
		n := &dstNode{
			id:              id,
			idx:             i,
			peers:           peers,
			electionTimeout: electionTimeouts[i],
			bugAckTimeLease: bugAckTimeLease,
			cluster:         c,
			term:            1,
		}
		c.nodes[id] = n
	}
	// Boot all nodes; start with n0 elected in term 1 so the cluster starts from a healthy leader.
	for _, id := range ids {
		c.nodes[id].start()
	}
	c.nodes["n0"].bootstrapLeader()
	c.net.Settle()
	return c
}

func (c *dstCluster) close() {
	for _, id := range c.nodeIDs {
		c.nodes[id].crash()
	}
}

func (n *dstNode) start() {
	n.mu.Lock()
	if n.stop != nil {
		n.mu.Unlock()
		return
	}
	n.role = roleFollower
	n.lastHeard = time.Now()
	n.leaseUntil = time.Time{}
	n.votesGot = make(map[sim.NodeID]bool)
	n.hbRound = 0
	n.hbAcks = make(map[int]map[sim.NodeID]bool)
	n.hbSentAt = make(map[int]time.Time)
	n.pendingWrites = make(map[int]int)
	n.appendAcks = make(map[int]map[sim.NodeID]bool)
	n.ep = n.cluster.net.Endpoint(n.id)
	n.inbox = make(chan sim.Envelope[dstMsg], 128)
	stop := make(chan struct{})
	done := make(chan struct{})
	n.stop = stop
	n.done = done
	inbox := n.inbox
	n.mu.Unlock()

	go n.runLoop(inbox, stop, done)
}

func (n *dstNode) crash() {
	n.mu.Lock()
	stop := n.stop
	done := n.done
	n.stop = nil
	n.done = nil
	n.inbox = nil
	n.role = roleFollower
	n.leaseUntil = time.Time{}
	n.mu.Unlock()
	if stop != nil {
		close(stop)
		<-done
	}
}

func (n *dstNode) bootstrapLeader() {
	n.mu.Lock()
	n.term = 1
	n.votedFor = n.id
	n.role = roleLeader
	n.lastHeard = time.Now()
	n.leaseUntil = time.Time{}
	n.mu.Unlock()
	n.onHeartbeatTick()
}

func (n *dstNode) runLoop(inbox chan sim.Envelope[dstMsg], stop, done chan struct{}) {
	defer close(done)
	// Stagger heartbeat and election tickers per node to reduce intra-node tie collisions.
	hbTicker := time.NewTicker(dstHeartbeatInterval + time.Duration(n.idx)*11*time.Millisecond)
	defer hbTicker.Stop()
	elTicker := time.NewTicker(97*time.Millisecond + time.Duration(n.idx)*17*time.Millisecond)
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

func (n *dstNode) onHeartbeatTick() {
	n.mu.Lock()
	if n.role != roleLeader {
		n.mu.Unlock()
		return
	}
	now := time.Now().UTC()
	n.hbRound++
	round := n.hbRound
	n.hbSentAt[round] = now
	n.hbAcks[round] = map[sim.NodeID]bool{n.id: true}
	msg := dstMsg{
		Kind:         msgHeartbeat,
		Term:         n.term,
		LogTerm:      n.logTerm,
		Round:        round,
		ReqSentAt:    now,
		Seq:          n.logSeq,
		Val:          n.logVal,
		CommittedSeq: n.committedSeq,
		CommittedVal: n.committedVal,
	}
	ep := n.ep
	n.mu.Unlock()

	for _, peer := range n.peers {
		ep.Send(peer, msg)
	}
}

func (n *dstNode) onElectionTick() {
	n.mu.Lock()
	now := time.Now()
	if n.role == roleLeader || now.Sub(n.lastHeard) < n.electionTimeout {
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
		Kind:    msgVoteReq,
		Term:    n.term,
		LogTerm: n.logTerm,
		Seq:     n.logSeq,
		Val:     n.logVal,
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
	// heartbeat ACK could still keep an earlier leader's send-time lease alive, ignore VoteReq
	// and refuse to ACK another leader (persisted across Crash/Restart).
	if now.Before(n.leasePromiseUntil) && env.From != n.leasePromisedTo {
		if m.Kind == msgVoteReq || m.Kind == msgHeartbeat {
			n.mu.Unlock()
			return
		}
	}

	if m.Term > n.term {
		n.term = m.Term
		n.votedFor = ""
		n.role = roleFollower
		n.leaseUntil = time.Time{}
	}

	switch m.Kind {
	case msgVoteReq:
		granted := false
		// Raft §5.4.1 up-to-date log check: compare (LogTerm, LogSeq), not sequence alone.
		upToDate := m.LogTerm > n.logTerm || (m.LogTerm == n.logTerm && m.Seq >= n.logSeq)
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
				if n.logSeq > 0 {
					// Raft §5.4.2 current-term barrier: re-stamp any carried-over entry with
					// this leader's current term before replicating via heartbeat so a quorum
					// ACK proves both the leader and a majority hold (n.term, n.logSeq) prior
					// to committing it.
					n.logTerm = n.term
				}
				if n.nextWriteSeq < n.logSeq {
					n.nextWriteSeq = n.logSeq
				}
				if n.nextWriteSeq < n.committedSeq {
					n.nextWriteSeq = n.committedSeq
				}
				becameLeader = true
			}
		}

	case msgHeartbeat:
		if m.Term == n.term {
			n.role = roleFollower
			n.lastHeard = now
			// Promise not to vote for or ACK another leader while this leader's lease could be live.
			// Because m.ReqSentAt <= now, now + dstLeaseDuration >= m.ReqSentAt + dstLeaseDuration.
			promise := now.Add(dstLeaseDuration)
			if promise.After(n.leasePromiseUntil) || n.leasePromisedTo == env.From {
				n.leasePromiseUntil = promise
				n.leasePromisedTo = env.From
			}
			// Replicate the leader's latest log entry (overwrite any stale uncommitted entry
			// from an earlier term) and advance committed state strictly from leader's CommittedSeq.
			if m.Seq > 0 && m.Seq >= n.committedSeq && (m.Term > n.logTerm || (m.Term == n.logTerm && m.Seq >= n.logSeq)) {
				n.logSeq = m.Seq
				n.logTerm = m.Term
				n.logVal = m.Val
			}
			if m.CommittedSeq > n.committedSeq {
				n.committedSeq = m.CommittedSeq
				n.committedVal = m.CommittedVal
				if n.committedSeq > n.logSeq {
					n.logSeq = n.committedSeq
					n.logTerm = m.Term
					n.logVal = n.committedVal
				}
			}
			replyTo = env.From
			reply = &dstMsg{
				Kind:      msgHBAck,
				Term:      n.term,
				Round:     m.Round,
				ReqSentAt: m.ReqSentAt,
				Seq:       m.Seq,
				Val:       m.Val,
			}
		}

	case msgHBAck:
		if n.role == roleLeader && m.Term == n.term {
			acks := n.hbAcks[m.Round]
			if acks != nil {
				acks[env.From] = true
				if len(acks) >= 2 {
					// Raft §5.4.2: once a majority acknowledges this term's heartbeat carrying
					// a current-term entry (n.logTerm == n.term), it is safely committed.
					if m.Seq > n.committedSeq && n.logTerm == n.term {
						n.committedSeq = m.Seq
						n.committedVal = m.Val
						n.cluster.recordCommit(m.Seq, m.Val)
					}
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

	case msgAppendReq:
		if m.Term == n.term {
			n.role = roleFollower
			n.lastHeard = now
			// Store uncommitted proposal in durable log without promoting to committedSeq.
			if m.Seq > n.committedSeq && (m.Term > n.logTerm || (m.Term == n.logTerm && m.Seq >= n.logSeq)) {
				n.logSeq = m.Seq
				n.logTerm = m.Term
				n.logVal = m.Val
			}
			if m.CommittedSeq > n.committedSeq {
				n.committedSeq = m.CommittedSeq
				n.committedVal = m.CommittedVal
			}
			replyTo = env.From
			reply = &dstMsg{Kind: msgAppendAck, Term: n.term, Seq: m.Seq, Val: m.Val}
		}

	case msgAppendAck:
		if n.role == roleLeader && m.Term == n.term {
			acks := n.appendAcks[m.Seq]
			if acks != nil {
				acks[env.From] = true
				if len(acks) >= 2 {
					val := n.pendingWrites[m.Seq]
					delete(n.pendingWrites, m.Seq)
					delete(n.appendAcks, m.Seq)
					if m.Seq > n.committedSeq {
						n.committedSeq = m.Seq
						n.committedVal = val
					}
					n.cluster.recordCommit(m.Seq, val)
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

func (c *dstCluster) recordCommit(seq, val int) {
	c.histMu.Lock()
	defer c.histMu.Unlock()
	if prev, ok := c.committedVals[seq]; ok && prev != val {
		if c.commitConflictErr == "" {
			c.commitConflictErr = fmt.Sprintf("conflicting committed values for seq=%d: existing val=%d, new val=%d", seq, prev, val)
		}
		return
	}
	if seq > c.maxCommitted {
		c.maxCommitted = seq
	}
	c.committedVals[seq] = val
}

func (c *dstCluster) submitWrite(id sim.NodeID, val int) string {
	if c.net.IsCrashed(id) {
		return "crashed"
	}
	n := c.nodes[id]
	n.mu.Lock()
	if n.role != roleLeader {
		n.mu.Unlock()
		return "not_leader"
	}
	if n.nextWriteSeq < n.logSeq {
		n.nextWriteSeq = n.logSeq
	}
	if n.nextWriteSeq < n.committedSeq {
		n.nextWriteSeq = n.committedSeq
	}
	n.nextWriteSeq++
	seq := n.nextWriteSeq
	n.logSeq = seq
	n.logTerm = n.term
	n.logVal = val
	n.pendingWrites[seq] = val
	n.appendAcks[seq] = map[sim.NodeID]bool{n.id: true}
	msg := dstMsg{
		Kind:         msgAppendReq,
		Term:         n.term,
		LogTerm:      n.term,
		Seq:          seq,
		Val:          val,
		CommittedSeq: n.committedSeq,
		CommittedVal: n.committedVal,
	}
	ep := n.ep
	n.mu.Unlock()

	for _, peer := range n.peers {
		ep.Send(peer, msg)
	}
	c.net.Settle()
	return fmt.Sprintf("proposed(seq=%d,val=%d)", seq, val)
}

func (c *dstCluster) leaseRead(id sim.NodeID) string {
	if c.net.IsCrashed(id) {
		return "crashed"
	}
	n := c.nodes[id]
	n.mu.Lock()
	now := time.Now()
	if n.role != roleLeader || !now.Before(n.leaseUntil) {
		n.mu.Unlock()
		return "no_lease"
	}
	gotSeq := n.committedSeq
	gotVal := n.committedVal
	term := n.term
	n.mu.Unlock()

	c.histMu.Lock()
	wantMinSeq := c.maxCommitted
	wantVal, hasVal := c.committedVals[gotSeq]
	if gotSeq < wantMinSeq && c.staleReadErr == "" {
		c.staleReadErr = fmt.Sprintf("stale leader lease read on %s (term %d): got seq=%d val=%d, cluster already committed seq=%d",
			id, term, gotSeq, gotVal, wantMinSeq)
	} else if gotSeq > 0 && hasVal && gotVal != wantVal && c.staleReadErr == "" {
		c.staleReadErr = fmt.Sprintf("corrupted committed value on %s (term %d): seq=%d got val=%d want %d",
			id, term, gotSeq, gotVal, wantVal)
	}
	c.histMu.Unlock()
	return fmt.Sprintf("read(seq=%d,val=%d)", gotSeq, gotVal)
}

func (c *dstCluster) checkSafety() error {
	now := time.Now()
	activeLeases := 0
	var leaseHolders []string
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
		n.mu.Unlock()
	}
	if activeLeases > 1 {
		return fmt.Errorf("split-brain dual active read leases: %s\n--- network trace ---\n%s",
			strings.Join(leaseHolders, ", "), c.net.FormatTrace())
	}

	c.histMu.Lock()
	dual := c.dualLeaseErr
	conflict := c.commitConflictErr
	stale := c.staleReadErr
	c.histMu.Unlock()
	if dual != "" {
		return fmt.Errorf("%s\n--- network trace ---\n%s", dual, c.net.FormatTrace())
	}
	if conflict != "" {
		return fmt.Errorf("%s\n--- network trace ---\n%s", conflict, c.net.FormatTrace())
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
			st := c.net.Stats()
			c.histMu.Lock()
			committed := c.maxCommitted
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
			t.TargetNamed("committed", float64(committed))
			t.TargetNamed("max_term", float64(maxTerm))
			t.TargetNamed("leaders", float64(leaderCount))
			t.Classify("dst:had_commit", committed > 0)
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

// TestE2EDSTLeaderLeaseKVPasses verifies that anchoring leader read leases to heartbeat
// send time (req.SentAt) combined with follower durable lease promises preserves single-lease
// and linearizable read safety across asymmetric partitions, message delays/drops/duplicates,
// and node crash/restarts.
func TestE2EDSTLeaderLeaseKVPasses(t *testing.T) {
	// 1. Direct regression for premature vote / dual-lease schedule when a follower has an
	//    active lease promise to n0 while n1 times out and starts term 2.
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

	// 1b. Direct regression for Raft §5.4.1 up-to-date (LogTerm, LogSeq) vote check:
	//     n0 proposes (seq=1, logTerm=1, val=11) while isolated then crashes; n1 elects in
	//     term 2 with n2 and commits (seq=1, logTerm=2, val=22); n1 crashes and n0 restarts.
	//     n2 MUST reject n0's stale (logTerm=1, seq=1) VoteReq despite equal seq=1.
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			c := newDSTCluster(false)
			ht.Cleanup(c.close)

			deliverKind := func(from, to sim.NodeID, kind dstMsgKind) bool {
				c.net.Settle()
				for _, env := range c.net.DeliverableOnLink(from, to) {
					if env.Payload.Kind == kind {
						_, ok := c.net.Deliver(env.ID)
						return ok
					}
				}
				return false
			}
			nodeRoleOf := func(id sim.NodeID) nodeRole {
				n := c.nodes[id]
				n.mu.Lock()
				defer n.mu.Unlock()
				return n.role
			}

			c.net.Isolate("n0")
			if res := c.submitWrite("n0", 11); res != "proposed(seq=1,val=11)" {
				ht.Fatalf("expected n0 to propose seq=1 val=11, got %q", res)
			}
			c.net.Crash("n0")

			// n1 (600ms timeout) elects term 2 with n2 and commits (seq=1, logTerm=2, val=22).
			c.net.Advance(800 * time.Millisecond)
			if !deliverKind("n1", "n2", msgVoteReq) || !deliverKind("n2", "n1", msgVoteResp) {
				ht.Fatalf("expected n1 to receive term-2 vote from n2")
			}
			if nodeRoleOf("n1") != roleLeader {
				ht.Fatalf("expected n1 to become term-2 leader")
			}
			if res := c.submitWrite("n1", 22); res != "proposed(seq=1,val=22)" {
				ht.Fatalf("expected n1 to propose seq=1 val=22, got %q", res)
			}
			if !deliverKind("n1", "n2", msgAppendReq) || !deliverKind("n2", "n1", msgAppendAck) {
				ht.Fatalf("expected n2 to ack n1's AppendReq for seq=1 val=22")
			}
			c.histMu.Lock()
			gotCommitted := c.committedVals[1]
			c.histMu.Unlock()
			if gotCommitted != 22 {
				ht.Fatalf("expected committedVals[1]==22, got %d", gotCommitted)
			}

			// Crash n1, heal & restart n0 (durable logTerm=1, seq=1, val=11).
			// Deliver n0's VoteReq to n2 (logTerm=2, seq=1, val=22): n2 must deny vote!
			c.net.Crash("n1")
			c.net.HealAll()
			c.net.Restart("n0")
			c.net.Advance(1000 * time.Millisecond)
			if !deliverKind("n0", "n2", msgVoteReq) || !deliverKind("n2", "n0", msgVoteResp) {
				ht.Fatalf("expected n0->n2 VoteReq/VoteResp exchange")
			}
			if nodeRoleOf("n0") == roleLeader {
				ht.Fatalf("stale n0 (logTerm=1, seq=1) must NOT win election over n2 (logTerm=2, seq=1)")
			}
			if err := c.checkSafety(); err != nil {
				ht.Fatalf("fixed cluster violated Raft §5.4.1 committed value safety: %v", err)
			}
		})
	}, homun.WithChecks(1), homun.WithSeed(1), homun.WithNoCache())

	// 1c. Direct regression for Raft §5.4.2 competing old-term entry commit safety:
	//     n0 holds uncommitted (seq=1, logTerm=1, val=11), n1 holds uncommitted (seq=1, logTerm=2, val=22),
	//     n0 wins term 3 with n2, stamps logTerm=3, and commits (seq=1, val=11). When n1 restarts and
	//     requests term-4 votes from n0 (with n2 isolated), n0 MUST reject n1 so seq=1 is never overwritten.
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			c := newDSTCluster(false)
			ht.Cleanup(c.close)

			deliverKind := func(from, to sim.NodeID, kind dstMsgKind) bool {
				c.net.Settle()
				for _, env := range c.net.DeliverableOnLink(from, to) {
					if env.Payload.Kind == kind {
						_, ok := c.net.Deliver(env.ID)
						return ok
					}
				}
				return false
			}
			dropKind := func(from, to sim.NodeID, kind dstMsgKind) {
				c.net.Settle()
				for _, env := range c.net.PendingOnLink(from, to) {
					if env.Payload.Kind == kind {
						c.net.Drop(env.ID)
					}
				}
			}
			nodeRoleOf := func(id sim.NodeID) nodeRole {
				n := c.nodes[id]
				n.mu.Lock()
				defer n.mu.Unlock()
				return n.role
			}

			// Step 1: Isolate n0, propose (seq=1, logTerm=1, val=11) only on n0, crash/restart n0.
			dropKind("n0", "n2", msgHeartbeat)
			dropKind("n0", "n1", msgHeartbeat)
			c.net.Isolate("n0")
			if res := c.submitWrite("n0", 11); res != "proposed(seq=1,val=11)" {
				ht.Fatalf("expected n0 to propose val=11, got %q", res)
			}
			c.net.Crash("n0")
			c.net.Restart("n0")

			// Step 2: n1 wins term 2 from n2, proposes (seq=1, logTerm=2, val=22) only on n1, crashes.
			c.net.Advance(800 * time.Millisecond)
			if !deliverKind("n1", "n2", msgVoteReq) || !deliverKind("n2", "n1", msgVoteResp) {
				ht.Fatalf("expected n1 to win term 2 from n2")
			}
			if nodeRoleOf("n1") != roleLeader {
				ht.Fatalf("expected n1 to be leader in term 2")
			}
			if res := c.submitWrite("n1", 22); res != "proposed(seq=1,val=22)" {
				ht.Fatalf("expected n1 to propose val=22, got %q", res)
			}
			c.net.Crash("n1")

			// Step 3: HealAll, n0 wins term 3 from n2, commits (seq=1, val=11) via HB ACK, serves lease read 11.
			c.net.HealAll()
			c.net.Advance(1000 * time.Millisecond)
			for range 2 {
				deliverKind("n0", "n2", msgVoteReq)
				deliverKind("n2", "n0", msgVoteResp)
			}
			if nodeRoleOf("n0") != roleLeader {
				ht.Fatalf("expected n0 to win term 3 from n2")
			}
			if !deliverKind("n0", "n2", msgHeartbeat) || !deliverKind("n2", "n0", msgHBAck) {
				ht.Fatalf("expected n0<->n2 HB/HBAck in term 3")
			}
			if got := c.leaseRead("n0"); got != "read(seq=1,val=11)" {
				ht.Fatalf("expected n0 leaseRead to return read(seq=1,val=11), got %q", got)
			}

			// Step 4: Isolate n2, restart n1 (durable logTerm=2, seq=1, val=22), drop n0->n1 HB,
			// advance past n0's lease window and let n1 request term-4 votes from n0.
			c.net.Isolate("n2")
			c.net.Restart("n1")
			dropKind("n0", "n1", msgHeartbeat)
			c.net.Advance(1400 * time.Millisecond)
			for range 3 {
				dropKind("n0", "n1", msgHeartbeat)
				deliverKind("n1", "n0", msgVoteReq)
				deliverKind("n0", "n1", msgVoteResp)
			}
			if nodeRoleOf("n1") == roleLeader {
				ht.Fatalf("n1 (uncommitted logTerm=2, val=22) must NOT win election over n0 (committed logTerm=3, val=11)")
			}
			c.histMu.Lock()
			gotCommitted := c.committedVals[1]
			c.histMu.Unlock()
			if gotCommitted != 11 {
				ht.Fatalf("expected committedVals[1] to remain 11, got %d", gotCommitted)
			}
			if err := c.checkSafety(); err != nil {
				ht.Fatalf("fixed cluster violated Raft §5.4.2 safety: %v", err)
			}
		})
	}, homun.WithChecks(1), homun.WithSeed(1), homun.WithNoCache())

	// 2. Randomized DST over 120 checks verifying non-vacuous commits & faults and 0 safety violations.
	cfg := buildDSTClusterConfig(false)
	baseAfter := cfg.AfterStep
	cfg.AfterStep = func(ht *homun.T, c *dstCluster, m struct{}) {
		baseAfter(ht, c, m)
		st := c.net.Stats()
		c.histMu.Lock()
		committed := c.maxCommitted
		c.histMu.Unlock()
		ht.Cover("dst:had_commit", 5.0, committed > 0)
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
		}, homun.WithChecks(400), homun.WithSeed(7), homun.WithNoCache(), homun.WithPropID("e2e_dst_leader_lease_buggy"))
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
	cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestE2EDSTLeaderLeaseKVCatchesAckTimeBug$")
	cmd.Env = sanitizedDSTSubprocessEnv("HOMUN_E2E_DST_BUGGY_SUBPROC=1", "CI=true")
	outBytes, err := cmd.CombinedOutput()
	out := string(outBytes)
	if err == nil {
		t.Fatalf("expected randomized DST to catch buggy ack-time lease cluster, but subprocess passed:\n%s", out)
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
