package stateful_test

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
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
// 1. Lost-Update Counter (race-detector clean, but NON-linearizable!)
//    Tests BOTH with runtime.Gosched() AND without runtime.Gosched() (Fable M3).
// ============================================================================

type lostUpdateCounter struct {
	mu      sync.Mutex
	val     int
	buggy   bool
	gosched bool
}

func (c *lostUpdateCounter) Inc() int {
	c.mu.Lock()
	v := c.val
	if c.buggy {
		c.mu.Unlock()
		if c.gosched {
			runtime.Gosched()
		}
		c.mu.Lock()
	}
	v++
	c.val = v
	c.mu.Unlock()
	return v
}

func (c *lostUpdateCounter) Get() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.val
}

type cntInc struct{ stateful.AlwaysPre[int] }

func (cntInc) String() string { return "Inc()" }
func (cntInc) Invoke(c *lostUpdateCounter) stateful.Observation[int] {
	got := c.Inc()
	return stateful.Observe(fmt.Sprintf("%d", got), func(m *int) error {
		*m++
		if got != *m {
			return fmt.Errorf("got %d, want %d", got, *m)
		}
		return nil
	})
}

type cntGet struct{ stateful.AlwaysPre[int] }

func (cntGet) String() string { return "Get()" }
func (cntGet) Invoke(c *lostUpdateCounter) stateful.Observation[int] {
	got := c.Get()
	return stateful.Observe(fmt.Sprintf("%d", got), func(m *int) error {
		if got != *m {
			return fmt.Errorf("got %d, want %d", got, *m)
		}
		return nil
	})
}

func TestRunParallelDetectsLostUpdateAndLinearizablePasses(t *testing.T) {
	makeCfg := func(buggy, gosched bool) stateful.ParallelConfig[*lostUpdateCounter, int] {
		return stateful.ParallelConfig[*lostUpdateCounter, int]{
			NewSUT:   func() *lostUpdateCounter { return &lostUpdateCounter{buggy: buggy, gosched: gosched} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*lostUpdateCounter, int]{
				stateful.StaticSpec("Inc", 3, gen.Const(cntInc{})),
				stateful.StaticSpec("Get", 1, gen.Const(cntGet{})),
			},
			CheckInvariant: func(c *lostUpdateCounter, m int) error {
				if got := c.Get(); got != m {
					return fmt.Errorf("final counter=%d != model=%d", got, m)
				}
				return nil
			},
			Workers:          3,
			MaxPrefixSteps:   2,
			MaxParallelSteps: 4,
			ParallelRetries:  10,
			ShrinkRetries:    40,
			CloneModel:       func(m int) int { return m },
			EqualModel:       func(a, b int) bool { return a == b },
			HashModel:        func(m int) uint64 { return uint64(m) },
		}
	}

	// 1. Atomic/mutex-protected counter passes RunParallel cleanly under -race.
	stateful.RunParallel(t, makeCfg(false, false), homun.WithChecks(30), homun.WithSeed(1))

	// 2. Lost-update counter with Gosched is caught & shrunk with ASCII timeline.
	res := homun.Run(t.Name(), stateful.ParallelProperty(makeCfg(true, true)),
		homun.WithChecks(50),
		homun.WithSeed(42),
		homun.WithMaxShrinks(200),
	)
	if res.Passed {
		t.Fatalf("expected lost-update counter to be caught as non-linearizable")
	}
	if res.FailureSig != "id=stateful:parallel:non_linearizable" {
		t.Fatalf("expected non_linearizable sig, got %q\n%s", res.FailureSig, res.FailureReport)
	}
	if !strings.Contains(res.FailureReport, " |") || !strings.Contains(res.FailureReport, "Inc()") {
		t.Fatalf("expected ASCII timeline in report, got:\n%s", res.FailureReport)
	}

	// 3. No-Gosched real race (Unlock immediately followed by Lock) — stepBarrier + ShrinkRetries
	//    must still catch it when GOMAXPROCS > 1.
	if runtime.GOMAXPROCS(0) >= 2 {
		noG := makeCfg(true, false)
		noG.Workers = 4
		noG.ParallelRetries = 40
		noG.ShrinkRetries = 80
		resNoG := homun.Run(t.Name()+"_nogosched", stateful.ParallelProperty(noG),
			homun.WithChecks(40),
			homun.WithSeed(7),
			homun.WithMaxShrinks(100),
		)
		if resNoG.Passed {
			t.Logf("note: no-Gosched race did not trigger on this CPU schedule")
		} else {
			if resNoG.FailureSig != "id=stateful:parallel:non_linearizable" {
				t.Fatalf("expected non_linearizable sig for no-Gosched race, got %q\n%s",
					resNoG.FailureSig, resNoG.FailureReport)
			}
			t.Logf("No-Gosched race caught: status=%s choices=%d->%d",
				resNoG.ShrinkStatus, resNoG.OrigChoices, resNoG.MinChoices)
		}
	}
}

// ============================================================================
// 2. Prefix Model Advancement & Worker Pre Filtering (Astra #3 & Fable M1)
// ============================================================================

type neverPreAct struct{}

func (neverPreAct) String() string { return "Forbidden()" }
func (neverPreAct) Pre(int) bool   { return false }
func (neverPreAct) Invoke(*lostUpdateCounter) stateful.Observation[int] {
	panic("Pre==false action must NEVER be invoked in parallel workers")
}

func TestRunParallelRespectsPreAndAdvancesPrefixModel(t *testing.T) {
	seenModels := make(map[int]bool)
	var mu sync.Mutex

	cfg := stateful.ParallelConfig[*lostUpdateCounter, int]{
		NewSUT:   func() *lostUpdateCounter { return &lostUpdateCounter{buggy: false} },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*lostUpdateCounter, int]{
			stateful.Spec("Inc", 4, func(m int) homun.Gen[cntInc] {
				mu.Lock()
				seenModels[m] = true
				mu.Unlock()
				return gen.Const(cntInc{})
			}),
			// Always Pre==false: must NEVER panic!
			stateful.StaticSpec("Forbidden", 4, gen.Const(neverPreAct{})),
		},
		Workers:          3,
		MaxPrefixSteps:   5,
		MaxParallelSteps: 3,
		ParallelRetries:  3,
		CloneModel:       func(m int) int { return m },
		EqualModel:       func(a, b int) bool { return a == b },
	}

	stateful.RunParallel(t, cfg, homun.WithChecks(40), homun.WithSeed(19))

	// Must have observed multiple non-zero post-prefix model states (not just initial 0)!
	if len(seenModels) < 3 {
		t.Fatalf("expected prefix to advance model across states, only saw %v", seenModels)
	}
}

// ============================================================================
// 3. Properly Synchronized Concurrent KV Store (4 workers, -race clean)
// ============================================================================

type syncKV struct {
	mu sync.Mutex
	m  map[string]int64
}

func (s *syncKV) Put(k string, v int64) {
	s.mu.Lock()
	s.m[k] = v
	s.mu.Unlock()
}

func (s *syncKV) Get(k string) (int64, bool) {
	s.mu.Lock()
	v, ok := s.m[k]
	s.mu.Unlock()
	return v, ok
}

type syncPut struct {
	stateful.AlwaysPre[kvModel]
	k string
	v int64
}

func (a syncPut) String() string { return fmt.Sprintf("Put(%q,%d)", a.k, a.v) }
func (a syncPut) Invoke(s *syncKV) stateful.Observation[kvModel] {
	s.Put(a.k, a.v)
	return stateful.Observe("ok", func(m *kvModel) error { (*m)[a.k] = a.v; return nil })
}

type syncGet struct {
	stateful.AlwaysPre[kvModel]
	k string
}

func (a syncGet) String() string { return fmt.Sprintf("Get(%q)", a.k) }
func (a syncGet) Invoke(s *syncKV) stateful.Observation[kvModel] {
	v, ok := s.Get(a.k)
	return stateful.Observe(fmt.Sprintf("(%d,%v)", v, ok), func(m *kvModel) error {
		wv, wok := (*m)[a.k]
		if ok != wok || v != wv {
			return fmt.Errorf("got=(%d,%v) want=(%d,%v)", v, ok, wv, wok)
		}
		return nil
	})
}

func TestRunParallelMutexKVPasses(t *testing.T) {
	keyGen := gen.OneOf("a", "b")
	valGen := gen.IntRange[int64](0, 5)
	cfg := stateful.ParallelConfig[*syncKV, kvModel]{
		NewSUT:   func() *syncKV { return &syncKV{m: make(map[string]int64)} },
		NewModel: func() kvModel { return make(kvModel) },
		Actions: []stateful.ActionSpec[*syncKV, kvModel]{
			stateful.StaticSpec("Put", 2, homun.Custom(func(s *homun.Source) syncPut {
				return syncPut{k: s.Draw(keyGen), v: s.Draw(valGen)}
			})),
			stateful.StaticSpec("Get", 2, keyGen.Map(func(k string) syncGet { return syncGet{k: k} })),
		},
		Workers:          4,
		MaxPrefixSteps:   3,
		MaxParallelSteps: 3,
		ParallelRetries:  3,
		CloneModel:       func(m kvModel) kvModel { return maps.Clone(m) },
		EqualModel:       func(a, b kvModel) bool { return maps.Equal(a, b) },
	}
	stateful.RunParallel(t, cfg, homun.WithChecks(30), homun.WithSeed(7))
}

