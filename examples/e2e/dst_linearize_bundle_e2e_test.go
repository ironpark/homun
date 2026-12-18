package e2e_test

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sim"
	"github.com/ironpark/homun/stateful"
)

// ============================================================================
// End-to-End Example 5: Full DST + Linearizability + Virtual Disk Bundle
//
// Demonstrates "Deterministic Jepsen" combining:
//   - sim.Network[repMsg] inside homun.SyncTest (asymmetric cuts, delays, drops, crash/restart)
//   - Per-replica sim.Disk WAL durability (Clock: net.Elapsed, PowerLoss on crash, recovery on restart)
//   - Async overlapping multi-client writes/reads verified purely by stateful.History[repKVModel]
//     (zero hand-written safety checker; unresolved writes explore applied/unapplied branches;
//     unresolved reads are filtered cleanly with remapped diagnostic indices)
//   - stateful.Config.Final invoking history.Check(t, nil) once after quiescence
//   - Automatic homun.trace.v1 kind="bundle" JSON export combining dst + linearize (clock="virtual")
//     + disks (n0, n1, n2) ready for `homun ui`
// ============================================================================

type repKVModel struct {
	kv map[string]int
}

func newRepKVModel() repKVModel {
	return repKVModel{kv: make(map[string]int)}
}

func cloneRepKVModel(m repKVModel) repKVModel {
	return repKVModel{kv: maps.Clone(m.kv)}
}

func equalRepKVModel(a, b repKVModel) bool {
	return maps.Equal(a.kv, b.kv)
}

func hashRepKVModel(m repKVModel) uint64 {
	var h uint64 = 14695981039346656037
	keys := make([]string, 0, len(m.kv))
	for k := range m.kv {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		for i := 0; i < len(k); i++ {
			h ^= uint64(k[i])
			h *= 1099511628211
		}
		h ^= uint64(m.kv[k])
		h *= 1099511628211
	}
	return h
}

type repMsgKind uint8

const (
	repClientWrite repMsgKind = iota + 1
	repAppend
	repAppendAck
	repClientWriteResp
	repClientRead
	repReadBarrier
	repReadBarrierAck
	repClientReadResp
)

type repMsg struct {
	Kind      repMsgKind
	ReqID     int
	Client    int
	Key       string
	Val       int
	LogIndex  int
	OK        bool
	FromRead  bool
	CommitIdx int
}

type repLogEntry struct {
	Index int
	ReqID int
	Key   string
	Val   int
}

type repNode struct {
	id        sim.NodeID
	disk      *sim.Disk
	log       []repLogEntry // 1-indexed via Index == pos+1
	commitIdx int
	state     map[string]int

	// Primary-only in-memory tracking (lost on crash; rebuilt from durable log on restart).
	acks      map[int]map[sim.NodeID]bool // logIndex -> acked replicas
	reqClient map[int]int                 // reqID -> clientID
	reqKey    map[int]string
	reqVal    map[int]int
	reqIndex  map[int]int // logIndex -> reqID
	seenReq   map[int]bool
	ackedReq  map[int]bool
	pendingRd map[int]struct {
		client int
		key    string
	}
	rdBarriers map[int]map[sim.NodeID]bool
}

func encodeRepWALEntry(e repLogEntry) []byte {
	var body bytes.Buffer
	var hdr [14]byte
	binary.LittleEndian.PutUint32(hdr[0:4], uint32(e.Index))
	binary.LittleEndian.PutUint32(hdr[4:8], uint32(e.ReqID))
	binary.LittleEndian.PutUint32(hdr[8:12], uint32(e.Val))
	binary.LittleEndian.PutUint16(hdr[12:14], uint16(len(e.Key)))
	body.Write(hdr[:])
	body.WriteString(e.Key)
	var crc [4]byte
	binary.LittleEndian.PutUint32(crc[:], crc32.ChecksumIEEE(body.Bytes()))
	body.Write(crc[:])
	return body.Bytes()
}

