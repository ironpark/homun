package kvexample_test

import (
	"bytes"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

// ============================================================================
// Recipe 1: Cooperative yield gap (runtime.Gosched())
//
// Widening a narrow read-modify-write window with runtime.Gosched() exposes
// lost-update concurrency bugs reliably under -race (no unsynchronized memory
// access) so homun's parallel linearizability checker catches and shrinks them.
// ============================================================================

type ledgerStorage struct {
	mu        sync.Mutex
	protected bool
	nextID    int
	balances  map[string]int
}

func newLedgerStorage(protected bool) *ledgerStorage {
	return &ledgerStorage{
		protected: protected,
		nextID:    1,
		balances:  map[string]int{"acct-0": 0},
	}
}

func (s *ledgerStorage) Create(initial int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := fmt.Sprintf("acct-%d", s.nextID)
	s.nextID++
	s.balances[id] = initial
	return id
}

func (s *ledgerStorage) Deposit(id string, delta int) (int, bool) {
	if s.protected {
		s.mu.Lock()
		defer s.mu.Unlock()
		cur, ok := s.balances[id]
		if !ok {
			return 0, false
		}
		cur += delta
		s.balances[id] = cur
		return cur, true
	}

	// Buggy read-modify-write: lock released across read and write; runtime.Gosched()
	// yields cooperatively so concurrent callers reliably overlap in the gap.
	s.mu.Lock()
	cur, ok := s.balances[id]
	s.mu.Unlock()
	if !ok {
		return 0, false
	}
	runtime.Gosched()
	s.mu.Lock()
	next := cur + delta
	s.balances[id] = next
	s.mu.Unlock()
	return next, true
}

func (s *ledgerStorage) Balance(id string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.balances[id]
	return v, ok
}

func (s *ledgerStorage) Snapshot() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return maps.Clone(s.balances)
}

type ledgerModel struct {
	Accounts stateful.Bundle[string]
	Balances map[string]int
}

func newLedgerModel() ledgerModel {
	var m ledgerModel
	m.Accounts.Add("acct-0")
	m.Balances = map[string]int{"acct-0": 0}
	return m
}

func cloneLedgerModel(m ledgerModel) ledgerModel {
	return ledgerModel{
		Accounts: m.Accounts.Clone(),
		Balances: maps.Clone(m.Balances),
	}
}

func equalLedgerModel(a, b ledgerModel) bool {
	return a.Accounts.Equal(b.Accounts) && maps.Equal(a.Balances, b.Balances)
}

func hashLedgerModel(m ledgerModel) uint64 {
	h := fnv.New64a()
	for _, k := range slices.Sorted(maps.Keys(m.Balances)) {
		fmt.Fprintf(h, "%s=%d;", k, m.Balances[k])
	}
	return h.Sum64()
}

type ledgerRes struct {
	Val int
	OK  bool
}

