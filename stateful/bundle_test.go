package stateful_test

import (
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

type sessionStore struct {
	mu       sync.Mutex
	nextID   int64
	sessions map[string]int
	buggyDel bool
}

var globalSessionNonce atomic.Int64

func newSessionStore(buggyDel bool) *sessionStore {
	return &sessionStore{
		// Start each SUT with a distinct runtime ID offset to verify Bundle ordinal-index Replay!
		nextID:   globalSessionNonce.Add(1000),
		sessions: make(map[string]int),
		buggyDel: buggyDel,
	}
}

func (s *sessionStore) Create(val int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.nextID++
	id := fmt.Sprintf("sess-%d", s.nextID)
	s.sessions[id] = val
	return id
}

func (s *sessionStore) Update(id string, delta int) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.sessions[id]
	if !ok {
		return 0, false
	}
	v += delta
	s.sessions[id] = v
	return v, true
}

func (s *sessionStore) Delete(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.sessions[id]
	if !ok {
		return false
	}
	// Hidden bug: deleting a session whose value reached >= 10 leaves a ghost entry behind!
	if s.buggyDel && v >= 10 {
		return true
	}
	delete(s.sessions, id)
	return true
}

func (s *sessionStore) Get(id string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.sessions[id]
	return v, ok
}

type sessionModel struct {
	IDs    stateful.Bundle[string]
	Values map[string]int
}

func cloneSessionModel(m sessionModel) sessionModel {
	return sessionModel{
		IDs:    m.IDs.Clone(),
		Values: maps.Clone(m.Values),
	}
}

func equalSessionModel(a, b sessionModel) bool {
	return a.IDs.Equal(b.IDs) && maps.Equal(a.Values, b.Values)
}

type createSessAct struct {
	stateful.AlwaysPre[sessionModel]
	Val int
}

func (a createSessAct) String() string { return fmt.Sprintf("Create(%d)", a.Val) }
func (a createSessAct) Invoke(s *sessionStore) stateful.Observation[sessionModel] {
	id := s.Create(a.Val)
	return stateful.Observe(fmt.Sprintf("Create(%d) -> %s", a.Val, id), func(m *sessionModel) error {
		m.IDs.Add(id)
		m.Values[id] = a.Val
		return nil
	})
}

type updateSessAct struct {
	stateful.AlwaysPre[sessionModel]
	ID    string
	Delta int
}

func (a updateSessAct) String() string { return fmt.Sprintf("Update(%s, %d)", a.ID, a.Delta) }
func (a updateSessAct) Invoke(s *sessionStore) stateful.Observation[sessionModel] {
	got, ok := s.Update(a.ID, a.Delta)
	return stateful.Observe(fmt.Sprintf("Update(%s, %d) -> (%d,%v)", a.ID, a.Delta, got, ok), func(m *sessionModel) error {
		cur, exists := m.Values[a.ID]
		if ok != exists {
			return fmt.Errorf("Update(%s) ok=%v want %v", a.ID, ok, exists)
		}
		if !exists {
			return nil
		}
		want := cur + a.Delta
		if got != want {
			return fmt.Errorf("Update(%s) got=%d want=%d", a.ID, got, want)
		}
		m.Values[a.ID] = want
		return nil
	})
}

type deleteSessAct struct {
	stateful.AlwaysPre[sessionModel]
	ID string
}

func (a deleteSessAct) String() string { return fmt.Sprintf("Delete(%s)", a.ID) }
func (a deleteSessAct) Invoke(s *sessionStore) stateful.Observation[sessionModel] {
	ok := s.Delete(a.ID)
	return stateful.Observe(fmt.Sprintf("Delete(%s) -> %v", a.ID, ok), func(m *sessionModel) error {
		_, exists := m.Values[a.ID]
		if ok != exists {
			return fmt.Errorf("Delete(%s) ok=%v want %v", a.ID, ok, exists)
		}
		delete(m.Values, a.ID)
		m.IDs.Remove(a.ID)
		return nil
	})
}

type getSessAct struct {
	stateful.AlwaysPre[sessionModel]
	ID string
}

