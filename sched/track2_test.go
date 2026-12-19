package sched_test

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sched"
	"github.com/ironpark/homun/sim"
)

type parsedSchedTrace struct {
	SchemaVersion int      `json:"schema_version"`
	Kind          string   `json:"kind"`
	Title         string   `json:"title"`
	ReplayToken   string   `json:"replay_token"`
	Failure       string   `json:"failure"`
	Steps         int      `json:"steps"`
	Preemptions   int      `json:"preemptions"`
	Goroutines    int      `json:"goroutines"`
	Deadlock      bool     `json:"deadlock"`
	DeadlockCycle []string `json:"deadlock_cycle"`
	PCTDepth      int      `json:"pct_depth"`
	ChangeSteps   []int    `json:"change_steps"`
	Workers       []struct {
		Path      string `json:"path"`
		Priority  int    `json:"priority"`
		State     string `json:"state"`
		WaitingOn string `json:"waiting_on"`
		Location  string `json:"location"`
	} `json:"workers"`
	Events []struct {
		Step       int    `json:"step"`
		Worker     string `json:"worker"`
		PrevWorker string `json:"prev_worker"`
		Kind       string `json:"kind"`
		Preempted  bool   `json:"preempted"`
		LockID     string `json:"lock_id"`
		Location   string `json:"location"`
		Detail     string `json:"detail"`
	} `json:"events"`
	OmittedEvents     int `json:"omitted_events"`
	LockOrderWarnings []struct {
		LockA   string `json:"lock_a"`
		LockB   string `json:"lock_b"`
		Worker1 string `json:"worker_1"`
		Site1   string `json:"site_1"`
		Worker2 string `json:"worker_2"`
		Site2   string `json:"site_2"`
	} `json:"lock_order_warnings"`
}

func runExpectFailWithTrace(t *testing.T, prop func(t *homun.T), opts ...homun.Option) (report, token string, traceRaw []byte) {
	t.Helper()
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		if tok := os.Getenv("HOMUN_SCHED_REPLAY"); tok != "" {
			homun.Replay(t, tok, prop, homun.WithPropID(t.Name()))
			return "", "", nil
		}
		allOpts := append([]homun.Option{homun.WithPropID(t.Name()), homun.WithNoCache()}, opts...)
		homun.Check(t, prop, allOpts...)
		return "", "", nil
	}

	dir := t.TempDir()
	tracePath := filepath.Join(dir, "trace.json")
	cmd := exec.Command(os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HOMUN_") || strings.HasPrefix(kv, "CI=") {
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env,
		"HOMUN_SCHED_SUBPROC=1",
		"HOMUN_TRACE_JSON="+tracePath,
		"CI=true",
	)
	out, err := cmd.CombinedOutput()
	report = string(out)
	if err == nil {
		t.Fatalf("expected property to fail, but it passed:\n%s", report)
	}
	token = replayTokenRe.FindString(report)
	if token == "" {
		t.Fatalf("expected v1: replay token in failure report:\n%s", report)
	}
	raw, rerr := os.ReadFile(tracePath)
	if rerr != nil {
		t.Fatalf("expected trace file %s to be written: %v\nreport:\n%s", tracePath, rerr, report)
	}
	return report, token, raw
}

var rawPtrRe = regexp.MustCompile(`0x[0-9a-fA-F]{6,}`)

