package e2e_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"hash/fnv"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

// ============================================================================
// End-to-End Example 1: Crash-Consistent CRC-Framed WAL + Checkpointed KV Engine
//
// Demonstrates combining:
//   - Call/Step rules (StaticRule / Rule) with CloneArgs slice isolation
//   - Fault-injection enums (0 = faultNone so shortlex shrinking strips faults)
//   - Targeted PBT (t.TargetNamed in AfterStep) driving deep WAL backlogs
//   - Concurrent linearizability verification (stateful.RunParallel)
//   - Quiescent crash + CRC WAL recovery verification via FinalSnapshot
// ============================================================================

var errDiskFull = errors.New("disk full (ENOSPC)")

type walFault uint8

const (
	faultNone        walFault = iota // choice 0: minimal shrink target
	faultTornTailCRC                 // power-loss corrupt partial frame at WAL tail
	faultENOSPC                      // storage rejects write cleanly without mutation
)

type walOp uint8

const (
	walOpPut   walOp = 1
	walOpDel   walOp = 2
	walOpBatch walOp = 3
)

type kvPair struct {
	Key string
	Val string
}

func encodeWALFrame(seq uint64, op walOp, key, val string) []byte {
	var body bytes.Buffer
	var hdr [13]byte
	binary.LittleEndian.PutUint64(hdr[0:8], seq)
	hdr[8] = byte(op)
	binary.LittleEndian.PutUint16(hdr[9:11], uint16(len(key)))
	binary.LittleEndian.PutUint16(hdr[11:13], uint16(len(val)))
	body.Write(hdr[:])
	body.WriteString(key)
	body.WriteString(val)
	sum := crc32.ChecksumIEEE(body.Bytes())
	var crcBuf [4]byte
	binary.LittleEndian.PutUint32(crcBuf[:], sum)
	body.Write(crcBuf[:])
	return body.Bytes()
}

func encodeWALBatchFrame(seq uint64, pairs []kvPair) []byte {
	var payload bytes.Buffer
	var countBuf [2]byte
	binary.LittleEndian.PutUint16(countBuf[:], uint16(len(pairs)))
	payload.Write(countBuf[:])
	for _, p := range pairs {
		var lens [4]byte
		binary.LittleEndian.PutUint16(lens[0:2], uint16(len(p.Key)))
		binary.LittleEndian.PutUint16(lens[2:4], uint16(len(p.Val)))
		payload.Write(lens[:])
		payload.WriteString(p.Key)
		payload.WriteString(p.Val)
	}
	return encodeWALFrame(seq, walOpBatch, "", payload.String())
}

func replayWALBytes(raw []byte, dst map[string]string) {
	pos := 0
	for pos+13 <= len(raw) {
		klen := int(binary.LittleEndian.Uint16(raw[pos+9 : pos+11]))
		vlen := int(binary.LittleEndian.Uint16(raw[pos+11 : pos+13]))
		frameLen := 13 + klen + vlen + 4
		if pos+frameLen > len(raw) {
			// Truncated/torn tail frame: stop recovery cleanly.
			break
		}
		payload := raw[pos : pos+13+klen+vlen]
		wantCRC := binary.LittleEndian.Uint32(raw[pos+13+klen+vlen : pos+frameLen])
		if crc32.ChecksumIEEE(payload) != wantCRC {
			// Corrupted tail frame CRC: stop recovery cleanly.
			break
		}
		op := walOp(raw[pos+8])
		key := string(raw[pos+13 : pos+13+klen])
		val := string(raw[pos+13+klen : pos+13+klen+vlen])
		switch op {
		case walOpPut:
			dst[key] = val
		case walOpDel:
			delete(dst, key)
		case walOpBatch:
			b := raw[pos+13+klen : pos+13+klen+vlen]
			if len(b) < 2 {
				return
			}
			cnt := int(binary.LittleEndian.Uint16(b[0:2]))
			off := 2
			for range cnt {
				if off+4 > len(b) {
					return
				}
				pk := int(binary.LittleEndian.Uint16(b[off : off+2]))
				pv := int(binary.LittleEndian.Uint16(b[off+2 : off+4]))
				off += 4
				if off+pk+pv > len(b) {
					return
				}
				dst[string(b[off:off+pk])] = string(b[off+pk : off+pk+pv])
				off += pk + pv
			}
		}
		pos += frameLen
	}
}

