package stateful_test

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/internal/tape"
	"github.com/ironpark/homun/internal/testhook"
	"github.com/ironpark/homun/stateful"
)

// ============================================================================
// Hand-written (~55 lines) Tombstone KV Stateful Demo (NO codegen required)
// Bug: when buggy=true, Put forgets `delete(s.tombstone, k)`, so deleting a key
// and re-putting it leaves the key permanently unreadable by Get.
// ============================================================================

type tombstoneKV struct {
	buggy     bool
	data      map[string]int64
	tombstone map[string]bool
	closed    bool
}

func newTombstoneKV(buggy bool) *tombstoneKV {
	return &tombstoneKV{buggy: buggy, data: make(map[string]int64), tombstone: make(map[string]bool)}
}
func (s *tombstoneKV) Put(k string, v int64) {
	s.data[k] = v
	if !s.buggy {
		delete(s.tombstone, k)
	}
}
func (s *tombstoneKV) Get(k string) (int64, bool) {
	if s.tombstone[k] {
		return 0, false
	}
	v, ok := s.data[k]
	return v, ok
}
func (s *tombstoneKV) Delete(k string) bool {
	if _, ok := s.data[k]; !ok {
		return false
	}
	delete(s.data, k)
	s.tombstone[k] = true
	return true
}

// --- Hand-written stateful model & actions (~40 lines with AlwaysPre) ---

type kvModel map[string]int64

type kvPut struct {
	stateful.AlwaysPre[kvModel]
	key string
	val int64
}

func (a kvPut) String() string { return fmt.Sprintf("Put(%q, %d)", a.key, a.val) }
func (a kvPut) Invoke(s *tombstoneKV) stateful.Observation[kvModel] {
	s.Put(a.key, a.val)
	return stateful.Observe("ok", func(m *kvModel) error { (*m)[a.key] = a.val; return nil })
}

type kvGet struct {
	stateful.AlwaysPre[kvModel]
	key string
}

func (a kvGet) String() string { return fmt.Sprintf("Get(%q)", a.key) }
func (a kvGet) Invoke(s *tombstoneKV) stateful.Observation[kvModel] {
	gotVal, gotOk := s.Get(a.key)
	return stateful.Observe(fmt.Sprintf("(%d, %v)", gotVal, gotOk), func(m *kvModel) error {
		wantVal, wantOk := (*m)[a.key]
		if gotOk != wantOk || gotVal != wantVal {
			return fmt.Errorf("got=(%d, %v), want=(%d, %v)", gotVal, gotOk, wantVal, wantOk)
		}
		return nil
	})
}

type kvDel struct {
	stateful.AlwaysPre[kvModel]
	key string
}

func (a kvDel) String() string { return fmt.Sprintf("Delete(%q)", a.key) }
func (a kvDel) Invoke(s *tombstoneKV) stateful.Observation[kvModel] {
	gotDel := s.Delete(a.key)
	return stateful.Observe(fmt.Sprintf("deleted=%v", gotDel), func(m *kvModel) error {
		_, wantDel := (*m)[a.key]
		delete(*m, a.key)
		if gotDel != wantDel {
			return fmt.Errorf("deleted=%v, want %v", gotDel, wantDel)
		}
		return nil
	})
}

func buildTombstoneKVConfig(buggy bool, opened, closed *atomic.Int64) stateful.Config[*tombstoneKV, kvModel] {
	keyGen := gen.OneOf("a", "b", "c", "d")
	valGen := gen.IntRange[int64](-1000, 1000)

	return stateful.Config[*tombstoneKV, kvModel]{
		MaxSteps: 50,
		NewSUT: func() *tombstoneKV {
			if opened != nil {
				opened.Add(1)
			}
			return newTombstoneKV(buggy)
		},
		CloseSUT: func(s *tombstoneKV) {
			s.closed = true
			if closed != nil {
				closed.Add(1)
			}
		},
		NewModel: func() kvModel { return make(kvModel) },
		Actions: []stateful.ActionSpec[*tombstoneKV, kvModel]{
			stateful.StaticSpec("Put", 4, homun.Custom(func(s *homun.Source) kvPut {
				return kvPut{key: s.Draw(keyGen), val: s.Draw(valGen)}
			})),
			stateful.StaticSpec("Get", 4, keyGen.Map(func(k string) kvGet { return kvGet{key: k} })),
			stateful.StaticSpec("Delete", 2, keyGen.Map(func(k string) kvDel { return kvDel{key: k} })),
		},
	}
}