// ============================================================================
// 4. Go 1.27 testing/synctest Bubble: Real TTL Expiration, CloseSUT & NewSUT Panic
// ============================================================================

type ttlEntry struct {
	val    int
	expire time.Time
}

type ttlCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	entries map[string]ttlEntry
	seq     atomic.Int64
}

func newTTLCache(ttl time.Duration) *ttlCache {
	return &ttlCache{ttl: ttl, entries: make(map[string]ttlEntry)}
}

func (c *ttlCache) Set(k string, v int) {
	c.mu.Lock()
	c.entries[k] = ttlEntry{val: v, expire: time.Now().Add(c.ttl)}
	c.mu.Unlock()
}

func (c *ttlCache) Get(k string) (int, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[k]
	if !ok || !time.Now().Before(e.expire) {
		delete(c.entries, k)
		return 0, false
	}
	return e.val, true
}

func (c *ttlCache) PutUniqueAndWaitExpire(v int) (int, bool) {
	k := fmt.Sprintf("exp-%d-%d", v, c.seq.Add(1))
	c.Set(k, v)
	time.Sleep(c.ttl + time.Second) // 6s virtual sleep -> guarantees expiration!
	return c.Get(k)
}

type ttlExpireCheck struct {
	stateful.AlwaysPre[int]
	v int
}

func (a ttlExpireCheck) String() string { return fmt.Sprintf("PutExpire(%d)", a.v) }
func (a ttlExpireCheck) Invoke(c *ttlCache) stateful.Observation[int] {
	_, ok := c.PutUniqueAndWaitExpire(a.v)
	return stateful.Observe(fmt.Sprintf("live=%v", ok), func(_ *int) error {
		if ok {
			return fmt.Errorf("unique key did not expire after TTL")
		}
		return nil
	})
}

func TestRunParallelSyncTestBubbleTTLExpirationAndNewSUTPanic(t *testing.T) {
	// 1. Real 5s TTL expiration + CloseSUT inside synctest bubble finishes in milliseconds!
	var opened, closed atomic.Int64
	start := time.Now()
	cfg := stateful.ParallelConfig[*ttlCache, int]{
		NewSUT: func() *ttlCache {
			opened.Add(1)
			return newTTLCache(5 * time.Second)
		},
		CloseSUT: func(_ *ttlCache) { closed.Add(1) },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*ttlCache, int]{
			stateful.StaticSpec("PutExpire", 1, gen.IntRange(1, 5).Map(func(v int) ttlExpireCheck {
				return ttlExpireCheck{v: v}
			})),
		},
		Workers:          3,
		MaxPrefixSteps:   1,
		MaxParallelSteps: 2,
		ParallelRetries:  3,
		UseSyncTest:      true,
		CloneModel:       func(m int) int { return m },
		EqualModel:       func(a, b int) bool { return a == b },
	}
	stateful.RunParallel(t, cfg, homun.WithChecks(20), homun.WithSeed(11))

	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("synctest bubble took too long (%v); virtual clock may not be active", elapsed)
	}
	if opened.Load() != closed.Load() || opened.Load() == 0 {
		t.Fatalf("CloseSUT mismatch in synctest bubble: opened=%d closed=%d", opened.Load(), closed.Load())
	}

	// 2. Regression for Fable M2 & Astra #5: NewSUT panicking inside UseSyncTest bubble
	//    must NOT crash the test binary; it must be caught cleanly as stateful:parallel:sut_panic!
	var calls atomic.Int64
	panicCfg := stateful.ParallelConfig[struct{}, int]{
		NewSUT: func() struct{} {
			if calls.Add(1) >= 2 {
				panic("NewSUT boom inside synctest")
			}
			return struct{}{}
		},
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[struct{}, int]{
			stateful.StaticSpec("Noop", 1, gen.Const(parNoop{})),
		},
		Workers:          2,
		MaxPrefixSteps:   0,
		MaxParallelSteps: 1,
		ParallelRetries:  1,
		UseSyncTest:      true,
		CloneModel:       func(m int) int { return m },
	}
	res := homun.Run("synctest_newsut_panic", stateful.ParallelPropertyWithT(t, panicCfg),
		homun.WithChecks(10), homun.WithSeed(1), homun.WithMaxShrinks(10))
	if res.Passed {
		t.Fatalf("expected NewSUT panic inside synctest bubble to fail cleanly")
	}
	if res.FailureSig != "id=stateful:parallel:sut_panic" {
		t.Fatalf("expected stateful:parallel:sut_panic, got %q\n%s", res.FailureSig, res.FailureReport)
	}
}

type parNoop struct{ stateful.AlwaysPre[int] }

func (parNoop) String() string                            { return "Noop()" }
func (parNoop) Invoke(struct{}) stateful.Observation[int] { return stateful.Observe[int]("ok", nil) }

// ============================================================================
// 5. SUT Panic, Worker Goexit, Model Panic, and All-Unknown Handling
// ============================================================================

