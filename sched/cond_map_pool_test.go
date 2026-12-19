package sched_test

import (
	"context"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

func TestSchedCond_SignalBroadcastFIFOAndDeadlock(t *testing.T) {
	// 1. FIFO Signal & Broadcast wakeups inside sched.Run.
	homun.Check(t, func(ht *homun.T) {
		var mu sched.Mutex
		cond := sched.NewCond(&mu)
		ready := false
		var woke atomic.Int32

		sched.Run(ht, sched.Config{MaxSteps: 500}, func(_ context.Context) {
			var wg sched.WaitGroup
			wg.Add(3)
			for range 2 {
				sched.Go(func() {
					defer wg.Done()
					mu.Lock()
					for !ready {
						cond.Wait()
					}
					woke.Add(1)
					mu.Unlock()
				})
			}
			sched.Go(func() {
				defer wg.Done()
				mu.Lock()
				ready = true
				cond.Broadcast()
				mu.Unlock()
			})
			wg.Wait()
		})
		if got := woke.Load(); got != 2 {
			ht.Fatalf("expected 2 woken waiters, got %d", got)
		}
	}, homun.WithChecks(20), homun.WithWorkers(1), homun.WithNoCache())

	// 2. Unsignaled Cond.Wait is detected as sched:deadlock with blocked_cond / C1 in trace JSON.
	t.Run("deadlock_and_lost_wakeup", func(t *testing.T) {
		var mu sched.Mutex
		cond := sched.NewCond(&mu)
		subOut, _, traceRaw := runExpectFailWithTrace(t, func(ht *homun.T) {
			sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
				mu.Lock()
				cond.Wait()
				mu.Unlock()
			})
		}, homun.WithChecks(1), homun.WithSeed(1))
		if !strings.Contains(subOut, sched.FailureDeadlock) || !strings.Contains(subOut, "blocked(Cond)") || !strings.Contains(string(traceRaw), `"blocked_cond"`) || !strings.Contains(string(traceRaw), `"C1"`) {
			t.Fatalf("expected sched:deadlock with blocked(Cond) and trace blocked_cond/C1:\nreport:\n%s\ntrace:\n%s", subOut, string(traceRaw))
		}

		// 3. Lost-wakeup bug (check predicate before locking, signal before waiter registers)
		// is discoverable under controlled PCT scheduling!
		lostOut, _ := runExpectFail(t, func(ht *homun.T) {
			var lmu sched.Mutex
			lcond := sched.NewCond(&lmu)
			var flag atomic.Bool
			sched.Run(ht, sched.Config{PCTDepth: 2, MaxSteps: 300}, func(_ context.Context) {
				var wg sched.WaitGroup
				wg.Add(2)
				sched.Go(func() {
					defer wg.Done()
					if !flag.Load() { // BUG: checked outside lmu!
						lmu.Lock()
						lcond.Wait()
						lmu.Unlock()
					}
				})
				sched.Go(func() {
					defer wg.Done()
					flag.Store(true)
					lcond.Signal()
				})
				wg.Wait()
			})
		}, homun.WithChecks(40), homun.WithSeed(42))
		if !strings.Contains(lostOut, sched.FailureDeadlock) {
			t.Fatalf("expected PCT to catch Cond lost-wakeup deadlock, got:\n%s", lostOut)
		}
	})

	// 4. Outside sched.Run: early Signal before Wait must NOT capture nil L via sync.Once!
	var c sched.Cond
	c.Signal() // L is still nil here
	var outerMu sched.Mutex
	c.L = &outerMu
	ch := make(chan struct{})
	go func() {
		outerMu.Lock()
		c.Wait()
		outerMu.Unlock()
		close(ch)
	}()
	for {
		outerMu.Lock()
		c.Signal()
		outerMu.Unlock()
		select {
		case <-ch:
			goto done
		default:
		}
	}
done:

	// 5. Cond with RWMutex.RLocker() works cleanly inside sched.Run.
	homun.Check(t, func(ht *homun.T) {
		var rw sched.RWMutex
		cond := sched.NewCond(rw.RLocker())
		done := false
		sched.Run(ht, sched.Config{MaxSteps: 300}, func(_ context.Context) {
			var wg sched.WaitGroup
			wg.Add(2)
			sched.Go(func() {
				defer wg.Done()
				cond.L.Lock()
				for !done {
					cond.Wait()
				}
				cond.L.Unlock()
			})
			sched.Go(func() {
				defer wg.Done()
				rw.Lock()
				done = true
				cond.Broadcast()
				rw.Unlock()
			})
			wg.Wait()
		})
	}, homun.WithChecks(10), homun.WithWorkers(1), homun.WithNoCache())
}

