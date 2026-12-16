package sim

import (
	"testing"
	"testing/synctest"
)

func TestCopySeqPrunedOnDeliverDropAndCrash(t *testing.T) {
	synctest.Test(t, func(st *testing.T) {
		net := New(Config[int]{
			Nodes:      []NodeID{"n0", "n1"},
			Deliver:    func(Envelope[int]) {},
			MaxPending: 4,
		})

		// 1. 10,000 Send -> Settle -> Duplicate -> DeliverDue(2) cycles must not leak copySeq.
		for i := range 10000 {
			if !net.Send("n0", "n1", i) {
				t.Fatalf("Send failed at iter %d", i)
			}
			net.Settle()
			pend := net.Pending()
			if len(pend) != 1 {
				t.Fatalf("iter %d: expected 1 pending, got %d", i, len(pend))
			}
			if _, ok := net.Duplicate(pend[0].ID); !ok {
				t.Fatalf("iter %d: Duplicate failed", i)
			}
			if got, _ := net.DeliverDue(2); got != 2 {
				t.Fatalf("iter %d: expected 2 delivered, got %d", i, got)
			}
		}
		if len(net.Pending()) != 0 {
			t.Fatalf("expected 0 pending after loop, got %d", len(net.Pending()))
		}
		net.mu.Lock()
		leakAfterDeliver := len(net.copySeq)
		net.mu.Unlock()
		if leakAfterDeliver != 0 {
			t.Fatalf("expected copySeq to be pruned to 0 after DeliverDue, got %d", leakAfterDeliver)
		}

		// 2. Delivering original while duplicate remains must keep copySeq until duplicate is dropped.
		net.Send("n0", "n1", 1)
		net.Settle()
		origID := net.Pending()[0].ID
		dup1, ok := net.Duplicate(origID)
		if !ok || dup1.Copy != 1 {
			t.Fatalf("expected Copy=1, got %+v ok=%v", dup1, ok)
		}
		if _, ok := net.Deliver(origID); !ok {
			t.Fatal("Deliver(origID) failed")
		}
		// Duplicating dup1 after origID was delivered must still advance Copy to 2 (rootID preserved).
		dup2, ok := net.Duplicate(dup1.ID)
		if !ok || dup2.Copy != 2 || dup2.DupOf != origID {
			t.Fatalf("expected Copy=2 DupOf=%d, got %+v ok=%v", origID, dup2, ok)
		}
		net.Drop(dup1.ID)
		net.mu.Lock()
		stillTracked := len(net.copySeq)
		net.mu.Unlock()
		if stillTracked != 1 {
			t.Fatalf("expected copySeq to retain root while dup2 is pending, got %d", stillTracked)
		}
		net.Drop(dup2.ID)
		net.mu.Lock()
		leakAfterDrop := len(net.copySeq)
		net.mu.Unlock()
		if leakAfterDrop != 0 {
			t.Fatalf("expected copySeq to be 0 after dropping last copy, got %d", leakAfterDrop)
		}

		// 3. Crash must prune copySeq entries whose pending lineage is dropped.
		net.Send("n0", "n1", 2)
		net.Settle()
		id := net.Pending()[0].ID
		if _, ok := net.Duplicate(id); !ok {
			t.Fatal("Duplicate failed before Crash")
		}
		net.Crash("n1")
		net.mu.Lock()
		leakAfterCrash := len(net.copySeq)
		net.mu.Unlock()
		if leakAfterCrash != 0 {
			t.Fatalf("expected copySeq to be 0 after Crash, got %d", leakAfterCrash)
		}
	})
}