func decodeRepWAL(raw []byte) []repLogEntry {
	var out []repLogEntry
	pos := 0
	for pos+14 <= len(raw) {
		klen := int(binary.LittleEndian.Uint16(raw[pos+12 : pos+14]))
		frameLen := 14 + klen + 4
		if pos+frameLen > len(raw) {
			break
		}
		payload := raw[pos : pos+14+klen]
		wantCRC := binary.LittleEndian.Uint32(raw[pos+14+klen : pos+frameLen])
		if crc32.ChecksumIEEE(payload) != wantCRC {
			break
		}
		out = append(out, repLogEntry{
			Index: int(binary.LittleEndian.Uint32(raw[pos : pos+4])),
			ReqID: int(binary.LittleEndian.Uint32(raw[pos+4 : pos+8])),
			Val:   int(binary.LittleEndian.Uint32(raw[pos+8 : pos+12])),
			Key:   string(raw[pos+14 : pos+14+klen]),
		})
		pos += frameLen
	}
	return out
}

func (n *repNode) recoverFromDisk() {
	n.log = nil
	n.state = make(map[string]int)
	n.commitIdx = 0
	n.acks = make(map[int]map[sim.NodeID]bool)
	n.reqClient = make(map[int]int)
	n.reqKey = make(map[int]string)
	n.reqVal = make(map[int]int)
	n.reqIndex = make(map[int]int)
	n.seenReq = make(map[int]bool)
	n.ackedReq = make(map[int]bool)
	n.pendingRd = make(map[int]struct {
		client int
		key    string
	})
	n.rdBarriers = make(map[int]map[sim.NodeID]bool)

	raw, err := n.disk.ReadFile("wal.log")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return
		}
		return
	}
	entries := decodeRepWAL(raw)
	for _, e := range entries {
		if e.Index == len(n.log)+1 {
			n.log = append(n.log, e)
			n.seenReq[e.ReqID] = true
		}
	}
	// Apply persisted log entries up to previously durable commit marker if present.
	if cmRaw, err := n.disk.ReadFile("commit.dat"); err == nil && len(cmRaw) == 4 {
		cm := int(binary.LittleEndian.Uint32(cmRaw))
		if cm > len(n.log) {
			cm = len(n.log)
		}
		n.commitIdx = cm
		for i := 0; i < cm; i++ {
			n.state[n.log[i].Key] = n.log[i].Val
			n.ackedReq[n.log[i].ReqID] = true
		}
	}
}

func (n *repNode) persistLogEntry(e repLogEntry) bool {
	f, err := n.disk.OpenFile("wal.log", os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o644)
	if err != nil {
		return false
	}
	if _, err := f.Write(encodeRepWALEntry(e)); err != nil {
		_ = f.Close()
		return false
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return false
	}
	_ = f.Close()
	if err := n.disk.SyncDir("."); err != nil {
		return false
	}
	return true
}

func (n *repNode) persistCommitIdx(idx int) {
	if idx <= n.commitIdx {
		return
	}
	for i := n.commitIdx; i < idx && i < len(n.log); i++ {
		n.state[n.log[i].Key] = n.log[i].Val
	}
	n.commitIdx = min(idx, len(n.log))
	var buf [4]byte
	binary.LittleEndian.PutUint32(buf[:], uint32(n.commitIdx))
	f, err := n.disk.OpenFile("commit.dat", os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return
	}
	_, _ = f.Write(buf[:])
	_ = f.Sync()
	_ = f.Close()
	_ = n.disk.SyncDir(".")
}

type repPendingOp struct {
	opID   stateful.OpID
	isRead bool
	key    string
	val    int
	done   bool
}

type repCluster struct {
	net              *sim.Network[repMsg]
	nodes            map[sim.NodeID]*repNode
	replicas         []sim.NodeID
	history          *stateful.History[repKVModel]
	bugStaleFollower bool
	nextReqID        int
	pending          map[int]*repPendingOp
	inFlightCount    int
	sawOverlap       bool
	completedWrites  int
	completedReads   int
	diskPowerLosses  int
}