func TestTrack2TraceJSONFlatAndBundle(t *testing.T) {
	t.Run("flat_sched_deadlock", func(t *testing.T) {
		prop := func(ht *homun.T) {
			var muA, muB sched.Mutex
			sched.Run(ht, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
				var wg sched.WaitGroup
				wg.Go(func() {
					muA.Lock()
					defer muA.Unlock()
					muB.Lock()
					defer muB.Unlock()
				})
				wg.Go(func() {
					muB.Lock()
					defer muB.Unlock()
					muA.Lock()
					defer muA.Unlock()
				})
				wg.Wait()
			})
		}

		_, token, raw := runExpectFailWithTrace(t, prop, homun.WithSeed(7), homun.WithChecks(64))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		if rawPtrRe.Match(raw) {
			t.Fatalf("trace JSON must not leak raw pointer addresses:\n%s", string(raw))
		}
		var doc parsedSchedTrace
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal sched trace: %v\n%s", err, string(raw))
		}
		if doc.SchemaVersion != 1 || doc.Kind != "sched" {
			t.Fatalf("unexpected header: schema=%d kind=%q", doc.SchemaVersion, doc.Kind)
		}
		if doc.ReplayToken != token {
			t.Fatalf("replay_token = %q, want %q", doc.ReplayToken, token)
		}
		if doc.Title == "" || doc.Failure == "" {
			t.Fatalf("expected non-empty title and failure: title=%q failure=%q", doc.Title, doc.Failure)
		}
		if !doc.Deadlock {
			t.Fatalf("expected deadlock=true")
		}
		if wantCycle := []string{"0.0", "0.1", "0.0"}; !slices.Equal(doc.DeadlockCycle, wantCycle) {
			t.Fatalf("deadlock_cycle = %v, want %v", doc.DeadlockCycle, wantCycle)
		}
		if doc.PCTDepth != 2 {
			t.Fatalf("pct_depth = %d, want 2", doc.PCTDepth)
		}
		if len(doc.Workers) != 3 {
			t.Fatalf("expected 3 workers, got %+v", doc.Workers)
		}
		if doc.Workers[0].Path != "0" || doc.Workers[1].Path != "0.0" || doc.Workers[2].Path != "0.1" {
			t.Fatalf("workers not sorted by path: %+v", doc.Workers)
		}
		// Workers must be frozen BEFORE abortAndDrain (blocked, not exited!).
		if doc.Workers[0].State != "blocked_wg" || doc.Workers[0].WaitingOn != "WG1" {
			t.Fatalf("root worker expected blocked_wg on WG1, got %+v", doc.Workers[0])
		}
		for _, w := range doc.Workers[1:] {
			if w.State != "blocked_lock" {
				t.Fatalf("worker %s expected blocked_lock before abortAndDrain, got %+v", w.Path, w)
			}
			if w.WaitingOn != "M1" && w.WaitingOn != "M2" {
				t.Fatalf("worker %s expected deterministic lock ID M1/M2, got %q", w.Path, w.WaitingOn)
			}
			if !strings.Contains(w.Location, "track2_test.go:") {
				t.Fatalf("worker %s expected user location, got %q", w.Path, w.Location)
			}
		}
		// Must include initial switch event (prev_worker == "", preempted == false) and no abort-unwind exits.
		sawInitialSwitch := false
		sawLockID := false
		for _, ev := range doc.Events {
			if ev.Kind == "switch" && ev.PrevWorker == "" && !ev.Preempted {
				sawInitialSwitch = true
			}
			if ev.Kind == "lock_pre" && (ev.LockID == "M1" || ev.LockID == "M2") {
				sawLockID = true
			}
			if ev.Kind == "exit" {
				t.Fatalf("unexpected exit event in frozen deadlock trace (abortAndDrain leaked into trace): %+v", ev)
			}
		}
		if !sawInitialSwitch {
			t.Fatalf("expected initial switch event with empty prev_worker in events: %+v", doc.Events)
		}
		if !sawLockID {
			t.Fatalf("expected deterministic lock_id on lock_pre event: %+v", doc.Events)
		}
	})

	t.Run("bundle_with_sim_disk", func(t *testing.T) {
		prop := func(ht *homun.T) {
			d := sim.NewDisk(sim.DiskConfig{SectorSize: 16})
			_ = d.WriteFile("wal.log", []byte("hi"), 0o644)
			d.AttachTrace(ht, "node0")

			var muA, muB sched.Mutex
			sched.Run(ht, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
				var wg sched.WaitGroup
				wg.Go(func() {
					muA.Lock()
					defer muA.Unlock()
					muB.Lock()
					defer muB.Unlock()
				})
				wg.Go(func() {
					muB.Lock()
					defer muB.Unlock()
					muA.Lock()
					defer muA.Unlock()
				})
				wg.Wait()
			})
		}

		_, _, raw := runExpectFailWithTrace(t, prop, homun.WithSeed(7), homun.WithChecks(64))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		var bundle struct {
			SchemaVersion int               `json:"schema_version"`
			Kind          string            `json:"kind"`
			ReplayToken   string            `json:"replay_token"`
			Sched         json.RawMessage   `json:"sched"`
			Disks         []json.RawMessage `json:"disks"`
		}
		if err := json.Unmarshal(raw, &bundle); err != nil {
			t.Fatalf("unmarshal bundle: %v\n%s", err, string(raw))
		}
		if bundle.SchemaVersion != 1 || bundle.Kind != "bundle" {
			t.Fatalf("expected bundle v1, got %+v", bundle)
		}
		if len(bundle.Disks) != 1 || len(bundle.Sched) == 0 {
			t.Fatalf("expected 1 disk and sched section in bundle:\n%s", string(raw))
		}
		var schedSec parsedSchedTrace
		if err := json.Unmarshal(bundle.Sched, &schedSec); err != nil {
			t.Fatalf("unmarshal bundle.sched: %v", err)
		}
		if schedSec.Kind != "sched" || !schedSec.Deadlock || len(schedSec.DeadlockCycle) != 3 {
			t.Fatalf("unexpected bundle.sched section: %+v", schedSec)
		}
	})

	t.Run("channel_deadlock_empty_cycle", func(t *testing.T) {
		prop := func(ht *homun.T) {
			sched.Run(ht, sched.Config{PCTDepth: -1}, func(ctx context.Context) {
				ch := make(chan int)
				_ = sched.Recv(ch)
			})
		}
		_, _, raw := runExpectFailWithTrace(t, prop, homun.WithSeed(1), homun.WithChecks(2))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		var doc parsedSchedTrace
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !doc.Deadlock || len(doc.DeadlockCycle) != 0 {
			t.Fatalf("expected deadlock=true with empty deadlock_cycle, got deadlock=%v cycle=%v", doc.Deadlock, doc.DeadlockCycle)
		}
		if len(doc.Workers) != 1 || doc.Workers[0].State != "blocked_native" {
			t.Fatalf("expected root worker in blocked_native, got %+v", doc.Workers)
		}
	})

	t.Run("wg_deadlock_empty_cycle", func(t *testing.T) {
		prop := func(ht *homun.T) {
			sched.Run(ht, sched.Config{PCTDepth: -1}, func(ctx context.Context) {
				var wg sched.WaitGroup
				wg.Add(1)
				wg.Wait()
			})
		}
		_, _, raw := runExpectFailWithTrace(t, prop, homun.WithSeed(1), homun.WithChecks(2))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		var doc parsedSchedTrace
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !doc.Deadlock || len(doc.DeadlockCycle) != 0 {
			t.Fatalf("expected deadlock=true with empty deadlock_cycle for WG deadlock, got deadlock=%v cycle=%v", doc.Deadlock, doc.DeadlockCycle)
		}
		if len(doc.Workers) != 1 || doc.Workers[0].State != "blocked_wg" || doc.Workers[0].WaitingOn != "WG1" {
			t.Fatalf("expected root worker blocked_wg on WG1, got %+v", doc.Workers)
		}
	})
}

