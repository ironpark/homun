package stateful_test

import (
	"bytes"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

func assertPanics(t *testing.T, name string, fn func()) {
	t.Helper()
	defer func() {
		if r := recover(); r == nil {
			t.Fatalf("%s: expected panic, got none", name)
		}
	}()
	fn()
}

func TestRuleConstructionPanics(t *testing.T) {
	noopGen := func(int) homun.Gen[int] { return gen.Const(1) }
	noopCall := func(*int, int) struct{} { return struct{}{} }
	noopStep := func(*int, int, struct{}) error { return nil }

	assertPanics(t, "Rule nil genArgs", func() {
		stateful.Rule("R", 1, nil, noopCall, noopStep)
	})
	assertPanics(t, "Rule nil call", func() {
		stateful.Rule[*int, int, int, struct{}]("R", 1, noopGen, nil, noopStep)
	})
	assertPanics(t, "Rule nil step", func() {
		stateful.Rule[*int, int, int, struct{}]("R", 1, noopGen, noopCall, nil)
	})
	assertPanics(t, "Rule >1 opts", func() {
		stateful.Rule("R", 1, noopGen, noopCall, noopStep, stateful.RuleOpts[int, int]{}, stateful.RuleOpts[int, int]{})
	})

	assertPanics(t, "StaticRule nil call", func() {
		stateful.StaticRule[*int, int, int, struct{}]("SR", 1, gen.Const(1), nil, noopStep)
	})
	assertPanics(t, "StaticRule nil step", func() {
		stateful.StaticRule[*int, int, int, struct{}]("SR", 1, gen.Const(1), noopCall, nil)
	})
	assertPanics(t, "StaticRule >1 opts", func() {
		stateful.StaticRule("SR", 1, gen.Const(1), noopCall, noopStep, stateful.RuleOpts[int, int]{}, stateful.RuleOpts[int, int]{})
	})
	assertPanics(t, "StaticRule zero-value Gen panics eagerly", func() {
		var zeroGen homun.Gen[int]
		stateful.StaticRule("SR", 1, zeroGen, noopCall, noopStep)
	})

	type bm struct{ ids stateful.Bundle[string] }
	extract := func(m bm) stateful.Bundle[string] { return m.ids }
	bCall := func(*int, string, int) struct{} { return struct{}{} }
	bStep := func(*bm, string, int, struct{}) error { return nil }

	assertPanics(t, "BundleRule nil extract", func() {
		stateful.BundleRule[*int, bm, string, int, struct{}]("BR", 1, nil, nil, bCall, bStep)
	})
	assertPanics(t, "BundleRule nil call", func() {
		stateful.BundleRule[*int, bm, string, int, struct{}]("BR", 1, extract, nil, nil, bStep)
	})
	assertPanics(t, "BundleRule nil step", func() {
		stateful.BundleRule[*int, bm, string, int, struct{}]("BR", 1, extract, nil, bCall, nil)
	})
	assertPanics(t, "BundleRule >1 opts", func() {
		stateful.BundleRule("BR", 1, extract, nil, bCall, bStep,
			stateful.BundleRuleOpts[bm, string, int]{},
			stateful.BundleRuleOpts[bm, string, int]{})
	})

	// nil genArgs in BundleRule must NOT panic.
	_ = stateful.BundleRule("BR", 1, extract, nil, bCall, bStep)
}

func TestRuleFormattingEmptyBundleAndObservationSnapshot(t *testing.T) {
	// 1. Rule/StaticRule default formatting, empty args, blank name, empty result ("ok"), custom Format.
	specEmpty := stateful.StaticRule("Ping", 1, gen.Const(struct{}{}),
		func(sut *int, _ struct{}) struct{} { return struct{}{} },
		func(m *int, _ struct{}, _ struct{}) error { return nil },
	)
	actEmpty := specEmpty.Gen(0).Example(1)
	if got := actEmpty.String(); got != "Ping()" {
		t.Fatalf("empty-args String() = %q, want Ping()", got)
	}
	if !actEmpty.Pre(0) {
		t.Fatal("default Pre should return true")
	}
	var sutVal int
	if got := actEmpty.Invoke(&sutVal).String(); got != "ok" {
		t.Fatalf("empty-res obs String() = %q, want ok", got)
	}

	specBlank := stateful.StaticRule("   ", 1, gen.Const(42),
		func(sut *int, n int) int { return n + 1 },
		func(m *int, n int, res int) error { return nil },
	)
	actBlank := specBlank.Gen(0).Example(1)
	if got := actBlank.String(); got != "action(42)" {
		t.Fatalf("blank-name String() = %q, want action(42)", got)
	}
	if got := actBlank.Invoke(&sutVal).String(); got != "43" {
		t.Fatalf("non-empty obs String() = %q, want 43", got)
	}

	specBlankEmpty := stateful.StaticRule("", 1, gen.Const(struct{}{}),
		func(sut *int, _ struct{}) struct{} { return struct{}{} },
		func(m *int, _ struct{}, _ struct{}) error { return nil },
	)
	if got := specBlankEmpty.Gen(0).Example(1).String(); got != "action()" {
		t.Fatalf("blank-name empty-args String() = %q, want action()", got)
	}

	specCustomFmt := stateful.Rule("Set", 1,
		func(m int) homun.Gen[int] { return gen.Const(7) },
		func(sut *int, n int) int { return n },
		func(m *int, n int, res int) error { return nil },
		stateful.RuleOpts[int, int]{
			Pre:    func(m int, n int) bool { return m < n },
			Format: func(n int) string { return fmt.Sprintf("custom[%d]", n) },
		},
	)
	actCustom := specCustomFmt.Gen(0).Example(1)
	if got := actCustom.String(); got != "custom[7]" {
		t.Fatalf("custom Format String() = %q, want custom[7]", got)
	}
	if !actCustom.Pre(5) || actCustom.Pre(7) {
		t.Fatal("custom Pre predicate did not evaluate as expected")
	}

	// 2. Observation description must be snapshotted immediately after call returns.
	sharedRes := []byte("orig")
	specMutRes := stateful.StaticRule("Snap", 1, gen.Const(struct{}{}),
		func(sut *int, _ struct{}) []byte { return sharedRes },
		func(m *int, _ struct{}, _ []byte) error { return nil },
	)
	obs := specMutRes.Gen(0).Example(1).Invoke(&sutVal)
	sharedRes[0] = 'X' // external mutation after Invoke returns
	if got := obs.String(); got != `[]byte("orig")` {
		t.Fatalf("obs.String() after external mutation = %q, want []byte(\"orig\")", got)
	}

	// 3. BundleRule empty bundle sentinel: must NOT invoke genArgs, CloneArgs, Format, Pre, call, or step.
	type bModel struct {
		ids stateful.Bundle[string]
	}
	var calledGen, calledClone, calledFormat, calledPre, calledCall, calledStep int
	specBundle := stateful.BundleRule("Touch", 1,
		func(m bModel) stateful.Bundle[string] { return m.ids },
		func(h string, m bModel) homun.Gen[int] {
			calledGen++
			return gen.Const(9)
		},
		func(sut *int, h string, n int) struct{} {
			calledCall++
			return struct{}{}
		},
		func(m *bModel, h string, n int, _ struct{}) error {
			calledStep++
			return nil
		},
		stateful.BundleRuleOpts[bModel, string, int]{
			Pre: func(m bModel, h string, n int) bool {
				calledPre++
				return true
			},
			Format: func(h string, n int) string {
				calledFormat++
				return "formatted"
			},
			CloneArgs: func(n int) int {
				calledClone++
				return n
			},
		},
	)

	emptyAct := specBundle.Gen(bModel{}).Example(1)
	if got := emptyAct.String(); got != "<empty bundle>" {
		t.Fatalf("empty bundle String() = %q, want <empty bundle>", got)
	}
	if emptyAct.Pre(bModel{}) {
		t.Fatal("empty bundle Pre() must return false")
	}
	if calledGen != 0 || calledClone != 0 || calledFormat != 0 || calledPre != 0 || calledCall != 0 || calledStep != 0 {
		t.Fatalf("empty bundle unexpectedly invoked hooks: gen=%d clone=%d fmt=%d pre=%d call=%d step=%d",
			calledGen, calledClone, calledFormat, calledPre, calledCall, calledStep)
	}

	// 4. BundleRule non-empty formatting (nil genArgs vs struct{} args vs value args) & membership check.
	var nonEmpty bModel
	nonEmpty.ids.Add("h-1")

	specNilGen := stateful.BundleRule("Close", 1,
		func(m bModel) stateful.Bundle[string] { return m.ids },
		nil,
		func(sut *int, h string, _ struct{}) bool { return true },
		func(m *bModel, h string, _ struct{}, _ bool) error { return nil },
	)
	actNilGen := specNilGen.Gen(nonEmpty).Example(1)
	if got := actNilGen.String(); got != `Close("h-1")` {
		t.Fatalf("BundleRule(nil genArgs) String() = %q, want Close(\"h-1\")", got)
	}
	if !actNilGen.Pre(nonEmpty) {
		t.Fatal("BundleRule Pre should be true when handle is in bundle")
	}
	if actNilGen.Pre(bModel{}) {
		t.Fatal("BundleRule Pre should be false when handle is missing from bundle")
	}

	// nil genArgs with non-struct{} A still consumes 0 extra choices and formats Name(handle).
	specNilGenInt := stateful.BundleRule("CloseInt", 1,
		func(m bModel) stateful.Bundle[string] { return m.ids },
		nil,
		func(sut *int, h string, _ int) struct{} { return struct{}{} },
		func(m *bModel, h string, _ int, _ struct{}) error { return nil },
	)
	if got := specNilGenInt.Gen(nonEmpty).Example(1).String(); got != `CloseInt("h-1")` {
		t.Fatalf("BundleRule(nil genArgs, int A) String() = %q, want CloseInt(\"h-1\")", got)
	}

	// Non-nil genArgs with struct{} A formats Name(handle).
	specEmptyStructGen := stateful.BundleRule("PingHandle", 1,
		func(m bModel) stateful.Bundle[string] { return m.ids },
		func(string, bModel) homun.Gen[struct{}] { return gen.Const(struct{}{}) },
		func(sut *int, h string, _ struct{}) struct{} { return struct{}{} },
		func(m *bModel, h string, _ struct{}, _ struct{}) error { return nil },
	)
	if got := specEmptyStructGen.Gen(nonEmpty).Example(1).String(); got != `PingHandle("h-1")` {
		t.Fatalf("BundleRule(struct{} A) String() = %q, want PingHandle(\"h-1\")", got)
	}

	// Non-nil genArgs with value A formats Name(handle, args).
	specValArgs := stateful.BundleRule("Resize", 1,
		func(m bModel) stateful.Bundle[string] { return m.ids },
		func(string, bModel) homun.Gen[int] { return gen.Const(16) },
		func(sut *int, h string, sz int) int { return sz },
		func(m *bModel, h string, sz int, res int) error { return nil },
	)
	if got := specValArgs.Gen(nonEmpty).Example(1).String(); got != `Resize("h-1", 16)` {
		t.Fatalf("BundleRule(int A) String() = %q, want Resize(\"h-1\", 16)", got)
	}
}

func TestRuleDoubleCloneArgumentIsolation(t *testing.T) {
	// Verify double-clone:
	// 1) Mutating the generator's shared slice after draw does NOT alter planArgs.
	// 2) Mutating callArgs inside call does NOT alter planArgs seen by Format, Pre, or step.
	genBacking := []byte("hello")
	var cloneCalls int
	var stepSaw []byte

	spec := stateful.StaticRule("Write", 1,
		homun.Custom(func(*homun.Source) []byte { return genBacking }),
		func(sut *int, buf []byte) struct{} {
			// Buggy SUT mutates its input slice in place!
			for i := range buf {
				buf[i] = 'Z'
			}
			return struct{}{}
		},
		func(m *int, args []byte, _ struct{}) error {
			stepSaw = slices.Clone(args)
			return nil
		},
		stateful.RuleOpts[int, []byte]{
			CloneArgs: func(b []byte) []byte {
				cloneCalls++
				return slices.Clone(b)
			},
			Pre: func(_ int, args []byte) bool {
				return bytes.Equal(args, []byte("hello"))
			},
		},
	)

	act := spec.Gen(0).Example(1)
	if cloneCalls != 1 {
		t.Fatalf("expected 1 CloneArgs call at draw time, got %d", cloneCalls)
	}
	// Mutate generator's shared slice after draw.
	genBacking[0] = 'X'

	if got := act.String(); got != `Write([]byte("hello"))` {
		t.Fatalf("String() after generator mutation = %q, want Write([]byte(\"hello\"))", got)
	}
	if !act.Pre(0) {
		t.Fatal("Pre() saw mutated generator backing slice")
	}

	var sut int
	obs := act.Invoke(&sut)
	if cloneCalls != 2 {
		t.Fatalf("expected 2nd CloneArgs call immediately before call, got %d", cloneCalls)
	}
	if got := act.String(); got != `Write([]byte("hello"))` {
		t.Fatalf("String() after SUT mutation = %q, want Write([]byte(\"hello\"))", got)
	}
	var m int
	if err := obs.Step(&m); err != nil {
		t.Fatalf("unexpected step error: %v", err)
	}
	if !bytes.Equal(stepSaw, []byte("hello")) {
		t.Fatalf("step saw %q, want \"hello\" (SUT mutation leaked into step)", stepSaw)
	}
}

// mutatingBlobStore is a buggy SUT that mutates the caller's []byte argument in place
// before storing it. Without CloneArgs, both SUT and model would observe the mutated bytes
// and miss the corruption! With CloneArgs, step keeps the untouched planArgs so a subsequent
// Read catches the corrupted value in both sequential Run and concurrent RunParallel.
type mutatingBlobStore struct {
	mu      sync.Mutex
	corrupt bool
	blobs   map[string][]byte
}

func newMutatingBlobStore(corrupt bool) *mutatingBlobStore {
	return &mutatingBlobStore{
		corrupt: corrupt,
		blobs:   make(map[string][]byte),
	}
}

func (s *mutatingBlobStore) Put(key string, payload []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.corrupt && len(payload) > 0 {
		payload[0] ^= 0xff // in-place mutation of caller buffer!
	}
	s.blobs[key] = slices.Clone(payload)
}

func (s *mutatingBlobStore) Get(key string) ([]byte, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.blobs[key]
	if !ok {
		return nil, false
	}
	return slices.Clone(v), true
}

type blobPutArgs struct {
	Key  string
	Data []byte
}

type blobGetRes struct {
	Data []byte
	OK   bool
}

type blobModel struct {
	data map[string][]byte
}

func cloneBlobModel(m blobModel) blobModel {
	out := make(map[string][]byte, len(m.data))
	for k, v := range m.data {
		out[k] = slices.Clone(v)
	}
	return blobModel{data: out}
}

func equalBlobModel(a, b blobModel) bool {
	if len(a.data) != len(b.data) {
		return false
	}
	for k, av := range a.data {
		bv, ok := b.data[k]
		if !ok || !bytes.Equal(av, bv) {
			return false
		}
	}
	return true
}

func buildBlobStoreConfig(corrupt bool) stateful.Config[*mutatingBlobStore, blobModel] {
	keyGen := gen.OneOf("k1", "k2")
	putGen := homun.Custom(func(s *homun.Source) blobPutArgs {
		return blobPutArgs{
			Key:  s.Draw(keyGen),
			Data: s.Draw(gen.Bytes(1, 4)),
		}
	})

	return stateful.Config[*mutatingBlobStore, blobModel]{
		MaxSteps: 20,
		NewSUT:   func() *mutatingBlobStore { return newMutatingBlobStore(corrupt) },
		NewModel: func() blobModel { return blobModel{data: make(map[string][]byte)} },
		Actions: []stateful.ActionSpec[*mutatingBlobStore, blobModel]{
			stateful.StaticRule("Put", 3, putGen,
				func(sut *mutatingBlobStore, args blobPutArgs) struct{} {
					sut.Put(args.Key, args.Data)
					return struct{}{}
				},
				func(m *blobModel, args blobPutArgs, _ struct{}) error {
					m.data[args.Key] = slices.Clone(args.Data)
					return nil
				},
				stateful.RuleOpts[blobModel, blobPutArgs]{
					CloneArgs: func(a blobPutArgs) blobPutArgs {
						return blobPutArgs{Key: a.Key, Data: slices.Clone(a.Data)}
					},
				},
			),
			stateful.StaticRule("Get", 3, keyGen,
				func(sut *mutatingBlobStore, key string) blobGetRes {
					d, ok := sut.Get(key)
					return blobGetRes{Data: d, OK: ok}
				},
				func(m *blobModel, key string, res blobGetRes) error {
					want, wantOK := m.data[key]
					if res.OK != wantOK || !bytes.Equal(res.Data, want) {
						return fmt.Errorf("Get(%q) = (%x, %v), want (%x, %v)", key, res.Data, res.OK, want, wantOK)
					}
					return nil
				},
			),
		},
	}
}

func TestRuleCloneArgsCatchesInPlaceMutationSequentialAndParallel(t *testing.T) {
	// Sequential: clean SUT passes, corrupting SUT is caught thanks to CloneArgs isolation.
	stateful.Run(t, buildBlobStoreConfig(false), homun.WithChecks(20), homun.WithSeed(1))

	seqRes := homun.Run("rule_clone_args_seq_bug", stateful.Property(buildBlobStoreConfig(true)),
		homun.WithChecks(50), homun.WithSeed(1), homun.WithMaxShrinks(500))
	if seqRes.Passed {
		t.Fatal("expected CloneArgs to catch SUT in-place []byte mutation in sequential Run")
	}
	if seqRes.FailureSig != "id=stateful:spec:Get" {
		t.Fatalf("expected FailureSig id=stateful:spec:Get, got %q\n%s", seqRes.FailureSig, seqRes.FailureReport)
	}

	// Parallel: clean SUT passes, corrupting SUT is caught under -race.
	cleanPar := stateful.ParallelConfig[*mutatingBlobStore, blobModel]{
		Config:           buildBlobStoreConfig(false),
		Workers:          2,
		MaxPrefixSteps:   2,
		MaxParallelSteps: 3,
		ParallelRetries:  3,
		CloneModel:       cloneBlobModel,
		EqualModel:       equalBlobModel,
	}
	stateful.RunParallel(t, cleanPar, homun.WithChecks(15), homun.WithSeed(2))

	bugPar := cleanPar
	bugPar.Config = buildBlobStoreConfig(true)
	parRes := homun.Run("rule_clone_args_par_bug", stateful.ParallelProperty(bugPar),
		homun.WithChecks(40), homun.WithSeed(2), homun.WithMaxShrinks(200))
	if parRes.Passed {
		t.Fatal("expected CloneArgs to catch SUT in-place []byte mutation in RunParallel")
	}
	if parRes.FailureSig != "id=stateful:parallel:non_linearizable" && !strings.HasPrefix(parRes.FailureSig, "id=stateful:parallel:prefix_spec:") {
		t.Fatalf("expected non_linearizable or prefix_spec FailureSig, got %q\n%s", parRes.FailureSig, parRes.FailureReport)
	}
}

// TestRuleTypeInferenceAndParallelBundleRebinding verifies:
//   - Zero explicit type arguments on StaticRule, Rule, and BundleRule (with and without opts)
//   - Sequential stateful.Run
//   - Concurrent stateful.RunParallel (-race) with BundleRule retry handle rebinding across
//     distinct runtime-allocated session IDs per retry attempt.
func TestRuleTypeInferenceAndParallelBundleRebinding(t *testing.T) {
	var nonce atomic.Int64

	type updateRes struct {
		val int
		ok  bool
	}
	type getRes struct {
		val int
		ok  bool
	}

	buildCfg := func(buggyDel bool) stateful.Config[*sessionStore, sessionModel] {
		return stateful.Config[*sessionStore, sessionModel]{
			MaxSteps: 25,
			NewSUT: func() *sessionStore {
				return &sessionStore{
					nextID:   nonce.Add(1000),
					sessions: make(map[string]int),
					buggyDel: buggyDel,
				}
			},
			NewModel: func() sessionModel {
				return sessionModel{Values: make(map[string]int)}
			},
			CheckInvariant: func(s *sessionStore, m sessionModel) error {
				s.mu.Lock()
				snap := maps.Clone(s.sessions)
				s.mu.Unlock()
				if !maps.Equal(snap, m.Values) {
					return fmt.Errorf("sessions %v != model %v", snap, m.Values)
				}
				return nil
			},
			Actions: []stateful.ActionSpec[*sessionStore, sessionModel]{
				// StaticRule: 0 explicit type arguments, no opts.
				stateful.StaticRule("Create", 3, gen.IntRange(0, 8),
					func(sut *sessionStore, val int) string {
						return sut.Create(val)
					},
					func(m *sessionModel, val int, id string) error {
						m.IDs.Add(id)
						m.Values[id] = val
						return nil
					},
				),
				// BundleRule: 0 explicit type arguments, non-nil genArgs, with BundleRuleOpts.
				stateful.BundleRule("Update", 3,
					func(m sessionModel) stateful.Bundle[string] { return m.IDs },
					func(id string, m sessionModel) homun.Gen[int] { return gen.IntRange(1, 5) },
					func(sut *sessionStore, id string, delta int) updateRes {
						v, ok := sut.Update(id, delta)
						return updateRes{val: v, ok: ok}
					},
					func(m *sessionModel, id string, delta int, res updateRes) error {
						cur, exists := m.Values[id]
						if res.ok != exists {
							return fmt.Errorf("Update(%s) ok=%v want %v", id, res.ok, exists)
						}
						if !exists {
							return nil
						}
						want := cur + delta
						if res.val != want {
							return fmt.Errorf("Update(%s) val=%d want %d", id, res.val, want)
						}
						m.Values[id] = want
						return nil
					},
					stateful.BundleRuleOpts[sessionModel, string, int]{
						Pre: func(m sessionModel, id string, delta int) bool {
							return delta > 0
						},
					},
				),
				// BundleRule: 0 explicit type arguments, nil genArgs!
				stateful.BundleRule("Delete", 2,
					func(m sessionModel) stateful.Bundle[string] { return m.IDs },
					nil,
					func(sut *sessionStore, id string, _ struct{}) bool {
						return sut.Delete(id)
					},
					func(m *sessionModel, id string, _ struct{}, ok bool) error {
						_, exists := m.Values[id]
						if ok != exists {
							return fmt.Errorf("Delete(%s) ok=%v want %v", id, ok, exists)
						}
						delete(m.Values, id)
						m.IDs.Remove(id)
						return nil
					},
				),
				// Rule: 0 explicit type arguments, model-dependent genArgs.
				stateful.Rule("GetExisting", 2,
					func(m sessionModel) homun.Gen[string] { return m.IDs.Gen() },
					func(sut *sessionStore, id string) getRes {
						v, ok := sut.Get(id)
						return getRes{val: v, ok: ok}
					},
					func(m *sessionModel, id string, res getRes) error {
						want, exists := m.Values[id]
						if res.ok != exists || (exists && res.val != want) {
							return fmt.Errorf("Get(%s) = (%d,%v), want (%d,%v)", id, res.val, res.ok, want, exists)
						}
						return nil
					},
					stateful.RuleOpts[sessionModel, string]{
						Pre: func(m sessionModel, id string) bool { return m.IDs.Contains(id) },
					},
				),
			},
		}
	}

	// Sequential Run passes on clean SUT.
	stateful.Run(t, buildCfg(false), homun.WithChecks(30), homun.WithSeed(42))

	// Sequential Run catches ghost-delete bug and formats cleanly.
	bugRes := homun.Run("bundle_rule_seq_bug", stateful.Property(buildCfg(true)),
		homun.WithChecks(100), homun.WithSeed(42), homun.WithMaxShrinks(500))
	if bugRes.Passed {
		t.Fatal("expected BundleRule sequential run to catch ghost delete bug")
	}
	if !strings.Contains(bugRes.FailureReport, "Create(") || !strings.Contains(bugRes.FailureReport, "Delete(") {
		t.Fatalf("expected readable rule descriptions in failure report:\n%s", bugRes.FailureReport)
	}

	// Concurrent RunParallel with retry handle rebinding across distinct runtime IDs (-race).
	var rebindCount atomic.Int64
	cleanParBase := buildCfg(false)
	cleanParBase.CheckInvariant = nil
	parCfg := stateful.ParallelConfig[*sessionStore, sessionModel]{
		Config:           cleanParBase,
		Workers:          3,
		MaxPrefixSteps:   3,
		MaxParallelSteps: 3,
		ParallelRetries:  5,
		CloneModel:       cloneSessionModel,
		EqualModel:       equalSessionModel,
		FinalSnapshot: func(s *sessionStore) func(sessionModel) error {
			rebindCount.Add(1)
			s.mu.Lock()
			snap := maps.Clone(s.sessions)
			s.mu.Unlock()
			return func(finalM sessionModel) error {
				if !maps.Equal(snap, finalM.Values) {
					return fmt.Errorf("final sessions %v != model %v", snap, finalM.Values)
				}
				return nil
			}
		},
	}
	stateful.RunParallel(t, parCfg, homun.WithChecks(20), homun.WithSeed(99))
	if rebindCount.Load() < 20 {
		t.Fatalf("expected multiple parallel retry attempts, got %d", rebindCount.Load())
	}
}

func TestBundleRuleCloneArgsIsolationAndZeroExtraChoices(t *testing.T) {
	type bm struct{ ids stateful.Bundle[string] }
	var m bm
	m.ids.Add("h1")
	m.ids.Add("h2")

	// Verify BundleRule double-clones args just like Rule/StaticRule.
	backing := []byte("abc")
	var clones int
	var stepArgs []byte
	spec := stateful.BundleRule("Patch", 1,
		func(m bm) stateful.Bundle[string] { return m.ids },
		func(h string, m bm) homun.Gen[[]byte] {
			return homun.Custom(func(*homun.Source) []byte { return backing })
		},
		func(sut *int, h string, data []byte) struct{} {
			data[0] = '!'
			return struct{}{}
		},
		func(m *bm, h string, data []byte, _ struct{}) error {
			stepArgs = slices.Clone(data)
			return nil
		},
		stateful.BundleRuleOpts[bm, string, []byte]{
			CloneArgs: func(b []byte) []byte {
				clones++
				return slices.Clone(b)
			},
		},
	)

	act := spec.Gen(m).Example(1)
	if clones != 1 {
		t.Fatalf("expected 1 CloneArgs call at draw time, got %d", clones)
	}
	backing[0] = '?'
	var sut int
	obs := act.Invoke(&sut)
	if clones != 2 {
		t.Fatalf("expected 2nd CloneArgs call before call, got %d", clones)
	}
	if err := obs.Step(&m); err != nil {
		t.Fatalf("unexpected step error: %v", err)
	}
	if !bytes.Equal(stepArgs, []byte("abc")) {
		t.Fatalf("BundleRule step saw %q, want \"abc\"", stepArgs)
	}

	// Verify BundleRule with genArgs == nil consumes exactly 1 choice (handle index only).
	nilGenSpec := stateful.BundleRule("Inspect", 1,
		func(m bm) stateful.Bundle[string] { return m.ids },
		nil,
		func(sut *int, h string, _ struct{}) struct{} { return struct{}{} },
		func(m *bm, h string, _ struct{}, _ struct{}) error { return nil },
	)
	res := homun.Run("bundle_rule_nil_gen_choices", func(ht *homun.T) {
		a := ht.Draw("act", nilGenSpec.Gen(m))
		if a.String() == "" {
			ht.Fatal("empty description")
		}
		ht.Fatal("force capture choice count")
	}, homun.WithChecks(1), homun.WithSeed(1), homun.WithMaxShrinks(1))
	if res.Passed {
		t.Fatal("expected forced failure")
	}
	if res.OrigChoices != 1 {
		t.Fatalf("BundleRule with nil genArgs consumed %d choices, want 1 (handle index only)", res.OrigChoices)
	}
}

func TestRuleCloneArgsPanicAttributedToModelPanic(t *testing.T) {
	// Sequential: pre-call CloneArgs panic (2nd call) must report stateful:model_panic, not SUT panic.
	var calls atomic.Int32
	seqCfg := stateful.Config[*int, int]{
		MaxSteps: 3,
		NewSUT:   func() *int { v := 0; return &v },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*int, int]{
			stateful.StaticRule("BadClone", 1, gen.Const(1),
				func(sut *int, a int) struct{} { return struct{}{} },
				func(m *int, a int, _ struct{}) error { return nil },
				stateful.RuleOpts[int, int]{
					CloneArgs: func(a int) int {
						if calls.Add(1)%2 == 0 {
							panic("clone boom")
						}
						return a
					},
				},
			),
		},
	}
	seqRes := homun.Run("rule_clone_panic_seq", stateful.Property(seqCfg),
		homun.WithChecks(5), homun.WithSeed(1), homun.WithMaxShrinks(20))
	if seqRes.Passed {
		t.Fatal("expected panicking CloneArgs to fail")
	}
	if !strings.Contains(seqRes.FailureSig, "stateful:model_panic:BadClone:CloneArgs") {
		t.Fatalf("expected stateful:model_panic:BadClone:CloneArgs signature, got %q\n%s", seqRes.FailureSig, seqRes.FailureReport)
	}

	// Parallel: pre-call CloneArgs panic in worker must report stateful:parallel:model_panic.
	var parCalls atomic.Int32
	parCfg := stateful.ParallelConfig[*int, int]{
		NewSUT:   func() *int { v := 0; return &v },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*int, int]{
			stateful.StaticRule("BadClonePar", 1, gen.Const(1),
				func(sut *int, a int) struct{} { return struct{}{} },
				func(m *int, a int, _ struct{}) error { return nil },
				stateful.RuleOpts[int, int]{
					CloneArgs: func(a int) int {
						if parCalls.Add(1) > 10 {
							panic("worker clone boom")
						}
						return a
					},
				},
			),
		},
		Workers:          2,
		MaxPrefixSteps:   0,
		MaxParallelSteps: 2,
		ParallelRetries:  2,
		CloneModel:       func(m int) int { return m },
		EqualModel:       func(a, b int) bool { return a == b },
	}
	parRes := homun.Run("rule_clone_panic_par", stateful.ParallelProperty(parCfg),
		homun.WithChecks(10), homun.WithSeed(2), homun.WithMaxShrinks(10))
	if parRes.Passed {
		t.Fatal("expected panicking worker CloneArgs to fail")
	}
	if !strings.Contains(parRes.FailureSig, "stateful:parallel:model_panic") {
		t.Fatalf("expected stateful:parallel:model_panic signature, got %q\n%s", parRes.FailureSig, parRes.FailureReport)
	}
}

