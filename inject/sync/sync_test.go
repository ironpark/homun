package sync_test

import (
	"context"
	stdsync "sync"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun"
	injectsync "github.com/ironpark/homun/inject/sync"
	"github.com/ironpark/homun/sched"
)

type embeddedHolder struct {
	injectsync.Mutex
	val int
}

type allEmbeddedParity struct {
	injectsync.Mutex
	injectsync.RWMutex
	injectsync.WaitGroup
	injectsync.Once
	injectsync.Cond
	injectsync.Map
	injectsync.Pool
}

var _ stdsync.Locker = (*injectsync.Mutex)(nil)
var _ stdsync.Locker = (*injectsync.RWMutex)(nil)

func TestInjectSyncAliasesAndControlledRun(t *testing.T) {
	// Embedded field name parity stays exact (Mutex, RWMutex, WaitGroup, Once, Cond, Map, Pool).
	h := &embeddedHolder{}
	h.Mutex.Lock()
	h.val = 1
	h.Mutex.Unlock()

	var all allEmbeddedParity
	all.Mutex.Lock()
	all.Mutex.Unlock()
	all.RWMutex.RLock()
	all.RWMutex.RUnlock()
	all.WaitGroup.Add(1)
	all.WaitGroup.Done()
	all.WaitGroup.Wait()
	all.Once.Do(func() {})
	all.Cond.L = &all.Mutex
	all.Cond.Signal()
	all.Map.Store("k", "v")
	if v, ok := all.Map.Load("k"); !ok || v != "v" {
		t.Fatalf("embedded Map.Load = (%v, %v)", v, ok)
	}
	all.Pool.New = func() any { return "pooled" }
	if v := all.Pool.Get(); v != "pooled" {
		t.Fatalf("embedded Pool.Get = %v", v)
	}

	// Unbound (outside sched.Run): NewCond, OnceFunc, OnceValue, OnceValues, Mutex, RWMutex, WaitGroup, Once, Cond, Map, Pool.
	var unboundMu injectsync.Mutex
	unboundCond := injectsync.NewCond(&unboundMu)
	var ready bool
	var unboundWG injectsync.WaitGroup
	unboundWG.Go(func() {
		unboundMu.Lock()
		for !ready {
			unboundCond.Wait()
		}
		unboundMu.Unlock()
	})
	unboundWG.Go(func() {
		unboundMu.Lock()
		ready = true
		unboundCond.Broadcast()
		unboundMu.Unlock()
	})
	unboundWG.Wait()

	var ofCount atomic.Int32
	of := injectsync.OnceFunc(func() { ofCount.Add(1) })
	of()
	of()
	if ofCount.Load() != 1 {
		t.Fatalf("unbound OnceFunc ran %d times, want 1", ofCount.Load())
	}

	var ovCount atomic.Int32
	ov := injectsync.OnceValue(func() int { return int(ovCount.Add(1)) * 7 })
	if a, b := ov(), ov(); a != 7 || b != 7 || ovCount.Load() != 1 {
		t.Fatalf("unbound OnceValue = (%d, %d, count=%d), want (7, 7, 1)", a, b, ovCount.Load())
	}

	var ovsCount atomic.Int32
	ovs := injectsync.OnceValues(func() (string, int) { return "ok", int(ovsCount.Add(1)) })
	if s1, n1 := ovs(); s1 != "ok" || n1 != 1 {
		t.Fatalf("unbound OnceValues #1 = (%q, %d)", s1, n1)
	}
	if s2, n2 := ovs(); s2 != "ok" || n2 != 1 || ovsCount.Load() != 1 {
		t.Fatalf("unbound OnceValues #2 = (%q, %d, count=%d)", s2, n2, ovsCount.Load())
	}

	// Inside sched.Run: exercise every primitive and helper under PCT scheduling.
	homun.Check(t, func(ht *homun.T) {
		sched.Run(ht, sched.Config{PCTDepth: 2, MaxSteps: 500}, func(ctx context.Context) {
			var (
				mu   injectsync.Mutex
				rw   injectsync.RWMutex
				wg   injectsync.WaitGroup
				once injectsync.Once
				m    injectsync.Map
				sum  int
			)
			p := &injectsync.Pool{New: func() any { return 5 }}
			condMu := &injectsync.Mutex{}
			cond := injectsync.NewCond(condMu)
			signaled := false

			var fnRuns atomic.Int32
			initFn := injectsync.OnceFunc(func() { fnRuns.Add(1) })
			initVal := injectsync.OnceValue(func() int { return 10 })
			initPair := injectsync.OnceValues(func() (string, int) { return "pair", 3 })

			for i := range 2 {
				idx := i
				wg.Go(func() {
					once.Do(func() { m.Store("once", true) })
					initFn()
					rw.RLock()
					v := initVal()
					k, extra := initPair()
					rw.RUnlock()

					m.Store(k, extra)
					pv := p.Get().(int)
					p.Put(pv)

					mu.Lock()
					sum += v + extra + pv
					mu.Unlock()

					if idx == 0 {
						condMu.Lock()
						for !signaled {
							cond.Wait()
						}
						condMu.Unlock()
					} else {
						condMu.Lock()
						signaled = true
						cond.Signal()
						condMu.Unlock()
					}
				})
			}
			wg.Wait()
			if sum != 36 {
				ht.Fatalf("sum = %d, want 36", sum)
			}
			if fnRuns.Load() != 1 {
				ht.Fatalf("OnceFunc ran %d times inside sched.Run, want 1", fnRuns.Load())
			}
			if v, ok := m.Load("pair"); !ok || v != 3 {
				ht.Fatalf("Map.Load('pair') = (%v, %v), want (3, true)", v, ok)
			}
			if v, ok := m.Load("once"); !ok || v != true {
				ht.Fatalf("Map.Load('once') = (%v, %v), want (true, true)", v, ok)
			}
		})
	}, homun.WithChecks(8), homun.WithSeed(1), homun.WithNoCache())
}
