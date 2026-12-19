package stateful_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

type regModel struct {
	val int
}

func newRegHistory(now func() time.Duration, maxNodes int) *stateful.History[regModel] {
	return stateful.NewHistory(stateful.HistoryConfig[regModel]{
		InitModel:  regModel{val: 0},
		CloneModel: func(m regModel) regModel { return m },
		EqualModel: func(a, b regModel) bool { return a == b },
		HashModel:  func(m regModel) uint64 { return uint64(m.val) },
		MaxNodes:   maxNodes,
		Now:        now,
	})
}

func TestHistoryAsyncOverlapIndeterminateAndReadOnlyFilter(t *testing.T) {
	vt := time.Duration(0)
	h := newRegHistory(func() time.Duration { return vt }, 0)

	// Client 0 starts async Write(1); before it returns, Client 1 reads 1 (legal overlap!).
	vt = 10 * time.Millisecond
	w1 := h.Call(0, "Write(1)", func(m *regModel) error { m.val = 1; return nil })
	// Client 2 starts a read whose reply is lost (nil ifLost): must NOT poison check with Unknown!
	_ = h.Call(2, "Read()->lost", nil)
	vt = 20 * time.Millisecond
	h.Record(1, stateful.Observe("Read()->1", func(m *regModel) error {
		if m.val != 1 {
			return fmt.Errorf("got 1, want %d", m.val)
		}
		return nil
	}))
	vt = 30 * time.Millisecond
	h.Return(w1, stateful.Observe("ok", func(m *regModel) error { m.val = 1; return nil }))

	res := h.Verify(func(m regModel) error {
		if m.val != 1 {
			return fmt.Errorf("final val %d != 1", m.val)
		}
		return nil
	})
	if res.Verdict != stateful.VerdictLinearizable {
		t.Fatalf("expected Linearizable, got %s (%s)\n%s", res.Verdict, res.Reason, res.Timeline)
	}

	// Now add a stale read returning 0 strictly AFTER Write(1) returned -> NonLinearizable!
	vt = 40 * time.Millisecond
	h.Record(1, stateful.Observe("Read()->0", func(m *regModel) error {
		if m.val != 0 {
			return fmt.Errorf("stale read: got 0, want %d", m.val)
		}
		return nil
	}))

	// Verify cached verdict was invalidated before Verify runs again.
	rawUnchecked, err := h.MarshalTraceJSON("stale", "v1:tok", "")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawUnchecked), `"verdict": "not-checked"`) {
		t.Fatalf("expected cache invalidation to emit not-checked, got:\n%s", string(rawUnchecked))
	}

	res2 := h.Verify(nil)
	if res2.Verdict != stateful.VerdictNonLinearizable {
		t.Fatalf("expected NonLinearizable, got %s\n%s", res2.Verdict, res2.Timeline)
	}
	if !strings.Contains(res2.Timeline, "BLOCKED") {
		t.Fatalf("expected BLOCKED marker in timeline:\n%s", res2.Timeline)
	}

	// Verify virtual-time JSON metadata & remapped Blocked index (Op #3 in fullOps, since #1 was lost read).
	rawChecked, err := h.MarshalTraceJSON("stale", "v1:tok", "stale read")
	if err != nil {
		t.Fatal(err)
	}
	var parsed struct {
		Clock      string `json:"clock"`
		Verdict    string `json:"verdict"`
		Operations []struct {
			Idx        int            `json:"idx"`
			Call       time.Duration  `json:"call"`
			Return     time.Duration  `json:"return"`
			CallAt     *time.Duration `json:"call_at"`
			ReturnAt   *time.Duration `json:"return_at"`
			Incomplete bool           `json:"incomplete"`
		} `json:"operations"`
		Blocked []struct {
			OpIdx int    `json:"op_idx"`
			Err   string `json:"err"`
		} `json:"blocked"`
	}
	if err := json.Unmarshal(rawChecked, &parsed); err != nil {
		t.Fatalf("unmarshal checked trace: %v", err)
	}
	if parsed.Clock != "virtual" || parsed.Verdict != "non-linearizable" {
		t.Fatalf("unexpected header: clock=%q verdict=%q", parsed.Clock, parsed.Verdict)
	}
	if len(parsed.Operations) != 4 {
		t.Fatalf("expected 4 ops (including lost read), got %d", len(parsed.Operations))
	}
	if !parsed.Operations[1].Incomplete || parsed.Operations[1].CallAt == nil || *parsed.Operations[1].CallAt != 10*time.Millisecond || *parsed.Operations[1].ReturnAt != 40*time.Millisecond {
		t.Fatalf("unexpected lost-read op metadata: %+v", parsed.Operations[1])
	}
	if len(parsed.Blocked) != 1 || parsed.Blocked[0].OpIdx != 3 {
		t.Fatalf("expected remapped Blocked op_idx=3 (fullOps index), got %+v", parsed.Blocked)
	}
}

