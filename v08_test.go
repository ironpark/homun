package homun_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestTTempDirDirectPromotion(t *testing.T) {
	var created []string
	homun.Check(t, func(t *homun.T) {
		dir := t.TempDir()
		created = append(created, dir)
		p := filepath.Join(dir, "probe.txt")
		if err := os.WriteFile(p, []byte("ok"), 0o600); err != nil {
			t.Fatalf("write inside TempDir failed: %v", err)
		}
	}, homun.WithChecks(6), homun.WithSeed(1), homun.WithWorkers(1), homun.WithNoCache())

	if len(created) != 6 {
		t.Fatalf("expected 6 TempDirs, got %d", len(created))
	}
	for _, dir := range created {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("TempDir %q was not cleaned up after iteration", dir)
		}
	}
}

func TestAdvanceInSyncTestAndGuards(t *testing.T) {
	// 1. Inside SyncTest: Advance advances virtual clock & settles timers immediately.
	homun.Check(t, func(t *homun.T) {
		mins := t.Draw("mins", gen.IntRange(1, 30))
		homun.SyncTest(t, func(t *homun.T) {
			start := time.Now()
			fired := make(chan time.Duration, 1)
			go func() {
				timer := time.NewTimer(time.Duration(mins) * time.Minute)
				defer timer.Stop()
				<-timer.C
				fired <- time.Since(start)
			}()
			homun.Advance(0) // settle goroutine startup without advancing clock
			select {
			case d := <-fired:
				t.Fatalf("timer fired prematurely at %v", d)
			default:
			}
			homun.Advance(time.Duration(mins) * time.Minute)
			select {
			case d := <-fired:
				if d != time.Duration(mins)*time.Minute {
					t.Fatalf("timer fired at %v, want %v", d, time.Duration(mins)*time.Minute)
				}
			default:
				t.Fatalf("timer did not fire after Advance(%dm)", mins)
			}
		})
	}, homun.WithChecks(10), homun.WithSeed(7), homun.WithNoCache())

	// 2. Outside bubble: must panic immediately without sleeping.
	t0 := time.Now()
	func() {
		defer func() {
			r := recover()
			if r == nil || !strings.Contains(r.(string), "homun.Advance: must be called inside") {
				t.Fatalf("expected clear bubble panic, got %v", r)
			}
		}()
		homun.Advance(time.Hour)
	}()
	if elapsed := time.Since(t0); elapsed > 500*time.Millisecond {
		t.Fatalf("Advance outside bubble took %v (must fail immediately without sleeping)", elapsed)
	}

	// 3. Negative duration must panic immediately.
	func() {
		defer func() {
			r := recover()
			if r == nil || !strings.Contains(r.(string), "must be >= 0") {
				t.Fatalf("expected negative duration panic, got %v", r)
			}
		}()
		homun.Advance(-time.Millisecond)
	}()
}