func newRepCluster(bugStaleFollower bool) *repCluster {
	replicas := []sim.NodeID{"n0", "n1", "n2"}
	allNodes := []sim.NodeID{"client", "n0", "n1", "n2"}

	c := &repCluster{
		nodes:            make(map[sim.NodeID]*repNode, len(replicas)),
		replicas:         replicas,
		bugStaleFollower: bugStaleFollower,
		pending:          make(map[int]*repPendingOp),
	}

	c.net = sim.New(sim.Config[repMsg]{
		Nodes: allNodes,
		Deliver: func(env sim.Envelope[repMsg]) {
			c.onDeliver(env)
		},
		OnCrash: func(id sim.NodeID) {
			if nd, ok := c.nodes[id]; ok {
				nd.disk.PowerLoss(sim.CrashPlan{})
				c.diskPowerLosses++
			}
		},
		OnRestart: func(id sim.NodeID) {
			if nd, ok := c.nodes[id]; ok {
				nd.recoverFromDisk()
			}
		},
	})

	for _, id := range replicas {
		d := sim.NewDisk(sim.DiskConfig{
			SectorSize: 16,
			Clock:      c.net.Elapsed,
		})
		nd := &repNode{id: id, disk: d}
		nd.recoverFromDisk()
		c.nodes[id] = nd
	}

	c.history = stateful.NewHistory(stateful.HistoryConfig[repKVModel]{
		InitModel:  newRepKVModel(),
		CloneModel: cloneRepKVModel,
		EqualModel: equalRepKVModel,
		HashModel:  hashRepKVModel,
		Now:        c.net.Elapsed,
	})

	c.net.Settle()
	return c
}

func (c *repCluster) submitWrite(client int, key string, val int) string {
	c.nextReqID++
	reqID := c.nextReqID
	if c.inFlightCount > 0 {
		c.sawOverlap = true
	}
	c.inFlightCount++
	k, v := key, val
	opID := c.history.Call(client, fmt.Sprintf("Put(%q,%d)", k, v), func(m *repKVModel) error {
		m.kv[k] = v
		return nil
	})
	c.pending[reqID] = &repPendingOp{opID: opID, key: k, val: v}
	c.net.Send("client", "n0", repMsg{
		Kind:   repClientWrite,
		ReqID:  reqID,
		Client: client,
		Key:    k,
		Val:    v,
	})
	c.net.Settle()
	return fmt.Sprintf("req#%d", reqID)
}

func (c *repCluster) submitRead(client int, target sim.NodeID, key string) string {
	c.nextReqID++
	reqID := c.nextReqID
	if c.inFlightCount > 0 {
		c.sawOverlap = true
	}
	c.inFlightCount++
	opID := c.history.Call(client, fmt.Sprintf("Get(%q)@%s", key, target), nil)
	c.pending[reqID] = &repPendingOp{opID: opID, isRead: true, key: key}
	c.net.Send("client", target, repMsg{
		Kind:   repClientRead,
		ReqID:  reqID,
		Client: client,
		Key:    key,
	})
	c.net.Settle()
	return fmt.Sprintf("req#%d", reqID)
}

