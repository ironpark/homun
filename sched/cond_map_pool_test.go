package sched_test

import (
	"context"
	"fmt"
	"math"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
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

func TestSchedCond_SequentialReuseAcrossRuns(t *testing.T) {
	// A single shared/package-level sched.Cond must release ownership at teardown
	// (both normal completion and aborted/deadlocked runs) so sequential iterations succeed.
	var sharedMu sched.Mutex
	sharedCond := sched.NewCond(&sharedMu)

	// 1. Multiple sequential passing iterations with Wait/Signal/Broadcast.
	homun.Check(t, func(ht *homun.T) {
		ready := false
		var woke atomic.Int32
		sched.Run(ht, sched.Config{MaxSteps: 400}, func(_ context.Context) {
			var wg sched.WaitGroup
			wg.Add(3)
			for range 2 {
				sched.Go(func() {
					defer wg.Done()
					sharedMu.Lock()
					for !ready {
						sharedCond.Wait()
					}
					woke.Add(1)
					sharedMu.Unlock()
				})
			}
			sched.Go(func() {
				defer wg.Done()
				sharedMu.Lock()
				ready = true
				sharedCond.Broadcast()
				sharedMu.Unlock()
			})
			wg.Wait()
		})
		if got := woke.Load(); got != 2 {
			ht.Fatalf("expected 2 woken waiters, got %d", got)
		}
	}, homun.WithChecks(10), homun.WithWorkers(1), homun.WithNoCache())

	// 2. Aborted/deadlocked run must also sweep Cond ownership so subsequent sequential runs succeed.
	t.Run("reuse_after_deadlock", func(t *testing.T) {
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			var subMu sched.Mutex
			subCond := sched.NewCond(&subMu)
			t.Run("deadlock", func(t *testing.T) {
				homun.Check(t, func(ht *homun.T) {
					sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
						subMu.Lock()
						subCond.Wait()
						subMu.Unlock()
					})
				}, homun.WithChecks(1), homun.WithWorkers(1), homun.WithMaxShrinks(0), homun.WithSeed(1), homun.WithNoCache())
			})
			t.Run("reuse", func(t *testing.T) {
				homun.Check(t, func(ht *homun.T) {
					ready := false
					sched.Run(ht, sched.Config{MaxSteps: 400}, func(_ context.Context) {
						var wg sched.WaitGroup
						wg.Add(2)
						sched.Go(func() {
							defer wg.Done()
							subMu.Lock()
							for !ready {
								subCond.Wait()
							}
							subMu.Unlock()
						})
						sched.Go(func() {
							defer wg.Done()
							subMu.Lock()
							ready = true
							subCond.Signal()
							subMu.Unlock()
						})
						wg.Wait()
					})
				}, homun.WithChecks(5), homun.WithWorkers(1), homun.WithNoCache())
			})
			return
		}

		cmd := exec.Command(os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
		cmd.Env = append(os.Environ(), "HOMUN_SCHED_SUBPROC=1")
		out, err := cmd.CombinedOutput()
		report := string(out)
		if err == nil {
			t.Fatalf("expected deadlock subtest to fail:\n%s", report)
		}
		if !strings.Contains(report, sched.FailureDeadlock) {
			t.Fatalf("expected %s in deadlock subtest:\n%s", sched.FailureDeadlock, report)
		}
		if strings.Contains(report, sched.FailureSharedLock) {
			t.Fatalf("unexpected %s during sequential reuse after deadlock:\n%s", sched.FailureSharedLock, report)
		}
		if !strings.Contains(report, "--- PASS: "+t.Name()+"/reuse") {
			t.Fatalf("expected sequential reuse subtest to PASS after deadlock teardown:\n%s", report)
		}
	})
}