func TestHistoryObserveIndeterminateAndNoOp(t *testing.T) {
	// Indeterminate write (either took effect or didn't) followed by Read(1) -> Linearizable (applied branch).
	h1 := newRegHistory(nil, 0)
	h1.Record(0, stateful.ObserveIndeterminate("Put(1)->timeout", func(m *regModel) error { m.val = 1; return nil }))
	h1.Record(1, stateful.Observe("Read()->1", func(m *regModel) error {
		if m.val != 1 {
			return errors.New("mismatch")
		}
		return nil
	}))
	if res := h1.Verify(nil); res.Verdict != stateful.VerdictLinearizable {
		t.Fatalf("indeterminate applied branch failed: %s\n%s", res.Verdict, res.Timeline)
	}

	// Same indeterminate write followed by Read(0) -> ALSO Linearizable (not-applied branch).
	h2 := newRegHistory(nil, 0)
	id := h2.Call(0, "Put(1)", func(m *regModel) error { m.val = 1; return nil })
	h2.Return(id, stateful.ObserveIndeterminate("timeout", func(m *regModel) error { m.val = 1; return nil }))
	// No-op return (Observe with nil step).
	id2 := h2.Call(1, "Put(9)", func(m *regModel) error { m.val = 9; return nil })
	h2.Return(id2, stateful.Observe[regModel]("ErrNotLeader", nil))
	h2.Record(1, stateful.Observe("Read()->0", func(m *regModel) error {
		if m.val != 0 {
			return errors.New("mismatch")
		}
		return nil
	}))
	if res := h2.Verify(nil); res.Verdict != stateful.VerdictLinearizable {
		t.Fatalf("indeterminate unapplied/noop branch failed: %s\n%s", res.Verdict, res.Timeline)
	}
}

func TestHistoryDifferentialNilPendingNeverChangesVerdict(t *testing.T) {
	type step struct {
		Kind   int // 0=Write, 1=Read, 2=LostRead
		Client int
		Val    int
	}
	stepGen := homun.Custom(func(s *homun.Source) step {
		return step{
			Kind:   s.Draw(gen.IntRange(0, 2)),
			Client: s.Draw(gen.IntRange(0, 2)),
			Val:    s.Draw(gen.IntRange(0, 2)),
		}
	})

	homun.Check(t, func(ht *homun.T) {
		steps := ht.Draw("steps", gen.SliceOf(stepGen, 1, 10))
		hWithLost := newRegHistory(nil, 20_000)
		hWithoutLost := newRegHistory(nil, 20_000)
		for _, st := range steps {
			switch st.Kind {
			case 0:
				v := st.Val
				obs := stateful.Observe(fmt.Sprintf("Put(%d)", v), func(m *regModel) error { m.val = v; return nil })
				hWithLost.Record(st.Client, obs)
				hWithoutLost.Record(st.Client, obs)
			case 1:
				want := st.Val
				obs := stateful.Observe(fmt.Sprintf("Get()->%d", want), func(m *regModel) error {
					if m.val != want {
						return fmt.Errorf("got %d want %d", want, m.val)
					}
					return nil
				})
				hWithLost.Record(st.Client, obs)
				hWithoutLost.Record(st.Client, obs)
			case 2:
				hWithLost.Call(st.Client, "Get()->lost", nil)
			}
		}
		r1 := hWithLost.Verify(nil)
		r2 := hWithoutLost.Verify(nil)
		if r1.Verdict != r2.Verdict {
			ht.Fatalf("lost read changed verdict: with=%s without=%s", r1.Verdict, r2.Verdict)
		}
	}, homun.WithChecks(60), homun.WithSeed(77), homun.WithNoCache())
}