func (c *repCluster) onDeliver(env sim.Envelope[repMsg]) {
	msg := env.Payload
	if env.To == "client" {
		p, ok := c.pending[msg.ReqID]
		if !ok || p.done {
			return
		}
		p.done = true
		c.inFlightCount--
		switch msg.Kind {
		case repClientWriteResp:
			if msg.OK {
				k, v := p.key, p.val
				c.completedWrites++
				c.history.Return(p.opID, stateful.Observe("ok", func(m *repKVModel) error {
					m.kv[k] = v
					return nil
				}))
			} else {
				c.history.Return(p.opID, stateful.Observe[repKVModel]("rejected", nil))
			}
		case repClientReadResp:
			if msg.OK {
				k, got := p.key, msg.Val
				c.completedReads++
				c.history.Return(p.opID, stateful.Observe(fmt.Sprintf("%d", got), func(m *repKVModel) error {
					if m.kv[k] != got {
						return fmt.Errorf("stale/invalid read key=%q: got %d, want %d", k, got, m.kv[k])
					}
					return nil
				}))
			} else {
				c.history.Return(p.opID, stateful.Observe[repKVModel]("not-leader", nil))
			}
		}
		return
	}

	nd := c.nodes[env.To]
	if nd == nil {
		return
	}

	switch msg.Kind {
	case repClientWrite:
		if env.To != "n0" {
			c.net.Send(env.To, "client", repMsg{Kind: repClientWriteResp, ReqID: msg.ReqID, OK: false})
			return
		}
		// Deduplicate retransmitted/duplicated client writes by reqID (both committed and in-flight).
		if nd.ackedReq[msg.ReqID] {
			c.net.Send("n0", "client", repMsg{Kind: repClientWriteResp, ReqID: msg.ReqID, OK: true})
			return
		}
		if nd.seenReq[msg.ReqID] {
			return
		}
		e := repLogEntry{Index: len(nd.log) + 1, ReqID: msg.ReqID, Key: msg.Key, Val: msg.Val}
		if !nd.persistLogEntry(e) {
			return
		}
		nd.seenReq[msg.ReqID] = true
		nd.log = append(nd.log, e)
		nd.acks[e.Index] = map[sim.NodeID]bool{"n0": true}
		nd.reqClient[msg.ReqID] = msg.Client
		nd.reqKey[msg.ReqID] = msg.Key
		nd.reqVal[msg.ReqID] = msg.Val
		nd.reqIndex[e.Index] = msg.ReqID
		for _, peer := range []sim.NodeID{"n1", "n2"} {
			c.net.Send("n0", peer, repMsg{
				Kind:      repAppend,
				ReqID:     msg.ReqID,
				Key:       e.Key,
				Val:       e.Val,
				LogIndex:  e.Index,
				CommitIdx: nd.commitIdx,
			})
		}

	case repAppend:
		if msg.LogIndex == len(nd.log)+1 {
			e := repLogEntry{Index: msg.LogIndex, ReqID: msg.ReqID, Key: msg.Key, Val: msg.Val}
			if !nd.persistLogEntry(e) {
				return
			}
			nd.log = append(nd.log, e)
		}
		if msg.CommitIdx > nd.commitIdx && msg.CommitIdx <= len(nd.log) {
			nd.persistCommitIdx(msg.CommitIdx)
		}
		if msg.LogIndex <= len(nd.log) {
			c.net.Send(env.To, "n0", repMsg{
				Kind:     repAppendAck,
				ReqID:    msg.ReqID,
				LogIndex: msg.LogIndex,
			})
		}

	case repAppendAck:
		if env.To != "n0" {
			return
		}
		if nd.acks[msg.LogIndex] == nil {
			nd.acks[msg.LogIndex] = map[sim.NodeID]bool{"n0": true}
		}
		nd.acks[msg.LogIndex][env.From] = true
		if len(nd.acks[msg.LogIndex]) >= 2 && msg.LogIndex > nd.commitIdx {
			// Commit contiguous prefix up to msg.LogIndex when every index has quorum.
			for idx := nd.commitIdx + 1; idx <= len(nd.log); idx++ {
				if len(nd.acks[idx]) < 2 {
					break
				}
				nd.persistCommitIdx(idx)
				reqID := nd.reqIndex[idx]
				if reqID != 0 && !nd.ackedReq[reqID] {
					nd.ackedReq[reqID] = true
					c.net.Send("n0", "client", repMsg{
						Kind:   repClientWriteResp,
						ReqID:  reqID,
						Client: nd.reqClient[reqID],
						OK:     true,
					})
				}
			}
		}

	case repClientRead:
		if env.To != "n0" {
			if c.bugStaleFollower {
				// Seeded bug: follower serves local disk-backed state directly without quorum!
				val := nd.state[msg.Key]
				c.net.Send(env.To, "client", repMsg{
					Kind:   repClientReadResp,
					ReqID:  msg.ReqID,
					Client: msg.Client,
					Key:    msg.Key,
					Val:    val,
					OK:     true,
				})
				return
			}
			c.net.Send(env.To, "client", repMsg{Kind: repClientReadResp, ReqID: msg.ReqID, OK: false})
			return
		}
		// Fixed primary confirms quorum reachability via ReadBarrier before replying.
		nd.pendingRd[msg.ReqID] = struct {
			client int
			key    string
		}{client: msg.Client, key: msg.Key}
		nd.rdBarriers[msg.ReqID] = map[sim.NodeID]bool{"n0": true}
		for _, peer := range []sim.NodeID{"n1", "n2"} {
			c.net.Send("n0", peer, repMsg{
				Kind:      repReadBarrier,
				ReqID:     msg.ReqID,
				CommitIdx: nd.commitIdx,
			})
		}

	case repReadBarrier:
		if msg.CommitIdx > nd.commitIdx && msg.CommitIdx <= len(nd.log) {
			nd.persistCommitIdx(msg.CommitIdx)
		}
		c.net.Send(env.To, "n0", repMsg{Kind: repReadBarrierAck, ReqID: msg.ReqID})

	case repReadBarrierAck:
		if env.To != "n0" {
			return
		}
		rd, ok := nd.pendingRd[msg.ReqID]
		if !ok {
			return
		}
		nd.rdBarriers[msg.ReqID][env.From] = true
		if len(nd.rdBarriers[msg.ReqID]) >= 2 {
			delete(nd.pendingRd, msg.ReqID)
			delete(nd.rdBarriers, msg.ReqID)
			c.net.Send("n0", "client", repMsg{
				Kind:   repClientReadResp,
				ReqID:  msg.ReqID,
				Client: rd.client,
				Key:    rd.key,
				Val:    nd.state[rd.key],
				OK:     true,
			})
		}
	}
}