func TestSchedCond_CrossBubbleSharedLock(t *testing.T) {
	t.Run("signal_broadcast", func(t *testing.T) {
		var sharedCond sched.Cond
		var arrived atomic.Int32
		claimed := make(chan struct{})
		release := make(chan struct{})
		var claimedOnce, releaseOnce sync.Once

		report, _ := runExpectFail(t, func(ht *homun.T) {
			sched.Run(ht, sched.Config{MaxSteps: 400}, func(_ context.Context) {
				switch arrived.Add(1) {
				case 1:
					sharedCond.Signal()
					claimedOnce.Do(func() { close(claimed) })
					<-release
				case 2:
					<-claimed
					defer releaseOnce.Do(func() { close(release) })
					sharedCond.Broadcast()
				}
			})
		}, homun.WithChecks(10), homun.WithWorkers(2), homun.WithMaxShrinks(0), homun.WithSeed(1))

		if !strings.Contains(report, sched.FailureSharedLock) {
			t.Fatalf("expected %s for cross-bubble Cond Signal/Broadcast, got:\n%s", sched.FailureSharedLock, report)
		}
	})

	t.Run("wait", func(t *testing.T) {
		var sharedCond sched.Cond
		var arrived atomic.Int32
		claimed := make(chan struct{})
		release := make(chan struct{})
		var claimedOnce, releaseOnce sync.Once

		report, _ := runExpectFail(t, func(ht *homun.T) {
			var localMu sched.Mutex
			sched.Run(ht, sched.Config{MaxSteps: 400}, func(_ context.Context) {
				switch arrived.Add(1) {
				case 1:
					sharedCond.Signal()
					claimedOnce.Do(func() { close(claimed) })
					<-release
				case 2:
					<-claimed
					defer releaseOnce.Do(func() { close(release) })
					localMu.Lock()
					defer localMu.Unlock()
					// Bubble 2 tries Wait on sharedCond owned by Bubble 1.
					sharedCond.Wait()
				}
			})
		}, homun.WithChecks(10), homun.WithWorkers(2), homun.WithMaxShrinks(0), homun.WithSeed(1))

		if !strings.Contains(report, sched.FailureSharedLock) {
			t.Fatalf("expected %s for cross-bubble Cond.Wait, got:\n%s", sched.FailureSharedLock, report)
		}
	})
}

func TestSchedCond_ConcurrentOutsideUseReportsUntracked(t *testing.T) {
	report, _ := runExpectFail(t, func(ht *homun.T) {
		var outerMu sync.Mutex
		sharedCond := sched.NewCond(&outerMu)
		waiting := make(chan struct{})
		done := make(chan struct{})

		outerMu.Lock()
		go func() {
			defer close(done)
			outerMu.Lock()
			close(waiting)
			sharedCond.Wait()
			outerMu.Unlock()
		}()
		outerMu.Unlock()
		<-waiting
		// Acquire and release outerMu so the outside goroutine is guaranteed inside stdCond.Wait.
		outerMu.Lock()
		outerMu.Unlock()

		defer func() {
			outerMu.Lock()
			sharedCond.Broadcast()
			outerMu.Unlock()
			<-done
		}()

		sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
			sharedCond.Signal()
		})
	}, homun.WithChecks(1), homun.WithWorkers(1), homun.WithMaxShrinks(0), homun.WithSeed(1))

	if !strings.Contains(report, sched.FailureUntracked) {
		t.Fatalf("expected %s when Cond is concurrently active outside sched.Run, got:\n%s", sched.FailureUntracked, report)
	}
}