func (a getSessAct) String() string { return fmt.Sprintf("Get(%s)", a.ID) }
func (a getSessAct) Invoke(s *sessionStore) stateful.Observation[sessionModel] {
	got, ok := s.Get(a.ID)
	return stateful.Observe(fmt.Sprintf("Get(%s) -> (%d,%v)", a.ID, got, ok), func(m *sessionModel) error {
		want, exists := m.Values[a.ID]
		if ok != exists || (exists && got != want) {
			return fmt.Errorf("Get(%s) got=(%d,%v) want=(%d,%v)", a.ID, got, ok, want, exists)
		}
		return nil
	})
}

func makeSessionConfig(buggyDel bool) stateful.Config[*sessionStore, sessionModel] {
	return stateful.Config[*sessionStore, sessionModel]{
		MaxSteps: 25,
		NewSUT:   func() *sessionStore { return newSessionStore(buggyDel) },
		NewModel: func() sessionModel { return sessionModel{Values: make(map[string]int)} },
		CheckInvariant: func(s *sessionStore, m sessionModel) error {
			s.mu.Lock()
			defer s.mu.Unlock()
			if len(s.sessions) != len(m.Values) {
				return fmt.Errorf("session count mismatch: sut=%d model=%d", len(s.sessions), len(m.Values))
			}
			for id, want := range m.Values {
				if got, ok := s.sessions[id]; !ok || got != want {
					return fmt.Errorf("session %s mismatch: sut=(%d,%v) model=%d", id, got, ok, want)
				}
			}
			return nil
		},
		Actions: []stateful.ActionSpec[*sessionStore, sessionModel]{
			stateful.StaticSpec[*sessionStore, sessionModel]("Create", 3,
				gen.IntRange(0, 15).Map(func(v int) createSessAct { return createSessAct{Val: v} })),
			stateful.BundleSpec[*sessionStore, sessionModel]("Update", 2,
				func(m sessionModel) stateful.Bundle[string] { return m.IDs },
				func(id string, _ sessionModel) homun.Gen[updateSessAct] {
					return gen.IntRange(-5, 10).Map(func(d int) updateSessAct { return updateSessAct{ID: id, Delta: d} })
				}),
			stateful.BundleSpec[*sessionStore, sessionModel]("Delete", 2,
				func(m sessionModel) stateful.Bundle[string] { return m.IDs },
				func(id string, _ sessionModel) homun.Gen[deleteSessAct] {
					return gen.Const(deleteSessAct{ID: id})
				}),
			stateful.Spec[*sessionStore, sessionModel]("Get", 2, func(m sessionModel) homun.Gen[getSessAct] {
				return m.IDs.GenOr(0.75, gen.Const("missing-id")).Map(func(id string) getSessAct {
					return getSessAct{ID: id}
				})
			}),
		},
	}
}