func buildLedgerParallelConfig(protected bool) stateful.ParallelConfig[*ledgerStorage, ledgerModel] {
	return stateful.ParallelConfig[*ledgerStorage, ledgerModel]{
		Config: stateful.Config[*ledgerStorage, ledgerModel]{
			NewSUT:   func() *ledgerStorage { return newLedgerStorage(protected) },
			NewModel: newLedgerModel,
			Actions: []stateful.ActionSpec[*ledgerStorage, ledgerModel]{
				stateful.StaticRule("Create", 1, gen.IntRange(0, 5),
					func(sut *ledgerStorage, initBal int) string {
						return sut.Create(initBal)
					},
					func(m *ledgerModel, initBal int, id string) error {
						m.Accounts.Add(id)
						m.Balances[id] = initBal
						return nil
					},
				),
				stateful.BundleRule("Deposit", 4,
					func(m ledgerModel) stateful.Bundle[string] { return m.Accounts },
					func(id string, m ledgerModel) homun.Gen[int] { return gen.IntRange(1, 5) },
					func(sut *ledgerStorage, id string, delta int) ledgerRes {
						v, ok := sut.Deposit(id, delta)
						return ledgerRes{Val: v, OK: ok}
					},
					func(m *ledgerModel, id string, delta int, res ledgerRes) error {
						cur, ok := m.Balances[id]
						if res.OK != ok {
							return fmt.Errorf("Deposit(%s, %d) ok=%v want %v", id, delta, res.OK, ok)
						}
						if !ok {
							return nil
						}
						want := cur + delta
						if res.Val != want {
							return fmt.Errorf("Deposit(%s, %d) = %d, want %d", id, delta, res.Val, want)
						}
						m.Balances[id] = want
						return nil
					},
				),
				stateful.BundleRule("Balance", 2,
					func(m ledgerModel) stateful.Bundle[string] { return m.Accounts },
					nil,
					func(sut *ledgerStorage, id string, _ struct{}) ledgerRes {
						v, ok := sut.Balance(id)
						return ledgerRes{Val: v, OK: ok}
					},
					func(m *ledgerModel, id string, _ struct{}, res ledgerRes) error {
						want, ok := m.Balances[id]
						if res.OK != ok || (ok && res.Val != want) {
							return fmt.Errorf("Balance(%s) = (%d,%v), want (%d,%v)", id, res.Val, res.OK, want, ok)
						}
						return nil
					},
				),
			},
		},
		Workers:          2,
		MaxPrefixSteps:   0,
		MaxParallelSteps: 4,
		ParallelRetries:  8,
		ShrinkRetries:    25,
		CloneModel:       cloneLedgerModel,
		EqualModel:       equalLedgerModel,
		HashModel:        hashLedgerModel,
		FinalSnapshot: func(sut *ledgerStorage) func(ledgerModel) error {
			snap := sut.Snapshot()
			return func(finalM ledgerModel) error {
				if !maps.Equal(snap, finalM.Balances) {
					return fmt.Errorf("final balances %v != model %v", snap, finalM.Balances)
				}
				return nil
			}
		},
	}
}

func TestRecipeCooperativeYieldGapCatchesLostUpdate(t *testing.T) {
	res := homun.Run("recipe_yield_gap_buggy",
		stateful.ParallelProperty(buildLedgerParallelConfig(false)),
		homun.WithSeed(11),
		homun.WithChecks(30),
		homun.WithMaxShrinks(250),
	)
	if res.Passed {
		t.Fatal("expected cooperative yield gap to expose lost-update race")
	}
	if !strings.Contains(res.FailureSig, "non_linearizable") {
		t.Fatalf("expected non_linearizable failure signature, got %q\n%s", res.FailureSig, res.FailureReport)
	}
	if res.MinChoices > res.OrigChoices {
		t.Fatalf("expected shrinking not to increase choice count (%d -> %d)", res.OrigChoices, res.MinChoices)
	}
}

func TestRecipeCooperativeYieldGapProtectedPasses(t *testing.T) {
	cfg := buildLedgerParallelConfig(true)
	cfg.ParallelRetries = 4
	stateful.RunParallel(t, cfg, homun.WithChecks(20), homun.WithSeed(11))
}

// ============================================================================
// Recipe 2: Per-action fault injection (0 = FaultNone, 1 = FaultShortWrite, 2 = FaultDiskFull)
//
// Encoding FaultNone as 0 allows Choice-Tape shortlex shrinking to reduce all
// extraneous faults in non-failing steps to 0 and isolate the single failing fault.
// ============================================================================

type writeFault int

const (
	FaultNone       writeFault = 0
	FaultShortWrite writeFault = 1
	FaultDiskFull   writeFault = 2
)

func (f writeFault) String() string {
	switch f {
	case FaultNone:
		return "FaultNone"
	case FaultShortWrite:
		return "FaultShortWrite"
	case FaultDiskFull:
		return "FaultDiskFull"
	default:
		return fmt.Sprintf("writeFault(%d)", int(f))
	}
}

var errDiskFull = errors.New("disk full")

type appendLogStore struct {
	buggyShortWrite bool
	buf             []byte
}