func TestHistoryCheckFailureIDsUnknownDiscardAndConfigFinal(t *testing.T) {
	// 1. NonLinearizable sets FailureID("stateful:history:non_linearizable").
	resFail := homun.Run("hist_non_lin", func(ht *homun.T) {
		h := newRegHistory(nil, 0)
		h.Record(0, stateful.Observe("Put(1)", func(m *regModel) error { m.val = 1; return nil }))
		h.Record(1, stateful.Observe("Get()->0", func(m *regModel) error {
			if m.val != 0 {
				return errors.New("stale")
			}
			return nil
		}))
		h.Check(ht, nil)
	}, homun.WithChecks(1), homun.WithSeed(1))
	if resFail.Passed || !strings.Contains(resFail.FailureSig, "stateful:history:non_linearizable") {
		t.Fatalf("expected non_linearizable sig, got passed=%v sig=%q", resFail.Passed, resFail.FailureSig)
	}

	// 2. Model panic sets FailureID("stateful:history:model_panic").
	resPanic := homun.Run("hist_model_panic", func(ht *homun.T) {
		h := newRegHistory(nil, 0)
		h.Record(0, stateful.Observe("Boom", func(m *regModel) error { panic("kaboom") }))
		h.Check(ht, nil)
	}, homun.WithChecks(1), homun.WithSeed(1))
	if resPanic.Passed || !strings.Contains(resPanic.FailureSig, "stateful:history:model_panic") {
		t.Fatalf("expected model_panic sig, got passed=%v sig=%q", resPanic.Passed, resPanic.FailureSig)
	}

	// 3. Budget exhaustion (Unknown) discards cleanly via Assume(false) rather than failing as violation.
	resUnknown := homun.Run("hist_unknown", func(ht *homun.T) {
		h := newRegHistory(nil, 1) // impossibly tiny budget -> Unknown
		w1 := h.Call(0, "Put(1)", func(m *regModel) error { m.val = 1; return nil })
		w2 := h.Call(1, "Put(2)", func(m *regModel) error { m.val = 2; return nil })
		h.Return(w1, stateful.Observe("ok", func(m *regModel) error { m.val = 1; return nil }))
		h.Return(w2, stateful.Observe("ok", func(m *regModel) error { m.val = 2; return nil }))
		h.Check(ht, nil)
	}, homun.WithChecks(1), homun.WithMaxDiscards(3), homun.WithSeed(1))
	if resUnknown.Passed {
		t.Fatal("expected give-up on repeated Unknown discards")
	}
	if strings.Contains(resUnknown.FailureSig, "non_linearizable") {
		t.Fatalf("Unknown must never be misclassified as non_linearizable: %q", resUnknown.FailureSig)
	}

	// 4. Config.Final runs even on empty plans (before CloseSUT), and ParallelConfig panics if Final is set.
	finalRan := false
	closedAfterFinal := false
	homun.Check(t, stateful.Property(stateful.Config[*int, struct{}]{
		MaxSteps: 0,
		NewSUT:   func() *int { v := 1; return &v },
		NewModel: func() struct{} { return struct{}{} },
		Actions: []stateful.ActionSpec[*int, struct{}]{
			stateful.StaticRule("NoOp", 1, gen.Const(struct{}{}),
				func(_ *int, _ struct{}) struct{} { return struct{}{} },
				func(_ *struct{}, _ struct{}, _ struct{}) error { return nil },
			),
		},
		Final: func(ht *homun.T, sut *int, _ struct{}) {
			finalRan = true
			if *sut != 1 {
				ht.Fatalf("expected SUT still alive in Final")
			}
		},
		CloseSUT: func(sut *int) {
			if finalRan {
				closedAfterFinal = true
			}
			*sut = 0
		},
	}), homun.WithChecks(5), homun.WithSeed(1), homun.WithNoCache())
	if !finalRan || !closedAfterFinal {
		t.Fatalf("expected Final before CloseSUT on 0-step plan: finalRan=%v closedAfterFinal=%v", finalRan, closedAfterFinal)
	}

	defer func() {
		if r := recover(); r == nil {
			t.Fatal("expected ParallelConfig with Config.Final to panic")
		}
	}()
	_ = stateful.ParallelProperty(stateful.ParallelConfig[*int, struct{}]{
		NewSUT:   func() *int { v := 1; return &v },
		NewModel: func() struct{} { return struct{}{} },
		Actions: []stateful.ActionSpec[*int, struct{}]{
			stateful.StaticRule("NoOp", 1, gen.Const(struct{}{}),
				func(_ *int, _ struct{}) struct{} { return struct{}{} },
				func(_ *struct{}, _ struct{}, _ struct{}) error { return nil },
			),
		},
		Final:      func(_ *homun.T, _ *int, _ struct{}) {},
		CloneModel: func(m struct{}) struct{} { return m },
	})
}