func TestSchedCond_OutsideUseWhileBubbleOwnedFailsFastAndRecovers(t *testing.T) {
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		var subMu sched.Mutex
		subCond := sched.NewCond(&subMu)

		t.Run("conflict", func(t *testing.T) {
			homun.Check(t, func(ht *homun.T) {
				claimed := make(chan struct{})
				outsideDone := make(chan struct{})
				var outsidePanicWait, outsidePanicSignal, outsidePanicBroadcast atomic.Value

				go func() {
					defer close(outsideDone)
					<-claimed

					callAndRecover := func(fn func()) string {
						var msg string
						func() {
							defer func() {
								if r := recover(); r != nil {
									msg = r.(string)
								}
							}()
							fn()
						}()
						return msg
					}

					var outerMu sync.Mutex
					subCond.L = &outerMu
					outsidePanicWait.Store(callAndRecover(func() {
						outerMu.Lock()
						defer outerMu.Unlock()
						subCond.Wait()
					}))
					outsidePanicSignal.Store(callAndRecover(func() {
						subCond.Signal()
					}))
					outsidePanicBroadcast.Store(callAndRecover(func() {
						subCond.Broadcast()
					}))
				}()

				sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
					subCond.Signal()
					close(claimed)
					<-outsideDone
				})

				for name, got := range map[string]any{
					"Wait":      outsidePanicWait.Load(),
					"Signal":    outsidePanicSignal.Load(),
					"Broadcast": outsidePanicBroadcast.Load(),
				} {
					s, _ := got.(string)
					if !strings.Contains(s, "called outside sched.Run while Cond is owned by an active bubble") {
						t.Errorf("outside Cond.%s panic = %q, want bubble-owned conflict panic", name, s)
					}
				}
			}, homun.WithChecks(1), homun.WithWorkers(1), homun.WithMaxShrinks(0), homun.WithSeed(1), homun.WithNoCache())
		})

		t.Run("reuse", func(t *testing.T) {
			subCond.L = &subMu
			homun.Check(t, func(ht *homun.T) {
				ready := false
				sched.Run(ht, sched.Config{MaxSteps: 400}, func(_ context.Context) {
					var wg sched.WaitGroup
					wg.Add(2)
					sched.Go(func() {
						defer wg.Done()
						subMu.Lock()
						for !ready {
							subCond.Wait()
						}
						subMu.Unlock()
					})
					sched.Go(func() {
						defer wg.Done()
						subMu.Lock()
						ready = true
						subCond.Signal()
						subMu.Unlock()
					})
					wg.Wait()
				})
			}, homun.WithChecks(5), homun.WithWorkers(1), homun.WithNoCache())
		})
		return
	}

	cmd := exec.Command(os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
	cmd.Env = append(os.Environ(), "HOMUN_SCHED_SUBPROC=1")
	out, err := cmd.CombinedOutput()
	report := string(out)
	if err == nil {
		t.Fatalf("expected conflict subtest to fail:\n%s", report)
	}
	if !strings.Contains(report, sched.FailureUntracked) {
		t.Fatalf("expected %s in conflict subtest:\n%s", sched.FailureUntracked, report)
	}
	if !strings.Contains(report, "--- PASS: "+t.Name()+"/reuse") {
		t.Fatalf("expected subsequent reuse subtest to PASS cleanly:\n%s", report)
	}
}

func TestSchedCond_StrictFIFOOrderingAcrossSeeds(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		var mu sched.Mutex
		cond := sched.NewCond(&mu)
		var wokeOrder []int

		sched.Run(ht, sched.Config{PCTDepth: 2, MaxSteps: 1000}, func(_ context.Context) {
			start2 := make(chan struct{})
			start3 := make(chan struct{})
			allParked := make(chan struct{})
			wokeAck := make(chan int, 1)

			var wg sched.WaitGroup
			wg.Go(func() {
				mu.Lock()
				close(start2)
				cond.Wait()
				wokeOrder = append(wokeOrder, 1)
				mu.Unlock()
				sched.Send(wokeAck, 1)
			})
			wg.Go(func() {
				sched.Recv(start2)
				mu.Lock()
				close(start3)
				cond.Wait()
				wokeOrder = append(wokeOrder, 2)
				mu.Unlock()
				sched.Send(wokeAck, 2)
			})
			wg.Go(func() {
				sched.Recv(start3)
				mu.Lock()
				close(allParked)
				cond.Wait()
				wokeOrder = append(wokeOrder, 3)
				mu.Unlock()
				sched.Send(wokeAck, 3)
			})
			wg.Go(func() {
				sched.Recv(allParked)
				for range 3 {
					mu.Lock()
					cond.Signal()
					mu.Unlock()
					_ = sched.Recv(wokeAck)
				}
			})
			wg.Wait()
		})
		if want := []int{1, 2, 3}; !slices.Equal(wokeOrder, want) {
			ht.Fatalf("Cond.Signal FIFO order = %v, want %v", wokeOrder, want)
		}
	}, homun.WithChecks(20), homun.WithSeed(13), homun.WithWorkers(1), homun.WithNoCache())
}