// TestTombstoneKVShrinksTo4StepsAndReplaysAfterFix verifies:
//  1. Finds the tombstone bug and shrinks to the exact 4-step minimal sequence.
//  2. CloseSUT matches NewSUT with zero leaks.
//  3. Strict homun.Replay on the FIXED KV passes cleanly despite the recorded tape
//     having ended mid-Repeat with no trailing stop bit (Astra M1 regression!).
//  4. Truncating the tape mid-step still fails strict Replay with OutcomeOverrun.
func TestTombstoneKVShrinksTo4StepsAndReplaysAfterFix(t *testing.T) {
	var opened, closed atomic.Int64
	buggyCfg := buildTombstoneKVConfig(true, &opened, &closed)

	res := homun.Run(t.Name(), stateful.Property(buggyCfg),
		homun.WithChecks(200),
		homun.WithSeed(42),
		homun.WithMaxShrinks(2000),
	)
	if res.Passed {
		t.Fatalf("expected tombstone KV bug to be caught")
	}
	if res.ShrinkStatus != "converged" {
		t.Fatalf("expected converged shrink, got %s (runs=%d)\n%s", res.ShrinkStatus, res.ShrinkRuns, res.FailureReport)
	}
	if res.FailureSig != "id=stateful:spec:Get" {
		t.Fatalf("expected fine-grained spec signature id=stateful:spec:Get, got %q", res.FailureSig)
	}
	if opened.Load() != closed.Load() || opened.Load() == 0 {
		t.Fatalf("CloseSUT leak: opened=%d, closed=%d", opened.Load(), closed.Load())
	}

	wantSteps := []string{
		`1. Put("a", 0) -> ok`,
		`2. Delete("a") -> deleted=true`,
		`3. Put("a", 0) -> ok`,
		`4. Get("a") -> (0, false)`,
	}
	if len(res.Logs) != len(wantSteps) {
		t.Fatalf("expected 4 minimal steps, got %d:\n%v", len(res.Logs), res.Logs)
	}
	for i, want := range wantSteps {
		if got := strings.TrimSpace(res.Logs[i]); got != want {
			t.Fatalf("step %d: got %q, want %q", i+1, got, want)
		}
	}

	// Regression for Astra M1: strict Replay on FIXED KV must PASS with exact SchemaHash!
	fixedCfg := buildTombstoneKVConfig(false, nil, nil)
	homun.Replay(t, res.Replay, stateful.Property(fixedCfg))

	// Strict Replay on BUGGY KV must still reproduce OutcomeFail + SchemaStatus=Pass.
	buggyEv, err := testhook.EvalStrictReplay(t.Name(), stateful.Property(buggyCfg), res.Replay)
	if err != nil {
		t.Fatalf("EvalStrictReplay error: %v", err)
	}
	if buggyEv.Outcome != tape.OutcomeFail || buggyEv.SchemaStatus != tape.OutcomePass {
		t.Fatalf("expected buggy replay Fail+SchemaPass, got outcome=%s schema=%s", buggyEv.Outcome, buggyEv.SchemaStatus)
	}

	// Truncating the last choice (mid-step Get argument!) must trigger OutcomeOverrun on strict Replay.
	rd, err := tape.DecodeReplay(res.Replay, tape.DefaultMaxDraws)
	if err != nil {
		t.Fatalf("DecodeReplay error: %v", err)
	}
	truncChoices := make([]tape.Choice, len(rd.Values)-1)
	for i, v := range rd.Values[:len(rd.Values)-1] {
		truncChoices[i] = tape.Choice{Value: v, Max: 1000}
	}
	truncEncoded := tape.EncodeReplay(t.Name(), truncChoices, nil)
	truncEv, err := testhook.EvalStrictReplay(t.Name(), stateful.Property(fixedCfg), truncEncoded)
	if err != nil {
		t.Fatalf("EvalStrictReplay trunc error: %v", err)
	}
	if truncEv.Outcome != tape.OutcomeOverrun {
		t.Fatalf("expected OutcomeOverrun on mid-step truncated tape, got %s", truncEv.Outcome)
	}
}