func TestTrack2TraceDeterministicIDsOmittedEventsAndCloneSafety(t *testing.T) {
	t.Run("deterministic_ids_small_ring_and_json_roundtrip", func(t *testing.T) {
		var sawPreemption bool
		var sawChangeSteps bool
		homun.Check(t, func(ht *homun.T) {
			rep := sched.Run(ht, sched.Config{PCTDepth: -1, MaxTraceEvents: 256}, func(ctx context.Context) {
				var mu sched.Mutex
				var rw sched.RWMutex
				var wg sched.WaitGroup
				var once sched.Once

				mu.Lock()
				mu.Unlock()
				if !rw.TryLock() {
					ht.Fatal("expected rw.TryLock to succeed")
				}
				rw.Unlock()
				if !rw.TryRLock() {
					ht.Fatal("expected rw.TryRLock to succeed")
				}
				rw.RUnlock()
				once.Do(func() {})
				wg.Add(1)
				sched.Go(func() {
					wg.Done()
				})
				wg.Wait()
			})

			seen := make(map[string]bool)
			sawRWTryLock, sawRTryLock := false, false
			for _, ev := range rep.Trace {
				if ev.LockID != "" {
					seen[ev.LockID] = true
				}
				if ev.Kind == "rwtrylock" && ev.LockID == "RW1" {
					sawRWTryLock = true
				}
				if ev.Kind == "rtrylock" && ev.LockID == "RW1" {
					sawRTryLock = true
				}
			}
			for _, want := range []string{"M1", "RW1", "WG1", "O1"} {
				if !seen[want] {
					ht.Fatalf("expected lock ID %q in trace, seen=%v", want, seen)
				}
			}
			if !sawRWTryLock || !sawRTryLock {
				ht.Fatalf("expected rwtrylock and rtrylock events with RW1: rwtrylock=%v rtrylock=%v", sawRWTryLock, sawRTryLock)
			}

			// AttachTrace(nil, ...) must be a safe no-op.
			rep.AttachTrace(nil, "ignored")

			// Verify smallRep (MaxTraceEvents: 4) retains the EXACT latest 4 events and exact
			// OmittedEvents compared to an unbounded run of the identical deterministic workload.
			workload := func(ctx context.Context) {
				var m sched.Mutex
				for range 10 {
					m.Lock()
					m.Unlock()
				}
			}
			fullRep := sched.Run(ht, sched.Config{PCTDepth: -1, MaxTraceEvents: 1000}, workload)
			smallRep := sched.Run(ht, sched.Config{PCTDepth: -1, MaxTraceEvents: 4}, workload)

			if len(smallRep.Trace) != 4 {
				ht.Fatalf("smallRep len(Trace) = %d, want 4", len(smallRep.Trace))
			}
			wantOmitted := len(fullRep.Trace) - 4
			if wantOmitted <= 0 || smallRep.OmittedEvents != wantOmitted {
				ht.Fatalf("smallRep OmittedEvents = %d, want %d (full=%d)", smallRep.OmittedEvents, wantOmitted, len(fullRep.Trace))
			}
			wantTail := fullRep.Trace[len(fullRep.Trace)-4:]
			if !slices.Equal(smallRep.Trace, wantTail) {
				ht.Fatalf("smallRep retained events mismatch:\ngot:  %+v\nwant: %+v", smallRep.Trace, wantTail)
			}

			// Verify JSON roundtrip of omitted_events, change_steps, preemptions > 0, preempted == true.
			pctRep := sched.Run(ht, sched.Config{PCTDepth: 2, MaxTraceEvents: 256}, func(ctx context.Context) {
				var wg sched.WaitGroup
				for range 2 {
					wg.Go(func() {
						for range 6 {
							sched.Point()
						}
					})
				}
				wg.Wait()
			})
			rawPCT, err := pctRep.MarshalTraceJSON("pct-roundtrip", "v1:pct", "")
			if err != nil {
				ht.Fatalf("MarshalTraceJSON(pctRep): %v", err)
			}
			if rawPtrRe.Match(rawPCT) {
				ht.Fatalf("unexpected raw pointer in trace JSON:\n%s", string(rawPCT))
			}
			var pctDoc parsedSchedTrace
			if err := json.Unmarshal(rawPCT, &pctDoc); err != nil {
				ht.Fatalf("unmarshal pctRep JSON: %v", err)
			}
			if len(pctDoc.ChangeSteps) != len(pctRep.Schedule.Changes) {
				ht.Fatalf("change_steps len=%d, want %d", len(pctDoc.ChangeSteps), len(pctRep.Schedule.Changes))
			}
			if len(pctDoc.ChangeSteps) > 0 {
				sawChangeSteps = true
			}
			if pctDoc.Preemptions > 0 {
				hasPreemptedEv := false
				for _, ev := range pctDoc.Events {
					if ev.Preempted {
						hasPreemptedEv = true
						break
					}
				}
				if !hasPreemptedEv {
					ht.Fatalf("preemptions=%d but no event had preempted==true", pctDoc.Preemptions)
				}
				sawPreemption = true
			}

			rawSmall, err := smallRep.MarshalTraceJSON("small-roundtrip", "v1:small", "")
			if err != nil {
				ht.Fatalf("MarshalTraceJSON(smallRep): %v", err)
			}
			var smallDoc parsedSchedTrace
			if err := json.Unmarshal(rawSmall, &smallDoc); err != nil {
				ht.Fatalf("unmarshal smallRep JSON: %v", err)
			}
			if smallDoc.OmittedEvents != wantOmitted || len(smallDoc.Events) != 4 {
				ht.Fatalf("smallDoc omitted_events=%d len(events)=%d, want %d and 4",
					smallDoc.OmittedEvents, len(smallDoc.Events), wantOmitted)
			}
		}, homun.WithChecks(16), homun.WithSeed(7), homun.WithNoCache())
		if !sawChangeSteps {
			t.Fatalf("expected at least one PCTDepth=2 run with non-empty change_steps in JSON")
		}
		if !sawPreemption {
			t.Fatalf("expected at least one PCTDepth=2 run with preemptions > 0 and preempted == true")
		}
	})

	t.Run("attach_trace_clone_safety_and_override", func(t *testing.T) {
		prop := func(ht *homun.T) {
			rep := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var muA, muB sched.Mutex
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					muA.Lock()
					muB.Lock()
					muB.Unlock()
					muA.Unlock()
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					muB.Lock()
					muA.Lock()
					muA.Unlock()
					muB.Unlock()
				})
				wg.Wait()
			})
			// Populate DeadlockCycle as well so all cloned slices are exercised.
			rep.DeadlockCycle = []string{"0.0", "0.1", "0.0"}

			// First AttachTrace, then a second AttachTrace that must override it.
			rep.AttachTrace(ht, "first-title")
			rep.AttachTrace(ht, "override-title")

			// Mutate every slice on rep AFTER AttachTrace; lazy HOMUN_TRACE_JSON render must
			// observe zero mutations!
			for i := range rep.Trace {
				rep.Trace[i].Kind = "MUTATED"
			}
			for i := range rep.Workers {
				rep.Workers[i].Path = "MUTATED"
			}
			for i := range rep.DeadlockCycle {
				rep.DeadlockCycle[i] = "MUTATED"
			}
			for i := range rep.LockOrderWarnings {
				rep.LockOrderWarnings[i].LockA = "MUTATED"
			}
			ht.Fatalf("force trace flush")
		}

		_, _, raw := runExpectFailWithTrace(t, prop, homun.WithSeed(1), homun.WithChecks(2))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		if strings.Contains(string(raw), "MUTATED") {
			t.Fatalf("post-AttachTrace mutation leaked into HOMUN_TRACE_JSON:\n%s", string(raw))
		}
		var doc parsedSchedTrace
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal attached trace: %v\n%s", err, string(raw))
		}
		if doc.Title != "override-title" {
			t.Fatalf("expected second AttachTrace to override title, got %q", doc.Title)
		}
		if !slices.Equal(doc.DeadlockCycle, []string{"0.0", "0.1", "0.0"}) {
			t.Fatalf("DeadlockCycle was corrupted: %v", doc.DeadlockCycle)
		}
		if len(doc.LockOrderWarnings) != 1 || doc.LockOrderWarnings[0].LockA != "M1" {
			t.Fatalf("LockOrderWarnings corrupted: %+v", doc.LockOrderWarnings)
		}
	})
}