func TestSchedMap_AllMethodsAndDeterministicInsertionOrderRange(t *testing.T) {
	var m sched.Map
	// Pre-populate outside sched.Run to verify single-source-of-truth visibility.
	m.Store("first", 1)
	m.Store("second", 2)
	m.Store("third", 3)

	var seenOrder [][]any
	for range 5 {
		homun.Check(t, func(ht *homun.T) {
			sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
				if v, ok := m.Load("first"); !ok || v != 1 {
					ht.Fatalf("expected first=1, got (%v, %v)", v, ok)
				}
				// Update existing key must preserve insertion ordinal.
				m.Store("second", 22)
				if v, loaded := m.LoadOrStore("fourth", 4); loaded || v != 4 {
					ht.Fatalf("LoadOrStore fourth = (%v, %v), want (4, false)", v, loaded)
				}
				var keys []any
				m.Range(func(k, v any) bool {
					keys = append(keys, k)
					if k == "second" && v != 22 {
						ht.Fatalf("expected updated second=22, got %v", v)
					}
					return true
				})
				seenOrder = append(seenOrder, keys)
			})
		}, homun.WithChecks(1), homun.WithSeed(1), homun.WithWorkers(1), homun.WithNoCache())
		m.Delete("fourth")
	}
	want := []any{"first", "second", "third", "fourth"}
	for i, got := range seenOrder {
		if !slices.Equal(got, want) {
			t.Fatalf("run %d: Range order = %v, want deterministic %v", i, got, want)
		}
	}

	// Exercise remaining methods: Swap, CompareAndSwap, CompareAndDelete, LoadAndDelete, Delete, Clear, and early Range false.
	m.Store("fourth", 4)
	if prev, loaded := m.Swap("third", 33); !loaded || prev != 3 {
		t.Fatalf("Swap = (%v, %v), want (3, true)", prev, loaded)
	}
	if m.CompareAndSwap("third", 3, 99) {
		t.Fatalf("CAS with stale old value should fail")
	}
	if !m.CompareAndSwap("third", 33, 99) {
		t.Fatalf("CAS with matching value should succeed")
	}
	if m.CompareAndDelete("third", 33) {
		t.Fatalf("CAD with stale old value should fail")
	}
	if !m.CompareAndDelete("third", 99) {
		t.Fatalf("CAD with matching value should succeed")
	}
	if v, loaded := m.LoadAndDelete("fourth"); !loaded || v != 4 {
		t.Fatalf("LoadAndDelete = (%v, %v), want (4, true)", v, loaded)
	}
	m.Delete("second")
	count := 0
	m.Range(func(k, v any) bool {
		count++
		return false
	})
	if count != 1 {
		t.Fatalf("expected Range early stop after 1 item, got %d", count)
	}
	m.Clear()
	if _, ok := m.Load("first"); ok {
		t.Fatalf("expected empty map after Clear")
	}

	// Spin-wait on Map.Load inside sched.Run must demote priority rather than livelocking into max_steps!
	homun.Check(t, func(ht *homun.T) {
		var spinMap sched.Map
		sched.Run(ht, sched.Config{MaxSteps: 300}, func(_ context.Context) {
			var wg sched.WaitGroup
			wg.Add(2)
			sched.Go(func() {
				defer wg.Done()
				for {
					if v, ok := spinMap.Load("go"); ok && v == true {
						return
					}
				}
			})
			sched.Go(func() {
				defer wg.Done()
				spinMap.Store("go", true)
			})
			wg.Wait()
		})
	}, homun.WithChecks(10), homun.WithSeed(7), homun.WithWorkers(1), homun.WithNoCache())
}

func TestSchedPool_LIFOAndNilAndNewOutsideLock(t *testing.T) {
	var created atomic.Int32
	p := &sched.Pool{
		New: func() any {
			return int(created.Add(1))
		},
	}

	// Outside sched.Run: works cleanly without mutating internal std.New.
	if v := p.Get(); v != 1 {
		t.Fatalf("outside Get = %v, want 1", v)
	}
	p.Put("outside-item")

	// Inside sched.Run: deterministic per-run LIFO, ignores nil, calls New unlocked.
	homun.Check(t, func(ht *homun.T) {
		var innerCreated atomic.Int32
		ip := &sched.Pool{
			New: func() any {
				return int(innerCreated.Add(1))
			},
		}
		sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
			ip.Put(nil) // ignored
			if v := ip.Get(); v != 1 {
				ht.Fatalf("empty Get = %v, want 1", v)
			}
			ip.Put("a")
			ip.Put("b")
			if v1, v2 := ip.Get(), ip.Get(); v1 != "b" || v2 != "a" {
				ht.Fatalf("expected LIFO (b, a), got (%v, %v)", v1, v2)
			}
			if v3 := ip.Get(); v3 != 2 {
				ht.Fatalf("post-drain Get = %v, want 2", v3)
			}
		})
	}, homun.WithChecks(5), homun.WithWorkers(1), homun.WithNoCache())
}