func TestHistoryResetRejectsStaleOpIDAndRemapsPanicReason(t *testing.T) {
	// 1. OpIDs must not be reused across Reset().
	h := newRegHistory(nil, 0)
	old := h.Call(0, "old", nil)
	h.Reset()
	cur := h.Call(1, "new", nil)
	if old == cur {
		t.Fatalf("expected distinct OpID after Reset: old=%d cur=%d", old, cur)
	}
	panicked := false
	func() {
		defer func() {
			if recover() != nil {
				panicked = true
			}
		}()
		h.Return(old, stateful.Observe[regModel]("stale reply", nil))
	}()
	if !panicked {
		t.Fatal("expected Return(old) after Reset() to panic")
	}

	// 2. When op #0 is a filtered lost read and op #1 panics, Reason must report op 1 (not op 0).
	h2 := newRegHistory(nil, 0)
	_ = h2.Call(0, "lost-read", nil)
	h2.Record(1, stateful.Observe("panic-op", func(*regModel) error { panic("probe") }))
	res := h2.Verify(nil)
	if res.Verdict != stateful.VerdictUnknown || res.ModelPanic == nil {
		t.Fatalf("expected model panic Unknown, got %+v", res)
	}
	if !strings.Contains(res.Reason, "op 1 (panic-op)") {
		t.Fatalf("expected remapped op 1 in Reason, got %q", res.Reason)
	}

	// 3. Return with panicking Observation.String() must leave entry unmutated so a valid Return can still run.
	h3 := newRegHistory(nil, 0)
	id3 := h3.Call(0, "Put(1)", func(m *regModel) error { m.val = 1; return nil })
	func() {
		defer func() { _ = recover() }()
		h3.Return(id3, panickingObs{})
	}()
	h3.Return(id3, stateful.Observe("ok", func(m *regModel) error { m.val = 1; return nil }))
	if r := h3.Verify(nil); r.Verdict != stateful.VerdictLinearizable {
		t.Fatalf("expected valid Return after panicking obs.String(), got %s", r.Verdict)
	}
}

type panickingObs struct{}

func (panickingObs) String() string       { panic("obs string boom") }
func (panickingObs) Step(*regModel) error { return nil }

func TestHistoryAttachTraceSurvivesCleanupResetAndMidRunPassingCheck(t *testing.T) {
	if mode := os.Getenv("HOMUN_HISTORY_TRACE_SUBPROC"); mode != "" {
		homun.Check(t, func(ht *homun.T) {
			h := newRegHistory(nil, 0)
			if mode == "cleanup_reset" {
				// Register CloseSUT-like cleanup BEFORE AttachTrace (LIFO means AttachTrace's freezer runs first!).
				ht.Cleanup(func() { h.Reset() })
				h.AttachTrace(ht, "Cleanup Reset Test")
				h.Record(0, stateful.Observe("Put(1)", func(m *regModel) error { m.val = 1; return nil }))
				ht.Fatalf("invariant failed before Check")
			}
			if mode == "midrun_check" {
				h.AttachTrace(ht, "Mid-Run Checkpoint")
				h.Record(0, stateful.Observe("Put(1)", func(m *regModel) error { m.val = 1; return nil }))
				h.Check(ht, nil) // passes; must NOT freeze out later ops!
				h.Record(1, stateful.Observe("Put(2)", func(m *regModel) error { m.val = 2; return nil }))
				ht.Fatalf("failed after second op")
			}
		}, homun.WithChecks(1), homun.WithSeed(1), homun.WithNoCache(), homun.WithPropID("hist_trace_"+mode))
		return
	}

	runCase := func(mode string) string {
		t.Helper()
		dir := t.TempDir()
		jsonPath := filepath.Join(dir, mode+".json")
		cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestHistoryAttachTraceSurvivesCleanupResetAndMidRunPassingCheck$")
		var env []string
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "HOMUN_") || strings.HasPrefix(kv, "CI=") {
				continue
			}
			env = append(env, kv)
		}
		cmd.Env = append(env,
			"HOMUN_HISTORY_TRACE_SUBPROC="+mode,
			"HOMUN_TRACE_JSON="+jsonPath,
			"CI=true",
		)
		out, err := cmd.CombinedOutput()
		if err == nil {
			t.Fatalf("%s: expected subprocess failure, got pass:\n%s", mode, string(out))
		}
		raw, rerr := os.ReadFile(jsonPath)
		if rerr != nil {
			t.Fatalf("%s: read trace JSON: %v\n%s", mode, rerr, string(out))
		}
		return string(raw)
	}

	rawCleanup := runCase("cleanup_reset")
	if !strings.Contains(rawCleanup, "Put(1)") || !strings.Contains(rawCleanup, `"verdict": "not-checked"`) {
		t.Fatalf("cleanup_reset lost trace ops:\n%s", rawCleanup)
	}

	rawMid := runCase("midrun_check")
	if !strings.Contains(rawMid, "Put(1)") || !strings.Contains(rawMid, "Put(2)") || !strings.Contains(rawMid, `"verdict": "not-checked"`) {
		t.Fatalf("midrun_check clobbered subsequent op Put(2):\n%s", rawMid)
	}
}