func TestTrack2MultiRunPreservesFirstFailingSchedSection(t *testing.T) {
	prop := func(ht *homun.T) {
		// First sched.Run has 3 workers and records a non-fatal assertion error.
		sched.Run(ht, sched.Config{PCTDepth: -1}, func(ctx context.Context) {
			var wg sched.WaitGroup
			wg.Go(func() { sched.Point() })
			wg.Go(func() { sched.Point() })
			wg.Wait()
			ht.Error("first-sched-run-failed")
		})
		// Second sched.Run has only 1 worker and passes cleanly; it must NOT overwrite
		// the first failing sched section on ht!
		sched.Run(ht, sched.Config{PCTDepth: -1}, func(ctx context.Context) {
			sched.Point()
		})
	}

	_, _, raw := runExpectFailWithTrace(t, prop, homun.WithSeed(1), homun.WithChecks(2))
	if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
		return
	}
	var doc parsedSchedTrace
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if doc.Goroutines != 3 {
		t.Fatalf("expected first failing sched.Run trace (goroutines=3) to be preserved, got goroutines=%d", doc.Goroutines)
	}
}

func TestTrack2GoodlockLockOrderDetector(t *testing.T) {
	t.Run("abba_detected_without_deadlock", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			var muA, muB sched.Mutex
			// Default DetectLockOrder=false produces zero warnings.
			repOff := sched.Run(ht, sched.Config{PCTDepth: -1}, func(ctx context.Context) {
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					muA.Lock()
					muB.Lock()
					muB.Unlock()
					muA.Unlock()
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					muB.Lock()
					muA.Lock()
					muA.Unlock()
					muB.Unlock()
				})
				wg.Wait()
			})
			if len(repOff.LockOrderWarnings) != 0 {
				ht.Fatalf("expected 0 warnings when DetectLockOrder=false, got %+v", repOff.LockOrderWarnings)
			}

			// Opt-in DetectLockOrder=true detects AB-BA even though workers never overlap!
			repOn := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					muA.Lock()
					muB.Lock()
					muB.Unlock()
					muA.Unlock()
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					muB.Lock()
					muA.Lock()
					muA.Unlock()
					muB.Unlock()
				})
				wg.Wait()
			})
			if len(repOn.LockOrderWarnings) != 1 {
				ht.Fatalf("expected 1 lock-order warning, got %+v", repOn.LockOrderWarnings)
			}
			w := repOn.LockOrderWarnings[0]
			if w.LockA != "M1" || w.LockB != "M2" {
				ht.Fatalf("unexpected lock pair: %+v", w)
			}
			if w.Worker1 == w.Worker2 || !strings.Contains(w.Site1, "track2_test.go:") || !strings.Contains(w.Site2, "track2_test.go:") {
				ht.Fatalf("unexpected warning details: %+v", w)
			}
		}, homun.WithChecks(2), homun.WithSeed(1), homun.WithNoCache())
	})

	t.Run("rwmutex_rlock_inversion_and_read_read_suppression", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			// RLock(A) -> Lock(B) vs Lock(B) -> Lock(A) MUST be detected!
			repRW := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var rwA, rwB sched.RWMutex
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					rwA.RLock()
					rwB.Lock()
					rwB.Unlock()
					rwA.RUnlock()
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					rwB.Lock()
					rwA.Lock()
					rwA.Unlock()
					rwB.Unlock()
				})
				wg.Wait()
			})
			if len(repRW.LockOrderWarnings) != 1 {
				ht.Fatalf("expected 1 warning for RLock(A)->Lock(B) vs Lock(B)->Lock(A), got %+v", repRW.LockOrderWarnings)
			}

			// Pure read-read on both sides: RLock(A)->RLock(B) vs RLock(B)->RLock(A) MUST be suppressed!
			repRR := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var rwA, rwB sched.RWMutex
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					rwA.RLock()
					rwB.RLock()
					rwB.RUnlock()
					rwA.RUnlock()
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					rwB.RLock()
					rwA.RLock()
					rwA.RUnlock()
					rwB.RUnlock()
				})
				wg.Wait()
			})
			if len(repRR.LockOrderWarnings) != 0 {
				ht.Fatalf("expected 0 warnings for pure read-read inversion, got %+v", repRR.LockOrderWarnings)
			}
		}, homun.WithChecks(2), homun.WithSeed(1), homun.WithNoCache())
	})

	t.Run("single_goroutine_no_warning", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			rep := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var muA, muB sched.Mutex
				muA.Lock()
				muB.Lock()
				muB.Unlock()
				muA.Unlock()

				muB.Lock()
				muA.Lock()
				muA.Unlock()
				muB.Unlock()
			})
			if len(rep.LockOrderWarnings) != 0 {
				ht.Fatalf("expected 0 warnings for single-goroutine reversal, got %+v", rep.LockOrderWarnings)
			}
		}, homun.WithChecks(2), homun.WithSeed(1), homun.WithNoCache())
	})

	t.Run("shared_gate_lock_and_multiple_witnesses", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			// Shared outer gate G suppresses AB-BA warning.
			repGated := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var gate, muA, muB sched.Mutex
				var wg sched.WaitGroup
				wg.Go(func() {
					gate.Lock()
					muA.Lock()
					muB.Lock()
					muB.Unlock()
					muA.Unlock()
					gate.Unlock()
				})
				wg.Go(func() {
					gate.Lock()
					muB.Lock()
					muA.Lock()
					muA.Unlock()
					muB.Unlock()
					gate.Unlock()
				})
				wg.Wait()
			})
			if len(repGated.LockOrderWarnings) != 0 {
				ht.Fatalf("expected shared outer gate lock to suppress warning, got %+v", repGated.LockOrderWarnings)
			}

			// If worker 1 ALSO acquires A->B without gate, multiple witnesses retain both and warn!
			repMixed := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var gate, muA, muB sched.Mutex
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					gate.Lock()
					muA.Lock()
					muB.Lock()
					muB.Unlock()
					muA.Unlock()
					gate.Unlock()

					// Ungated acquisition!
					muA.Lock()
					muB.Lock()
					muB.Unlock()
					muA.Unlock()
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					gate.Lock()
					muB.Lock()
					muA.Lock()
					muA.Unlock()
					muB.Unlock()
					gate.Unlock()
				})
				wg.Wait()
			})
			if len(repMixed.LockOrderWarnings) != 1 {
				ht.Fatalf("expected ungated witness to trigger warning, got %+v", repMixed.LockOrderWarnings)
			}
		}, homun.WithChecks(2), homun.WithSeed(1), homun.WithNoCache())
	})

	t.Run("trylock_outer_and_target_semantics", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			// TryLock(A) as outer lock followed by blocking Lock(B) vs Lock(B)->Lock(A) IS detected.
			repOuter := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var muA, muB sched.Mutex
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					if muA.TryLock() {
						muB.Lock()
						muB.Unlock()
						muA.Unlock()
					}
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					muB.Lock()
					muA.Lock()
					muA.Unlock()
					muB.Unlock()
				})
				wg.Wait()
			})
			if len(repOuter.LockOrderWarnings) != 1 {
				ht.Fatalf("expected TryLock outer lock to produce warning, got %+v", repOuter.LockOrderWarnings)
			}

			// Lock(A) -> TryLock(B) (non-blocking target!) vs Lock(B) -> Lock(A) MUST NOT warn.
			repTarget := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var muA, muB sched.Mutex
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					muA.Lock()
					if muB.TryLock() {
						muB.Unlock()
					}
					muA.Unlock()
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					muB.Lock()
					muA.Lock()
					muA.Unlock()
					muB.Unlock()
				})
				wg.Wait()
			})
			if len(repTarget.LockOrderWarnings) != 0 {
				ht.Fatalf("expected TryLock target NOT to record blocking edge, got %+v", repTarget.LockOrderWarnings)
			}
		}, homun.WithChecks(2), homun.WithSeed(1), homun.WithNoCache())
	})

	t.Run("cross_goroutine_unlock_no_stale_held_lock", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			rep := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var muA, muB sched.Mutex
				handedOff := make(chan struct{})
				unlocked := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					muA.Lock()
					close(handedOff)
					sched.Recv(unlocked)
					// muA was unlocked by worker 2, so locking muB must NOT record muA->muB!
					muB.Lock()
					muB.Unlock()
				})
				wg.Go(func() {
					sched.Recv(handedOff)
					muA.Unlock() // Cross-goroutine unlock of worker 1's lock!
					close(unlocked)
					muB.Lock()
					muA.Lock()
					muA.Unlock()
					muB.Unlock()
				})
				wg.Wait()
			})
			if len(rep.LockOrderWarnings) != 0 {
				ht.Fatalf("cross-goroutine Unlock left stale held lock: %+v", rep.LockOrderWarnings)
			}
		}, homun.WithChecks(2), homun.WithSeed(1), homun.WithNoCache())
	})

	t.Run("fail_on_lock_order_clean_run_and_replay", func(t *testing.T) {
		prop := func(ht *homun.T) {
			var muA, muB sched.Mutex
			sched.Run(ht, sched.Config{PCTDepth: -1, FailOnLockOrder: true}, func(ctx context.Context) {
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					muA.Lock()
					muB.Lock()
					muB.Unlock()
					muA.Unlock()
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					muB.Lock()
					muA.Lock()
					muA.Unlock()
					muB.Unlock()
				})
				wg.Wait()
			})
		}

		report, token, raw := runExpectFailWithTrace(t, prop, homun.WithSeed(1), homun.WithChecks(4))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		if !strings.Contains(report, "potential lock-order inversion detected") {
			t.Fatalf("expected lock-order failure diagnostic:\n%s", report)
		}
		if !strings.Contains(report, sched.FailureLockOrder+":") {
			t.Fatalf("expected stable FailureID %q in report:\n%s", sched.FailureLockOrder+":", report)
		}
		var doc parsedSchedTrace
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if doc.Deadlock || len(doc.LockOrderWarnings) != 1 {
			t.Fatalf("expected deadlock=false and 1 warning in trace, got deadlock=%v warnings=%+v", doc.Deadlock, doc.LockOrderWarnings)
		}
		assertReplayFailsWith(t, token, "potential lock-order inversion detected", 2)
	})

	t.Run("fail_on_lock_order_yields_behind_deadlock", func(t *testing.T) {
		prop := func(ht *homun.T) {
			var muA, muB sched.Mutex
			sched.Run(ht, sched.Config{PCTDepth: -1, FailOnLockOrder: true}, func(ctx context.Context) {
				// Synchronize so both workers hold their first lock before requesting the second,
				// guaranteeing a real AB-BA deadlock while FailOnLockOrder is enabled.
				gotA := make(chan struct{})
				gotB := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					muA.Lock()
					defer muA.Unlock()
					close(gotA)
					sched.Recv(gotB)
					muB.Lock()
					defer muB.Unlock()
				})
				wg.Go(func() {
					muB.Lock()
					defer muB.Unlock()
					close(gotB)
					sched.Recv(gotA)
					muA.Lock()
					defer muA.Unlock()
				})
				wg.Wait()
			})
		}

		report, _, raw := runExpectFailWithTrace(t, prop, homun.WithSeed(7), homun.WithChecks(4))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		if !strings.Contains(report, "sched: deadlock detected") {
			t.Fatalf("expected FailOnLockOrder to yield behind sched:deadlock, got:\n%s", report)
		}
		if strings.Contains(report, "potential lock-order inversion detected") {
			t.Fatalf("FailOnLockOrder should not override deadlock failure:\n%s", report)
		}
		// Trace should still capture the lock-order warning alongside the deadlock!
		var doc parsedSchedTrace
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if !doc.Deadlock || len(doc.LockOrderWarnings) != 1 {
			t.Fatalf("expected deadlock=true and 1 lock-order warning in trace, got deadlock=%v warnings=%+v", doc.Deadlock, doc.LockOrderWarnings)
		}
	})

	t.Run("shrinking_stability_preserves_failure_lock_order", func(t *testing.T) {
		prop := func(ht *homun.T) {
			// Extra draws before sched.Run to ensure shrinking actually shrinks Choice-Tape
			// while preserving the exact FailureLockOrder bug class.
			pad := ht.Draw("pad", gen.IntRange(0, 100))
			flag := ht.Draw("flag", gen.Bool())
			_ = pad
			_ = flag

			var muA, muB sched.Mutex
			sched.Run(ht, sched.Config{PCTDepth: 2, FailOnLockOrder: true}, func(ctx context.Context) {
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					muA.Lock()
					muB.Lock()
					muB.Unlock()
					muA.Unlock()
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					muB.Lock()
					muA.Lock()
					muA.Unlock()
					muB.Unlock()
				})
				wg.Wait()
			})
		}

		report, token, raw := runExpectFailWithTrace(t, prop, homun.WithSeed(19), homun.WithChecks(16))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		if !strings.Contains(report, sched.FailureLockOrder+":") {
			t.Fatalf("expected FailureLockOrder in shrunken report:\n%s", report)
		}
		var doc parsedSchedTrace
		if err := json.Unmarshal(raw, &doc); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		if doc.Deadlock || len(doc.LockOrderWarnings) != 1 {
			t.Fatalf("expected deadlock=false and 1 warning after shrink, got deadlock=%v warnings=%+v", doc.Deadlock, doc.LockOrderWarnings)
		}
		assertReplayFailsWith(t, token, sched.FailureLockOrder+":", 3)
	})

	t.Run("rlock_lock_asymmetric_matrix_and_rw_gate", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			// 1. RLock(A)->RLock(B) vs Lock(B)->Lock(A) MUST warn (asymmetric write on other side).
			repRRvsWW := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var rwA, rwB sched.RWMutex
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					rwA.RLock()
					rwB.RLock()
					rwB.RUnlock()
					rwA.RUnlock()
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					rwB.Lock()
					rwA.Lock()
					rwA.Unlock()
					rwB.Unlock()
				})
				wg.Wait()
			})
			if len(repRRvsWW.LockOrderWarnings) != 1 {
				ht.Fatalf("RLock->RLock vs Lock->Lock: got %+v, want 1 warning", repRRvsWW.LockOrderWarnings)
			}

			// 2. Lock(A)->RLock(B) vs Lock(B)->Lock(A) MUST warn.
			repWRvsWW := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var rwA, rwB sched.RWMutex
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					rwA.Lock()
					rwB.RLock()
					rwB.RUnlock()
					rwA.Unlock()
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					rwB.Lock()
					rwA.Lock()
					rwA.Unlock()
					rwB.Unlock()
				})
				wg.Wait()
			})
			if len(repWRvsWW.LockOrderWarnings) != 1 {
				ht.Fatalf("Lock->RLock vs Lock->Lock: got %+v, want 1 warning", repWRvsWW.LockOrderWarnings)
			}

			// 3. TryRLock(A) outer + Lock(B) vs Lock(B)->Lock(A) MUST warn.
			repTryROuter := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var rwA, rwB sched.RWMutex
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					if rwA.TryRLock() {
						rwB.Lock()
						rwB.Unlock()
						rwA.RUnlock()
					}
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					rwB.Lock()
					rwA.Lock()
					rwA.Unlock()
					rwB.Unlock()
				})
				wg.Wait()
			})
			if len(repTryROuter.LockOrderWarnings) != 1 {
				ht.Fatalf("TryRLock outer -> Lock vs Lock->Lock: got %+v, want 1 warning", repTryROuter.LockOrderWarnings)
			}

			// 4. Lock(A) -> TryRLock(B) target vs Lock(B)->Lock(A) MUST NOT warn.
			repTryRTarget := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var rwA, rwB sched.RWMutex
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					rwA.Lock()
					if rwB.TryRLock() {
						rwB.RUnlock()
					}
					rwA.Unlock()
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					rwB.Lock()
					rwA.Lock()
					rwA.Unlock()
					rwB.Unlock()
				})
				wg.Wait()
			})
			if len(repTryRTarget.LockOrderWarnings) != 0 {
				ht.Fatalf("Lock -> TryRLock target: got %+v, want 0 warnings", repTryRTarget.LockOrderWarnings)
			}

			// 5. Shared RWMutex.Lock() outer gate suppresses warning; RWMutex.RLock() does NOT!
			repWriteGate := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var gate sched.RWMutex
				var muA, muB sched.Mutex
				var wg sched.WaitGroup
				wg.Go(func() {
					gate.Lock()
					muA.Lock()
					muB.Lock()
					muB.Unlock()
					muA.Unlock()
					gate.Unlock()
				})
				wg.Go(func() {
					gate.Lock()
					muB.Lock()
					muA.Lock()
					muA.Unlock()
					muB.Unlock()
					gate.Unlock()
				})
				wg.Wait()
			})
			if len(repWriteGate.LockOrderWarnings) != 0 {
				ht.Fatalf("RWMutex.Lock() shared gate should suppress warning, got %+v", repWriteGate.LockOrderWarnings)
			}

			repReadGate := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var gate sched.RWMutex
				var muA, muB sched.Mutex
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					gate.RLock()
					muA.Lock()
					muB.Lock()
					muB.Unlock()
					muA.Unlock()
					gate.RUnlock()
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					gate.RLock()
					muB.Lock()
					muA.Lock()
					muA.Unlock()
					muB.Unlock()
					gate.RUnlock()
				})
				wg.Wait()
			})
			if len(repReadGate.LockOrderWarnings) != 1 {
				ht.Fatalf("RWMutex.RLock() shared gate must NOT suppress warning, got %+v", repReadGate.LockOrderWarnings)
			}
		}, homun.WithChecks(2), homun.WithSeed(1), homun.WithNoCache())
	})

	t.Run("compare_lock_id_numeric_sorting_10_plus_locks", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			rep := sched.Run(ht, sched.Config{PCTDepth: -1, DetectLockOrder: true}, func(ctx context.Context) {
				var mus [11]sched.Mutex
				// Touch M1..M10 in order so mus[1] is M2 and mus[9] is M10.
				for i := range 10 {
					mus[i].Lock()
					mus[i].Unlock()
				}
				turn := make(chan struct{})
				var wg sched.WaitGroup
				wg.Go(func() {
					mus[1].Lock() // M2
					mus[9].Lock() // M10
					mus[9].Unlock()
					mus[1].Unlock()
					close(turn)
				})
				wg.Go(func() {
					sched.Recv(turn)
					mus[9].Lock() // M10
					mus[1].Lock() // M2
					mus[1].Unlock()
					mus[9].Unlock()
				})
				wg.Wait()
			})
			if len(rep.LockOrderWarnings) != 1 {
				ht.Fatalf("expected 1 warning for M2 vs M10, got %+v", rep.LockOrderWarnings)
			}
			w := rep.LockOrderWarnings[0]
			if w.LockA != "M2" || w.LockB != "M10" {
				ht.Fatalf("expected numeric sort M2 < M10, got LockA=%q LockB=%q", w.LockA, w.LockB)
			}
		}, homun.WithChecks(2), homun.WithSeed(1), homun.WithNoCache())
	})
}

