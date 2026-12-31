package explore

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
)

func TestExploreE2E_InjectSchedOverlayCoverage(t *testing.T) {
	modDir := writeTempGoModule(t, map[string]string{
		"pkg/svc.go": `package pkg

import "sync"

func Process(x int) bool {
	var mu sync.Mutex
	mu.Lock()
	defer mu.Unlock()
	if x > 20 {
		if x%3 == 0 {
			if x == 33 {
				return true
			}
		}
	}
	return false
}
`,
		"pkg/svc_test.go": `package pkg_test

import (
	"context"
	"testing"

	"example.com/exploree2e/pkg"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sched"
)

func TestInjectOverlayCovFindsBranch(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 60))
		var hit bool
		sched.Run(ht, sched.Config{MaxSteps: 100}, func(_ context.Context) {
			hit = pkg.Process(x)
		})
		if hit {
			ht.FailureID("branch_bug")
			ht.Fatalf("reached guarded bug at x=%d", x)
		}
	}, homun.WithChecks(60))
}
`,
	})

	var stdout, stderr bytes.Buffer
	rep, err := Run(context.Background(), Options{
		Dir:      modDir,
		Packages: []string{"./..."},
		Rounds:   2,
		Mode:     ModeCoverage,
		Seed:     99,
		Inject:   "sched",
		FailFast: true,
		Stdout:   &stdout,
		Stderr:   &stderr,
	})
	var ee *ExitError
	if !errors.As(err, &ee) || ee.Code != 1 {
		t.Fatalf("expected exit 1 finding branch_bug, got err=%v\nstdout:\n%s\nstderr:\n%s", err, stdout.String(), stderr.String())
	}
	if !rep.CoverEnabled || rep.CoverMode != "overlay" {
		t.Fatalf("expected CoverEnabled=true CoverMode=overlay, got enabled=%v mode=%q", rep.CoverEnabled, rep.CoverMode)
	}
	if rep.Inject == nil || !rep.Inject.OverlayCover {
		t.Fatalf("expected Inject.OverlayCover=true, got %+v", rep.Inject)
	}
	if rep.UniqueFindings != 1 || !strings.Contains(rep.Findings[0].FailureSig, "branch_bug") {
		t.Fatalf("unexpected findings: %+v", rep.Findings)
	}
}
