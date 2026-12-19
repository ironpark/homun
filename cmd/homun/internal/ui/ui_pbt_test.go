package ui

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/ironpark/ggui"
	"github.com/ironpark/ggui/ui/theme"
)

func TestUI_PBT_LoadBytesSchedAndBundleResilience(t *testing.T) {
	rng := rand.New(rand.NewPCG(0xabcdef01, 0x23456789))
	kinds := []string{"spawn", "switch", "lock_pre", "lock_post", "rlock_pre", "rlock_post", "unlock_post", "runlock_post", "block_lock", "block_rwlock", "block_wg", "block_once", "exit"}

	for trial := range 60 {
		nWorkers := 1 + rng.IntN(14)
		nEvents := rng.IntN(260)

		workers := make([]map[string]any, nWorkers)
		paths := make([]string, nWorkers)
		for i := range nWorkers {
			if i == 0 {
				paths[i] = "0"
			} else {
				paths[i] = fmt.Sprintf("0.%d", i-1)
			}
			workers[i] = map[string]any{
				"path":     paths[i],
				"priority": rng.IntN(64),
				"state":    "done",
			}
		}

		events := make([]map[string]any, nEvents)
		step := 0
		for i := range nEvents {
			step += rng.IntN(2)
			w := paths[rng.IntN(nWorkers)]
			prev := paths[rng.IntN(nWorkers)]
			events[i] = map[string]any{
				"step":        step,
				"worker":      w,
				"prev_worker": prev,
				"kind":        kinds[rng.IntN(len(kinds))],
				"preempted":   rng.IntN(5) == 0,
				"lock_id":     fmt.Sprintf("M%d", 1+rng.IntN(4)),
				"location":    fmt.Sprintf("pkg_test.go:%d", 10+rng.IntN(200)),
			}
		}

		schedPayload := map[string]any{
			"schema_version": 1,
			"kind":           "sched",
			"title":          fmt.Sprintf("pbt_%d", trial),
			"steps":          step,
			"preemptions":    rng.IntN(10),
			"goroutines":     nWorkers,
			"deadlock":       rng.IntN(4) == 0,
			"pct_depth":      rng.IntN(4),
			"workers":        workers,
			"events":         events,
			"omitted_events": rng.IntN(50),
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
		if len(doc.Sched.Events) != nEvents || len(doc.Sched.Workers) != nWorkers {
			t.Fatalf("trial %d: count mismatch events=%d/%d workers=%d/%d",
				trial, len(doc.Sched.Events), nEvents, len(doc.Sched.Workers), nWorkers)
		}
		lanes, idxMap := deriveSchedLanes(doc.Sched)
		if len(lanes) != nWorkers || len(idxMap) != nWorkers {
			t.Fatalf("trial %d: expected %d lanes, got %d", trial, nWorkers, len(lanes))
		}

		// Render headless ggui layout + paint on a sample of randomized traces with strict diagnostics.
		if trial < 10 {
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
	if c1, c2 := compareSpawnPath("01", "1"), compareSpawnPath("1", "01"); c1 == 0 || c1 != -c2 {
		t.Fatalf("compareSpawnPath must be strictly antisymmetric for numeric-equal non-canonical paths: (%d, %d)", c1, c2)
	}
}