func TestHistoryCheckFinalErrWithFailureIDPropagation(t *testing.T) {
	// Direct homun.WithFailureID returned from final check must propagate to FailureSig.
	resDirect := homun.Run("hist_final_custom_id", func(ht *homun.T) {
		h := newRegHistory(nil, 0)
		h.Record(0, stateful.Observe("Put(1)", func(m *regModel) error { m.val = 1; return nil }))
		h.Check(ht, func(m regModel) error {
			return homun.WithFailureID("custom:hist_final", fmt.Errorf("bad final val=%d", m.val))
		})
	}, homun.WithChecks(1), homun.WithSeed(1))
	if resDirect.Passed || resDirect.FailureSig != "id=custom:hist_final" {
		t.Fatalf("expected id=custom:hist_final, got passed=%v sig=%q\n%s",
			resDirect.Passed, resDirect.FailureSig, resDirect.FailureReport)
	}

	// %w-wrapped homun.WithFailureID returned from final check must also propagate.
	resWrapped := homun.Run("hist_final_wrapped_id", func(ht *homun.T) {
		h := newRegHistory(nil, 0)
		h.Record(0, stateful.Observe("Put(2)", func(m *regModel) error { m.val = 2; return nil }))
		h.Check(ht, func(m regModel) error {
			inner := homun.WithFailureID("custom:hist_wrapped_final", errors.New("diverged"))
			return fmt.Errorf("final snapshot check failed: %w", inner)
		})
	}, homun.WithChecks(1), homun.WithSeed(1))
	if resWrapped.Passed || resWrapped.FailureSig != "id=custom:hist_wrapped_final" {
		t.Fatalf("expected id=custom:hist_wrapped_final, got passed=%v sig=%q\n%s",
			resWrapped.Passed, resWrapped.FailureSig, resWrapped.FailureReport)
	}
}