func buildRepClusterConfig(bugStaleFollower bool) stateful.Config[*repCluster, struct{}] {
	allNodes := []sim.NodeID{"client", "n0", "n1", "n2"}
	faultCfg := sim.DefaultFaultConfig(allNodes, 25*time.Millisecond)
	faultCfg.DeliverDueWeight = 6
	faultCfg.AdvanceWeight = 2
	faultCfg.DeliverLinkWeight = 3
	faultCfg.DropLinkWeight = 1
	faultCfg.DuplicateLinkWeight = 1
	faultCfg.CutLinkWeight = 1
	faultCfg.HealLinkWeight = 2
	faultCfg.SetDelayWeight = 2
	faultCfg.CrashNodeWeight = 1
	faultCfg.RestartNodeWeight = 2

	type writeArg struct {
		Client int
		Key    string
		Val    int
	}
	type readArg struct {
		Client int
		Target int
		Key    string
	}
	keys := []string{"k1", "k2"}
	targets := []sim.NodeID{"n0", "n1", "n2"}

	actions := sim.Actions[*repCluster, struct{}, repMsg](
		func(c *repCluster) *sim.Network[repMsg] { return c.net },
		faultCfg,
	)
	actions = append(actions,
		stateful.StaticRule(
			"ClientWrite",
			5,
			homun.Custom(func(s *homun.Source) writeArg {
				return writeArg{
					Client: s.Draw(gen.IntRange(0, 2)),
					Key:    keys[s.Draw(gen.IntRange(0, len(keys)-1))],
					Val:    s.Draw(gen.IntRange(1, 3)),
				}
			}),
			func(c *repCluster, arg writeArg) string {
				return c.submitWrite(arg.Client, arg.Key, arg.Val)
			},
			func(_ *struct{}, _ writeArg, _ string) error { return nil },
			stateful.RuleOpts[struct{}, writeArg]{
				Format: func(arg writeArg) string {
					return fmt.Sprintf("ClientWrite(c%d, %q, %d)", arg.Client, arg.Key, arg.Val)
				},
			},
		),
		stateful.StaticRule(
			"ClientRead",
			5,
			homun.Custom(func(s *homun.Source) readArg {
				return readArg{
					Client: s.Draw(gen.IntRange(0, 2)),
					Target: s.Draw(gen.IntRange(0, len(targets)-1)),
					Key:    keys[s.Draw(gen.IntRange(0, len(keys)-1))],
				}
			}),
			func(c *repCluster, arg readArg) string {
				return c.submitRead(arg.Client, targets[arg.Target], arg.Key)
			},
			func(_ *struct{}, _ readArg, _ string) error { return nil },
			stateful.RuleOpts[struct{}, readArg]{
				Format: func(arg readArg) string {
					return fmt.Sprintf("ClientRead(c%d, %s, %q)", arg.Client, targets[arg.Target], arg.Key)
				},
			},
		),
	)

	return stateful.Config[*repCluster, struct{}]{
		MaxSteps: 45,
		NewSUT:   func() *repCluster { return newRepCluster(bugStaleFollower) },
		NewModel: func() struct{} { return struct{}{} },
		Actions:  actions,
		AfterStep: func(t *homun.T, c *repCluster, _ struct{}) {
			// Attach all 3 trace layers: sim.Network ("dst"), per-node sim.Disk ("disk:n*"),
			// and stateful.History ("linearize") -> automatically composes kind="bundle" JSON!
			c.net.AttachTrace(t, "Replicated KV DST + Disk + Linearizability")
			for _, id := range c.replicas {
				c.nodes[id].disk.AttachTrace(t, string(id))
			}
			c.history.AttachTrace(t, "Replicated KV Linearizability")
		},
		Final: func(t *homun.T, c *repCluster, _ struct{}) {
			// Settle and verify linearizability over the full async overlapping history.
			c.net.Settle()
			c.history.Check(t, nil)
		},
	}
}

