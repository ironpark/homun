// Package sched provides a 100%-stdlib deterministic controlled concurrency scheduler
// layered on Go 1.27's testing/synctest quiescence barrier and homun's Choice-Tape engine.
package sched

import (
	"cmp"
	"fmt"
	"strconv"
	"strings"

	"github.com/ironpark/homun"
)

const (
	schedulePrioritySlots = 16
	scheduleMaxPriority   = 63
	scheduleMaxBucket     = 13   // octaves [2^0 .. 2^13]: single-step in [1, 2047], quantized coverage through 16376
	scheduleMaxFrac       = 1023 // single-step resolution across [1, 2047]; quantized octave steps above 2047 up to 16376
)

// ChangePoint encodes a single 1-based PCT priority-drop trigger step.
type ChangePoint struct {
	Step int
}

// Schedule is an upfront, constant-Max Choice-Tape PCT concurrency schedule plan.
//
// Zero value (all Priorities == 0 and Changes == nil) is the canonical minimal schedule:
// equal worker priorities (ties broken strictly by lexicographic spawn path) with zero
// forced PCT priority drops.
type Schedule struct {
	Priorities [schedulePrioritySlots]int
	Changes    []ChangePoint
}

// String renders a concise human-readable summary of non-zero priorities and change points.
func (sc Schedule) String() string {
	var prios []string
	for i, p := range sc.Priorities {
		if p != 0 {
			prios = append(prios, fmt.Sprintf("slot[%d]=%d", i, p))
		}
	}
	var steps []string
	for _, cp := range sc.Changes {
		steps = append(steps, strconv.Itoa(cp.Step))
	}
	pStr := "equal(0)"
	if len(prios) > 0 {
		pStr = strings.Join(prios, ",")
	}
	cStr := "none"
	if len(steps) > 0 {
		cStr = "[" + strings.Join(steps, ",") + "]"
	}
	return fmt.Sprintf("Schedule{priorities:%s changes:%s}", pStr, cStr)
}

// GenSchedule constructs a Choice-Tape generator for Schedule with up to maxDepth deletable
// PCT priority-change points with single-step resolution across [1, 2047] and quantized octave
// coverage through 16376 via log-uniform biased draws.
// All draws use constant Choice.Max bounds and satisfy zero-tape minimality.
func GenSchedule(maxDepth int) homun.Gen[Schedule] {
	if maxDepth < 0 {
		maxDepth = 0
	}
	if maxDepth > 8 {
		maxDepth = 8
	}
	return homun.Custom(func(s *homun.Source) Schedule {
		var sc Schedule
		for i := range sc.Priorities {
			sc.Priorities[i] = int(s.DrawUint64(scheduleMaxPriority))
		}
		if maxDepth > 0 {
			s.Repeat(0, maxDepth, func(_ int) bool {
				b := int(s.DrawUint64(scheduleMaxBucket))
				frac := s.DrawUint64(scheduleMaxFrac)
				span := uint64(1) << b
				var off uint64
				if span <= scheduleMaxFrac+1 {
					off = frac % span
				} else {
					off = (frac * span) / (scheduleMaxFrac + 1)
				}
				sc.Changes = append(sc.Changes, ChangePoint{Step: int(span + off)})
				return true
			})
		}
		return sc
	})
}

// hashSpawnPath computes a well-mixed deterministic slot index in [0, schedulePrioritySlots)
// from a worker's hierarchical spawn path (never from runtime goroutine IDs).
// Applies a SplitMix64 avalanche finalizer after FNV-1a so child index 0 never collides
// with its parent's low bits.
func hashSpawnPath(path []int) int {
	const (
		offset64 = uint64(14695981039346656037)
		prime64  = uint64(1099511628211)
	)
	h := offset64 ^ uint64(len(path))
	for _, seg := range path {
		u := uint64(seg) + 1
		for range 8 {
			h ^= u & 0xff
			h *= prime64
			u >>= 8
		}
	}
	// SplitMix64 finalizer for full bit avalanche before slot reduction.
	h ^= h >> 30
	h *= 0xbf58476d1ce4e5b9
	h ^= h >> 27
	h *= 0x94d049bb133111eb
	h ^= h >> 31
	return int(h % schedulePrioritySlots)
}

func comparePath(a, b []int) int {
	n := min(len(a), len(b))
	for i := range n {
		if c := cmp.Compare(a[i], b[i]); c != 0 {
			return c
		}
	}
	return cmp.Compare(len(a), len(b))
}

func formatPath(path []int) string {
	if len(path) == 0 {
		return "0"
	}
	var b strings.Builder
	for i, seg := range path {
		if i > 0 {
			b.WriteByte('.')
		}
		b.WriteString(strconv.Itoa(seg))
	}
	return b.String()
}