func TestCacheInvalidatesOnSignatureOrSchemaChange(t *testing.T) {
	if mode := os.Getenv("HOMUN_V08_CACHE_SUBPROC"); mode != "" {
		cacheDir := os.Getenv("HOMUN_V08_CACHE_DIR")
		homun.Check(t, func(t *homun.T) {
			hi := 100
			switch mode {
			case "schema_changed":
				hi = 200
			case "needle_a":
				hi = 1 << 20
			case "needle_schema":
				hi = 1 << 21
			}
			x := t.Draw("x", gen.IntRange(0, hi))
			switch mode {
			case "bug_a":
				if x >= 20 {
					t.FailureID("bug:a")
					t.Fatalf("bug A: x=%d", x)
				}
			case "bug_b":
				if x >= 10 {
					t.FailureID("bug:b")
					t.Fatalf("bug B: x=%d", x)
				}
			case "schema_changed":
				if x >= 5 {
					t.FailureID("bug:schema")
					t.Fatalf("bug schema: x=%d", x)
				}
			case "newline_sig":
				if x >= 15 {
					t.FailureID("bug:line1\nline2")
					t.Fatalf("bug multiline: x=%d", x)
				}
			case "needle_a":
				if x >= 500000 {
					t.FailureID("bug:needle")
					t.Fatalf("needle A: x=%d", x)
				}
			case "needle_schema":
				if x == 500000 {
					t.FailureID("bug:needle")
					t.Fatalf("needle schema: x=%d", x)
				}
			}
		}, homun.WithPropID(os.Getenv("HOMUN_V08_PROP_ID")), homun.WithCacheDir(cacheDir), homun.WithChecks(100), homun.WithSeed(42))
		return
	}

	cacheDir := t.TempDir()
	runSub := func(propID, mode string) (string, error) {
		cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestCacheInvalidatesOnSignatureOrSchemaChange$")
		var env []string
		for _, kv := range os.Environ() {
			if strings.HasPrefix(kv, "HOMUN_") || strings.HasPrefix(kv, "CI=") {
				continue
			}
			env = append(env, kv)
		}
		env = append(env, "HOMUN_V08_CACHE_SUBPROC="+mode, "HOMUN_V08_PROP_ID="+propID, "HOMUN_V08_CACHE_DIR="+cacheDir)
		cmd.Env = env
		b, err := cmd.CombinedOutput()
		return string(b), err
	}

	// Step 1: Initial failure caches token + sig=id=bug:a (shrunk to x=20).
	out1, err1 := runSub("v08_cache_sig", "bug_a")
	if err1 == nil || !strings.Contains(out1, "bug A: x=20") {
		t.Fatalf("step 1 expected bug A x=20, err=%v\n%s", err1, out1)
	}

	// Step 2: Same bug still hits fast local cache immediately.
	out2, err2 := runSub("v08_cache_sig", "bug_a")
	if err2 == nil || !strings.Contains(out2, "cached failure still reproduces") {
		t.Fatalf("step 2 expected cached failure hit, err=%v\n%s", err2, out2)
	}

	// Step 3: Model/test edited so cached input now hits bug:b (different FailureSig, same schema).
	// Must re-shrink to bug B's true minimal counterexample (x=10) instead of printing stale x=20!
	out3, err3 := runSub("v08_cache_sig", "bug_b")
	if err3 == nil {
		t.Fatalf("step 3 expected failure, got pass:\n%s", out3)
	}
	if !strings.Contains(out3, "cached failure signature changed") {
		t.Fatalf("step 3 expected signature-change re-shrink notice, got:\n%s", out3)
	}
	if !strings.Contains(out3, "bug B: x=10") {
		t.Fatalf("step 3 expected re-shrunk bug B x=10, got:\n%s", out3)
	}

	// Step 4: Schema changed (range widened 100 -> 200) and cached input still fails;
	// must NEVER skip the failure — must re-shrink under the new schema to x=5.
	out4, err4 := runSub("v08_cache_sig", "schema_changed")
	if err4 == nil {
		t.Fatalf("step 4 expected failure, got pass:\n%s", out4)
	}
	if !strings.Contains(out4, "schema and signature changed") || !strings.Contains(out4, "re-shrinking") {
		t.Fatalf("step 4 expected schema+signature re-shrink notice, got:\n%s", out4)
	}
	if !strings.Contains(out4, "bug schema: x=5") {
		t.Fatalf("step 4 expected re-shrunk x=5, got:\n%s", out4)
	}

	// Step 5: Rare needle failure MUST STILL FAIL even when schema changed (never silently PASS).
	out5a, err5a := runSub("v08_cache_needle", "needle_a")
	if err5a == nil || !strings.Contains(out5a, "needle A: x=500000") {
		t.Fatalf("step 5a expected needle A x=500000, err=%v\n%s", err5a, out5a)
	}
	out5b, err5b := runSub("v08_cache_needle", "needle_schema")
	if err5b == nil || !strings.Contains(out5b, "needle schema: x=500000") {
		t.Fatalf("step 5b expected schema-changed needle x=500000 to still fail, err=%v\n%s", err5b, out5b)
	}

	// Step 6: Multiline FailureID round-trips cleanly through local cache without breaking cache hit.
	out6a, err6a := runSub("v08_cache_newline", "newline_sig")
	if err6a == nil || !strings.Contains(out6a, "bug multiline: x=15") {
		t.Fatalf("step 6a expected multiline failure x=15, err=%v\n%s", err6a, out6a)
	}
	out6b, err6b := runSub("v08_cache_newline", "newline_sig")
	if err6b == nil || !strings.Contains(out6b, "cached failure still reproduces") {
		t.Fatalf("step 6b expected cache hit on multiline FailureID, err=%v\n%s", err6b, out6b)
	}
}