func TestStatefulBundleLifecycleShrinkAndReplay(t *testing.T) {
	// 1. Unit operations on Bundle[T].
	var b stateful.Bundle[string]
	if !b.Empty() || b.Len() != 0 {
		t.Fatalf("zero Bundle should be empty")
	}
	b.Add("a")
	b.Add("b")
	b.Add("a") // idempotent
	if b.Len() != 2 || !b.Contains("a") || !b.Contains("b") {
		t.Fatalf("unexpected bundle after Add: %v", b.Items())
	}
	cp := b.Clone()
	if !b.Equal(cp) {
		t.Fatal("Clone should be Equal")
	}
	if !b.Remove("a") || b.Remove("a") {
		t.Fatal("Remove return value mismatch")
	}
	if !slices.Equal(b.Items(), []string{"b"}) || !slices.Equal(cp.Items(), []string{"a", "b"}) {
		t.Fatalf("Clone aliased original: b=%v cp=%v", b.Items(), cp.Items())
	}

	// GenOr panics on NaN / out-of-range pickProb.
	for _, bad := range []float64{math.NaN(), -0.1, 1.1} {
		panicked := false
		func() {
			defer func() {
				if recover() != nil {
					panicked = true
				}
			}()
			_ = b.GenOr(bad, gen.Const("x"))
		}()
		if !panicked {
			t.Fatalf("GenOr(%v) did not panic", bad)
		}
	}

	// 2. Buggy SUT: Create(>=10) + Delete() triggers invariant violation, shrinks cleanly to 2 steps,
	//    and strictly replays deterministically EVEN THOUGH every SUT gets brand-new session IDs!
	res := homun.Run("bundle_ghost_delete", stateful.Property(makeSessionConfig(true)),
		homun.WithChecks(100), homun.WithSeed(7))
	if res.Passed {
		t.Fatal("expected Bundle stateful test to find ghost-delete bug")
	}
	if res.ShrinkStatus != "converged" {
		t.Fatalf("expected converged shrink, got %s:\n%s", res.ShrinkStatus, res.FailureReport)
	}
	if len(res.Logs) != 2 {
		t.Fatalf("expected minimal 2-step sequence (Create(10) + Delete), got %d steps:\n%s",
			len(res.Logs), strings.Join(res.Logs, "\n"))
	}
	if !strings.Contains(res.Logs[0], "Create(10)") || !strings.Contains(res.Logs[1], "Delete(") {
		t.Fatalf("expected Create(10) -> Delete(...), got:\n%s", strings.Join(res.Logs, "\n"))
	}

	// 3. Fixed SUT: strict Replay with fresh runtime session IDs MUST pass with exact schema match!
	homun.Replay(t, res.Replay, stateful.Property(makeSessionConfig(false)), homun.WithIgnorePropHash())

	// 4. Parallel RunParallel with Bundle + CloneModel + EqualModel passes cleanly with -race!
	parCfg := stateful.ParallelConfig[*sessionStore, sessionModel]{
		Config:           makeSessionConfig(false),
		Workers:          3,
		MaxPrefixSteps:   4,
		MaxParallelSteps: 4,
		ParallelRetries:  4,
		CloneModel:       cloneSessionModel,
		EqualModel:       equalSessionModel,
	}
	stateful.RunParallel(t, parCfg, homun.WithChecks(20), homun.WithSeed(3))

	// 5. Copy-on-write isolation on shallow struct copy + NaN rejection (Opus S1 + Astra S1).
	var orig stateful.Bundle[string]
	orig.Add("k1")
	orig.Add("k2")
	shallow := orig
	orig.Add("k3")
	shallow.Add("k4")
	if !slices.Equal(orig.Items(), []string{"k1", "k2", "k3"}) || !slices.Equal(shallow.Items(), []string{"k1", "k2", "k4"}) {
		t.Fatalf("shallow copy Add aliased: orig=%v shallow=%v", orig.Items(), shallow.Items())
	}
	shallow2 := orig
	orig.Remove("k1")
	if !slices.Equal(orig.Items(), []string{"k2", "k3"}) || !slices.Equal(shallow2.Items(), []string{"k1", "k2", "k3"}) {
		t.Fatalf("shallow copy Remove aliased: orig=%v shallow2=%v", orig.Items(), shallow2.Items())
	}
	var fb stateful.Bundle[float64]
	nanPanicked := false
	func() {
		defer func() {
			if recover() != nil {
				nanPanicked = true
			}
		}()
		fb.Add(math.NaN())
	}()
	if !nanPanicked {
		t.Fatal("expected Bundle[float64].Add(NaN) to panic")
	}
}

// TestStatefulBundleParallelRetriesRebindHandles verifies (Astra M1 + Opus M1) that
// RunParallel with ParallelRetries > 1 re-binds Bundle[T] actions to each retry's fresh
// SUT handles instead of invoking stale handles from attempt 0.
func TestStatefulBundleParallelRetriesRebindHandles(t *testing.T) {
	var (
		liveLookups    atomic.Int64
		unknownLookups atomic.Int64
	)

	readSpec := stateful.BundleSpec[*sessionStore, sessionModel, string, stateful.Action[*sessionStore, sessionModel]](
		"ReadLive",
		2,
		func(m sessionModel) stateful.Bundle[string] { return m.IDs },
		func(id string, _ sessionModel) homun.Gen[stateful.Action[*sessionStore, sessionModel]] {
			return gen.Const[stateful.Action[*sessionStore, sessionModel]](bundleReadAction{
				id:             id,
				liveLookups:    &liveLookups,
				unknownLookups: &unknownLookups,
			})
		},
	)

	cfg := stateful.ParallelConfig[*sessionStore, sessionModel]{
		Config: stateful.Config[*sessionStore, sessionModel]{
			NewSUT:   func() *sessionStore { return newSessionStore(false) },
			NewModel: func() sessionModel { return sessionModel{Values: make(map[string]int)} },
			Actions: []stateful.ActionSpec[*sessionStore, sessionModel]{
				stateful.Spec("Create", 1, func(sessionModel) homun.Gen[createSessAct] {
					return gen.IntRange(1, 5).Map(func(v int) createSessAct { return createSessAct{Val: v} })
				}),
				readSpec,
			},
		},
		Workers:          2,
		MaxPrefixSteps:   3,
		MaxParallelSteps: 3,
		ParallelRetries:  5,
		CloneModel:       cloneSessionModel,
		EqualModel:       equalSessionModel,
	}

	stateful.RunParallel(t, cfg, homun.WithChecks(40), homun.WithSeed(3), homun.WithNoCache())
	if liveLookups.Load() == 0 {
		t.Fatal("expected live bundle handle lookups across parallel retries")
	}
	if unknownLookups.Load() != 0 {
		t.Fatalf("expected 0 stale/unknown handle lookups across ParallelRetries=5, got %d (live=%d)",
			unknownLookups.Load(), liveLookups.Load())
	}
}