func (s *appendLogStore) Append(payload []byte, fault writeFault) (int, error) {
	switch fault {
	case FaultNone:
		s.buf = append(s.buf, payload...)
		return len(payload), nil
	case FaultDiskFull:
		return 0, errDiskFull
	case FaultShortWrite:
		n := len(payload) / 2
		// Bug: on a non-empty log, forgets to truncate the unwritten tail payload[n:]
		// while still returning (n, io.ErrShortWrite).
		if s.buggyShortWrite && len(s.buf) > 0 && len(payload) >= 2 {
			s.buf = append(s.buf, payload...)
			return n, io.ErrShortWrite
		}
		s.buf = append(s.buf, payload[:n]...)
		return n, io.ErrShortWrite
	default:
		return 0, fmt.Errorf("unknown fault %v", fault)
	}
}

func (s *appendLogStore) ReadAll() []byte {
	return slices.Clone(s.buf)
}

type appendArgs struct {
	Payload []byte
	Fault   writeFault
}

type appendRes struct {
	N   int
	Err error
}

func buildFaultInjectionConfig(buggyShortWrite bool) stateful.Config[*appendLogStore, []byte] {
	appendGen := homun.Custom(func(s *homun.Source) appendArgs {
		return appendArgs{
			Payload: s.Draw(gen.Bytes(1, 6)),
			Fault:   writeFault(s.Draw(gen.IntRange(0, 2))),
		}
	})

	return stateful.Config[*appendLogStore, []byte]{
		MaxSteps: 25,
		NewSUT:   func() *appendLogStore { return &appendLogStore{buggyShortWrite: buggyShortWrite} },
		NewModel: func() []byte { return nil },
		CheckInvariant: func(sut *appendLogStore, m []byte) error {
			got := sut.ReadAll()
			if !bytes.Equal(got, m) {
				return fmt.Errorf("log bytes %x != model %x", got, m)
			}
			return nil
		},
		Actions: []stateful.ActionSpec[*appendLogStore, []byte]{
			stateful.StaticRule("Append", 4, appendGen,
				func(sut *appendLogStore, args appendArgs) appendRes {
					n, err := sut.Append(args.Payload, args.Fault)
					return appendRes{N: n, Err: err}
				},
				func(m *[]byte, args appendArgs, res appendRes) error {
					switch args.Fault {
					case FaultNone:
						if res.Err != nil || res.N != len(args.Payload) {
							return fmt.Errorf("FaultNone returned (%d, %v), want (%d, nil)", res.N, res.Err, len(args.Payload))
						}
						*m = append(*m, args.Payload...)
					case FaultShortWrite:
						if !errors.Is(res.Err, io.ErrShortWrite) {
							return fmt.Errorf("FaultShortWrite err=%v, want io.ErrShortWrite", res.Err)
						}
						if res.N < 0 || res.N > len(args.Payload) {
							return fmt.Errorf("FaultShortWrite n=%d out of range [0, %d]", res.N, len(args.Payload))
						}
						*m = append(*m, args.Payload[:res.N]...)
					case FaultDiskFull:
						if !errors.Is(res.Err, errDiskFull) || res.N != 0 {
							return fmt.Errorf("FaultDiskFull returned (%d, %v), want (0, errDiskFull)", res.N, res.Err)
						}
					}
					return nil
				},
				stateful.RuleOpts[[]byte, appendArgs]{
					Format: func(a appendArgs) string {
						return fmt.Sprintf("Append(len=%d, %s)", len(a.Payload), a.Fault)
					},
					CloneArgs: func(a appendArgs) appendArgs {
						return appendArgs{Payload: slices.Clone(a.Payload), Fault: a.Fault}
					},
				},
			),
			stateful.StaticRule("ReadAll", 1, gen.Const(struct{}{}),
				func(sut *appendLogStore, _ struct{}) []byte { return sut.ReadAll() },
				func(m *[]byte, _ struct{}, got []byte) error {
					if !bytes.Equal(got, *m) {
						return fmt.Errorf("ReadAll() = %x, want %x", got, *m)
					}
					return nil
				},
			),
		},
	}
}

func TestRecipeFaultInjectionPassesOnCorrectStore(t *testing.T) {
	stateful.Run(t, buildFaultInjectionConfig(false), homun.WithChecks(40), homun.WithSeed(3))
}