func TestHistoryDriverGuardValidationPanicsLenAndFormatTimeline(t *testing.T) {
	// 1. enterDriver re-entrant panic guard (inside Now, CloneModel, and final callback)
	//    must panic cleanly and still release inDriver via defer so History remains usable.
	var hReent *stateful.History[regModel]
	triggerReent := false
	hReent = stateful.NewHistory(stateful.HistoryConfig[regModel]{
		InitModel:  regModel{},
		CloneModel: func(m regModel) regModel { return m },
		Now: func() time.Duration {
			if triggerReent {
				_ = hReent.Len() // re-entrant call while Call/Record holds inDriver!
			}
			return time.Millisecond
		},
	})
	triggerReent = true
	assertPanicsWith(t, "concurrent or re-entrant call detected", func() {
		hReent.Record(0, stateful.Observe("Put(1)", func(m *regModel) error { m.val = 1; return nil }))
	})
	triggerReent = false
	// inDriver must be released after panic so subsequent calls succeed cleanly.
	if got := hReent.Len(); got != 0 {
		t.Fatalf("expected Len()==0 after aborted re-entrant Record, got %d", got)
	}
	hReent.Record(0, stateful.Observe("Put(1)", func(m *regModel) error { m.val = 1; return nil }))
	// Inside Verify's final callback, enterDriver also panics (caught by linearize.Check as ModelPanic).
	vReent := hReent.Verify(func(regModel) error {
		_ = hReent.FormatTimeline()
		return nil
	})
	if vReent.Verdict != stateful.VerdictUnknown || !strings.Contains(fmt.Sprint(vReent.ModelPanic), "concurrent or re-entrant call detected") {
		t.Fatalf("expected re-entrant call in Verify final to trigger enterDriver panic, got %+v", vReent)
	}
	if res := hReent.Verify(nil); res.Verdict != stateful.VerdictLinearizable {
		t.Fatalf("expected History usable after re-entrant Verify panic, got %s", res.Verdict)
	}

	// 2. Validation panics across NewHistory, Call, Return, Record.
	assertPanicsWith(t, "CloneModel must not be nil", func() {
		stateful.NewHistory(stateful.HistoryConfig[regModel]{})
	})
	assertPanicsWith(t, "MaxNodes must not be negative", func() {
		stateful.NewHistory(stateful.HistoryConfig[regModel]{
			CloneModel: func(m regModel) regModel { return m },
			MaxNodes:   -1,
		})
	})

	h := newRegHistory(nil, 0)
	assertPanicsWith(t, "client must not be negative", func() {
		h.Call(-1, "neg", nil)
	})
	assertPanicsWith(t, "client must not be negative", func() {
		h.Record(-1, stateful.Observe[regModel]("neg", nil))
	})
	assertPanicsWith(t, "obs must not be nil", func() {
		h.Record(0, nil)
	})
	assertPanicsWith(t, "obs must not be nil", func() {
		h.Return(0, nil)
	})
	assertPanicsWith(t, "invalid or stale OpID", func() {
		h.Return(-1, stateful.Observe[regModel]("ok", nil))
	})
	assertPanicsWith(t, "invalid or stale OpID", func() {
		h.Return(99, stateful.Observe[regModel]("ok", nil))
	})

	// 3. Len(), double Return panic, FormatTimeline() before/after Verify and after mutation,
	//    and HistoryVerdict.String().
	if h.Len() != 0 {
		t.Fatalf("expected initial Len()==0, got %d", h.Len())
	}
	id := h.Call(0, "Put(1)", func(m *regModel) error { m.val = 1; return nil })
	if h.Len() != 1 {
		t.Fatalf("expected Len()==1 after Call, got %d", h.Len())
	}
	h.Return(id, stateful.Observe("ok", func(m *regModel) error { m.val = 1; return nil }))
	assertPanicsWith(t, "already returned", func() {
		h.Return(id, stateful.Observe[regModel]("dup", nil))
	})

	h.Record(1, stateful.Observe("Get()->0", func(m *regModel) error {
		if m.val != 0 {
			return errors.New("stale read")
		}
		return nil
	}))
	if h.Len() != 2 {
		t.Fatalf("expected Len()==2 after Record, got %d", h.Len())
	}

	// Before Verify: FormatTimeline renders unchecked timeline (no BLOCKED annotation).
	tlBefore := h.FormatTimeline()
	if !strings.Contains(tlBefore, "Put(1)") || !strings.Contains(tlBefore, "Get()->0") {
		t.Fatalf("expected ops in unchecked FormatTimeline, got:\n%s", tlBefore)
	}
	if strings.Contains(tlBefore, "BLOCKED") {
		t.Fatalf("expected no BLOCKED marker before Verify, got:\n%s", tlBefore)
	}

	// After Verify: FormatTimeline renders annotated timeline with BLOCKED marker.
	vRes := h.Verify(nil)
	if vRes.Verdict != stateful.VerdictNonLinearizable {
		t.Fatalf("expected NonLinearizable, got %s", vRes.Verdict)
	}
	tlAfter := h.FormatTimeline()
	if !strings.Contains(tlAfter, "BLOCKED") {
		t.Fatalf("expected BLOCKED marker in FormatTimeline after Verify, got:\n%s", tlAfter)
	}

	// Mutating History invalidates cached verdict in FormatTimeline.
	h.Record(0, stateful.Observe("Put(2)", func(m *regModel) error { m.val = 2; return nil }))
	if h.Len() != 3 {
		t.Fatalf("expected Len()==3, got %d", h.Len())
	}
	tlInvalidated := h.FormatTimeline()
	if strings.Contains(tlInvalidated, "BLOCKED") || !strings.Contains(tlInvalidated, "Put(2)") {
		t.Fatalf("expected cache invalidation in FormatTimeline after new Record, got:\n%s", tlInvalidated)
	}

	h.Reset()
	if h.Len() != 0 {
		t.Fatalf("expected Len()==0 after Reset, got %d", h.Len())
	}

	// HistoryVerdict.String() coverage including unknown value.
	if stateful.VerdictLinearizable.String() != "linearizable" ||
		stateful.VerdictNonLinearizable.String() != "non-linearizable" ||
		stateful.VerdictUnknown.String() != "unknown" ||
		stateful.HistoryVerdict(99).String() != "verdict(99)" {
		t.Fatalf("unexpected HistoryVerdict.String() values")
	}
}