type signalOnUnlockLocker struct {
	mu      sched.Mutex
	onFirst func()
}

func (l *signalOnUnlockLocker) Lock() { l.mu.Lock() }
func (l *signalOnUnlockLocker) Unlock() {
	fn := l.onFirst
	l.onFirst = nil
	l.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func TestSchedCond_AbortCleanupLatchedWakeupMultiReaderAndUntracked(t *testing.T) {
	// 1. Abort cleanup while parked in stateBlockedCond via peer panic & via MaxSteps -> reusable!
	t.Run("abort_cleanup_panic_and_max_steps_reusable", func(t *testing.T) {
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			var subMu sched.Mutex
			subCond := sched.NewCond(&subMu)

			t.Run("peer_panic", func(t *testing.T) {
				homun.Check(t, func(ht *homun.T) {
					sched.Run(ht, sched.Config{MaxSteps: 300}, func(_ context.Context) {
						parked := make(chan struct{})
						sched.Go(func() {
							subMu.Lock()
							close(parked)
							subCond.Wait()
							subMu.Unlock()
						})
						sched.Recv(parked)
						// Acquire/release subMu so waiter is guaranteed blocked in stateBlockedCond.
						subMu.Lock()
						subMu.Unlock()
						panic("peer-boom")
					})
				}, homun.WithChecks(1), homun.WithMaxShrinks(0), homun.WithSeed(1), homun.WithNoCache())
			})

			t.Run("peer_max_steps", func(t *testing.T) {
				homun.Check(t, func(ht *homun.T) {
					sched.Run(ht, sched.Config{MaxSteps: 40}, func(_ context.Context) {
						parked := make(chan struct{})
						sched.Go(func() {
							subMu.Lock()
							close(parked)
							subCond.Wait()
							subMu.Unlock()
						})
						sched.Recv(parked)
						subMu.Lock()
						subMu.Unlock()
						for range 100 {
							sched.Point()
						}
					})
				}, homun.WithChecks(1), homun.WithMaxShrinks(0), homun.WithSeed(1), homun.WithNoCache())
			})

			t.Run("reuse_clean", func(t *testing.T) {
				homun.Check(t, func(ht *homun.T) {
					ready := false
					sched.Run(ht, sched.Config{MaxSteps: 300}, func(_ context.Context) {
						var wg sched.WaitGroup
						wg.Go(func() {
							subMu.Lock()
							for !ready {
								subCond.Wait()
							}
							subMu.Unlock()
						})
						wg.Go(func() {
							subMu.Lock()
							ready = true
							subCond.Signal()
							subMu.Unlock()
						})
						wg.Wait()
					})
				}, homun.WithChecks(5), homun.WithWorkers(1), homun.WithNoCache())
			})
			return
		}

		cmd := exec.Command(os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
		cmd.Env = append(os.Environ(), "HOMUN_SCHED_SUBPROC=1")
		out, err := cmd.CombinedOutput()
		report := string(out)
		if err == nil {
			t.Fatalf("expected peer_panic / peer_max_steps subtests to fail:\n%s", report)
		}
		if !strings.Contains(report, "peer-boom") {
			t.Fatalf("expected peer-boom panic failure:\n%s", report)
		}
		if !strings.Contains(report, sched.FailureMaxSteps) {
			t.Fatalf("expected %s in peer_max_steps:\n%s", sched.FailureMaxSteps, report)
		}
		if strings.Contains(report, sched.FailureSharedLock) {
			t.Fatalf("leaked Cond ownership across aborted runs:\n%s", report)
		}
		if !strings.Contains(report, "--- PASS: "+t.Name()+"/reuse_clean") {
			t.Fatalf("expected reuse_clean to PASS after panic + MaxSteps aborts:\n%s", report)
		}
	})

	// 2. Latched wakeup during c.L.Unlock(): Signal runs while Wait is inside c.L.Unlock() -> Wait returns immediately.
	homun.Check(t, func(ht *homun.T) {
		sched.Run(ht, sched.Config{MaxSteps: 300}, func(_ context.Context) {
			var c *sched.Cond
			l := &signalOnUnlockLocker{}
			c = sched.NewCond(l)
			l.onFirst = func() {
				c.Signal()
			}
			l.Lock()
			c.Wait()
			l.Unlock()
		})
	}, homun.WithChecks(10), homun.WithWorkers(1), homun.WithNoCache())

	// 3. Multiple readers on rw.RLocker() woken simultaneously by Broadcast().
	homun.Check(t, func(ht *homun.T) {
		var rw sched.RWMutex
		cond := sched.NewCond(rw.RLocker())
		ready := false
		var woke atomic.Int32

		sched.Run(ht, sched.Config{PCTDepth: 2, MaxSteps: 600}, func(_ context.Context) {
			var wg sched.WaitGroup
			for range 3 {
				wg.Go(func() {
					cond.L.Lock()
					for !ready {
						cond.Wait()
					}
					woke.Add(1)
					cond.L.Unlock()
				})
			}
			wg.Go(func() {
				rw.Lock()
				ready = true
				cond.Broadcast()
				rw.Unlock()
			})
			wg.Wait()
		})
		if got := woke.Load(); got != 3 {
			ht.Fatalf("expected all 3 RLocker readers woken by Broadcast, got %d", got)
		}
	}, homun.WithChecks(15), homun.WithSeed(5), homun.WithWorkers(1), homun.WithNoCache())

	// 4. Untracked raw go calling Cond inside sched.Run -> FailureUntracked.
	t.Run("untracked_raw_go_cond", func(t *testing.T) {
		report, _ := runExpectFail(t, func(ht *homun.T) {
			var mu sched.Mutex
			c := sched.NewCond(&mu)
			sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
				done := make(chan struct{})
				go func() {
					defer close(done)
					c.Signal()
				}()
				<-done
			})
		}, homun.WithChecks(1), homun.WithMaxShrinks(0), homun.WithSeed(1))
		if !strings.Contains(report, sched.FailureUntracked) {
			t.Fatalf("expected %s for untracked raw go calling Cond, got:\n%s", sched.FailureUntracked, report)
		}
	})
}