func TestSchedMap_NaNRangeAndRecoveredPanicSafety(t *testing.T) {
	var m sched.Map
	// 1. Recovered panic on unhashable key must NOT permanently lock m.mu.
	func() {
		defer func() { _ = recover() }()
		m.Store([]int{1}, "bad")
	}()
	m.Store("ok", 1)
	if v, ok := m.Load("ok"); !ok || v != 1 {
		t.Fatalf("Map wedged after recovered panic: got (%v, %v)", v, ok)
	}
	func() {
		defer func() { _ = recover() }()
		m.Store("slice", []int{1})
		m.CompareAndSwap("slice", []int{1}, []int{2})
	}()
	if _, ok := m.Load("ok"); !ok {
		t.Fatalf("Map wedged after recovered CompareAndSwap panic")
	}

	// 2. Range must visit all NaN keys in insertion order (matching Go 1.27 sync.Map.Range).
	var nanMap sched.Map
	nanMap.Store(math.NaN(), "a")
	nanMap.Store(math.NaN(), "b")
	var vals []string
	nanMap.Range(func(k, v any) bool {
		vals = append(vals, v.(string))
		return true
	})
	if !slices.Equal(vals, []string{"a", "b"}) {
		t.Fatalf("Range NaN keys = %v, want [a b]", vals)
	}
}

type panicOnceUnlockLocker struct {
	mu          sched.Mutex
	panicUnlock bool
}

func (l *panicOnceUnlockLocker) Lock() { l.mu.Lock() }
func (l *panicOnceUnlockLocker) Unlock() {
	if l.panicUnlock {
		l.panicUnlock = false
		panic("boom unlock")
	}
	l.mu.Unlock()
}

func TestSchedCond_CopyCheckerAndPanickingUnlockCleanup(t *testing.T) {
	// 1. Waiter registered before a panicking Unlock must be cleaned up so Signal wakes the live waiter.
	homun.Check(t, func(ht *homun.T) {
		sched.Run(ht, sched.Config{MaxSteps: 300}, func(_ context.Context) {
			l := &panicOnceUnlockLocker{panicUnlock: true}
			c := sched.NewCond(l)
			l.Lock()
			func() {
				defer func() {
					if r := recover(); r == nil {
						ht.Fatalf("expected unlock panic")
					}
				}()
				c.Wait()
			}()
			ready := false
			var wg sched.WaitGroup
			wg.Add(1)
			sched.Go(func() {
				defer wg.Done()
				l.Lock()
				for !ready {
					c.Wait()
				}
				l.Unlock()
			})
			sched.Yield()
			ready = true
			c.Signal()
			l.Unlock()
			wg.Wait()
		})
	}, homun.WithChecks(5), homun.WithWorkers(1), homun.WithNoCache())

	// 2. Copying a Cond after first use inside sched.Run must panic matching sync.Cond.
	var panicked atomic.Bool
	homun.Check(t, func(ht *homun.T) {
		sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
			var mu sched.Mutex
			c1 := sched.Cond{L: &mu}
			c1.Signal()
			var c2 sched.Cond // intentional illegal copy after first use (bypassing go vet copylocks)
			copy(
				unsafe.Slice((*byte)(unsafe.Pointer(&c2)), unsafe.Sizeof(c2)),
				unsafe.Slice((*byte)(unsafe.Pointer(&c1)), unsafe.Sizeof(c1)),
			)
			defer func() {
				if r := recover(); r != nil && strings.Contains(r.(string), "copied") {
					panicked.Store(true)
				}
			}()
			c2.Signal()
		})
	}, homun.WithChecks(1), homun.WithWorkers(1), homun.WithNoCache())
	if !panicked.Load() {
		t.Fatalf("expected copied sched.Cond to panic inside sched.Run")
	}
}

func TestSchedCond_ConcurrentFirstUseOutsideRun(t *testing.T) {
	var c sched.Cond
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wg.Go(func() {
			<-start
			for range 100 {
				c.Signal()
				c.Broadcast()
			}
		})
	}
	close(start)
	wg.Wait()
}