func TestTrack2SelectStartZeroAndValFor(t *testing.T) {
	// Outside sched.Run: n<=1 -> 0; n>1 -> fair random in [0, n).
	if got := sched.SelectStart(0); got != 0 {
		t.Fatalf("SelectStart(0) = %d, want 0", got)
	}
	if got := sched.SelectStart(1); got != 0 {
		t.Fatalf("SelectStart(1) = %d, want 0", got)
	}
	seenOutside := make(map[int]bool)
	for range 64 {
		idx := sched.SelectStart(4)
		if idx < 0 || idx >= 4 {
			t.Fatalf("SelectStart(4) out of range: %d", idx)
		}
		seenOutside[idx] = true
	}
	if len(seenOutside) < 2 {
		t.Fatalf("expected fair random distribution outside sched.Run, got %v", seenOutside)
	}

	// Zero & ValFor type-checking helpers.
	anonCh := make(chan struct{ k int })
	z := sched.Zero(anonCh)
	if z.k != 0 {
		t.Fatalf("Zero(anonCh) = %+v, want zero", z)
	}
	intCh := make(chan int64)
	if v := sched.ValFor(intCh)(1 << 4); v != 16 {
		t.Fatalf("ValFor(intCh)(1<<4) = %d, want 16", v)
	}
	errCh := make(chan error)
	if v := sched.ValFor(errCh)(nil); v != nil {
		t.Fatalf("ValFor(errCh)(nil) = %v, want nil", v)
	}
	if v := sched.ValFor(errCh)(os.ErrNotExist); v != os.ErrNotExist {
		t.Fatalf("ValFor(errCh)(os.ErrNotExist) = %v", v)
	}

	// Inside sched.Run: round-robin fairness on repeated calls + exploration of all cases across 64 seeds.
	firstStarts := make(map[int]bool)
	homun.Check(t, func(ht *homun.T) {
		sched.Run(ht, sched.Config{PCTDepth: -1}, func(ctx context.Context) {
			s0 := sched.SelectStart(4)
			firstStarts[s0] = true
			for k := 1; k < 8; k++ {
				got := sched.SelectStart(4)
				want := (s0 + k) % 4
				if got != want {
					ht.Fatalf("SelectStart round-robin mismatch at k=%d: got %d, want %d", k, got, want)
				}
			}
		})
	}, homun.WithChecks(64), homun.WithSeed(42), homun.WithNoCache())

	if len(firstStarts) != 4 {
		t.Fatalf("expected SelectStart(4) to explore all 4 starting cases across 64 seeds, got %v", firstStarts)
	}
}