func TestWithMaxFailuresSequentialParallelAndAlwaysFail(t *testing.T) {
	if os.Getenv("HOMUN_V08_MULTIFAIL_SUBPROC") == "1" {
		homun.Check(t, func(t *homun.T) {
			kind := t.Draw("kind", gen.IntRange(0, 2))
			val := t.Draw("val", gen.IntRange(0, 50))
			switch kind {
			case 0:
				if val >= 5 {
					t.FailureID("bug:k0")
					t.Fatalf("k0 val=%d", val)
				}
			case 1:
				if val >= 10 {
					t.FailureID("bug:k1")
					t.Fatalf("k1 val=%d", val)
				}
			case 2:
				if val >= 15 {
					t.FailureID("bug:k2")
					t.Fatalf("k2 val=%d", val)
				}
			}
		}, homun.WithChecks(200), homun.WithSeed(7), homun.WithNoCache())
		return
	}

	prop := func(t *homun.T) {
		kind := t.Draw("kind", gen.IntRange(0, 2))
		val := t.Draw("val", gen.IntRange(0, 50))
		switch kind {
		case 0:
			if val >= 5 {
				t.FailureID("bug:k0")
				t.Fatalf("k0 val=%d", val)
			}
		case 1:
			if val >= 10 {
				t.FailureID("bug:k1")
				t.Fatalf("k1 val=%d", val)
			}
		case 2:
			if val >= 15 {
				t.FailureID("bug:k2")
				t.Fatalf("k2 val=%d", val)
			}
		}
	}

	// 1. Sequential multi-failure collection finds and shrinks all 3 distinct bugs independently.
	res := homun.Run("multi_seq", prop, homun.WithChecks(200), homun.WithSeed(7), homun.WithMaxFailures(3))
	if res.Passed {
		t.Fatal("expected failure")
	}
	if len(res.Failures) != 3 {
		t.Fatalf("expected 3 distinct failures, got %d:\n%s", len(res.Failures), res.FailureReport)
	}
	wantBySig := map[string]string{
		"id=bug:k0": "k0 val=5",
		"id=bug:k1": "k1 val=10",
		"id=bug:k2": "k2 val=15",
	}
	for _, f := range res.Failures {
		wantMsg, ok := wantBySig[f.FailureSig]
		if !ok {
			t.Fatalf("unexpected or duplicate sig %q", f.FailureSig)
		}
		delete(wantBySig, f.FailureSig)
		if !strings.Contains(f.FailureReport, wantMsg) {
			t.Fatalf("failure %s did not shrink to %q:\n%s", f.FailureSig, wantMsg, f.FailureReport)
		}
		if !strings.HasPrefix(f.Replay, "v1:") {
			t.Fatalf("missing v1 replay token for %s: %q", f.FailureSig, f.Replay)
		}
	}

	// 2. Parallel WithWorkers(2) vs WithWorkers(4) collect identical deterministic failures.
	r2 := homun.Run("multi_par", prop, homun.WithChecks(200), homun.WithSeed(7), homun.WithMaxFailures(3), homun.WithWorkers(2))
	r4 := homun.Run("multi_par", prop, homun.WithChecks(200), homun.WithSeed(7), homun.WithMaxFailures(3), homun.WithWorkers(4))
	if len(r2.Failures) != 3 || len(r4.Failures) != 3 {
		t.Fatalf("expected 3 failures for w=2 and w=4, got %d and %d", len(r2.Failures), len(r4.Failures))
	}
	for i := range 3 {
		if r2.Failures[i].FailureSig != r4.Failures[i].FailureSig || r2.Failures[i].Replay != r4.Failures[i].Replay {
			t.Fatalf("w=2 vs w=4 mismatch at failure %d: (%s, %s) vs (%s, %s)",
				i, r2.Failures[i].FailureSig, r2.Failures[i].Replay, r4.Failures[i].FailureSig, r4.Failures[i].Replay)
		}
	}

	// 3. Always-failing single-signature property terminates cleanly within WithChecks budget.
	var calls atomic.Int64
	rAlways := homun.Run("always_one", func(t *homun.T) {
		calls.Add(1)
		_ = t.Draw("x", gen.IntRange(0, 10))
		t.FailureID("bug:only")
		t.Fatalf("always fails")
	}, homun.WithChecks(15), homun.WithSeed(1), homun.WithMaxFailures(5))
	if rAlways.Passed || len(rAlways.Failures) != 1 {
		t.Fatalf("expected 1 deduplicated failure, got passed=%v len=%d", rAlways.Passed, len(rAlways.Failures))
	}

	// 4. HOMUN_MAX_FAILURES env in Check reports all 3 distinct failures.
	cmd := exec.Command(os.Args[0], "-test.v", "-test.run=^TestWithMaxFailuresSequentialParallelAndAlwaysFail$")
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "HOMUN_") || strings.HasPrefix(kv, "CI=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "HOMUN_V08_MULTIFAIL_SUBPROC=1", "HOMUN_MAX_FAILURES=3", "CI=true")
	cmd.Env = env
	outBytes, err := cmd.CombinedOutput()
	out := string(outBytes)
	if err == nil {
		t.Fatalf("expected subprocess Check to fail, got pass:\n%s", out)
	}
	if !strings.Contains(out, "collected 3 distinct failures") || !strings.Contains(out, "k0 val=5") || !strings.Contains(out, "k1 val=10") || !strings.Contains(out, "k2 val=15") {
		t.Fatalf("expected 3 shrunk failures in Check output, got:\n%s", out)
	}

	// 5. Sequential WithMaxFailures > 1 MUST return already-collected failures even when
	//    MaxDiscards is subsequently exceeded (matching parallel behavior and never losing failures).
	rDisc := homun.Run("multi_seq_discard", func(t *homun.T) {
		x := t.Draw("x", gen.IntRange(0, 4))
		t.Assume(x == 1)
		t.FailureID("one")
		t.Fatal("one")
	}, homun.WithSeed(7), homun.WithChecks(50), homun.WithMaxDiscards(5), homun.WithMaxFailures(3))
	if rDisc.Passed {
		t.Fatal("expected failure on multi_seq_discard")
	}
	if len(rDisc.Failures) != 1 || rDisc.FailureSig != "id=one" {
		t.Fatalf("expected collected failure id=one despite MaxDiscards, got len=%d sig=%q report=%s",
			len(rDisc.Failures), rDisc.FailureSig, rDisc.FailureReport)
	}

	// 6. WithShrinkAnyFailure + WithMaxFailures never drops all failures when shrunk signatures swap/cross.
	rCross := homun.Run("multi_cross_shrink", func(t *homun.T) {
		x := t.Draw("x", gen.IntRange(0, 1))
		y := t.Draw("y", gen.IntRange(0, 3))
		if x == 0 && y == 0 {
			return
		}
		if x == 0 {
			t.FailureID("A")
			t.Fatal("A")
		}
		if y == 0 {
			t.FailureID("C")
			t.Fatal("C")
		}
		t.FailureID("B")
		t.Fatal("B")
	}, homun.WithSeed(3), homun.WithChecks(50), homun.WithWorkers(2), homun.WithMaxFailures(3), homun.WithShrinkAnyFailure())
	if rCross.Passed || len(rCross.Failures) == 0 {
		t.Fatalf("expected non-empty collected failures under WithShrinkAnyFailure, got passed=%v len=%d",
			rCross.Passed, len(rCross.Failures))
	}
}