type bundleReadAction struct {
	id             string
	liveLookups    *atomic.Int64
	unknownLookups *atomic.Int64
}

func (a bundleReadAction) String() string          { return "ReadLive(" + a.id + ")" }
func (a bundleReadAction) Pre(m sessionModel) bool { return m.IDs.Contains(a.id) }
func (a bundleReadAction) Invoke(s *sessionStore) stateful.Observation[sessionModel] {
	v, ok := s.Get(a.id)
	if ok {
		a.liveLookups.Add(1)
	} else {
		a.unknownLookups.Add(1)
	}
	return stateful.Observe(fmt.Sprintf("(%d,%v)", v, ok), func(m *sessionModel) error {
		want, wok := m.Values[a.id]
		if ok != wok || (ok && v != want) {
			return fmt.Errorf("ReadLive(%s) = (%d,%v), want (%d,%v)", a.id, v, ok, want, wok)
		}
		return nil
	})
}

// TestParallelRebindMismatchDoesNotApproveUnknown verifies (Astra M3) that when attempt 0
// returns Unknown (MaxLinearizeNodes=1) and retry rebinding fails due to changed generator
// draw count on a non-deterministic model, the retry is treated as inconclusive instead of
// executing 0 ops and approving the run as Linearizable.
func TestParallelRebindMismatchDoesNotApproveUnknown(t *testing.T) {
	var modelRuns atomic.Int64
	cfg := stateful.ParallelConfig[*struct{}, int]{
		Config: stateful.Config[*struct{}, int]{
			NewSUT: func() *struct{} { return &struct{}{} },
			NewModel: func() int {
				// Attempt 0 gets model=1 (draws 1 choice); retry gets model=2 (draws 2 choices -> EOF).
				return int(modelRuns.Add(1))
			},
			Actions: []stateful.ActionSpec[*struct{}, int]{
				stateful.Spec("Op", 1, func(m int) homun.Gen[rebindShapeAct] {
					return homun.Custom(func(s *homun.Source) rebindShapeAct {
						v := s.Draw(gen.IntRange(0, 5))
						if m > 1 {
							_ = s.Draw(gen.IntRange(0, 5))
						}
						return rebindShapeAct{v: v}
					})
				}),
			},
		},
		Workers:           2,
		MaxPrefixSteps:    0,
		MaxParallelSteps:  1,
		ParallelRetries:   2,
		MaxLinearizeNodes: 1,
		CloneModel:        func(m int) int { return m },
		EqualModel:        func(a, b int) bool { return a == b },
	}

	res := homun.Run("rebind_unknown_guard", stateful.ParallelProperty(cfg),
		homun.WithChecks(1), homun.WithSeed(9))
	if res.Passed && res.Checks > 0 && res.Discards == 0 {
		t.Fatalf("expected rebind mismatch after Unknown attempt 0 to discard rather than pass (checks=%d discards=%d)",
			res.Checks, res.Discards)
	}
}

type rebindShapeAct struct {
	stateful.AlwaysPre[int]
	v int
}

func (a rebindShapeAct) String() string { return fmt.Sprintf("Op(%d)", a.v) }
func (a rebindShapeAct) Invoke(*struct{}) stateful.Observation[int] {
	return stateful.Observe("ok", func(m *int) error {
		*m++
		return nil
	})
}