type walKVEngine struct {
	mu                              sync.Mutex
	bugTruncateBeforeCheckpointSync bool

	nextSeq     uint64
	mem         map[string]string
	volatileWAL []byte
	durableWAL  []byte
	tornTail    []byte // simulates a partial/corrupt tail write visible after power loss
	pendingSnap map[string]string
	durableSnap map[string]string
}

func newWALKVEngine(buggyCheckpoint bool) *walKVEngine {
	return &walKVEngine{
		bugTruncateBeforeCheckpointSync: buggyCheckpoint,
		mem:                             make(map[string]string),
		durableSnap:                     make(map[string]string),
	}
}

func (e *walKVEngine) Put(key, val string, fault walFault) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	switch fault {
	case faultENOSPC:
		return errDiskFull
	case faultTornTailCRC:
		// Simulate a crashed/torn tail write with corrupt CRC; in-memory state stays untouched.
		bad := encodeWALFrame(e.nextSeq+1, walOpPut, key, val)
		bad[len(bad)-1] ^= 0xff
		e.tornTail = bad[:max(4, len(bad)-2)]
		return errors.New("torn tail write")
	}
	e.nextSeq++
	e.mem[key] = val
	e.volatileWAL = append(e.volatileWAL, encodeWALFrame(e.nextSeq, walOpPut, key, val)...)
	return nil
}

func (e *walKVEngine) BatchPut(pairs []kvPair, fault walFault) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if fault == faultENOSPC {
		return errDiskFull
	}
	// Mutate caller's slice intentionally in-place if uncloned; RuleOpts.CloneArgs shields the model.
	for i := range pairs {
		pairs[i].Val = pairs[i].Val + ""
	}
	// Encode the entire batch as a single atomic CRC-protected WAL frame so a torn tail
	// can never commit half a batch on crash recovery.
	frame := encodeWALBatchFrame(e.nextSeq+1, pairs)
	if fault == faultTornTailCRC && len(frame) > 4 {
		e.tornTail = slices.Clone(frame[:len(frame)-3])
		return errors.New("torn batch write")
	}
	e.nextSeq++
	for _, p := range pairs {
		e.mem[p.Key] = p.Val
	}
	e.volatileWAL = append(e.volatileWAL, frame...)
	return nil
}

func (e *walKVEngine) Delete(key string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.nextSeq++
	delete(e.mem, key)
	e.volatileWAL = append(e.volatileWAL, encodeWALFrame(e.nextSeq, walOpDel, key, "")...)
}

func (e *walKVEngine) Get(key string) (string, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	v, ok := e.mem[key]
	return v, ok
}

func (e *walKVEngine) Fsync() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.pendingSnap != nil {
		e.durableSnap = maps.Clone(e.pendingSnap)
		e.pendingSnap = nil
	}
	if len(e.volatileWAL) > 0 {
		e.durableWAL = append(e.durableWAL, e.volatileWAL...)
		e.volatileWAL = nil
	}
	e.tornTail = nil
}

func (e *walKVEngine) Checkpoint() {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.bugTruncateBeforeCheckpointSync {
		// BUG: truncates durableWAL BEFORE fsyncing the new checkpoint snapshot to disk.
		// A crash before the next Fsync loses all entries committed since the prior checkpoint.
		e.pendingSnap = maps.Clone(e.mem)
		e.volatileWAL = nil
		e.durableWAL = nil
		e.tornTail = nil
		return
	}
	// Sound ordering: persist & sync checkpoint snapshot atomically BEFORE truncating WAL.
	e.durableSnap = maps.Clone(e.mem)
	e.pendingSnap = nil
	e.volatileWAL = nil
	e.durableWAL = nil
	e.tornTail = nil
}

// CrashAndRecover simulates sudden power loss (discarding volatileWAL & pendingSnap) and
// recovers state strictly from durableSnap + CRC-verified durableWAL frames (+ tornTail).
func (e *walKVEngine) CrashAndRecover() map[string]string {
	e.mu.Lock()
	defer e.mu.Unlock()
	recovered := maps.Clone(e.durableSnap)
	if recovered == nil {
		recovered = make(map[string]string)
	}
	diskWAL := make([]byte, 0, len(e.durableWAL)+len(e.tornTail))
	diskWAL = append(diskWAL, e.durableWAL...)
	diskWAL = append(diskWAL, e.tornTail...)
	replayWALBytes(diskWAL, recovered)
	return recovered
}

type walKVModel struct {
	mem             map[string]string
	durable         map[string]string
	unflushedFrames int
}