// TestStatefulInitialInvariantFailureAndReplayAfterFix verifies step-0 invariant failure
// and confirms fixing the initial state makes strict Replay pass cleanly on the empty tape.
func TestStatefulInitialInvariantFailureAndReplayAfterFix(t *testing.T) {
	makeCfg := func(initVal int) stateful.Config[int, int] {
		return stateful.Config[int, int]{
			MaxSteps: 10,
			NewSUT:   func() int { return initVal },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[int, int]{
				stateful.StaticSpec("Noop", 1, gen.Const(noopAct{})),
			},
			CheckInvariant: func(sut int, m int) error {
				if sut != m {
					return fmt.Errorf("sut=%d != model=%d", sut, m)
				}
				return nil
			},
		}
	}

	res := homun.Run(t.Name(), stateful.Property(makeCfg(-1)), homun.WithChecks(10), homun.WithSeed(1))
	if res.Passed {
		t.Fatalf("expected initial invariant failure at step 0")
	}
	if res.MinChoices != 0 {
		t.Fatalf("expected 0 choices for step-0 invariant failure, got %d", res.MinChoices)
	}
	if res.FailureSig != "id=stateful:invariant:init" {
		t.Fatalf("expected id=stateful:invariant:init, got %q", res.FailureSig)
	}

	// Fixing initial SUT (0 == 0) must pass strict Replay on the empty tape!
	homun.Replay(t, res.Replay, stateful.Property(makeCfg(0)))
}

type noopAct struct{ stateful.AlwaysPre[int] }

func (noopAct) String() string                       { return "Noop()" }
func (noopAct) Invoke(int) stateful.Observation[int] { return stateful.Observe[int]("ok", nil) }