func TestRecipeFaultInjectionShrinksToSingleFault(t *testing.T) {
	res := homun.Run("recipe_fault_injection_bug",
		stateful.Property(buildFaultInjectionConfig(true)),
		homun.WithChecks(80),
		homun.WithSeed(3),
		homun.WithMaxShrinks(1000),
	)
	if res.Passed {
		t.Fatal("expected buggy short-write handling to fail")
	}

	var noneCount, shortCount, fullCount int
	for _, line := range res.Logs {
		if strings.Contains(line, "FaultNone") {
			noneCount++
		}
		if strings.Contains(line, "FaultShortWrite") {
			shortCount++
		}
		if strings.Contains(line, "FaultDiskFull") {
			fullCount++
		}
	}
	if shortCount != 1 {
		t.Fatalf("expected shortlex shrinking to isolate exactly 1 FaultShortWrite, got %d\nlogs:\n%s",
			shortCount, strings.Join(res.Logs, "\n"))
	}
	if fullCount != 0 {
		t.Fatalf("expected shortlex shrinking to eliminate all FaultDiskFull steps, got %d\nlogs:\n%s",
			fullCount, strings.Join(res.Logs, "\n"))
	}
	if noneCount != 1 {
		t.Fatalf("expected prefix step fault shrunk to 0 (FaultNone), got noneCount=%d\nlogs:\n%s",
			noneCount, strings.Join(res.Logs, "\n"))
	}
	if len(res.Logs) != 2 {
		t.Fatalf("expected 2-step minimal counterexample (FaultNone then FaultShortWrite), got %d steps:\n%s",
			len(res.Logs), strings.Join(res.Logs, "\n"))
	}
}

// ============================================================================
// Recipe 3: Quiescent crash-recovery via FinalSnapshot
//
// An attempt-local durable+volatile WAL/KV harness where FinalSnapshot(sut)
// simulates sudden crash (dropping un-fsynced volatile writes), reopens from
// durable WAL once, and compares against onModelCrash applied to a CLONED
// copy of finalM so linearizer backtracking stays pure.
// ============================================================================

type walRecord struct {
	key string
	val int
}

type walKVStore struct {
	mu                 sync.Mutex
	syncOnDurableWrite bool
	durableWAL         []walRecord
	volatileWAL        []walRecord
	mem                map[string]int
}

func newWALKVStore(syncOnDurableWrite bool) *walKVStore {
	return &walKVStore{
		syncOnDurableWrite: syncOnDurableWrite,
		mem:                make(map[string]int),
	}
}

func (s *walKVStore) WriteBuffered(key string, val int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mem[key] = val
	s.volatileWAL = append(s.volatileWAL, walRecord{key: key, val: val})
}

func (s *walKVStore) WriteDurable(key string, val int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mem[key] = val
	s.volatileWAL = append(s.volatileWAL, walRecord{key: key, val: val})
	if s.syncOnDurableWrite {
		// Real WAL durability flushes all pending records up to this commit LSN so
		// earlier buffered records are never replayed out of order after a later Fsync.
		s.durableWAL = append(s.durableWAL, s.volatileWAL...)
		s.volatileWAL = nil
	}
}

func (s *walKVStore) WriteInFlight(key string, val int, persisted bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !persisted {
		return
	}
	s.mem[key] = val
	s.volatileWAL = append(s.volatileWAL, walRecord{key: key, val: val})
	if s.syncOnDurableWrite {
		s.durableWAL = append(s.durableWAL, s.volatileWAL...)
		s.volatileWAL = nil
	}
}

func (s *walKVStore) Fsync() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.volatileWAL) == 0 {
		return
	}
	s.durableWAL = append(s.durableWAL, s.volatileWAL...)
	s.volatileWAL = nil
}

func (s *walKVStore) Get(key string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.mem[key]
	return v, ok
}

// CrashAndRecover drops volatileWAL and mem without flushing, then replays durableWAL
// into a fresh map simulating a reopen after sudden power loss.
func (s *walKVStore) CrashAndRecover() map[string]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.volatileWAL = nil
	s.mem = nil
	recovered := make(map[string]int, len(s.durableWAL))
	for _, rec := range s.durableWAL {
		recovered[rec.key] = rec.val
	}
	return recovered
}

type walModel struct {
	durable map[string]int
	mem     map[string]int
}

func newWALModel() walModel {
	return walModel{
		durable: make(map[string]int),
		mem:     make(map[string]int),
	}
}

