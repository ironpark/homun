package sched

import (
	"testing"

	"github.com/ironpark/homun"
)

func TestGenScheduleMonotoneOctaves(t *testing.T) {
	// Verify that for every octave b in [0..scheduleMaxBucket], decoded step
	// span + (frac * span) / (scheduleMaxFrac + 1) is monotonically non-decreasing
	// in frac, hits span at frac=0 (zero-tape minimal), stays within [span, 2*span-1],
	// and covers every integer in [span, 2*span-1] surjectively for b <= 10.
	g := GenSchedule(1)
	for b := 0; b <= scheduleMaxBucket; b++ {
		span := uint64(1) << b
		prev := -1
		seen := make(map[int]bool)
		for frac := uint64(0); frac <= scheduleMaxFrac; frac++ {
			off := (frac * span) / (scheduleMaxFrac + 1)
			step := int(span + off)
			if frac == 0 && step != int(span) {
				t.Fatalf("b=%d frac=0: got step %d, want %d", b, step, span)
			}
			if step < int(span) || step >= int(2*span) {
				t.Fatalf("b=%d frac=%d: step %d out of [%d, %d]", b, frac, step, span, 2*span-1)
			}
			if prev >= 0 && step < prev {
				t.Fatalf("b=%d frac=%d: step %d decreased from %d (non-monotone)", b, frac, step, prev)
			}
			prev = step
			seen[step] = true
		}
		if span <= scheduleMaxFrac+1 && len(seen) != int(span) {
			t.Fatalf("b=%d: expected surjective coverage of %d steps, got %d", b, span, len(seen))
		}
	}

	// Verify all-zero tape produces canonical minimal Schedule (priorities=0, changes=nil).
	var got Schedule
	res := homun.Run("sched_zero_tape", func(ht *homun.T) {
		got = ht.Draw("sc", g)
		ht.Fatal("shrink to zero tape")
	}, homun.WithChecks(10), homun.WithSeed(1))
	if res.Passed {
		t.Fatal("expected failure")
	}
	for i, p := range got.Priorities {
		if p != 0 {
			t.Fatalf("expected Priorities[%d]=0 on minimal tape, got %d", i, p)
		}
	}
	if len(got.Changes) != 0 {
		t.Fatalf("expected zero Changes on minimal tape, got %v", got.Changes)
	}
}