func newWALKVModel() walKVModel {
	return walKVModel{
		mem:     make(map[string]string),
		durable: make(map[string]string),
	}
}

func cloneWALKVModel(m walKVModel) walKVModel {
	return walKVModel{
		mem:             maps.Clone(m.mem),
		durable:         maps.Clone(m.durable),
		unflushedFrames: m.unflushedFrames,
	}
}

func equalWALKVModel(a, b walKVModel) bool {
	return a.unflushedFrames == b.unflushedFrames &&
		maps.Equal(a.mem, b.mem) &&
		maps.Equal(a.durable, b.durable)
}

func hashWALKVModel(m walKVModel) uint64 {
	h := fnv.New64a()
	var buf [8]byte
	binary.LittleEndian.PutUint64(buf[:], uint64(m.unflushedFrames))
	_, _ = h.Write(buf[:])
	for _, k := range slices.Sorted(maps.Keys(m.mem)) {
		_, _ = h.Write([]byte("m:" + k + "=" + m.mem[k] + ";"))
	}
	for _, k := range slices.Sorted(maps.Keys(m.durable)) {
		_, _ = h.Write([]byte("d:" + k + "=" + m.durable[k] + ";"))
	}
	return h.Sum64()
}

func buildWALKVParallelConfig(buggyCheckpoint bool) stateful.ParallelConfig[*walKVEngine, walKVModel] {
	keyGen := gen.OneOf("k1", "k2", "k3", "k4")
	valGen := gen.OneOf("v1", "v2", "v3")
	faultGen := gen.Weighted(
		gen.Weight(7, gen.Const(faultNone)),
		gen.Weight(2, gen.Const(faultTornTailCRC)),
		gen.Weight(1, gen.Const(faultENOSPC)),
	)

	type putArgs struct {
		Key   string
		Val   string
		Fault walFault
	}
	putArgsGen := homun.Custom(func(s *homun.Source) putArgs {
		return putArgs{
			Key:   s.Draw(keyGen),
			Val:   s.Draw(valGen),
			Fault: s.Draw(faultGen),
		}
	})

	type batchArgs struct {
		Pairs []kvPair
		Fault walFault
	}
	pairGen := homun.Custom(func(s *homun.Source) kvPair {
		return kvPair{Key: s.Draw(keyGen), Val: s.Draw(valGen)}
	})
	batchArgsGen := homun.Custom(func(s *homun.Source) batchArgs {
		return batchArgs{
			Pairs: s.Draw(gen.SliceOf(pairGen, 1, 3)),
			Fault: s.Draw(faultGen),
		}
	})

	type getRes struct {
		Val string
		OK  bool
	}

	return stateful.ParallelConfig[*walKVEngine, walKVModel]{
		Config: stateful.Config[*walKVEngine, walKVModel]{
			MaxSteps: 25,
			NewSUT:   func() *walKVEngine { return newWALKVEngine(buggyCheckpoint) },
			NewModel: newWALKVModel,
			Actions: []stateful.ActionSpec[*walKVEngine, walKVModel]{
				stateful.StaticRule("Put", 5, putArgsGen,
					func(sut *walKVEngine, a putArgs) error { return sut.Put(a.Key, a.Val, a.Fault) },
					func(m *walKVModel, a putArgs, err error) error {
						if a.Fault != faultNone {
							if err == nil {
								return fmt.Errorf("expected error for fault=%d", a.Fault)
							}
							return nil
						}
						if err != nil {
							return fmt.Errorf("unexpected put error: %v", err)
						}
						m.mem[a.Key] = a.Val
						m.unflushedFrames++
						return nil
					},
				),
				stateful.StaticRule("BatchPut", 3, batchArgsGen,
					func(sut *walKVEngine, a batchArgs) error { return sut.BatchPut(a.Pairs, a.Fault) },
					func(m *walKVModel, a batchArgs, err error) error {
						if a.Fault != faultNone {
							if err == nil {
								return fmt.Errorf("expected error for batch fault=%d", a.Fault)
							}
							return nil
						}
						if err != nil {
							return fmt.Errorf("unexpected batch error: %v", err)
						}
						for _, p := range a.Pairs {
							m.mem[p.Key] = p.Val
						}
						m.unflushedFrames += len(a.Pairs)
						return nil
					},
					stateful.RuleOpts[walKVModel, batchArgs]{
						CloneArgs: func(a batchArgs) batchArgs {
							return batchArgs{Pairs: slices.Clone(a.Pairs), Fault: a.Fault}
						},
					},
				),
				stateful.StaticRule("Delete", 2, keyGen,
					func(sut *walKVEngine, k string) struct{} { sut.Delete(k); return struct{}{} },
					func(m *walKVModel, k string, _ struct{}) error {
						delete(m.mem, k)
						m.unflushedFrames++
						return nil
					},
				),
				stateful.StaticRule("Get", 3, keyGen,
					func(sut *walKVEngine, k string) getRes {
						v, ok := sut.Get(k)
						return getRes{Val: v, OK: ok}
					},
					func(m *walKVModel, k string, got getRes) error {
						want, ok := m.mem[k]
						if got.OK != ok || (ok && got.Val != want) {
							return fmt.Errorf("Get(%q)=(%q,%v) want (%q,%v)", k, got.Val, got.OK, want, ok)
						}
						return nil
					},
				),
				stateful.StaticRule("Fsync", 3, gen.Const(struct{}{}),
					func(sut *walKVEngine, _ struct{}) struct{} { sut.Fsync(); return struct{}{} },
					func(m *walKVModel, _ struct{}, _ struct{}) error {
						m.durable = maps.Clone(m.mem)
						m.unflushedFrames = 0
						return nil
					},
				),
				stateful.StaticRule("Checkpoint", 2, gen.Const(struct{}{}),
					func(sut *walKVEngine, _ struct{}) struct{} { sut.Checkpoint(); return struct{}{} },
					func(m *walKVModel, _ struct{}, _ struct{}) error {
						m.durable = maps.Clone(m.mem)
						m.unflushedFrames = 0
						return nil
					},
				),
			},
			// Guide exploration toward deep uncommitted WAL backlogs and multi-key states.
			AfterStep: func(t *homun.T, _ *walKVEngine, m walKVModel) {
				t.TargetNamed("wal_backlog", float64(m.unflushedFrames))
				t.TargetNamed("live_keys", float64(len(m.mem)))
			},
		},
		Workers:          3,
		MaxPrefixSteps:   3,
		MaxParallelSteps: 3,
		ParallelRetries:  4,
		CloneModel:       cloneWALKVModel,
		EqualModel:       equalWALKVModel,
		HashModel:        hashWALKVModel,
		// Quiescent crash-recovery invariant: capture recovered disk state ONCE, then clone
		// finalM per DFS branch before applying the crash transition.
		FinalSnapshot: func(sut *walKVEngine) func(walKVModel) error {
			recovered := sut.CrashAndRecover()
			return func(finalM walKVModel) error {
				crashed := cloneWALKVModel(finalM)
				crashed.mem = maps.Clone(crashed.durable)
				if !maps.Equal(recovered, crashed.mem) {
					return fmt.Errorf("post-crash recovered=%v != durable model=%v", recovered, crashed.mem)
				}
				return nil
			}
		},
	}
}