type indeterminateRPCRes struct {
	val      int
	timedOut bool
}

func (r indeterminateRPCRes) IsIndeterminate() bool { return r.timedOut }

type typedNilIndetRes struct{ timedOut bool }

func (r *typedNilIndetRes) IsIndeterminate() bool { return r.timedOut }

func TestRuleIndeterminateResultAndTypedNilSafety(t *testing.T) {
	// 1. Typed-nil pointer implementing IndeterminateResult must never panic inside Rule.Invoke.
	nilRule := stateful.StaticRule("NilPtr", 1, gen.Const(struct{}{}),
		func(sut *int, _ struct{}) *typedNilIndetRes { return nil },
		func(m *int, _ struct{}, res *typedNilIndetRes) error {
			if res != nil {
				return fmt.Errorf("expected nil")
			}
			return nil
		},
	)
	nilCfg := stateful.Config[*int, int]{
		MaxSteps: 5,
		NewSUT:   func() *int { v := 0; return &v },
		NewModel: func() int { return 0 },
		Actions:  []stateful.ActionSpec[*int, int]{nilRule},
	}
	if res := homun.Run("rule_typed_nil_indet", stateful.Property(nilCfg), homun.WithChecks(10), homun.WithSeed(1)); !res.Passed {
		t.Fatalf("typed-nil IndeterminateResult failed:\n%s", res.FailureReport)
	}

	// 2. BundleRule returning IndeterminateResult works with ParallelProperty linearizer
	// both when the server applies before timeout and when it drops before timeout.
	type acctSUT struct {
		mu             sync.Mutex
		nextID         int
		balances       map[string]int
		applyOnTimeout bool
	}
	type acctModel struct {
		ids      stateful.Bundle[string]
		balances map[string]int
	}
	for _, applyOnTimeout := range []bool{true, false} {
		cfg := stateful.ParallelConfig[*acctSUT, acctModel]{
			NewSUT: func() *acctSUT {
				return &acctSUT{balances: map[string]int{"a0": 0}, applyOnTimeout: applyOnTimeout}
			},
			NewModel: func() acctModel {
				var b stateful.Bundle[string]
				b.Add("a0")
				return acctModel{ids: b, balances: map[string]int{"a0": 0}}
			},
			Actions: []stateful.ActionSpec[*acctSUT, acctModel]{
				stateful.BundleRule("AddTimeout", 3,
					func(m acctModel) stateful.Bundle[string] { return m.ids },
					func(string, acctModel) homun.Gen[int] { return gen.IntRange(1, 3) },
					func(s *acctSUT, id string, delta int) indeterminateRPCRes {
						s.mu.Lock()
						defer s.mu.Unlock()
						if s.applyOnTimeout {
							s.balances[id] += delta
						}
						return indeterminateRPCRes{timedOut: true}
					},
					func(m *acctModel, id string, delta int, res indeterminateRPCRes) error {
						m.balances[id] += delta
						return nil
					},
				),
				stateful.BundleRule("Get", 2,
					func(m acctModel) stateful.Bundle[string] { return m.ids },
					nil,
					func(s *acctSUT, id string, _ struct{}) indeterminateRPCRes {
						s.mu.Lock()
						defer s.mu.Unlock()
						return indeterminateRPCRes{val: s.balances[id]}
					},
					func(m *acctModel, id string, _ struct{}, res indeterminateRPCRes) error {
						if m.balances[id] != res.val {
							return fmt.Errorf("balance %d != model %d", res.val, m.balances[id])
						}
						return nil
					},
				),
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 3,
			ParallelRetries:  3,
			CloneModel: func(m acctModel) acctModel {
				return acctModel{ids: m.ids.Clone(), balances: maps.Clone(m.balances)}
			},
			EqualModel: func(a, b acctModel) bool {
				return a.ids.Equal(b.ids) && maps.Equal(a.balances, b.balances)
			},
			FinalSnapshot: func(s *acctSUT) func(acctModel) error {
				s.mu.Lock()
				snap := maps.Clone(s.balances)
				s.mu.Unlock()
				return func(m acctModel) error {
					if !maps.Equal(snap, m.balances) {
						return fmt.Errorf("final %v != model %v", snap, m.balances)
					}
					return nil
				}
			},
		}
		res := homun.Run(fmt.Sprintf("bundle_rule_indet_%v", applyOnTimeout),
			stateful.ParallelProperty(cfg), homun.WithChecks(20), homun.WithSeed(7))
		if !res.Passed {
			t.Fatalf("applyOnTimeout=%v failed:\n%s", applyOnTimeout, res.FailureReport)
		}
	}
}