func cloneWALModel(m walModel) walModel {
	return walModel{
		durable: maps.Clone(m.durable),
		mem:     maps.Clone(m.mem),
	}
}

func equalWALModel(a, b walModel) bool {
	return maps.Equal(a.durable, b.durable) && maps.Equal(a.mem, b.mem)
}

func hashWALModel(m walModel) uint64 {
	h := fnv.New64a()
	for _, k := range slices.Sorted(maps.Keys(m.durable)) {
		fmt.Fprintf(h, "d:%s=%d;", k, m.durable[k])
	}
	for _, k := range slices.Sorted(maps.Keys(m.mem)) {
		fmt.Fprintf(h, "m:%s=%d;", k, m.mem[k])
	}
	return h.Sum64()
}

func onModelCrash(m *walModel) {
	// Crash discards all un-fsynced volatile entries and restores mem from durable storage.
	m.mem = maps.Clone(m.durable)
}

type walWriteArgs struct {
	Key string
	Val int
}

type walGetRes struct {
	Val int
	OK  bool
}

type inFlightWriteAction struct {
	stateful.AlwaysPre[walModel]
	key       string
	val       int
	persisted bool
}

func (a inFlightWriteAction) String() string {
	return fmt.Sprintf("WriteInFlight(%q, %d)", a.key, a.val)
}

func (a inFlightWriteAction) Invoke(sut *walKVStore) stateful.Observation[walModel] {
	sut.WriteInFlight(a.key, a.val, a.persisted)
	// Ambiguous RPC timeout: the write may have committed to durable WAL or been dropped.
	return stateful.ObserveIndeterminate("in-flight timeout", func(m *walModel) error {
		m.mem[a.key] = a.val
		m.durable = maps.Clone(m.mem)
		return nil
	})
}

func walCrashFinalSnapshot(sut *walKVStore) func(walModel) error {
	recovered := sut.CrashAndRecover()
	return func(finalM walModel) error {
		// MUST clone finalM before mutating so linearizer backtracking never sees corruption.
		m := cloneWALModel(finalM)
		onModelCrash(&m)
		if !maps.Equal(recovered, m.mem) {
			return fmt.Errorf("post-crash recovered %v != expected durable %v", recovered, m.mem)
		}
		return nil
	}
}

func TestRecipeCrashRecoveryFsyncedPasses(t *testing.T) {
	keyGen := gen.OneOf("k1", "k2")
	writeGen := homun.Custom(func(s *homun.Source) walWriteArgs {
		return walWriteArgs{Key: s.Draw(keyGen), Val: s.Draw(gen.IntRange(1, 9))}
	})
	inFlightGen := homun.Custom(func(s *homun.Source) inFlightWriteAction {
		return inFlightWriteAction{
			key:       s.Draw(keyGen),
			val:       s.Draw(gen.IntRange(1, 9)),
			persisted: s.Draw(gen.Bool()),
		}
	})

	cfg := stateful.ParallelConfig[*walKVStore, walModel]{
		Config: stateful.Config[*walKVStore, walModel]{
			NewSUT:   func() *walKVStore { return newWALKVStore(true) },
			NewModel: newWALModel,
			Actions: []stateful.ActionSpec[*walKVStore, walModel]{
				stateful.StaticRule("WriteBuffered", 2, writeGen,
					func(sut *walKVStore, a walWriteArgs) struct{} {
						sut.WriteBuffered(a.Key, a.Val)
						return struct{}{}
					},
					func(m *walModel, a walWriteArgs, _ struct{}) error {
						m.mem[a.Key] = a.Val
						return nil
					},
				),
				stateful.StaticRule("WriteDurable", 2, writeGen,
					func(sut *walKVStore, a walWriteArgs) struct{} {
						sut.WriteDurable(a.Key, a.Val)
						return struct{}{}
					},
					func(m *walModel, a walWriteArgs, _ struct{}) error {
						m.mem[a.Key] = a.Val
						m.durable = maps.Clone(m.mem)
						return nil
					},
				),
				stateful.StaticSpec[*walKVStore, walModel]("WriteInFlight", 2, inFlightGen),
				stateful.StaticRule("Fsync", 2, gen.Const(struct{}{}),
					func(sut *walKVStore, _ struct{}) struct{} {
						sut.Fsync()
						return struct{}{}
					},
					func(m *walModel, _ struct{}, _ struct{}) error {
						m.durable = maps.Clone(m.mem)
						return nil
					},
				),
				stateful.StaticRule("Get", 2, keyGen,
					func(sut *walKVStore, key string) walGetRes {
						v, ok := sut.Get(key)
						return walGetRes{Val: v, OK: ok}
					},
					func(m *walModel, key string, res walGetRes) error {
						want, ok := m.mem[key]
						if res.OK != ok || (ok && res.Val != want) {
							return fmt.Errorf("Get(%q) = (%d,%v), want (%d,%v)", key, res.Val, res.OK, want, ok)
						}
						return nil
					},
				),
			},
		},
		Workers:          2,
		MaxPrefixSteps:   0,
		MaxParallelSteps: 4,
		ParallelRetries:  4,
		CloneModel:       cloneWALModel,
		EqualModel:       equalWALModel,
		HashModel:        hashWALModel,
		FinalSnapshot:    walCrashFinalSnapshot,
	}

	stateful.RunParallel(t, cfg, homun.WithChecks(100), homun.WithSeed(19))
}

