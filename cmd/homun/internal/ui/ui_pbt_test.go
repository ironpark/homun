package ui

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"strings"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

func TestUI_PBT_LoadBytesSchedAndBundleResilience(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xabcdef01, 0x23456789))
	kinds := []string{
		"lock", "unlock", "rlock", "runlock", "rwlock", "rwunlock",
		"trylock", "rwtrylock", "rtrylock",
		"lock_pre", "unlock_post", "rlock_pre", "runlock_post", "rwlock_pre", "rwunlock_post",
		"trylock_pre", "rwtrylock_pre", "rtrylock_pre",
		"block_lock", "block_rwlock", "block_rlock", "block_wg", "block_once", "block_cond",
		"cond_wait_pre", "cond_signal_pre", "cond_signal", "cond_broadcast_pre", "cond_broadcast",
		"wg_done", "once_pre", "go_spawn", "spawn", "switch", "point", "yield",
		"recv_pre", "send_pre", "sleep_pre", "arrival", "atomic_point", "atomic_yield",
		"pool_put", "pool_get", "exit", "deadlock",
	}
	acquireKinds := map[string]bool{
		"lock": true, "rwlock": true, "rlock": true,
		"trylock": true, "rwtrylock": true, "rtrylock": true,
	}
	lockKinds := map[string]bool{
		"lock": true, "lock_pre": true, "unlock": true, "unlock_post": true,
		"trylock": true, "trylock_pre": true,
		"rlock": true, "rlock_pre": true, "runlock": true, "runlock_post": true,
		"tryrlock": true, "rtrylock": true, "rtrylock_pre": true,
		"rwlock": true, "rwlock_pre": true, "rwunlock": true, "rwunlock_post": true,
		"rwtrylock": true, "rwtrylock_pre": true,
		"block_lock": true, "block_rwlock": true, "block_rlock": true,
	}
	lockPrefixes := []string{"M", "RW", "WG", "O", "C", ""}
	states := []string{"runnable", "running", "blocked", "wait", "done"}

	for trial := range 80 {
		nWorkers := 1 + rng.IntN(14)
		nEvents := rng.IntN(220)
		if trial%11 == 0 {
			nEvents = 0
		}
		omitWorkers := trial%7 == 0

		paths := make([]string, nWorkers)
		for i := range nWorkers {
			if i == 0 {
				paths[i] = "0"
			} else {
				paths[i] = fmt.Sprintf("0.%d", i-1)
			}
		}

		var workers []map[string]any
		if !omitWorkers {
			workers = make([]map[string]any, nWorkers)
			for i := range nWorkers {
				workers[i] = map[string]any{
					"path":     paths[i],
					"priority": rng.IntN(64),
					"state":    states[rng.IntN(len(states))],
				}
			}
		}

		events := make([]map[string]any, nEvents)
		step := 0
		expectedAcquires := 0
		for i := range nEvents {
			step += rng.IntN(2)
			w := paths[rng.IntN(nWorkers)]
			prev := paths[rng.IntN(nWorkers)]
			kind := kinds[rng.IntN(len(kinds))]
			prefix := lockPrefixes[rng.IntN(len(lockPrefixes))]
			lockID := ""
			if prefix != "" {
				lockID = fmt.Sprintf("%s%d", prefix, 1+rng.IntN(4))
			}
			if acquireKinds[kind] && lockID != "" && w != "" {
				expectedAcquires++
			}
			events[i] = map[string]any{
				"step":        step,
				"worker":      w,
				"prev_worker": prev,
				"kind":        kind,
				"preempted":   rng.IntN(5) == 0,
				"lock_id":     lockID,
				"location":    fmt.Sprintf("pkg_test.go:%d", 10+rng.IntN(200)),
			}
		}

		deadlock := rng.IntN(3) == 0
		var cycle []string
		switch trial % 5 {
		case 0:
			// empty cycle (0)
		case 1:
			// 2-worker cycle
			if nWorkers >= 2 {
				cycle = []string{paths[0], paths[1], paths[0]}
			}
		case 2:
			// 3+ worker cycle
			if nWorkers >= 3 {
				cycle = []string{paths[0], paths[1], paths[2], paths[0]}
			}
		case 3:
			// self-loop
			cycle = []string{paths[0], paths[0]}
		case 4:
			// missing worker not in workers list
			cycle = []string{paths[0], "0.99", paths[0]}
		}

		var warnings []map[string]any
		if nWarn := rng.IntN(3); nWarn > 0 {
			warnings = make([]map[string]any, nWarn)
			for i := range nWarn {
				warnings[i] = map[string]any{
					"lock_a":   fmt.Sprintf("M%d", 1+rng.IntN(3)),
					"lock_b":   fmt.Sprintf("M%d", 1+rng.IntN(3)),
					"worker_1": paths[rng.IntN(nWorkers)],
					"site_1":   "a.go:10 -> a.go:20",
					"worker_2": paths[rng.IntN(nWorkers)],
					"site_2":   "b.go:30 -> b.go:40",
				}
			}
		}

		var changeSteps []int
		if step > 0 {
			for range rng.IntN(4) {
				changeSteps = append(changeSteps, 1+rng.IntN(step+1))
			}
		}

		schedPayload := map[string]any{
			"schema_version":      1,
			"kind":                "sched",
			"title":               fmt.Sprintf("pbt_%d", trial),
			"steps":               step,
			"preemptions":         rng.IntN(10),
			"goroutines":          nWorkers,
			"deadlock":            deadlock,
			"deadlock_cycle":      cycle,
			"pct_depth":           rng.IntN(4),
			"change_steps":        changeSteps,
			"workers":             workers,
			"events":              events,
			"omitted_events":      rng.IntN(50),
			"lock_order_warnings": warnings,
		}

		var raw []byte
		var err error
		if trial%2 == 0 {
			raw, err = json.Marshal(schedPayload)
		} else {
			raw, err = json.Marshal(map[string]any{
				"schema_version": 1,
				"kind":           "bundle",
				"title":          fmt.Sprintf("bundle_%d", trial),
				"sched":          schedPayload,
			})
		}
		if err != nil {
			t.Fatalf("trial %d: marshal: %v", trial, err)
		}

		doc, err := LoadBytes(raw, fmt.Sprintf("pbt_%d.json", trial))
		if err != nil {
			t.Fatalf("trial %d: LoadBytes failed: %v", trial, err)
		}
		if doc.Sched == nil {
			t.Fatalf("trial %d: expected non-nil doc.Sched", trial)
		}
		if len(doc.Sched.Events) != nEvents {
			t.Fatalf("trial %d: events count mismatch %d/%d", trial, len(doc.Sched.Events), nEvents)
		}
		if !omitWorkers && len(doc.Sched.Workers) != nWorkers {
			t.Fatalf("trial %d: workers count mismatch %d/%d", trial, len(doc.Sched.Workers), nWorkers)
		}

		lanes, idxMap := deriveSchedLanes(doc.Sched)
		if len(lanes) != len(idxMap) {
			t.Fatalf("trial %d: lanes/idxMap size mismatch %d vs %d", trial, len(lanes), len(idxMap))
		}
		for idx, lane := range lanes {
			if idxMap[lane.Path] != idx {
				t.Fatalf("trial %d: idxMap[%q]=%d, want %d", trial, lane.Path, idxMap[lane.Path], idx)
			}
		}

		// Invariant 1: heldLocks span bounds & non-empty hits when lock acquisitions occur.
		spans := heldLocks(doc.Sched.Events)
		if len(spans) != expectedAcquires {
			t.Fatalf("trial %d: heldLocks count %d, want %d", trial, len(spans), expectedAcquires)
		}
		for si, sp := range spans {
			if sp.worker == "" {
				t.Fatalf("trial %d: span[%d] has empty worker", trial, si)
			}
			if sp.start < 0 || sp.start >= len(doc.Sched.Events) || sp.end <= sp.start || sp.end > len(doc.Sched.Events) {
				t.Fatalf("trial %d: span[%d] out of bounds: %+v (nEvents=%d)", trial, si, sp, len(doc.Sched.Events))
			}
		}

		// Invariant 2: computeSchedBlockedAt length & persistence across switch/deadlock.
		blocked := computeSchedBlockedAt(doc.Sched.Events)
		if len(blocked) != len(doc.Sched.Events) {
			t.Fatalf("trial %d: blockedAt len=%d, want %d", trial, len(blocked), len(doc.Sched.Events))
		}
		for i, ev := range doc.Sched.Events {
			if i == 0 {
				continue
			}
			k := strings.ToLower(ev.Kind)
			if k == "switch" || strings.HasPrefix(k, "deadlock") {
				if blocked[i][ev.Worker] != blocked[i-1][ev.Worker] {
					t.Fatalf("trial %d event %d (%s): blocked state for %q did not persist across %s (%q -> %q)",
						trial, i, ev.Kind, ev.Worker, k, blocked[i-1][ev.Worker], blocked[i][ev.Worker])
				}
			}
			for w, prevTarget := range blocked[i-1] {
				if w != ev.Worker && blocked[i][w] != prevTarget {
					t.Fatalf("trial %d event %d: unrelated worker %q changed blocked state (%q -> %q)",
						trial, i, w, prevTarget, blocked[i][w])
				}
			}
		}

		// Invariant 3: matchesSchedFilter subset/monotonicity & "Locks" excluding WG*/O* on non-lock kinds.
		for i, ev := range doc.Sched.Events {
			if !matchesSchedFilter(ev, "All") {
				t.Fatalf("trial %d event %d: All filter must match every event", trial, i)
			}
			for _, f := range []string{"Preemptions", "Locks", "Blocked", "Deadlock"} {
				if matchesSchedFilter(ev, f) && !matchesSchedFilter(ev, "All") {
					t.Fatalf("trial %d event %d: filter %q matched when All did not", trial, i, f)
				}
			}
			k := strings.ToLower(ev.Kind)
			if !lockKinds[k] && (strings.HasPrefix(ev.LockID, "WG") || strings.HasPrefix(ev.LockID, "O") || strings.HasPrefix(ev.LockID, "C")) {
				if matchesSchedFilter(ev, "Locks") {
					t.Fatalf("trial %d event %d: Locks filter must exclude non-lock kind %q with LockID %q", trial, i, ev.Kind, ev.LockID)
				}
			}
		}

		// Render headless ggui layout + paint on a sample of randomized traces with strict diagnostics.
		if trial < 12 {
			var m *model
			p := ggui.ProbeBuilder(func() ggui.Widget {
				m = newModel(doc)
				return ggui.Provide(ggui.ReducedMotionKey, true, theme.Provide(appTheme(m), buildView(m)))
			}, ggui.Sz(1240, 820))
			p.StrictDiagnostics(t)
			p.Frame()
			if p.Read(m.Tab) != 4 {
				p.Close()
				t.Fatalf("trial %d: expected Tab=4 (Concurrency), got %d", trial, p.Read(m.Tab))
			}
			p.Close()
		}
	}

	// Invariant 4: compareSpawnPath strict weak ordering (irreflexive, antisymmetric, transitive).
	samplePaths := []string{
		"", "0", "00", "01", "1", "2", "10",
		"0.0", "0.00", "0.01", "0.1", "0.2", "0.10", "0.11",
		"0.0.0", "0.0.1", "0.1.0", "0.10.0",
		"a", "0.a", "0.b", "1.a",
	}
	for _, a := range samplePaths {
		if c := compareSpawnPath(a, a); c != 0 {
			t.Fatalf("compareSpawnPath(%q, %q) = %d, want 0 (irreflexive)", a, a, c)
		}
		for _, b := range samplePaths {
			ab := compareSpawnPath(a, b)
			ba := compareSpawnPath(b, a)
			if ab != -ba {
				t.Fatalf("compareSpawnPath antisymmetry violated for (%q, %q): %d vs %d", a, b, ab, ba)
			}
			if a != b && ab == 0 {
				t.Fatalf("compareSpawnPath returned 0 for distinct paths (%q, %q)", a, b)
			}
			for _, c := range samplePaths {
				bc := compareSpawnPath(b, c)
				ac := compareSpawnPath(a, c)
				if ab < 0 && bc < 0 && !(ac < 0) {
					t.Fatalf("compareSpawnPath transitivity violated: %q < %q < %q but cmp(%q,%q)=%d", a, b, c, a, c, ac)
				}
			}
		}
	}
}