func TestE2E_DSTLinearizeBundle_FixedPasses(t *testing.T) {
	// 1. Direct regression for in-flight DuplicateLink client write deduplication:
	//    duplicating ReqID=1 before commit and delivering it after ReqID=2 must never re-append ReqID=1.
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, func(ht *homun.T) {
			c := newRepCluster(false)
			c.submitWrite(0, "k1", 1) // ReqID=1 queued on client->n0
			envs := c.net.PendingOnLink("client", "n0")
			if len(envs) != 1 {
				ht.Fatalf("expected 1 pending msg on client->n0, got %d", len(envs))
			}
			dupEnv, ok := c.net.Duplicate(envs[0].ID)
			if !ok {
				ht.Fatal("Duplicate failed")
			}
			c.net.Deliver(envs[0].ID) // n0 appends Index 1 (ReqID=1, k1=1); not committed yet
			c.submitWrite(1, "k1", 2) // ReqID=2 queued on client->n0
			// Deliver ReqID=2 first, then deliver the duplicate of ReqID=1 while ReqID=1 is still in-flight!
			for _, e := range c.net.DeliverableOnLink("client", "n0") {
				if e.ID != dupEnv.ID {
					c.net.Deliver(e.ID)
				}
			}
			c.net.Deliver(dupEnv.ID)
			c.net.DeliverDue(64)
			c.submitRead(2, "n0", "k1")
			c.net.DeliverDue(64)
			c.submitRead(2, "n0", "k1")
			c.net.DeliverDue(64)
			c.history.Check(ht, nil)
		})
	}, homun.WithChecks(1), homun.WithSeed(1), homun.WithNoCache())

	// 2. Randomized DST + linearizability + non-vacuous coverage.
	cfg := buildRepClusterConfig(false)
	baseFinal := cfg.Final
	cfg.Final = func(ht *homun.T, c *repCluster, m struct{}) {
		baseFinal(ht, c, m)
		st := c.net.Stats()
		ht.Cover("dst_lin:overlap", 20.0, c.sawOverlap)
		ht.Cover("dst_lin:write_ack", 20.0, c.completedWrites > 0)
		ht.Cover("dst_lin:read_ok", 10.0, c.completedReads > 0)
		ht.Cover("dst_lin:net_fault", 40.0, st.Cuts+st.Dropped+st.Crashes > 0)
	}
	homun.Check(t, func(ht *homun.T) {
		homun.SyncTest(ht, stateful.Property(cfg))
	}, homun.WithChecks(80), homun.WithSeed(31), homun.WithNoCache(), homun.WithPropID("e2e_dst_lin_bundle_fixed"))
}