func TestSchedMap_ConcurrentRangePBTDeterminismNaNAndMissingKeys(t *testing.T) {
	// 1. Concurrent Range + mutators PBT inside sched.Run(PCTDepth: 2):
	//    strict insertion-ordinal order, pre-Range deleted keys skipped, and identical replay output.
	runSnapshot := func(ht *homun.T, deleteIdx int) []int {
		var visited []int
		sched.Run(ht, sched.Config{PCTDepth: 2, MaxSteps: 800}, func(_ context.Context) {
			var m sched.Map
			// Insert keys 0..5 in strict ordinal order; delete deleteIdx BEFORE Range starts.
			for k := range 6 {
				m.Store(k, k*10)
			}
			m.Delete(deleteIdx)

			var wg sched.WaitGroup
			wg.Go(func() {
				m.Range(func(k, v any) bool {
					visited = append(visited, k.(int))
					return true
				})
			})
			wg.Go(func() {
				m.Store((deleteIdx+2)%6, 200) // update existing pre-Range key (never re-insert deleteIdx)
				m.Store(6, 60)                // insert new key after Range snapshot or before
				m.Delete((deleteIdx + 1) % 6)
			})
			wg.Go(func() {
				m.LoadOrStore(7, 70)
				m.Swap((deleteIdx+3)%6, 300)
			})
			wg.Wait()
		})
		return visited
	}

	homun.Check(t, func(ht *homun.T) {
		delIdx := ht.Draw("delIdx", gen.IntRange(0, 5))
		visited := runSnapshot(ht, delIdx)
		seen := make(map[int]bool, len(visited))
		sawConcurrentInsert := false
		lastPreRange := -1
		for _, k := range visited {
			if seen[k] {
				ht.Fatalf("duplicate key %d visited in %v", k, visited)
			}
			seen[k] = true
			if k == delIdx {
				ht.Fatalf("key %d deleted before Range was visited in %v", delIdx, visited)
			}
			if k >= 6 {
				// Keys 6 and 7 are inserted concurrently on separate goroutines, so either
				// relative ordinal between 6 and 7 is valid, but both must follow pre-Range keys.
				sawConcurrentInsert = true
				continue
			}
			if sawConcurrentInsert {
				ht.Fatalf("pre-Range key %d appeared after concurrently inserted key in %v", k, visited)
			}
			if k <= lastPreRange {
				ht.Fatalf("pre-Range Range order violated strict insertion ordinals: %v", visited)
			}
			lastPreRange = k
		}
	}, homun.WithChecks(30), homun.WithSeed(11), homun.WithWorkers(1), homun.WithNoCache())

	// Identical replay determinism check: same seed produces bit-identical visited sequences.
	var seqA, seqB [][]int
	for pass := range 2 {
		homun.Check(t, func(ht *homun.T) {
			delIdx := ht.Draw("delIdx", gen.IntRange(0, 5))
			v := runSnapshot(ht, delIdx)
			if pass == 0 {
				seqA = append(seqA, v)
			} else {
				seqB = append(seqB, v)
			}
		}, homun.WithChecks(10), homun.WithSeed(99), homun.WithWorkers(1), homun.WithNoCache())
	}
	if fmt.Sprint(seqA) != fmt.Sprint(seqB) {
		t.Fatalf("Map.Range concurrent replay mismatch:\nA=%v\nB=%v", seqA, seqB)
	}

	// 2. Full NaN key parity + missing-key Swap / LoadAndDelete / Delete.
	var m sched.Map
	nan := math.NaN()
	if v, ok := m.Load(nan); ok || v != nil {
		t.Fatalf("Load(NaN) on empty = (%v, %v), want (nil, false)", v, ok)
	}
	if actual, loaded := m.LoadOrStore(nan, "n1"); loaded || actual != "n1" {
		t.Fatalf("LoadOrStore(NaN, n1) = (%v, %v), want (n1, false)", actual, loaded)
	}
	if actual, loaded := m.LoadOrStore(nan, "n2"); loaded || actual != "n2" {
		t.Fatalf("second LoadOrStore(NaN, n2) = (%v, %v), want (n2, false)", actual, loaded)
	}
	if prev, loaded := m.Swap(nan, "n3"); loaded || prev != nil {
		t.Fatalf("Swap(NaN, n3) = (%v, %v), want (nil, false)", prev, loaded)
	}
	if v, ok := m.Load(nan); ok || v != nil {
		t.Fatalf("Load(NaN) after stores = (%v, %v), want (nil, false)", v, ok)
	}
	if m.CompareAndSwap(nan, "n1", "x") {
		t.Fatalf("CompareAndSwap(NaN) = true, want false")
	}
	if m.CompareAndDelete(nan, "n1") {
		t.Fatalf("CompareAndDelete(NaN) = true, want false")
	}
	m.Delete(nan) // must NOT remove stored NaN entries
	var nanVals []string
	m.Range(func(_, v any) bool {
		nanVals = append(nanVals, v.(string))
		return true
	})
	if !slices.Equal(nanVals, []string{"n1", "n2", "n3"}) {
		t.Fatalf("Range NaN entries = %v, want [n1 n2 n3]", nanVals)
	}
	m.Clear()
	nanCount := 0
	m.Range(func(_, _ any) bool {
		nanCount++
		return true
	})
	if nanCount != 0 {
		t.Fatalf("expected Clear() to remove all NaN entries, got %d remaining", nanCount)
	}

	// Missing-key Swap / LoadAndDelete / Delete.
	if prev, loaded := m.Swap("missing_swap", 42); loaded || prev != nil {
		t.Fatalf("Swap(missing) = (%v, %v), want (nil, false)", prev, loaded)
	}
	if v, ok := m.Load("missing_swap"); !ok || v != 42 {
		t.Fatalf("Load after Swap(missing) = (%v, %v), want (42, true)", v, ok)
	}
	if v, loaded := m.LoadAndDelete("never_existed"); loaded || v != nil {
		t.Fatalf("LoadAndDelete(missing) = (%v, %v), want (nil, false)", v, loaded)
	}
	m.Delete("never_existed")
}