func TestRecipeCrashRecoveryCatchesUnfsyncedWrite(t *testing.T) {
	keyGen := gen.OneOf("k1", "k2")
	writeGen := homun.Custom(func(s *homun.Source) walWriteArgs {
		return walWriteArgs{Key: s.Draw(keyGen), Val: s.Draw(gen.IntRange(1, 9))}
	})

	cfg := stateful.ParallelConfig[*walKVStore, walModel]{
		Config: stateful.Config[*walKVStore, walModel]{
			// syncOnDurableWrite=false: WriteDurable buffers without fsyncing.
			NewSUT:   func() *walKVStore { return newWALKVStore(false) },
			NewModel: newWALModel,
			Actions: []stateful.ActionSpec[*walKVStore, walModel]{
				stateful.StaticRule("WriteDurable", 3, writeGen,
					func(sut *walKVStore, a walWriteArgs) struct{} {
						sut.WriteDurable(a.Key, a.Val)
						return struct{}{}
					},
					func(m *walModel, a walWriteArgs, _ struct{}) error {
						m.mem[a.Key] = a.Val
						m.durable = maps.Clone(m.mem)
						return nil
					},
				),
				stateful.StaticRule("Fsync", 1, gen.Const(struct{}{}),
					func(sut *walKVStore, _ struct{}) struct{} {
						sut.Fsync()
						return struct{}{}
					},
					func(m *walModel, _ struct{}, _ struct{}) error {
						m.durable = maps.Clone(m.mem)
						return nil
					},
				),
				stateful.StaticRule("Get", 2, keyGen,
					func(sut *walKVStore, key string) walGetRes {
						v, ok := sut.Get(key)
						return walGetRes{Val: v, OK: ok}
					},
					func(m *walModel, key string, res walGetRes) error {
						want, ok := m.mem[key]
						if res.OK != ok || (ok && res.Val != want) {
							return fmt.Errorf("Get(%q) = (%d,%v), want (%d,%v)", key, res.Val, res.OK, want, ok)
						}
						return nil
					},
				),
			},
		},
		Workers:          2,
		MaxPrefixSteps:   0,
		MaxParallelSteps: 3,
		ParallelRetries:  3,
		ShrinkRetries:    10,
		CloneModel:       cloneWALModel,
		EqualModel:       equalWALModel,
		HashModel:        hashWALModel,
		FinalSnapshot:    walCrashFinalSnapshot,
	}

	res := homun.Run("recipe_crash_recovery_unfsynced_bug",
		stateful.ParallelProperty(cfg),
		homun.WithSeed(5),
		homun.WithChecks(30),
		homun.WithMaxShrinks(200),
	)
	if res.Passed {
		t.Fatal("expected FinalSnapshot crash recovery to catch un-fsynced buffered write")
	}
	if !strings.Contains(res.FailureReport, "post-crash recovered") {
		t.Fatalf("expected post-crash recovery failure in report:\n%s", res.FailureReport)
	}
}