func TestE2E_DSTLinearizeBundle_BuggyConvergesExportsBundleAndReplays(t *testing.T) {
	if os.Getenv("HOMUN_E2E_DST_LIN_BUGGY") == "1" {
		cfg := buildRepClusterConfig(true)
		homun.Check(t, func(ht *homun.T) {
			homun.SyncTest(ht, stateful.Property(cfg))
		}, homun.WithChecks(200), homun.WithSeed(7), homun.WithNoCache(), homun.WithPropID("e2e_dst_lin_bundle_buggy"))
		return
	}
	if tok := os.Getenv("HOMUN_E2E_DST_LIN_REPLAY"); tok != "" {
		cfg := buildRepClusterConfig(true)
		homun.Replay(t, tok, func(ht *homun.T) {
			homun.SyncTest(ht, stateful.Property(cfg))
		}, homun.WithPropID("e2e_dst_lin_bundle_buggy"))
		return
	}

	dir := t.TempDir()
	jsonPath := filepath.Join(dir, "bundle.json")
	cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestE2E_DSTLinearizeBundle_BuggyConvergesExportsBundleAndReplays$")
	cmd.Env = sanitizedDSTSubprocessEnv(
		"HOMUN_E2E_DST_LIN_BUGGY=1",
		"HOMUN_TRACE_JSON="+jsonPath,
		"HOMUN_HTML_TIMELINE="+dir,
		"CI=true",
	)
	outBytes, err := cmd.CombinedOutput()
	out := string(outBytes)
	if err == nil {
		t.Fatalf("expected stale-follower bug to fail linearizability, but passed:\n%s", out)
	}
	if !strings.Contains(out, "status=converged") {
		t.Fatalf("expected status=converged, got:\n%s", out)
	}
	if !strings.Contains(out, "stateful:history:non_linearizable") || !strings.Contains(out, "BLOCKED") {
		t.Fatalf("expected non_linearizable + BLOCKED diagnostics, got:\n%s", out)
	}

	// Verify exported homun.trace.v1 kind="bundle" JSON contains dst + linearize (virtual clock) + 3 disks.
	rawJSON, rerr := os.ReadFile(jsonPath)
	if rerr != nil {
		t.Fatalf("read exported bundle.json: %v\noutput:\n%s", rerr, out)
	}
	var bundle struct {
		SchemaVersion int    `json:"schema_version"`
		Kind          string `json:"kind"`
		ReplayToken   string `json:"replay_token"`
		Failure       string `json:"failure"`
		DST           *struct {
			Nodes  []string          `json:"nodes"`
			Events []json.RawMessage `json:"events"`
		} `json:"dst"`
		Linearize *struct {
			Clock      string `json:"clock"`
			Verdict    string `json:"verdict"`
			Operations []struct {
				Idx      int            `json:"idx"`
				CallAt   *time.Duration `json:"call_at"`
				ReturnAt *time.Duration `json:"return_at"`
			} `json:"operations"`
			Blocked []struct {
				OpIdx int    `json:"op_idx"`
				Err   string `json:"err"`
			} `json:"blocked"`
		} `json:"linearize"`
		Disks []struct {
			Node     string `json:"node"`
			HasClock bool   `json:"has_clock"`
		} `json:"disks"`
	}
	if err := json.Unmarshal(rawJSON, &bundle); err != nil {
		t.Fatalf("unmarshal bundle.json: %v\n%s", err, string(rawJSON))
	}
	if bundle.SchemaVersion != 1 || bundle.Kind != "bundle" || !strings.HasPrefix(bundle.ReplayToken, "v1:") {
		t.Fatalf("unexpected bundle header: %+v", bundle)
	}
	if bundle.DST == nil || len(bundle.DST.Nodes) != 4 || len(bundle.DST.Events) == 0 {
		t.Fatalf("expected populated DST section, got %+v", bundle.DST)
	}
	if bundle.Linearize == nil || bundle.Linearize.Clock != "virtual" || bundle.Linearize.Verdict != "non-linearizable" || len(bundle.Linearize.Blocked) == 0 {
		t.Fatalf("expected virtual-clock non-linearizable section with Blocked ops, got %+v", bundle.Linearize)
	}
	for _, op := range bundle.Linearize.Operations {
		if op.CallAt == nil || op.ReturnAt == nil {
			t.Fatalf("expected call_at and return_at on virtual-clock op #%d", op.Idx)
		}
	}
	if len(bundle.Disks) != 3 || bundle.Disks[0].Node != "n0" || bundle.Disks[1].Node != "n1" || bundle.Disks[2].Node != "n2" || !bundle.Disks[0].HasClock {
		t.Fatalf("expected 3 sorted clocked disks [n0,n1,n2], got %+v", bundle.Disks)
	}

	// Verify HTML timeline was written as linearize HTML (priority 20 > dst 10).
	htmlFiles, _ := filepath.Glob(filepath.Join(dir, "*.html"))
	if len(htmlFiles) != 1 {
		t.Fatalf("expected 1 HTML timeline file, got %v", htmlFiles)
	}
	if htmlRaw, _ := os.ReadFile(htmlFiles[0]); !strings.Contains(string(htmlRaw), "Non-Linearizable") {
		t.Fatalf("expected linearize HTML timeline in %s", htmlFiles[0])
	}

	tokRe := regexp.MustCompile(`v1:[0-9a-f]+:[0-9]+:[0-9a-f]+:[0-9a-f]*`)
	tok := tokRe.FindString(out)
	if tok == "" {
		t.Fatalf("expected v1: replay token in output:\n%s", out)
	}

	// Replay stability: run strict Replay 3 times against the buggy cluster and verify identical failure.
	for run := 1; run <= 3; run++ {
		repCmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestE2E_DSTLinearizeBundle_BuggyConvergesExportsBundleAndReplays$")
		repCmd.Env = sanitizedDSTSubprocessEnv("HOMUN_E2E_DST_LIN_REPLAY="+tok, "CI=true")
		repOut, repErr := repCmd.CombinedOutput()
		if repErr == nil {
			t.Fatalf("replay run #%d: expected failure, got pass:\n%s", run, string(repOut))
		}
		if !strings.Contains(string(repOut), "stale/invalid read") || !strings.Contains(string(repOut), "BLOCKED") {
			t.Fatalf("replay run #%d: missing expected stale read/BLOCKED diagnostics:\n%s", run, string(repOut))
		}
	}

	// Strict Replay of the exact SAME token MUST PASS against the fixed cluster!
	fixedCfg := buildRepClusterConfig(false)
	homun.Replay(t, tok, func(ht *homun.T) {
		homun.SyncTest(ht, stateful.Property(fixedCfg))
	}, homun.WithPropID("e2e_dst_lin_bundle_buggy"))
}