func TestRunParallelPanicGoexitAndUnknownHandling(t *testing.T) {
	t.Run("sut_panic_joins_workers_and_closes_sut", func(t *testing.T) {
		var opened, closed atomic.Int64
		cfg := stateful.ParallelConfig[*atomic.Int64, int]{
			NewSUT: func() *atomic.Int64 {
				opened.Add(1)
				return &atomic.Int64{}
			},
			CloseSUT: func(_ *atomic.Int64) { closed.Add(1) },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*atomic.Int64, int]{
				stateful.StaticSpec("Boom", 1, gen.Const(parBoomAct{})),
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 2,
			ParallelRetries:  1,
			CloneModel:       func(m int) int { return m },
		}

		res := homun.Run(t.Name(), stateful.ParallelProperty(cfg), homun.WithChecks(50), homun.WithSeed(1))
		if res.Passed {
			t.Fatalf("expected parallel SUT panic failure")
		}
		if res.FailureSig != "id=stateful:parallel:sut_panic" {
			t.Fatalf("expected stateful:parallel:sut_panic, got %q", res.FailureSig)
		}
		if !strings.Contains(res.FailureReport, "[INCOMPLETE]") {
			t.Fatalf("expected [INCOMPLETE] op in timeline, got:\n%s", res.FailureReport)
		}
		if opened.Load() != closed.Load() || opened.Load() == 0 {
			t.Fatalf("CloseSUT leak on parallel SUT panic: opened=%d closed=%d", opened.Load(), closed.Load())
		}
	})

	t.Run("worker_goexit_detected_not_linearizable", func(t *testing.T) {
		cfg := stateful.ParallelConfig[struct{}, int]{
			NewSUT:   func() struct{} { return struct{}{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[struct{}, int]{
				stateful.StaticSpec("Goexit", 1, gen.Const(parGoexitAct{})),
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 2,
			ParallelRetries:  1,
			CloneModel:       func(m int) int { return m },
		}
		res := homun.Run(t.Name(), stateful.ParallelProperty(cfg), homun.WithChecks(30), homun.WithSeed(1))
		if res.Passed {
			t.Fatalf("worker Goexit was silently treated as Linearizable!")
		}
		if res.FailureSig != "id=stateful:parallel:worker_goexit" {
			t.Fatalf("expected stateful:parallel:worker_goexit, got %q\n%s", res.FailureSig, res.FailureReport)
		}
		if !strings.Contains(res.FailureReport, "[INCOMPLETE]") {
			t.Fatalf("expected [INCOMPLETE] op preserved on worker Goexit, got:\n%s", res.FailureReport)
		}
	})

	t.Run("model_panic_separated_from_non_linearizable", func(t *testing.T) {
		cfg := stateful.ParallelConfig[struct{}, int]{
			NewSUT:   func() struct{} { return struct{}{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[struct{}, int]{
				stateful.StaticSpec("BadModel", 1, gen.Const(badModelAct{})),
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 2,
			ParallelRetries:  1,
			CloneModel:       func(m int) int { return m },
		}

		res := homun.Run(t.Name(), stateful.ParallelProperty(cfg), homun.WithChecks(50), homun.WithSeed(1))
		if res.Passed {
			t.Fatalf("expected model panic failure")
		}
		if res.FailureSig != "id=stateful:parallel:model_panic" {
			t.Fatalf("expected stateful:parallel:model_panic, got %q", res.FailureSig)
		}
	})

	t.Run("all_unknown_discards_not_pass", func(t *testing.T) {
		// MaxLinearizeNodes=1 forces Unknown whenever >=2 ops execute; must NOT pass silently!
		cfg := stateful.ParallelConfig[struct{}, int]{
			NewSUT:   func() struct{} { return struct{}{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[struct{}, int]{
				stateful.StaticSpec("Noop", 1, gen.Const(parNoop{})),
			},
			Workers:           2,
			MaxPrefixSteps:    0,
			MaxParallelSteps:  3,
			ParallelRetries:   2,
			MaxLinearizeNodes: 1,
			CloneModel:        func(m int) int { return m },
		}
		res := homun.Run(t.Name(), stateful.ParallelProperty(cfg),
			homun.WithChecks(30), homun.WithMaxDiscards(20), homun.WithSeed(1))
		if strings.Contains(res.FailureSig, "model_panic") {
			t.Fatalf("Unknown check must never be misclassified as model_panic: %q\n%s", res.FailureSig, res.FailureReport)
		}
		if res.FailureSig == "id=stateful:parallel:non_linearizable" {
			t.Fatalf("Unknown check must never be misclassified as non_linearizable:\n%s", res.FailureReport)
		}
		if res.Discards == 0 {
			t.Fatalf("expected Unknown checks to discard rather than silently pass (passed=%v checks=%d discards=%d)",
				res.Passed, res.Checks, res.Discards)
		}
	})
}

type parBoomAct struct{ stateful.AlwaysPre[int] }

func (parBoomAct) String() string { return "Boom()" }
func (parBoomAct) Invoke(_ *atomic.Int64) stateful.Observation[int] {
	panic("parallel sut crash")
}

type parGoexitAct struct{ stateful.AlwaysPre[int] }

func (parGoexitAct) String() string { return "Goexit()" }
func (parGoexitAct) Invoke(struct{}) stateful.Observation[int] {
	runtime.Goexit()
	return nil
}

type blockSUT struct {
	stopOnce     sync.Once
	stopCh       chan struct{}
	closed       atomic.Bool
	afterCloseOp atomic.Int64
}

func newBlockSUT() *blockSUT { return &blockSUT{stopCh: make(chan struct{})} }
func (b *blockSUT) Close() {
	b.closed.Store(true)
	b.stopOnce.Do(func() { close(b.stopCh) })
}

type blockAct struct{ stateful.AlwaysPre[int] }

func (blockAct) String() string { return "Deadlock()" }
func (blockAct) Invoke(s *blockSUT) stateful.Observation[int] {
	if s.closed.Load() {
		s.afterCloseOp.Add(1)
		return stateful.Observe("Deadlock() -> after_close", func(m *int) error { return nil })
	}
	<-s.stopCh
	return stateful.Observe("Deadlock() -> unblocked", func(m *int) error { return nil })
}

type mutexLeakSUT struct {
	mu sync.Mutex
}

func (s *mutexLeakSUT) Leak() {
	s.mu.Lock()
	// Intentionally never unlocks -> next Lock or CloseSUT deadlocks!
}

func (s *mutexLeakSUT) Close() {
	s.mu.Lock()
	s.mu.Unlock()
}

type mutexLeakAct struct{ stateful.AlwaysPre[int] }

func (mutexLeakAct) String() string { return "LeakLock()" }
func (mutexLeakAct) Invoke(s *mutexLeakSUT) stateful.Observation[int] {
	s.Leak()
	return stateful.Observe("LeakLock()", func(m *int) error { return nil })
}

type chanBlockAct struct{ stateful.AlwaysPre[int] }

func (chanBlockAct) String() string { return "ChanWait()" }
func (chanBlockAct) Invoke(ch chan struct{}) stateful.Observation[int] {
	<-ch
	return stateful.Observe("ChanWait()", func(m *int) error { return nil })
}

type regSUT struct {
	mu  sync.Mutex
	val int
}

func (r *regSUT) Write(v int) {
	r.mu.Lock()
	r.val = v
	r.mu.Unlock()
}

func (r *regSUT) Read() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.val
}

type regWriteAct struct {
	stateful.AlwaysPre[int]
	v int
}

func (a regWriteAct) String() string { return fmt.Sprintf("Write(%d)", a.v) }
func (a regWriteAct) Invoke(r *regSUT) stateful.Observation[int] {
	r.Write(a.v)
	return stateful.Observe(a.String(), func(m *int) error {
		*m = a.v
		return nil
	})
}

// TestRunParallelAttemptTimeoutFinalSnapshotAndDiagnostics verifies Item 3 enhancements:
//  1. Non-synctest AttemptTimeout watchdog catches hung workers without hanging `go test`,
//     reports `stateful:parallel:deadlock` + stuck in-flight op timeline, and is -race clean.
//  2. FinalSnapshot is called ONCE per attempt at quiescence (not per DFS leaf), works inside
//     UseSyncTest bubbles while deferring linearize.Check outside the bubble, and catches panics.
//  3. MaxUnknownRatio validation & diagnostic path.
func TestRunParallelAttemptTimeoutFinalSnapshotAndDiagnostics(t *testing.T) {
	t.Run("non_synctest_deadlock_watchdog", func(t *testing.T) {
		var afterCloseTotal atomic.Int64
		start := time.Now()
		cfg := stateful.ParallelConfig[*blockSUT, int]{
			NewSUT: newBlockSUT,
			CloseSUT: func(s *blockSUT) {
				s.Close()
				time.Sleep(5 * time.Millisecond)
				afterCloseTotal.Add(s.afterCloseOp.Load())
			},
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*blockSUT, int]{
				stateful.StaticSpec[*blockSUT, int]("Deadlock", 1, gen.Const(blockAct{})),
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 3,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			AttemptTimeout:   40 * time.Millisecond,
			CloneModel:       func(m int) int { return m },
		}
		res := homun.Run(t.Name(), stateful.ParallelProperty(cfg),
			homun.WithChecks(20), homun.WithMaxShrinks(5), homun.WithSeed(1))
		elapsed := time.Since(start)
		if res.Passed {
			t.Fatalf("expected AttemptTimeout watchdog to catch deadlocked worker")
		}
		if !strings.Contains(res.FailureSig, "stateful:parallel:deadlock") {
			t.Fatalf("expected FailureSig containing stateful:parallel:deadlock, got %q (report:\n%s)", res.FailureSig, res.FailureReport)
		}
		if !strings.Contains(res.FailureReport, "Deadlock()") || !strings.Contains(res.FailureReport, "AttemptTimeout") {
			t.Fatalf("expected stuck in-flight op & AttemptTimeout in report, got:\n%s", res.FailureReport)
		}
		if afterCloseTotal.Load() != 0 {
			t.Fatalf("expected ZERO Invoke calls after timeout/CloseSUT, got %d", afterCloseTotal.Load())
		}
		if elapsed > 3*time.Second {
			t.Fatalf("watchdog took too long: %v", elapsed)
		}
	})

	t.Run("close_sut_blocks_on_leaked_mutex", func(t *testing.T) {
		start := time.Now()
		cfg := stateful.ParallelConfig[*mutexLeakSUT, int]{
			NewSUT:   func() *mutexLeakSUT { return &mutexLeakSUT{} },
			CloseSUT: func(s *mutexLeakSUT) { s.Close() }, // blocks on leaked mutex!
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*mutexLeakSUT, int]{
				stateful.StaticSpec[*mutexLeakSUT, int]("LeakLock", 1, gen.Const(mutexLeakAct{})),
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 2,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			AttemptTimeout:   40 * time.Millisecond,
			CloneModel:       func(m int) int { return m },
		}
		res := homun.Run(t.Name(), stateful.ParallelProperty(cfg),
			homun.WithChecks(20), homun.WithMaxShrinks(2), homun.WithSeed(1))
		elapsed := time.Since(start)
		if res.Passed || !strings.Contains(res.FailureSig, "stateful:parallel:deadlock") {
			t.Fatalf("expected deadlock failure when CloseSUT also blocks, passed=%v sig=%q report=%s",
				res.Passed, res.FailureSig, res.FailureReport)
		}
		if !strings.Contains(res.FailureReport, "CloseSUT") || !strings.Contains(res.FailureReport, "blocked") {
			t.Fatalf("expected CloseSUT blocked note in report, got:\n%s", res.FailureReport)
		}
		if elapsed > 2*time.Second {
			t.Fatalf("blocked CloseSUT hung too long: %v", elapsed)
		}
	})

	t.Run("synctest_channel_deadlock_classified_with_timeline", func(t *testing.T) {
		cfg := stateful.ParallelConfig[chan struct{}, int]{
			NewSUT:   func() chan struct{} { return make(chan struct{}) },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[chan struct{}, int]{
				stateful.StaticSpec[chan struct{}, int]("ChanWait", 1, gen.Const(chanBlockAct{})),
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 2,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			CloneModel:       func(m int) int { return m },
			UseSyncTest:      true,
		}
		res := homun.Run(t.Name(), stateful.ParallelPropertyWithT(t, cfg),
			homun.WithChecks(20), homun.WithMaxShrinks(2), homun.WithSeed(1))
		if res.Passed || !strings.Contains(res.FailureSig, "stateful:parallel:deadlock") {
			t.Fatalf("expected synctest bubble deadlock classification, passed=%v sig=%q report:\n%s",
				res.Passed, res.FailureSig, res.FailureReport)
		}
		if !strings.Contains(res.FailureReport, "ChanWait()") {
			t.Fatalf("expected in-flight ChanWait() timeline in synctest deadlock report, got:\n%s", res.FailureReport)
		}
	})

	t.Run("final_snapshot_once_per_attempt_with_synctest", func(t *testing.T) {
		var snapshotCalls atomic.Int64
		var attempts atomic.Int64
		cfg := stateful.ParallelConfig[*regSUT, int]{
			NewSUT: func() *regSUT {
				attempts.Add(1)
				return &regSUT{}
			},
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*regSUT, int]{
				stateful.StaticSpec[*regSUT, int]("Write", 1, gen.IntRange(1, 3).Map(func(v int) regWriteAct {
					return regWriteAct{v: v}
				})),
			},
			Workers:          3,
			MaxPrefixSteps:   1,
			MaxParallelSteps: 3,
			ParallelRetries:  3,
			CloneModel:       func(m int) int { return m },
			EqualModel:       func(a, b int) bool { return a == b },
			HashModel:        func(m int) uint64 { return uint64(m) },
			UseSyncTest:      true,
			FinalSnapshot: func(sut *regSUT) func(int) error {
				snapshotCalls.Add(1)
				// Capture final register value ONCE at quiescence; returned closure never touches sut!
				snapVal := sut.Read()
				return func(finalM int) error {
					if finalM != snapVal {
						return fmt.Errorf("final register=%d != model=%d", snapVal, finalM)
					}
					return nil
				}
			},
		}
		stateful.RunParallel(t, cfg, homun.WithChecks(15), homun.WithSeed(7))
		if snapshotCalls.Load() != attempts.Load() {
			t.Fatalf("FinalSnapshot must be called exactly once per attempt: snapshots=%d attempts=%d",
				snapshotCalls.Load(), attempts.Load())
		}
	})

	t.Run("final_snapshot_failure_preserves_reason_and_catches_panic", func(t *testing.T) {
		// 1. Failing FinalSnapshot preserves its error reason in NonLinearizable report.
		failCfg := stateful.ParallelConfig[*regSUT, int]{
			NewSUT:   func() *regSUT { return &regSUT{} },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*regSUT, int]{
				stateful.StaticSpec[*regSUT, int]("Write", 1, gen.Const(regWriteAct{v: 1})),
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 2,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			CloneModel:       func(m int) int { return m },
			EqualModel:       func(a, b int) bool { return a == b },
			UseSyncTest:      true,
			FinalSnapshot: func(sut *regSUT) func(int) error {
				return func(finalM int) error {
					if finalM == 1 {
						return fmt.Errorf("custom snapshot mismatch: got %d", finalM)
					}
					return nil
				}
			},
		}
		res := homun.Run(t.Name()+"/fail", stateful.ParallelPropertyWithT(t, failCfg),
			homun.WithChecks(20), homun.WithMaxShrinks(10), homun.WithSeed(2))
		if res.Passed || !strings.Contains(res.FailureReport, "custom snapshot mismatch") {
			t.Fatalf("expected FinalSnapshot error in report, passed=%v report=%s", res.Passed, res.FailureReport)
		}

		// 2. Panic inside FinalSnapshot inside UseSyncTest bubble is caught as model_panic.
		panicCfg := failCfg
		panicCfg.FinalSnapshot = func(sut *regSUT) func(int) error {
			panic("snapshot boom")
		}
		res2 := homun.Run(t.Name()+"/panic", stateful.ParallelPropertyWithT(t, panicCfg),
			homun.WithChecks(5), homun.WithMaxShrinks(2), homun.WithSeed(2))
		if res2.Passed || !strings.Contains(res2.FailureSig, "stateful:parallel:model_panic") || !strings.Contains(res2.FailureReport, "snapshot boom") {
			t.Fatalf("expected model_panic from FinalSnapshot, got passed=%v sig=%q report=%s",
				res2.Passed, res2.FailureSig, res2.FailureReport)
		}

		// 3. FinalSnapshot returning nil closure is rejected as model_panic (never silently skipped).
		nilCfg := failCfg
		nilCfg.FinalSnapshot = func(sut *regSUT) func(int) error { return nil }
		res3 := homun.Run(t.Name()+"/nil", stateful.ParallelPropertyWithT(t, nilCfg),
			homun.WithChecks(5), homun.WithMaxShrinks(2), homun.WithSeed(2))
		if res3.Passed || !strings.Contains(res3.FailureSig, "stateful:parallel:model_panic") {
			t.Fatalf("expected model_panic for nil FinalSnapshot closure, got passed=%v sig=%q report=%s",
				res3.Passed, res3.FailureSig, res3.FailureReport)
		}

		// 4. CloseSUT runs BEFORE returned FinalSnapshot closure executes outside synctest bubble,
		//    and a panic inside the returned closure is classified as model_panic.
		var closedBeforeClosure atomic.Bool
		var sutClosed atomic.Bool
		orderCfg := failCfg
		orderCfg.CloseSUT = func(_ *regSUT) { sutClosed.Store(true) }
		orderCfg.FinalSnapshot = func(_ *regSUT) func(int) error {
			return func(int) error {
				if sutClosed.Load() {
					closedBeforeClosure.Store(true)
				}
				panic("closure boom")
			}
		}
		res4 := homun.Run(t.Name()+"/closure_panic", stateful.ParallelPropertyWithT(t, orderCfg),
			homun.WithChecks(5), homun.WithMaxShrinks(2), homun.WithSeed(2))
		if res4.Passed || !strings.Contains(res4.FailureSig, "stateful:parallel:model_panic") || !strings.Contains(res4.FailureReport, "closure boom") {
			t.Fatalf("expected model_panic from FinalSnapshot closure, got passed=%v sig=%q report=%s",
				res4.Passed, res4.FailureSig, res4.FailureReport)
		}
		if !closedBeforeClosure.Load() {
			t.Fatalf("expected CloseSUT to finish before FinalSnapshot closure ran outside synctest bubble")
		}
	})

	t.Run("max_unknown_ratio_nan_and_enforcement", func(t *testing.T) {
		// NaN MaxUnknownRatio must panic immediately on validation.
		func() {
			defer func() {
				if r := recover(); r == nil {
					t.Fatalf("expected panic for MaxUnknownRatio=NaN")
				}
			}()
			stateful.ParallelProperty(stateful.ParallelConfig[*regSUT, int]{
				NewSUT:   func() *regSUT { return &regSUT{} },
				NewModel: func() int { return 0 },
				Actions: []stateful.ActionSpec[*regSUT, int]{
					stateful.StaticSpec[*regSUT, int]("Write", 1, gen.Const(regWriteAct{v: 1})),
				},
				CloneModel:      func(m int) int { return m },
				MaxUnknownRatio: math.NaN(),
			})
		}()

		// Subprocess verifies RunParallel fails with clear message when MaxUnknownRatio is exceeded.
		cmd := exec.Command(os.Args[0], "-test.run=^TestMaxUnknownRatioSubprocessHelper$")
		cmd.Env = append(os.Environ(), "HOMUN_TEST_MAX_UNKNOWN_SUBPROC=1")
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("expected RunParallel subprocess to fail on MaxUnknownRatio, output:\n%s", string(out))
		}
		if !strings.Contains(string(out), "exceeded MaxUnknownRatio") {
			t.Fatalf("expected 'exceeded MaxUnknownRatio' in output, got:\n%s", string(out))
		}
	})
}

func TestMaxUnknownRatioSubprocessHelper(t *testing.T) {
	if os.Getenv("HOMUN_TEST_MAX_UNKNOWN_SUBPROC") != "1" {
		t.Skip("subprocess helper")
	}
	cfg := stateful.ParallelConfig[*regSUT, int]{
		NewSUT:   func() *regSUT { return &regSUT{} },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*regSUT, int]{
			stateful.StaticSpec[*regSUT, int]("Write", 1, gen.IntRange(1, 2).Map(func(v int) regWriteAct {
				return regWriteAct{v: v}
			})),
		},
		Workers:           3,
		MaxPrefixSteps:    0,
		MaxParallelSteps:  4,
		ParallelRetries:   2,
		MaxLinearizeNodes: 2,
		MaxUnknownRatio:   0.05,
		CloneModel:        func(m int) int { return m },
	}
	stateful.RunParallel(t, cfg, homun.WithChecks(20), homun.WithMaxDiscards(200), homun.WithSeed(1))
}

// ============================================================================
// 5. Pillar 3: ObserveIndeterminate & Single-Write HOMUN_HTML_TIMELINE
// ============================================================================

type ambiguousReg struct {
	mu    sync.Mutex
	val   int
	apply bool // whether timed-out writes actually took effect on the server
}

func (r *ambiguousReg) writeMaybeTimeout(v int) (timedOut bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.apply {
		r.val = v
	}
	return true // Simulate ambiguous RPC timeout
}

func (r *ambiguousReg) read() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.val
}

type ambigWriteAct struct {
	stateful.AlwaysPre[int]
	v int
}

func (a ambigWriteAct) String() string { return fmt.Sprintf("AmbigWrite(%d)", a.v) }
func (a ambigWriteAct) Invoke(s *ambiguousReg) stateful.Observation[int] {
	_ = s.writeMaybeTimeout(a.v)
	return stateful.ObserveIndeterminate("timeout", func(m *int) error {
		*m = a.v
		return nil
	})
}

type ambigReadAct struct {
	stateful.AlwaysPre[int]
}

func (ambigReadAct) String() string { return "Read()" }
func (ambigReadAct) Invoke(s *ambiguousReg) stateful.Observation[int] {
	got := s.read()
	return stateful.Observe(fmt.Sprintf("%d", got), func(m *int) error {
		if *m != got {
			return fmt.Errorf("got %d, want %d", got, *m)
		}
		return nil
	})
}

func TestPillar3ObserveIndeterminateAndHTMLTimelineExport(t *testing.T) {
	// 1. ObserveIndeterminate linearizes BOTH when server applied the timed-out write AND when it dropped it!
	for _, tc := range []struct {
		name  string
		apply bool
	}{
		{"timeout_applied_on_server", true},
		{"timeout_dropped_on_server", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := stateful.ParallelConfig[*ambiguousReg, int]{
				NewSUT:   func() *ambiguousReg { return &ambiguousReg{apply: tc.apply} },
				NewModel: func() int { return 0 },
				Actions: []stateful.ActionSpec[*ambiguousReg, int]{
					stateful.StaticSpec[*ambiguousReg, int]("AmbigWrite", 1, gen.IntRange(1, 3).Map(func(v int) ambigWriteAct {
						return ambigWriteAct{v: v}
					})),
					stateful.StaticSpec[*ambiguousReg, int]("Read", 1, gen.Const(ambigReadAct{})),
				},
				Workers:          2,
				MaxPrefixSteps:   0,
				MaxParallelSteps: 3,
				ParallelRetries:  3,
				CloneModel:       func(m int) int { return m },
				EqualModel:       func(a, b int) bool { return a == b },
				FinalSnapshot: func(s *ambiguousReg) func(int) error {
					finalV := s.read()
					return func(m int) error {
						if m != finalV {
							return fmt.Errorf("final sut=%d model=%d", finalV, m)
						}
						return nil
					}
				},
			}
			stateful.RunParallel(t, cfg, homun.WithChecks(20), homun.WithSeed(7))
		})
	}

	// 2. HOMUN_HTML_TIMELINE=<dir> writes EXACTLY ONE self-contained HTML file (0600 perms)
	//    on the final shrunk failure (never during shrinking!), and dry-run writes ZERO files.
	outDir := t.TempDir()
	cmd := exec.Command(os.Args[0], "-test.run=^TestHTMLTimelineSubprocessHelper$", "-test.v")
	cmd.Env = append(os.Environ(),
		"HOMUN_TEST_HTML_SUBPROC=1",
		"HOMUN_HTML_TIMELINE="+outDir,
		"HOMUN_TRACE_JSON="+outDir,
		"HOMUN_CORPUS_PRUNE=",
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected HTML timeline subprocess to fail on buggy lost-update counter, output:\n%s", string(out))
	}
	if !strings.Contains(string(out), "html timeline:") {
		t.Fatalf("expected 'html timeline:' log line in output:\n%s", string(out))
	}
	if !strings.Contains(string(out), "trace json:") {
		t.Fatalf("expected 'trace json:' log line in output:\n%s", string(out))
	}

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatalf("readdir %s: %v", outDir, err)
	}
	var htmlFiles, jsonFiles []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".html") {
			htmlFiles = append(htmlFiles, filepath.Join(outDir, e.Name()))
		} else if strings.HasSuffix(e.Name(), ".json") {
			jsonFiles = append(jsonFiles, filepath.Join(outDir, e.Name()))
		}
	}
	if len(htmlFiles) != 1 {
		t.Fatalf("expected EXACTLY 1 HTML timeline file written on final shrunk failure, got %d: %v", len(htmlFiles), htmlFiles)
	}
	if len(jsonFiles) != 1 {
		t.Fatalf("expected EXACTLY 1 JSON trace file written on final shrunk failure, got %d: %v", len(jsonFiles), jsonFiles)
	}
	rawJSON, err := os.ReadFile(jsonFiles[0])
	if err != nil {
		t.Fatalf("read json trace file: %v", err)
	}
	jsonStr := string(rawJSON)
	if !strings.Contains(jsonStr, `"kind": "linearize"`) || !strings.Contains(jsonStr, `"verdict": "non-linearizable"`) || !strings.Contains(jsonStr, `"replay_token": "v1:`) {
		t.Fatalf("unexpected JSON trace content:\n%s", jsonStr)
	}
	fi, err := os.Stat(htmlFiles[0])
	if err != nil {
		t.Fatalf("stat html file: %v", err)
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Fatalf("expected 0600 permissions on HTML file, got %o", fi.Mode().Perm())
	}
	raw, err := os.ReadFile(htmlFiles[0])
	if err != nil {
		t.Fatalf("read html file: %v", err)
	}
	htmlStr := string(raw)
	if !strings.Contains(htmlStr, "Non-Linearizable") || !strings.Contains(htmlStr, "<!DOCTYPE html>") {
		t.Fatalf("unexpected HTML timeline content:\n%s", htmlStr[:min(len(htmlStr), 400)])
	}
	if strings.Contains(htmlStr, "http://") || strings.Contains(htmlStr, "https://") {
		t.Fatalf("HTML timeline must contain zero external URLs")
	}

	// 3. HOMUN_CORPUS_PRUNE=dry-run must suppress HTML writes too.
	dryDir := t.TempDir()
	cmdDry := exec.Command(os.Args[0], "-test.run=^TestHTMLTimelineSubprocessHelper$")
	cmdDry.Env = append(os.Environ(),
		"HOMUN_TEST_HTML_SUBPROC=1",
		"HOMUN_HTML_TIMELINE="+dryDir,
		"HOMUN_CORPUS_PRUNE=dry-run",
	)
	_, _ = cmdDry.CombinedOutput()
	dryEntries, _ := os.ReadDir(dryDir)
	if len(dryEntries) != 0 {
		t.Fatalf("expected 0 HTML files in dry-run mode, got %d", len(dryEntries))
	}
	// 4. HOMUN_HTML_TIMELINE=1 without -artifacts persists HTML file after subprocess exits (Fable M3).
	cmdArt := exec.Command(os.Args[0], "-test.run=^TestHTMLTimelineSubprocessHelper$", "-test.v")
	cmdArt.Env = append(os.Environ(),
		"HOMUN_TEST_HTML_SUBPROC=1",
		"HOMUN_HTML_TIMELINE=1",
		"HOMUN_CORPUS_PRUNE=",
	)
	outArt, errArt := cmdArt.CombinedOutput()
	if errArt == nil {
		t.Fatalf("expected artifact-dir subprocess to fail on buggy counter")
	}
	outArtStr := string(outArt)
	_, after, ok := strings.Cut(outArtStr, "html timeline: ")
	if !ok {
		t.Fatalf("expected 'html timeline:' with HOMUN_HTML_TIMELINE=1, got:\n%s", outArtStr)
	}
	persistedPath := strings.TrimSpace(strings.SplitN(after, "\n", 2)[0])
	if _, err := os.Stat(persistedPath); err != nil {
		t.Fatalf("expected HOMUN_HTML_TIMELINE=1 file %q to persist after test exit: %v", persistedPath, err)
	}
	_ = os.Remove(persistedPath)

	// 5. ObserveIndeterminate(desc, nil) panics loudly (Astra M7).
	func() {
		defer func() {
			if recover() == nil {
				t.Fatalf("expected panic for ObserveIndeterminate with nil step")
			}
		}()
		_ = stateful.ObserveIndeterminate[int]("opaque", nil)
	}()

	// 6. ObserveIndeterminate in sequential stateful.Run and RunParallel prefix discards cleanly
	//    instead of reporting a false spec/prefix_spec violation (Fable M4).
	seqCfg := stateful.Config[*ambiguousReg, int]{
		NewSUT:   func() *ambiguousReg { return &ambiguousReg{apply: false} },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*ambiguousReg, int]{
			stateful.StaticSpec[*ambiguousReg, int]("AmbigWrite", 1, gen.Const(ambigWriteAct{v: 1})),
			stateful.StaticSpec[*ambiguousReg, int]("Read", 1, gen.Const(ambigReadAct{})),
		},
		MaxSteps: 4,
	}
	seqRes := homun.Run("indet_seq", stateful.Property(seqCfg), homun.WithChecks(20), homun.WithMaxDiscards(200), homun.WithSeed(1))
	if !seqRes.Passed {
		t.Fatalf("expected sequential Run with ObserveIndeterminate to pass via discards, got sig=%q\n%s",
			seqRes.FailureSig, seqRes.FailureReport)
	}
	if seqRes.Discards == 0 {
		t.Fatalf("expected sequential Run to discard on ObserveIndeterminate (discards=%d)", seqRes.Discards)
	}
	if strings.Contains(seqRes.FailureSig, "stateful:spec:") || strings.Contains(seqRes.FailureSig, "model_panic") {
		t.Fatalf("sequential Run must NOT falsely fail with spec/model_panic on ObserveIndeterminate: %+v", seqRes)
	}

	prefCfg := stateful.ParallelConfig[*ambiguousReg, int]{
		Config:           seqCfg,
		Workers:          2,
		MaxPrefixSteps:   3,
		MaxParallelSteps: 2,
		ParallelRetries:  2,
		CloneModel:       func(m int) int { return m },
		EqualModel:       func(a, b int) bool { return a == b },
	}
	prefRes := homun.Run("indet_prefix", stateful.ParallelProperty(prefCfg), homun.WithChecks(15), homun.WithMaxDiscards(200), homun.WithSeed(1))
	if !prefRes.Passed {
		t.Fatalf("expected RunParallel prefix with ObserveIndeterminate to pass via discards, got sig=%q\n%s",
			prefRes.FailureSig, prefRes.FailureReport)
	}
	if prefRes.Discards == 0 {
		t.Fatalf("expected RunParallel prefix to discard on ObserveIndeterminate (discards=%d)", prefRes.Discards)
	}
	if strings.Contains(prefRes.FailureSig, "prefix_spec") || strings.Contains(prefRes.FailureSig, "model_panic") {
		t.Fatalf("RunParallel prefix must NOT falsely fail with prefix_spec/model_panic on ObserveIndeterminate: %+v", prefRes)
	}

	// 7. ParallelConfig.AbortSUT unblocks stuck workers cleanly before CloseSUT runs (zero race!),
	//    and skips CloseSUT if AbortSUT fails to unblock workers within grace timeout.
	t.Run("abort_sut_unblocks_before_close", func(t *testing.T) {
		var closeCount, abortCount atomic.Int32
		var raced atomic.Bool
		cfg := stateful.ParallelConfig[*abortableSUT, int]{
			NewSUT: func() *abortableSUT { return &abortableSUT{abortCh: make(chan struct{})} },
			CloseSUT: func(s *abortableSUT) {
				closeCount.Add(1)
				if s.inWorker.Load() != 0 {
					raced.Store(true)
				}
				s.closed.Store(true)
			},
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*abortableSUT, int]{
				stateful.StaticSpec[*abortableSUT, int]("Block", 1, gen.Const(abortBlockAct{})),
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 1,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			AttemptTimeout:   40 * time.Millisecond,
			AbortSUT: func(s *abortableSUT) {
				abortCount.Add(1)
				s.abortOnce.Do(func() { close(s.abortCh) })
			},
			CloneModel: func(m int) int { return m },
		}
		res := homun.Run("abort_sut_ok", stateful.ParallelProperty(cfg), homun.WithChecks(10), homun.WithMaxShrinks(2), homun.WithSeed(1))
		if res.Passed || !strings.Contains(res.FailureSig, "stateful:parallel:deadlock") {
			t.Fatalf("expected deadlock failure with AbortSUT, got passed=%v sig=%q", res.Passed, res.FailureSig)
		}
		if abortCount.Load() == 0 || closeCount.Load() == 0 {
			t.Fatalf("expected both AbortSUT (%d) and CloseSUT (%d) to run", abortCount.Load(), closeCount.Load())
		}
		if raced.Load() {
			t.Fatalf("CloseSUT ran while worker was still inside Invoke!")
		}
	})

	t.Run("abort_sut_incomplete_skips_close", func(t *testing.T) {
		var closeCount atomic.Int32
		var abortCount atomic.Int32
		releaseAll := make(chan struct{})
		defer close(releaseAll)

		cfg := stateful.ParallelConfig[*abortableSUT, int]{
			NewSUT: func() *abortableSUT { return &abortableSUT{abortCh: releaseAll, refuseEnd: true} },
			CloseSUT: func(s *abortableSUT) {
				closeCount.Add(1)
			},
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*abortableSUT, int]{
				stateful.StaticSpec[*abortableSUT, int]("Block", 1, gen.Const(abortBlockAct{})),
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 1,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			AttemptTimeout:   30 * time.Millisecond,
			AbortSUT: func(s *abortableSUT) {
				abortCount.Add(1) // intentionally does NOT close s.abortCh
			},
			CloneModel: func(m int) int { return m },
		}
		res := homun.Run("abort_sut_incomplete", stateful.ParallelProperty(cfg), homun.WithChecks(5), homun.WithMaxShrinks(1), homun.WithSeed(1))
		if res.Passed || !strings.Contains(res.FailureReport, "CloseSUT skipped") {
			t.Fatalf("expected 'CloseSUT skipped' when AbortSUT did not unblock workers, got:\n%s", res.FailureReport)
		}
		if abortCount.Load() == 0 {
			t.Fatalf("expected AbortSUT to be called")
		}
		if closeCount.Load() != 0 {
			t.Fatalf("expected CloseSUT to be skipped when workers did not join, got %d calls", closeCount.Load())
		}
	})

	t.Run("timeout_without_abort_skips_close_no_overlap", func(t *testing.T) {
		// Regression (Astra M5): even when AbortSUT is nil, CloseSUT must NOT overlap with
		// still-running stuck workers; if workers do not exit within grace, CloseSUT is skipped.
		var closeOverlap atomic.Int32
		var closeCalled atomic.Int32
		var leakChs []chan struct{}
		var leakMu sync.Mutex
		defer func() {
			leakMu.Lock()
			for _, ch := range leakChs {
				close(ch)
			}
			leakMu.Unlock()
		}()

		cfg := stateful.ParallelConfig[*abortableSUT, int]{
			NewSUT: func() *abortableSUT {
				ch := make(chan struct{})
				leakMu.Lock()
				leakChs = append(leakChs, ch)
				leakMu.Unlock()
				return &abortableSUT{abortCh: ch}
			},
			CloseSUT: func(s *abortableSUT) {
				closeCalled.Add(1)
				if s.inWorker.Load() > 0 {
					closeOverlap.Add(1)
				}
			},
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*abortableSUT, int]{
				{
					Name:   "Block",
					Weight: 1,
					Gen: func(int) homun.Gen[stateful.Action[*abortableSUT, int]] {
						return gen.Const[stateful.Action[*abortableSUT, int]](abortBlockAct{})
					},
				},
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 1,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			AttemptTimeout:   30 * time.Millisecond,
			CloneModel:       func(m int) int { return m },
		}
		res := homun.Run("timeout_no_abort_skip_close", stateful.ParallelProperty(cfg), homun.WithChecks(5), homun.WithMaxShrinks(1), homun.WithSeed(1))
		if res.Passed || !strings.Contains(res.FailureReport, "CloseSUT skipped") {
			t.Fatalf("expected 'CloseSUT skipped' when AbortSUT is nil and workers stay stuck, got:\n%s", res.FailureReport)
		}
		if closeOverlap.Load() != 0 || closeCalled.Load() != 0 {
			t.Fatalf("expected CloseSUT skipped without overlap, got closeCalled=%d closeOverlap=%d", closeCalled.Load(), closeOverlap.Load())
		}
	})

	t.Run("blocking_abort_sut_bounded_by_grace_timeout", func(t *testing.T) {
		// Regression (Astra M5): a blocking AbortSUT itself must be bounded by the grace timer
		// and never hang RunParallel indefinitely.
		var closeCalled atomic.Int32
		unblockAll := make(chan struct{})
		defer close(unblockAll)

		start := time.Now()
		cfg := stateful.ParallelConfig[*abortableSUT, int]{
			NewSUT: func() *abortableSUT {
				return &abortableSUT{abortCh: unblockAll}
			},
			CloseSUT: func(*abortableSUT) {
				closeCalled.Add(1)
			},
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[*abortableSUT, int]{
				{
					Name:   "Block",
					Weight: 1,
					Gen: func(int) homun.Gen[stateful.Action[*abortableSUT, int]] {
						return gen.Const[stateful.Action[*abortableSUT, int]](abortBlockAct{})
					},
				},
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 1,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			AttemptTimeout:   30 * time.Millisecond,
			AbortSUT: func(*abortableSUT) {
				<-unblockAll // intentionally blocks until test ends
			},
			CloneModel: func(m int) int { return m },
		}
		res := homun.Run("blocking_abort_bounded", stateful.ParallelProperty(cfg), homun.WithChecks(5), homun.WithMaxShrinks(1), homun.WithSeed(1))
		elapsed := time.Since(start)
		if res.Passed || !strings.Contains(res.FailureReport, "CloseSUT skipped") {
			t.Fatalf("expected bounded deadlock failure skipping CloseSUT, got:\n%s", res.FailureReport)
		}
		if closeCalled.Load() != 0 {
			t.Fatalf("expected CloseSUT skipped when AbortSUT blocked, got %d calls", closeCalled.Load())
		}
		if elapsed > 2*time.Second {
			t.Fatalf("blocking AbortSUT hung too long: %v", elapsed)
		}
	})

	t.Run("close_panic_not_swallowed_on_afterstep_assume", func(t *testing.T) {
		// Regression (Astra M5): CloseSUT panic when AfterStep(init) calls Assume(false)
		// must fail with stateful:parallel:close_panic instead of being silently discarded.
		cfg := stateful.ParallelConfig[struct{}, int]{
			NewSUT:   func() struct{} { return struct{}{} },
			CloseSUT: func(struct{}) { panic("close boom on discard") },
			NewModel: func() int { return 0 },
			AfterStep: func(ht *homun.T, _ struct{}, _ int) {
				if ht.Draw("skip", gen.Bool()) {
					ht.Assume(false)
				}
			},
			Actions: []stateful.ActionSpec[struct{}, int]{
				stateful.StaticSpec("Noop", 1, gen.Const(parNoop{})),
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 1,
			ParallelRetries:  1,
			CloneModel:       func(m int) int { return m },
		}
		res := homun.Run("close_panic_afterstep_assume", stateful.ParallelProperty(cfg), homun.WithChecks(20), homun.WithSeed(1))
		if res.Passed || res.FailureSig != "id=stateful:parallel:close_panic" {
			t.Fatalf("expected stateful:parallel:close_panic, got passed=%v sig=%q\n%s", res.Passed, res.FailureSig, res.FailureReport)
		}
	})

	t.Run("close_sut_goexit_detected_without_timeout", func(t *testing.T) {
		// Regression (Opus S7): runtime.Goexit inside CloseSUT must report immediately as
		// stateful:parallel:close_goexit rather than hanging until AttemptTimeout.
		start := time.Now()
		cfg := stateful.ParallelConfig[struct{}, int]{
			NewSUT:   func() struct{} { return struct{}{} },
			CloseSUT: func(struct{}) { runtime.Goexit() },
			NewModel: func() int { return 0 },
			Actions: []stateful.ActionSpec[struct{}, int]{
				stateful.StaticSpec("Noop", 1, gen.Const(parNoop{})),
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 1,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			AttemptTimeout:   2 * time.Second,
			CloneModel:       func(m int) int { return m },
		}
		res := homun.Run("close_goexit_fast", stateful.ParallelProperty(cfg), homun.WithChecks(5), homun.WithMaxShrinks(2), homun.WithSeed(1))
		elapsed := time.Since(start)
		if res.Passed || res.FailureSig != "id=stateful:parallel:close_goexit" {
			t.Fatalf("expected stateful:parallel:close_goexit, got passed=%v sig=%q\n%s", res.Passed, res.FailureSig, res.FailureReport)
		}
		if elapsed > time.Second {
			t.Fatalf("CloseSUT Goexit blocked instead of failing fast: %v", elapsed)
		}
	})
}

type abortableSUT struct {
	abortCh   chan struct{}
	abortOnce sync.Once
	inWorker  atomic.Int32
	raced     atomic.Bool
	closed    atomic.Bool
	refuseEnd bool
}

type abortBlockAct struct{ stateful.AlwaysPre[int] }

func (abortBlockAct) String() string { return "Block()" }
func (abortBlockAct) Invoke(s *abortableSUT) stateful.Observation[int] {
	s.inWorker.Add(1)
	defer s.inWorker.Add(-1)
	<-s.abortCh
	return stateful.Observe("unblocked", func(*int) error { return nil })
}

func TestHTMLTimelineSubprocessHelper(t *testing.T) {
	if os.Getenv("HOMUN_TEST_HTML_SUBPROC") != "1" {
		t.Skip("subprocess helper")
	}
	cfg := stateful.ParallelConfig[*lostUpdateCounter, int]{
		NewSUT:   func() *lostUpdateCounter { return &lostUpdateCounter{buggy: true, gosched: true} },
		NewModel: func() int { return 0 },
		Actions: []stateful.ActionSpec[*lostUpdateCounter, int]{
			stateful.StaticSpec("Inc", 3, gen.Const(cntInc{})),
			stateful.StaticSpec("Get", 1, gen.Const(cntGet{})),
		},
		Workers:          3,
		MaxPrefixSteps:   1,
		MaxParallelSteps: 3,
		ParallelRetries:  8,
		ShrinkRetries:    10,
		CloneModel:       func(m int) int { return m },
		EqualModel:       func(a, b int) bool { return a == b },
		HashModel:        func(m int) uint64 { return uint64(m) },
	}
	stateful.RunParallel(t, cfg, homun.WithChecks(30), homun.WithMaxShrinks(25), homun.WithSeed(1))
}

func TestParallelFinalSnapshotCoexistenceLegacyFailureIDShrinkRetriesAndShrinkQuality(t *testing.T) {
	// 1. FinalSnapshot + CheckInvariant coexistence: CheckInvariant runs at init + prefix ONLY
	//    (never at quiescent final check), while FinalSnapshot runs ONCE per attempt at quiescence.
	t.Run("final_snapshot_and_check_invariant_coexistence", func(t *testing.T) {
		var invCalls, snapCalls, finalClosureCalls atomic.Int64
		cfg := stateful.ParallelConfig[*regSUT, int]{
			Config: stateful.Config[*regSUT, int]{
				NewSUT:   func() *regSUT { return &regSUT{} },
				NewModel: func() int { return 0 },
				CheckInvariant: func(s *regSUT, m int) error {
					invCalls.Add(1)
					if s.Read() != m {
						return fmt.Errorf("prefix inv sut=%d model=%d", s.Read(), m)
					}
					return nil
				},
				Actions: []stateful.ActionSpec[*regSUT, int]{
					stateful.NoArgRule("Inc", 1,
						func(s *regSUT) int {
							s.mu.Lock()
							s.val++
							v := s.val
							s.mu.Unlock()
							return v
						},
						func(m *int, got int) error {
							*m++
							if got != *m {
								return fmt.Errorf("got %d want %d", got, *m)
							}
							return nil
						},
					),
				},
			},
			Workers:          2,
			MaxPrefixSteps:   2,
			MaxParallelSteps: 1,
			ParallelRetries:  2,
			ShrinkRetries:    2,
			CloneModel:       func(m int) int { return m },
			EqualModel:       func(a, b int) bool { return a == b },
			FinalSnapshot: func(s *regSUT) func(int) error {
				snapCalls.Add(1)
				snap := s.Read()
				return func(m int) error {
					finalClosureCalls.Add(1)
					if m != snap {
						return fmt.Errorf("final snap=%d model=%d", snap, m)
					}
					return nil
				}
			},
		}
		// Exact tape: 2 prefix steps (continue=1, act=0, continue=1, act=0, stop=0),
		// W0: 1 step (continue=1, act=0, stop=0), W1: 1 step (continue=1, act=0, stop=0).
		ev := testhook.EvalShrinkTape(stateful.ParallelProperty(cfg), []uint64{
			1, 0, 1, 0, 0,
			1, 0, 0,
			1, 0, 0,
		})
		if ev.Outcome != tape.OutcomePass {
			t.Fatalf("expected coexistence plan to pass, got %s (sig=%s msgs=%v)", ev.Outcome, ev.Sig, ev.FailMsgs)
		}
		// 2 attempts x (1 init + 2 prefix) = 6 CheckInvariant calls; NEVER called at quiescence!
		if got := invCalls.Load(); got != 6 {
			t.Fatalf("expected exactly 6 CheckInvariant calls (2 attempts * (1 init + 2 prefix)), got %d", got)
		}
		// 2 attempts x 1 quiescent snapshot = 2 FinalSnapshot calls!
		if got := snapCalls.Load(); got != 2 {
			t.Fatalf("expected exactly 2 FinalSnapshot calls (1 per attempt), got %d", got)
		}
		if finalClosureCalls.Load() < 2 {
			t.Fatalf("expected FinalSnapshot returned closure to run at least once per attempt, got %d", finalClosureCalls.Load())
		}
	})

	// 2. Legacy CheckInvariant (without FinalSnapshot) returning %w-wrapped WithFailureID on
	//    quiescent final check propagates the wrapped FailureID.
	t.Run("legacy_check_invariant_wrapped_failure_id_on_final", func(t *testing.T) {
		cfg := stateful.ParallelConfig[*regSUT, int]{
			Config: stateful.Config[*regSUT, int]{
				NewSUT:   func() *regSUT { return &regSUT{} },
				NewModel: func() int { return 0 },
				CheckInvariant: func(s *regSUT, m int) error {
					if m >= 2 {
						inner := homun.WithFailureID("legacy:inv_final_id", errors.New("diverged at quiescence"))
						return fmt.Errorf("final invariant wrap: %w", inner)
					}
					return nil
				},
				Actions: []stateful.ActionSpec[*regSUT, int]{
					stateful.NoArgRule("Inc", 1,
						func(s *regSUT) int {
							s.mu.Lock()
							s.val++
							v := s.val
							s.mu.Unlock()
							return v
						},
						func(m *int, _ int) error { *m++; return nil },
					),
				},
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 2,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			CloneModel:       func(m int) int { return m },
		}
		res := homun.Run("legacy_inv_wrapped_id", stateful.ParallelProperty(cfg),
			homun.WithChecks(20), homun.WithSeed(11))
		if res.Passed || res.FailureSig != "id=legacy:inv_final_id" {
			t.Fatalf("expected id=legacy:inv_final_id, got passed=%v sig=%q\n%s",
				res.Passed, res.FailureSig, res.FailureReport)
		}
	})

	// 3. FinalSnapshot closure returning an error whose Error() method panics -> model_panic.
	t.Run("final_snapshot_panicking_error_is_model_panic", func(t *testing.T) {
		cfg := stateful.ParallelConfig[*regSUT, int]{
			Config: stateful.Config[*regSUT, int]{
				NewSUT:   func() *regSUT { return &regSUT{} },
				NewModel: func() int { return 0 },
				Actions: []stateful.ActionSpec[*regSUT, int]{
					stateful.NoArgRule("Noop", 1, func(*regSUT) int { return 0 }, func(*int, int) error { return nil }),
				},
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 1,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			CloneModel:       func(m int) int { return m },
			FinalSnapshot: func(*regSUT) func(int) error {
				return func(int) error { return panickingError{} }
			},
		}
		res := homun.Run("final_snap_panicking_err", stateful.ParallelProperty(cfg),
			homun.WithChecks(5), homun.WithSeed(1))
		if res.Passed || res.FailureSig != "id=stateful:parallel:model_panic" {
			t.Fatalf("expected id=stateful:parallel:model_panic, got passed=%v sig=%q\n%s",
				res.Passed, res.FailureSig, res.FailureReport)
		}
	})

	// 4. FinalSnapshot returning WithFailureID on a 0-op parallel plan propagates exact FailureID.
	t.Run("final_snapshot_with_failure_id_on_zero_op_plan", func(t *testing.T) {
		cfg := stateful.ParallelConfig[*regSUT, int]{
			Config: stateful.Config[*regSUT, int]{
				NewSUT:   func() *regSUT { return &regSUT{} },
				NewModel: func() int { return 0 },
				Actions: []stateful.ActionSpec[*regSUT, int]{
					stateful.NoArgRule("Noop", 1, func(*regSUT) int { return 0 }, func(*int, int) error { return nil }),
				},
			},
			Workers:          2,
			MaxPrefixSteps:   1,
			MaxParallelSteps: 1,
			ParallelRetries:  1,
			ShrinkRetries:    1,
			CloneModel:       func(m int) int { return m },
			FinalSnapshot: func(*regSUT) func(int) error {
				return func(int) error {
					return homun.WithFailureID("snap:zero_ops", errors.New("broken even with 0 ops"))
				}
			},
		}
		// All-zero tape: 0 prefix steps, 0 worker steps -> 0-op parallel plan.
		ev := testhook.EvalShrinkTape(stateful.ParallelProperty(cfg), []uint64{0, 0, 0})
		if ev.Outcome != tape.OutcomeFail || ev.Sig.String() != "id=snap:zero_ops" {
			t.Fatalf("expected id=snap:zero_ops on 0-op plan, got outcome=%s sig=%s", ev.Outcome, ev.Sig)
		}
	})

	// 5. ParallelConfig.ShrinkRetries is enforced on homun.Replay (not ParallelRetries).
	t.Run("shrink_retries_enforced_on_replay", func(t *testing.T) {
		var attempts atomic.Int64
		var failOnLast atomic.Bool
		failOnLast.Store(true)

		cfg := stateful.ParallelConfig[*regSUT, int]{
			Config: stateful.Config[*regSUT, int]{
				NewSUT: func() *regSUT {
					attempts.Add(1)
					return &regSUT{}
				},
				NewModel: func() int { return 0 },
				Actions: []stateful.ActionSpec[*regSUT, int]{
					stateful.NoArgRule("Inc", 1,
						func(s *regSUT) int {
							s.mu.Lock()
							s.val++
							v := s.val
							s.mu.Unlock()
							return v
						},
						func(m *int, _ int) error { *m++; return nil },
					),
				},
			},
			Workers:          2,
			MaxPrefixSteps:   0,
			MaxParallelSteps: 1,
			ParallelRetries:  2,
			ShrinkRetries:    6,
			CloneModel:       func(m int) int { return m },
			EqualModel:       func(a, b int) bool { return a == b },
			FinalSnapshot: func(s *regSUT) func(int) error {
				snap := s.Read()
				return func(m int) error {
					if failOnLast.Load() && snap >= 2 {
						return errors.New("trigger capture of 2-worker replay token")
					}
					return nil
				}
			},
		}

		failRes := homun.Run("shrink_retries_capture", stateful.ParallelProperty(cfg),
			homun.WithChecks(20), homun.WithSeed(3), homun.WithMaxShrinks(5))
		if failRes.Passed {
			t.Fatal("expected capture run to fail on 2-worker plan")
		}

		// Now switch to passing mode and replay via homun.Replay: must execute all ShrinkRetries=6 attempts!
		failOnLast.Store(false)
		attempts.Store(0)
		homun.Replay(t, failRes.Replay, stateful.ParallelProperty(cfg), homun.WithIgnorePropHash())
		if got := attempts.Load(); got != 6 {
			t.Fatalf("expected homun.Replay to run ShrinkRetries=6 attempts (not ParallelRetries=2), got %d", got)
		}
	})

	// 6. Parallel history shrinking quality: deterministic 2-worker bug shrinks (MinChoices < OrigChoices)
	//    and reproduces strictly via EvalStrictReplay with SchemaStatus == OutcomePass.
	t.Run("parallel_history_shrinking_quality_and_strict_replay", func(t *testing.T) {
		type buggyPairSUT struct {
			mu      sync.Mutex
			val     int
			bugHit  bool
			trigger int
		}
		makeCfg := func(buggy bool) stateful.ParallelConfig[*buggyPairSUT, int] {
			return stateful.ParallelConfig[*buggyPairSUT, int]{
				Config: stateful.Config[*buggyPairSUT, int]{
					NewSUT:   func() *buggyPairSUT { return &buggyPairSUT{trigger: 5} },
					NewModel: func() int { return 0 },
					Actions: []stateful.ActionSpec[*buggyPairSUT, int]{
						stateful.StaticRule("Add", 3, gen.IntRange(1, 5),
							func(s *buggyPairSUT, d int) int {
								s.mu.Lock()
								defer s.mu.Unlock()
								s.val += d
								if buggy && d == s.trigger && s.val >= 6 {
									s.bugHit = true
									return s.val + 777
								}
								return s.val
							},
							func(m *int, d int, got int) error {
								*m += d
								if got != *m {
									return fmt.Errorf("got %d want %d", got, *m)
								}
								return nil
							},
						),
						stateful.NoArgRule("Noop", 2,
							func(s *buggyPairSUT) int {
								s.mu.Lock()
								defer s.mu.Unlock()
								return s.val
							},
							func(m *int, got int) error {
								if got != *m {
									return fmt.Errorf("noop got %d want %d", got, *m)
								}
								return nil
							},
						),
					},
				},
				Workers:          2,
				MaxPrefixSteps:   4,
				MaxParallelSteps: 5,
				ParallelRetries:  3,
				ShrinkRetries:    3,
				CloneModel:       func(m int) int { return m },
				EqualModel:       func(a, b int) bool { return a == b },
			}
		}

		res := homun.Run("par_shrink_quality", stateful.ParallelProperty(makeCfg(true)),
			homun.WithChecks(60), homun.WithSeed(42), homun.WithMaxShrinks(200))
		if res.Passed {
			t.Fatal("expected deterministic parallel bug to fail")
		}
		if res.FailureSig != "id=stateful:parallel:non_linearizable" && !strings.HasPrefix(res.FailureSig, "id=stateful:parallel:prefix_spec:") {
			t.Fatalf("unexpected FailureSig: %q\n%s", res.FailureSig, res.FailureReport)
		}
		if res.MinChoices >= res.OrigChoices {
			t.Fatalf("expected parallel shrinking to reduce choices: MinChoices=%d OrigChoices=%d\n%s",
				res.MinChoices, res.OrigChoices, res.FailureReport)
		}

		evBug, err := testhook.EvalStrictReplay("par_shrink_quality", stateful.ParallelProperty(makeCfg(true)), res.Replay)
		if err != nil {
			t.Fatalf("EvalStrictReplay(buggy) error: %v", err)
		}
		if evBug.Outcome != tape.OutcomeFail || evBug.SchemaStatus != tape.OutcomePass {
			t.Fatalf("expected strict replay Fail+SchemaPass on buggy cfg, got outcome=%s schema=%s",
				evBug.Outcome, evBug.SchemaStatus)
		}
		homun.Replay(t, res.Replay, stateful.ParallelProperty(makeCfg(false)), homun.WithIgnorePropHash())
	})
}
