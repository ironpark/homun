package homun

import (
	"math"
	"testing"
)

func TestParallelCutoffPreservesEarlierDequeuedAttempts(t *testing.T) {
	var cutoff parallelCutoff
	cutoff.firstSkipped.Store(math.MaxInt64)
	if cutoff.skip(0) || cutoff.skip(5) {
		t.Fatal("skipped an attempt before cancellation")
	}
	// Workers have dequeued 0..5. Three workers exit before worker 0
	// gets to inspect cancellation. Only the smallest cutoff can win.
	for _, idx := range []int{4, 2, 5} {
		cutoff.stopAt(idx)
	}
	for idx := range 6 {
		if got := cutoff.skip(idx); got != (idx >= 2) {
			t.Errorf("skip(%d) = %t after speculative exits", idx, got)
		}
	}
	cutoff.stopAt(0)
	cutoff.stopAt(1)
	if !cutoff.skip(0) {
		t.Fatal("a late exit reopened dispatch after commit")
	}
}