// TestStatefulModelPanicControlSignalAndSUTPanic verifies:
//  1. Model panics include trimmed stack traces and fine-grained IDs (stateful:model_panic:<Action>:Step).
//  2. SUT panics inside Invoke remain FailurePanic with the pre-snapshotted step logged.
//  3. Internal control signals (Filter discard / Assume) inside ActionSpec.Gen are NOT misclassified
//     as model panics.
func TestStatefulModelPanicControlSignalAndSUTPanic(t *testing.T) {
	t.Run("model_panic_includes_stack_and_action_id", func(t *testing.T) {
		cfg := stateful.Config[struct{}, int]{
			MaxSteps: 5,
			NewSUT:   func() struct{} { return struct{}{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[struct{}, int]{
				stateful.StaticSpec("BadModel", 1, gen.Const(badModelAct{})),
			},
		}
		res := homun.Run(t.Name(), stateful.Property(cfg), homun.WithChecks(50), homun.WithSeed(1))
		if res.Passed {
			t.Fatalf("expected model panic failure")
		}
		if res.FailureSig != "id=stateful:model_panic:BadModel:Step" {
			t.Fatalf("expected id=stateful:model_panic:BadModel:Step, got %q", res.FailureSig)
		}
		if !strings.Contains(res.FailureReport, "stateful_test.go:") {
			t.Fatalf("expected trimmed stack frame in model panic report, got:\n%s", res.FailureReport)
		}
	})

	t.Run("sut_panic_in_invoke_logs_step", func(t *testing.T) {
		cfg := stateful.Config[struct{}, int]{
			MaxSteps: 5,
			NewSUT:   func() struct{} { return struct{}{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[struct{}, int]{
				stateful.StaticSpec("Explode", 1, gen.Const(sutPanicAct{})),
			},
		}
		res := homun.Run(t.Name(), stateful.Property(cfg), homun.WithChecks(50), homun.WithSeed(1))
		if res.Passed {
			t.Fatalf("expected SUT panic failure")
		}
		if strings.Contains(res.FailureSig, "model_panic") {
			t.Fatalf("SUT panic must NOT be misclassified as model_panic: %q", res.FailureSig)
		}
		if !strings.Contains(res.FailureReport, "Explode() [PANIC]") {
			t.Fatalf("expected panicking step in report, got:\n%s", res.FailureReport)
		}
	})

	t.Run("filter_discard_in_gen_not_misclassified_as_model_panic", func(t *testing.T) {
		cfg := stateful.Config[int, int]{
			MaxSteps: 5,
			NewSUT:   func() int { return 0 },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[int, int]{
				stateful.StaticSpec("Filtered", 1, gen.IntRange(0, 10).
					Filter(func(x int) bool { return x > 100 }). // always discards!
					Map(func(int) noopAct { return noopAct{} })),
			},
		}
		res := homun.Run(t.Name(), stateful.Property(cfg),
			homun.WithChecks(20), homun.WithMaxDiscards(50), homun.WithSeed(1))
		// Must exercise discards (Filter always discards on non-empty step) and NEVER misclassify as model_panic!
		if strings.Contains(res.FailureSig, "model_panic") {
			t.Fatalf("Filter discard was misclassified as model_panic:\n%s", res.FailureReport)
		}
		if res.Discards == 0 {
			t.Fatalf("expected Filter to trigger discards, got discards=0 (passed=%v checks=%d)", res.Passed, res.Checks)
		}
		if !res.Passed && !strings.Contains(res.FailureReport, "discard") {
			t.Fatalf("expected non-passing Filter test to fail only from discard exhaustion, got sig=%q\n%s",
				res.FailureSig, res.FailureReport)
		}
	})
}

type badModelAct struct{ stateful.AlwaysPre[int] }

func (badModelAct) String() string { return "BadModel()" }
func (badModelAct) Invoke(struct{}) stateful.Observation[int] {
	return stateful.Observe("ok", func(*int) error { panic("broken model") })
}

type sutPanicAct struct{ stateful.AlwaysPre[int] }

func (sutPanicAct) String() string { return "Explode()" }
func (sutPanicAct) Invoke(struct{}) stateful.Observation[int] {
	panic(errors.New("sut nil deref"))
}

// FuzzStatefulKV verifies stateful.Property integrates natively with Go testing.F.
func FuzzStatefulKV(f *testing.F) {
	cfg := stateful.Config[map[string]int64, kvModel]{
		MaxSteps: 16,
		NewSUT:   func() map[string]int64 { return make(map[string]int64) },
		NewModel: func() kvModel { return make(kvModel) },
		Actions: []stateful.ActionSpec[map[string]int64, kvModel]{
			stateful.StaticSpec("Put", 1, gen.OneOf("a", "b").Map(func(k string) goodPut { return goodPut{k: k} })),
		},
	}
	homun.Fuzz(f, stateful.Property(cfg))
}

type goodPut struct {
	stateful.AlwaysPre[kvModel]
	k string
}

func (a goodPut) String() string { return fmt.Sprintf("Put(%q)", a.k) }
func (a goodPut) Invoke(s map[string]int64) stateful.Observation[kvModel] {
	s[a.k] = 1
	return stateful.Observe("ok", func(m *kvModel) error { (*m)[a.k] = 1; return nil })
}

func TestSequentialConfigUseSyncTestAndParallelMerge(t *testing.T) {
	type ttlStore struct {
		mu      sync.Mutex
		expires time.Time
		value   int
	}
	type ttlModel struct {
		expires time.Time
		value   int
	}
	type getRes struct {
		val int
		now time.Time
	}

	// 1. Sequential stateful.Config{UseSyncTest: true} runs inside a synctest bubble
	//    and advances multi-minute virtual time via homun.Advance in milliseconds.
	cfg := stateful.Config[*ttlStore, ttlModel]{
		MaxSteps:    12,
		UseSyncTest: true,
		NewSUT:      func() *ttlStore { return &ttlStore{} },
		NewModel:    func() ttlModel { return ttlModel{} },
		Actions: []stateful.ActionSpec[*ttlStore, ttlModel]{
			stateful.StaticRule("Set", 2, gen.IntRange(1, 5),
				func(s *ttlStore, v int) time.Time {
					s.mu.Lock()
					defer s.mu.Unlock()
					s.value = v
					s.expires = time.Now().Add(5 * time.Minute)
					return s.expires
				},
				func(m *ttlModel, v int, exp time.Time) error {
					m.value = v
					m.expires = exp
					return nil
				},
			),
			stateful.StaticRule("Advance", 2, gen.IntRange(1, 6),
				func(_ *ttlStore, mins int) struct{} {
					homun.Advance(time.Duration(mins) * time.Minute)
					return struct{}{}
				},
				func(_ *ttlModel, _ int, _ struct{}) error { return nil },
			),
			stateful.StaticRule("Get", 2, gen.Const(struct{}{}),
				func(s *ttlStore, _ struct{}) getRes {
					s.mu.Lock()
					defer s.mu.Unlock()
					now := time.Now()
					if !now.Before(s.expires) {
						return getRes{val: 0, now: now}
					}
					return getRes{val: s.value, now: now}
				},
				func(m *ttlModel, _ struct{}, got getRes) error {
					want := m.value
					if !got.now.Before(m.expires) {
						want = 0
					}
					if got.val != want {
						return fmt.Errorf("Get got %d want %d", got.val, want)
					}
					return nil
				},
			),
		},
	}
	stateful.Run(t, cfg, homun.WithChecks(20), homun.WithSeed(1), homun.WithNoCache())

	// 2. ParallelConfig inherits promoted Config.UseSyncTest without shadowing (mutating pc.UseSyncTest mutates pc.Config.UseSyncTest).
	parCfg := stateful.Config[*ttlStore, ttlModel]{
		MaxSteps:    6,
		UseSyncTest: true,
		NewSUT:      func() *ttlStore { return &ttlStore{} },
		NewModel:    func() ttlModel { return ttlModel{} },
		Actions: []stateful.ActionSpec[*ttlStore, ttlModel]{
			stateful.StaticRule("Set", 2, gen.IntRange(1, 5),
				func(s *ttlStore, v int) time.Time {
					s.mu.Lock()
					defer s.mu.Unlock()
					s.value = v
					s.expires = time.Now().Add(5 * time.Minute)
					return s.expires
				},
				func(m *ttlModel, v int, exp time.Time) error {
					m.value = v
					m.expires = exp
					return nil
				},
			),
			stateful.StaticRule("Get", 2, gen.Const(struct{}{}),
				func(s *ttlStore, _ struct{}) getRes {
					s.mu.Lock()
					defer s.mu.Unlock()
					now := time.Now()
					if !now.Before(s.expires) {
						return getRes{val: 0, now: now}
					}
					return getRes{val: s.value, now: now}
				},
				func(m *ttlModel, _ struct{}, got getRes) error {
					want := m.value
					if !got.now.Before(m.expires) {
						want = 0
					}
					if got.val != want {
						return fmt.Errorf("Get got %d want %d", got.val, want)
					}
					return nil
				},
			),
		},
	}
	pCfg := stateful.ParallelConfig[*ttlStore, ttlModel]{
		Config:           parCfg,
		Workers:          2,
		MaxPrefixSteps:   2,
		MaxParallelSteps: 3,
		ParallelRetries:  2,
		CloneModel:       func(m ttlModel) ttlModel { return m },
		EqualModel:       func(a, b ttlModel) bool { return a == b },
	}
	if !pCfg.UseSyncTest || !pCfg.Config.UseSyncTest {
		t.Fatal("expected promoted pCfg.UseSyncTest == true")
	}
	pCfgCopy := pCfg
	pCfgCopy.UseSyncTest = false
	if pCfgCopy.Config.UseSyncTest {
		t.Fatal("expected promoted pCfgCopy.UseSyncTest = false to update embedded Config.UseSyncTest without shadowing")
	}
	stateful.RunParallel(t, pCfg, homun.WithChecks(10), homun.WithSeed(2), homun.WithNoCache())
}
