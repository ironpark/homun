package goregistry

import (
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
