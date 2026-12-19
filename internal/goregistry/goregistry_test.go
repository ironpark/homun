package goregistry

import (
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestParseStackHeader(t *testing.T) {
	c1 := parseStackHeader([]byte("goroutine 42 [running]:\nmain.main()\n"))
	if c1.GID != 42 || c1.BubbleID != 0 {
		t.Fatalf("c1 = %+v, want {GID:42 BubbleID:0}", c1)
	}
	c2 := parseStackHeader([]byte("goroutine 109 [running, synctest bubble 7]:\nfoo.bar()\n"))
	if c2.GID != 109 || c2.BubbleID != 7 {
		t.Fatalf("c2 = %+v, want {GID:109 BubbleID:7}", c2)
	}
}

func TestCurrentInfoAndBindInsideBubble(t *testing.T) {
	if Active() {
		t.Fatalf("expected Active() == false initially")
	}
	outer := CurrentInfo()
	if outer.GID == 0 || outer.BubbleID != 0 {
		t.Fatalf("outer CurrentInfo() = %+v, want GID>0 BubbleID=0", outer)
	}

	synctest.Test(t, func(t *testing.T) {
		info, unbind := Bind("root-worker")
		defer unbind()
		if info.GID == 0 || info.BubbleID == 0 {
			t.Fatalf("expected non-zero GID and BubbleID inside synctest bubble, got %+v", info)
		}
		if !Active() {
			t.Fatalf("expected Active() == true")
		}
		val, gotInfo, ok := Lookup()
		if !ok || val != "root-worker" || gotInfo != info {
			t.Fatalf("Lookup() = (%v, %+v, %v), want (root-worker, %+v, true)", val, gotInfo, ok, info)
		}

		// Child goroutine in same bubble sees same BubbleID, different GID, and no binding.
		done := make(chan Info, 1)
		go func() {
			v, ci, ok := Lookup()
			if ok || v != nil {
				t.Errorf("unbound child unexpectedly found binding %v", v)
			}
			done <- ci
		}()
		childInfo := <-done
		if childInfo.GID == info.GID || childInfo.BubbleID != info.BubbleID {
			t.Fatalf("childInfo = %+v, parent = %+v (want distinct GID, same BubbleID)", childInfo, info)
		}

		unbind()
		unbind() // idempotent
	})

	if Active() {
		t.Fatalf("expected Active() == false after unbind")
	}
}

func TestDualMapIsolationAndNestedPushNode(t *testing.T) {
	if Active() || NodeActive() {
		t.Fatalf("expected clean state: Active=%v NodeActive=%v", Active(), NodeActive())
	}

	// Binding node map must NOT flip Active().
	gid, pop1 := PushNode("node-A")
	if gid == 0 {
		t.Fatalf("PushNode returned gid=0")
	}
	if Active() {
		t.Fatalf("Active() unexpectedly true when only node map is bound")
	}
	if !NodeActive() || nodeActiveCount.Load() != 1 {
		t.Fatalf("expected NodeActive=true count=1, got %v %d", NodeActive(), nodeActiveCount.Load())
	}
	if v, ok := LookupNode(); !ok || v != "node-A" {
		t.Fatalf("LookupNode() = (%v, %v), want (node-A, true)", v, ok)
	}

	// Nested PushNode must NOT increment nodeActiveCount beyond 1 for same GID.
	_, pop2 := PushNode([]string{"uncomparable-value"})
	if nodeActiveCount.Load() != 1 {
		t.Fatalf("nested PushNode incremented count to %d, want 1", nodeActiveCount.Load())
	}
	if v, ok := LookupNode(); !ok || v.([]string)[0] != "uncomparable-value" {
		t.Fatalf("nested LookupNode() = (%v, %v)", v, ok)
	}

	// Binding sched map independently must NOT disturb node map.
	info, unbind := Bind("sched-worker")
	if !Active() || !NodeActive() {
		t.Fatalf("expected both Active and NodeActive true")
	}
	if v, ok := LookupByGID(info.GID); !ok || v != "sched-worker" {
		t.Fatalf("LookupByGID(%d) = (%v, %v), want (sched-worker, true)", info.GID, v, ok)
	}
	if v, ok := LookupByGID(0); ok || v != nil {
		t.Fatalf("LookupByGID(0) = (%v, %v), want (nil, false)", v, ok)
	}

	// Unbinding sched map must NOT disturb node map.
	unbind()
	if Active() {
		t.Fatalf("expected Active() == false after unbind")
	}
	if !NodeActive() || nodeActiveCount.Load() != 1 {
		t.Fatalf("node map disturbed by sched unbind: NodeActive=%v count=%d", NodeActive(), nodeActiveCount.Load())
	}

	// Pop inner restores outer.
	pop2()
	pop2() // idempotent
	if v, ok := LookupNode(); !ok || v != "node-A" {
		t.Fatalf("LookupNode() after pop2 = (%v, %v), want (node-A, true)", v, ok)
	}
	if nodeActiveCount.Load() != 1 {
		t.Fatalf("count after pop2 = %d, want 1", nodeActiveCount.Load())
	}

	// Pop outer clears entry and decrements count to 0.
	pop1()
	pop1() // idempotent
	if NodeActive() || nodeActiveCount.Load() != 0 {
		t.Fatalf("expected NodeActive=false count=0 after pop1, got %v %d", NodeActive(), nodeActiveCount.Load())
	}
	if v, ok := LookupNode(); ok || v != nil {
		t.Fatalf("LookupNode() after pop1 = (%v, %v), want (nil, false)", v, ok)
	}
}

func TestDeleteNodeByGIDFromAnotherGoroutine(t *testing.T) {
	ready := make(chan uint64, 1)
	release := make(chan struct{})
	done := make(chan struct{})

	go func() {
		defer close(done)
		gid, pop1 := PushNode("outer")
		defer pop1()
		_, pop2 := PushNode("inner")
		defer pop2()
		ready <- gid
		<-release
	}()

	gid := <-ready
	if !NodeActive() || nodeActiveCount.Load() != 1 {
		t.Fatalf("expected NodeActive=true count=1, got %v %d", NodeActive(), nodeActiveCount.Load())
	}

	// Delete from coordinator goroutine while worker is still parked.
	DeleteNodeByGID(gid)
	DeleteNodeByGID(gid) // idempotent
	DeleteNodeByGID(0)   // safe no-op
	if NodeActive() || nodeActiveCount.Load() != 0 {
		t.Fatalf("expected NodeActive=false count=0 after DeleteNodeByGID, got %v %d", NodeActive(), nodeActiveCount.Load())
	}

	// Let worker unwind its defers; count must remain 0 and no zombie entry restored.
	close(release)
	<-done
	if NodeActive() || nodeActiveCount.Load() != 0 {
		t.Fatalf("expected NodeActive=false count=0 after worker unwind, got %v %d", NodeActive(), nodeActiveCount.Load())
	}
}

func TestPushNodeConcurrentWithDeleteNeverFalseNegative(t *testing.T) {
	const (
		churnWorkers = 4
		iters        = 2000
	)
	var stop atomic.Bool
	var wg sync.WaitGroup

	// Observer goroutine keeps its own node binding live and asserts LookupNode never
	// transiently returns false due to counter underflow/ordering races.
	observerErr := make(chan string, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, pop := PushNode("live-observer")
		defer pop()
		for !stop.Load() {
			v, ok := LookupNode()
			if !ok || v != "live-observer" {
				select {
				case observerErr <- "LookupNode returned false or wrong value while live":
				default:
				}
				return
			}
		}
	}()

	var churnWG sync.WaitGroup
	for range churnWorkers {
		churnWG.Add(1)
		go func() {
			defer churnWG.Done()
			for range iters {
				gid, pop := PushNode("churn")
				// Race DeleteNodeByGID concurrently against PushNode/pop.
				doneDel := make(chan struct{})
				go func(id uint64) {
					defer close(doneDel)
					DeleteNodeByGID(id)
				}(gid)
				pop()
				<-doneDel
			}
		}()
	}

	churnWG.Wait()
	stop.Store(true)
	wg.Wait()

	select {
	case msg := <-observerErr:
		t.Fatal(msg)
	default:
	}
	if NodeActive() || nodeActiveCount.Load() != 0 {
		t.Fatalf("expected NodeActive=false count=0 after stress test, got %v %d", NodeActive(), nodeActiveCount.Load())
	}
}

func TestDoubleBindPanicsPreservingCountAndOriginalBinding(t *testing.T) {
	if Active() || schedActiveCount.Load() != 0 {
		t.Fatalf("expected clean initial sched state, got Active=%v count=%d", Active(), schedActiveCount.Load())
	}

	info, unbind := Bind("original-worker")
	if schedActiveCount.Load() != 1 {
		unbind()
		t.Fatalf("schedActiveCount = %d after Bind, want 1", schedActiveCount.Load())
	}

	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _ = Bind("duplicate-worker")
	}()
	if recovered == nil {
		unbind()
		t.Fatal("expected second Bind on same goroutine to panic")
	}

	// Active count must stay 1 (rolled back cleanly) and original binding must remain intact.
	if got := schedActiveCount.Load(); got != 1 {
		unbind()
		t.Fatalf("schedActiveCount after double-Bind panic = %d, want 1", got)
	}
	if val, ok := LookupByGID(info.GID); !ok || val != "original-worker" {
		unbind()
		t.Fatalf("LookupByGID after double-Bind panic = (%v, %v), want (original-worker, true)", val, ok)
	}

	unbind()
	if Active() || schedActiveCount.Load() != 0 {
		t.Fatalf("expected Active=false count=0 after unbind, got Active=%v count=%d", Active(), schedActiveCount.Load())
	}
}