func TestTrack2AtomicPointAndWrappers(t *testing.T) {
	// Outside sched.Run: all 6 wrappers execute transparently.
	t.Run("outside_sched_run", func(t *testing.T) {
		var n atomic.Int64
		sched.Wrap1V(n.Store)(10)
		if got := sched.Wrap0R(n.Load)(); got != 10 {
			t.Fatalf("Wrap0R = %d, want 10", got)
		}
		if got := sched.Wrap1R(n.Add)(5); got != 15 {
			t.Fatalf("Wrap1R = %d, want 15", got)
		}
		if ok := sched.Wrap2R(n.CompareAndSwap)(15, 20); !ok || n.Load() != 20 {
			t.Fatalf("Wrap2R failed: ok=%v n=%d", ok, n.Load())
		}
		var raw int64
		sched.Wrap2V(atomic.StoreInt64)(&raw, 7)
		if !sched.Wrap3R(atomic.CompareAndSwapInt64)(&raw, 7, 9) || raw != 9 {
			t.Fatalf("Wrap2V/Wrap3R failed: raw=%d", raw)
		}
	})

	// Spin-wait demotion: high-priority spinner must demote after 16 consecutive AtomicPoints
	// so lower-priority writer can make progress without hitting MaxSteps!
	t.Run("spin_wait_demotion_prevents_livelock", func(t *testing.T) {
		homun.Check(t, func(ht *homun.T) {
			var flag atomic.Bool
			var spins int
			rep := sched.Run(ht, sched.Config{PCTDepth: -1, MaxSteps: 200}, func(ctx context.Context) {
				var wg sched.WaitGroup
				wg.Go(func() {
					for !sched.Wrap0R(flag.Load)() {
						spins++
					}
				})
				wg.Go(func() {
					sched.Wrap1V(flag.Store)(true)
				})
				wg.Wait()
			})
			if !flag.Load() {
				ht.Fatalf("expected flag to be true")
			}
			if rep.Steps >= 200 {
				ht.Fatalf("unexpected step count: %d", rep.Steps)
			}
		}, homun.WithChecks(16), homun.WithSeed(9), homun.WithNoCache())
	})

	// Concurrency race detection using Wrap0R / Wrap1V catches non-atomic counter lost update.
	t.Run("wrappers_expose_atomic_lost_update_race", func(t *testing.T) {
		prop := func(ht *homun.T) {
			var cnt atomic.Int64
			sched.Run(ht, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
				var wg sched.WaitGroup
				for range 2 {
					wg.Go(func() {
						v := sched.Wrap0R(cnt.Load)()
						sched.Wrap1V(cnt.Store)(v + 1)
					})
				}
				wg.Wait()
			})
			if got := cnt.Load(); got != 2 {
				ht.FailureID("app:atomic_lost_update")
				ht.Fatalf("lost update: cnt=%d, want 2", got)
			}
		}

		report, token := runExpectFail(t, prop, homun.WithSeed(42), homun.WithChecks(256))
		if os.Getenv("HOMUN_SCHED_SUBPROC") == "1" {
			return
		}
		if !strings.Contains(report, "lost update: cnt=1") {
			t.Fatalf("expected lost update diagnostic:\n%s", report)
		}
		assertReplayFailsWith(t, token, "lost update: cnt=1", 2)
	})
}