// TestParallelRebindPreSkipAndExtraRepeatDoNotApproveUnknown verifies (Astra M2 + M3, Carbon SF-3):
//  1. A retry that skips steps via rebindPreFalse (running a truncated Linearizable plan) must
//     NOT clear allUnknown from a full-plan Unknown attempt 0.
//  2. A retry whose Gen adds an optional Repeat(0, 4, ...) against an empty attempt-0 sub-tape
//     must fail rebinding (AtReplayBoundary disabled + SubSchemaHash check) instead of silently EOFing.
func TestParallelRebindPreSkipAndExtraRepeatDoNotApproveUnknown(t *testing.T) {
	// Case 1 (Astra M2 + Carbon SF-3): partial Pre=false skip on retry leaves >= 2 active workers.
	var modelRun1 atomic.Int64
	cfgPre := stateful.ParallelConfig[*struct{}, int]{
		Config: stateful.Config[*struct{}, int]{
			NewSUT:   func() *struct{} { return &struct{}{} },
			NewModel: func() int { return int(modelRun1.Add(1)) },
			Actions: []stateful.ActionSpec[*struct{}, int]{
				stateful.Spec("Step", 1, func(m int) homun.Gen[condPreAct] {
					return gen.IntRange(0, 1).Map(func(k int) condPreAct { return condPreAct{k: k} })
				}),
			},
		},
		Workers:           4,
		MaxPrefixSteps:    0,
		MaxParallelSteps:  2,
		ParallelRetries:   2,
		MaxLinearizeNodes: 3,
		CloneModel:        func(m int) int { return m },
		EqualModel:        func(a, b int) bool { return a == b },
	}
	resPre := homun.Run("rebind_preskip_unknown", stateful.ParallelProperty(cfgPre),
		homun.WithChecks(1), homun.WithSeed(19))
	if resPre.Passed && resPre.Checks > 0 && resPre.Discards == 0 {
		t.Fatalf("expected truncated rebindPreSkipped retry not to approve Unknown attempt 0 (checks=%d discards=%d labels=%v)",
			resPre.Checks, resPre.Discards, resPre.LabelCounts)
	}

	// Case 2 (Astra M3): empty attempt-0 sub-tape vs retry adding an optional Repeat(0, 4, ...).
	var modelRun2 atomic.Int64
	cfgRep := stateful.ParallelConfig[*struct{}, int]{
		Config: stateful.Config[*struct{}, int]{
			NewSUT:   func() *struct{} { return &struct{}{} },
			NewModel: func() int { return int(modelRun2.Add(1)) },
			Actions: []stateful.ActionSpec[*struct{}, int]{
				stateful.Spec("OptRep", 1, func(m int) homun.Gen[rebindShapeAct] {
					return homun.Custom(func(s *homun.Source) rebindShapeAct {
						if m > 1 {
							_ = s.Draw(gen.SliceOf(gen.IntRange(0, 3), 0, 4))
						}
						return rebindShapeAct{v: m}
					})
				}),
			},
		},
		Workers:           3,
		MaxPrefixSteps:    0,
		MaxParallelSteps:  1,
		ParallelRetries:   2,
		MaxLinearizeNodes: 1,
		CloneModel:        func(m int) int { return m },
		EqualModel:        func(a, b int) bool { return a == b },
	}
	resRep := homun.Run("rebind_extra_repeat_unknown", stateful.ParallelProperty(cfgRep),
		homun.WithChecks(1), homun.WithSeed(9))
	if resRep.Passed && resRep.Checks > 0 && resRep.Discards == 0 {
		t.Fatalf("expected extra optional Repeat on retry to trigger rebindMismatch (checks=%d discards=%d)",
			resRep.Checks, resRep.Discards)
	}
}

type condPreAct struct{ k int }

func (a condPreAct) String() string { return fmt.Sprintf("Step(%d)", a.k) }
func (a condPreAct) Pre(m int) bool { return m == 1 || a.k == 0 }
func (a condPreAct) Invoke(*struct{}) stateful.Observation[int] {
	return stateful.Observe("ok", func(m *int) error {
		*m++
		return nil
	})
}