func TestSchedPool_UseAfterPutPCTDiscoveryNilNewPerRunIsolationAndUnlockedNew(t *testing.T) {
	// 1. New == nil returns nil both outside and inside sched.Run.
	var nilNewPool sched.Pool
	if v := nilNewPool.Get(); v != nil {
		t.Fatalf("outside Pool{New:nil}.Get() = %v, want nil", v)
	}
	homun.Check(t, func(ht *homun.T) {
		sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
			if v := nilNewPool.Get(); v != nil {
				ht.Fatalf("inside Pool{New:nil}.Get() = %v, want nil", v)
			}
		})
	}, homun.WithChecks(2), homun.WithWorkers(1), homun.WithNoCache())

	// 2. Per-run isolation: Put outside or in run 1 does NOT leak into run 2.
	var sharedPool sched.Pool
	sharedPool.Put("outside-only")
	homun.Check(t, func(ht *homun.T) {
		sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
			if v := sharedPool.Get(); v != nil {
				ht.Fatalf("run 1 observed leaked pool item: %v", v)
			}
			sharedPool.Put("run1-item")
		})
		sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
			if v := sharedPool.Get(); v != nil {
				ht.Fatalf("run 2 observed leaked item from run 1: %v", v)
			}
		})
	}, homun.WithChecks(3), homun.WithWorkers(1), homun.WithNoCache())

	// 3. Unlocked Pool.New calling sched.Point() + sched.Mutex succeeds without deadlock.
	homun.Check(t, func(ht *homun.T) {
		var mu sched.Mutex
		var n int
		p := &sched.Pool{
			New: func() any {
				sched.Point()
				mu.Lock()
				n++
				v := n
				mu.Unlock()
				return v
			},
		}
		sched.Run(ht, sched.Config{PCTDepth: 2, MaxSteps: 400}, func(_ context.Context) {
			var wg sched.WaitGroup
			for range 2 {
				wg.Go(func() {
					v := p.Get()
					p.Put(v)
				})
			}
			wg.Wait()
		})
	}, homun.WithChecks(10), homun.WithSeed(3), homun.WithWorkers(1), homun.WithNoCache())

	// 4. Multi-worker LIFO reuse & use-after-Put corruption discovery under PCT (PCTDepth: 2) + replay.
	t.Run("use_after_put_corruption_discovery", func(t *testing.T) {
		type pooledBuf struct {
			val atomic.Int32
		}
		prop := func(ht *homun.T) {
			p := &sched.Pool{
				New: func() any { return &pooledBuf{} },
			}
			var corrupted atomic.Bool
			sched.Run(ht, sched.Config{PCTDepth: 2, MaxSteps: 500}, func(_ context.Context) {
				var wg sched.WaitGroup
				wg.Go(func() {
					b := p.Get().(*pooledBuf)
					b.val.Store(1)
					p.Put(b)
					// BUG: use-after-Put overwrites buffer after returning it to pool!
					sched.Point()
					b.val.Store(999)
				})
				wg.Go(func() {
					b := p.Get().(*pooledBuf)
					b.val.Store(42)
					sched.Point()
					if b.val.Load() != 42 {
						corrupted.Store(true)
					}
					p.Put(b)
				})
				wg.Wait()
			})
			if corrupted.Load() {
				ht.FailureID("app:pool_use_after_put")
				ht.Fatalf("pool use-after-Put corruption detected")
			}
		}

		report, token := runExpectFail(t, prop, homun.WithSeed(1), homun.WithChecks(5000))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		if !strings.Contains(report, "pool use-after-Put corruption detected") {
			t.Fatalf("expected pool use-after-Put failure:\n%s", report)
		}
		assertReplayFailsWith(t, token, "pool use-after-Put corruption detected", 2)
	})
}