func TestE2EWALCheckpointedEngine_CrashConsistent(t *testing.T) {
	cfg := buildWALKVParallelConfig(false)

	t.Run("sequential", func(t *testing.T) {
		seqCfg := cfg.Config
		seqCfg.CheckInvariant = func(sut *walKVEngine, m walKVModel) error {
			if got := sut.CrashAndRecover(); !maps.Equal(got, m.durable) {
				return fmt.Errorf("crash recovery mismatch: got=%v want=%v", got, m.durable)
			}
			return nil
		}
		stateful.Run(t, seqCfg, homun.WithChecks(40), homun.WithSeed(11))
	})

	t.Run("parallel_crash_recovery", func(t *testing.T) {
		stateful.RunParallel(t, cfg, homun.WithChecks(35), homun.WithSeed(17))
	})
}

func TestE2EWALCheckpointedEngine_CatchesUnfsyncedCheckpointBug(t *testing.T) {
	cfg := buildWALKVParallelConfig(true)
	res := homun.Run("e2e_wal_unfsynced_checkpoint", stateful.ParallelProperty(cfg),
		homun.WithChecks(80), homun.WithSeed(5), homun.WithMaxShrinks(250))
	if res.Passed {
		t.Fatal("expected homun to catch data loss from unfsynced checkpoint WAL truncation")
	}
	if res.MinChoices > res.OrigChoices {
		t.Fatalf("expected shrinking to not increase choices: orig=%d min=%d", res.OrigChoices, res.MinChoices)
	}
	if res.Replay == "" {
		t.Fatal("expected non-empty replay token for shrunk crash-recovery failure")
	}
}
