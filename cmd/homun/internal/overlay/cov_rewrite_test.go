package overlay

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestOverlayInjectCover_LinePreservationAndE2E(t *testing.T) {
	modDir := t.TempDir()
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	goMod := `module example.com/covoverlay

go 1.27

require github.com/ironpark/homun v0.0.0

replace github.com/ironpark/homun => ` + repoRoot + "\n"

	prodSrc := `package covoverlay

import (
	"os"
	"sync"
)

var globalInit int

func init() {
	if true {
		globalInit = 1
	}
}

//go:nosplit
func fastHelper(x int) int {
	if x > 0 {
		return x
	}
	return 0
}

func BranchySched(x int) int { // inline comment on func brace
	var mu sync.Mutex
	ch := make(chan int, 1)
	done := make(chan struct{})
	go func() {
		mu.Lock()
		defer mu.Unlock()
		if x > 10 { // inline comment on if brace
			ch <- x
		} else {
			ch <- -x
		}
		close(done)
	}()
	<-done
	out := 0
	for i := 0; i < 2; i++ {
		switch i {
		case 0: // inline comment on case colon
			out += fastHelper(globalInit)
			fallthrough
		default:
			select {
			case v := <-ch:
				out += v
			default:
				out++
			}
		}
	}
	for range []int{1, 2} {
		out++
	}
	return out
}

func BranchyOS(dir string, flag bool) error {
	if flag {
		return os.WriteFile(filepathJoin(dir, "a.txt"), []byte("ok"), 0o600)
	}
	_, err := os.Stat(filepathJoin(dir, "missing.txt"))
	return err
}

func filepathJoin(a, b string) string {
	return a + "/" + b
}
`

	testSrc := `package covoverlay_test

import (
	"context"
	"testing"

	"example.com/covoverlay"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sched"
	"github.com/ironpark/homun/sim"
)

func TestCovOverlaySched(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		x := ht.Draw("x", gen.IntRange(0, 20))
		sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
			_ = covoverlay.BranchySched(x)
		})
	}, homun.WithChecks(25), homun.WithWorkers(1), homun.WithNoCache(), homun.WithCoverageGuided(), homun.WithStats())
}

func TestCovOverlayOS(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		d := sim.NewDisk(sim.DiskConfig{})
		flag := ht.Draw("flag", gen.Bool())
		sim.WithNode(&sim.NodeEnv{Disk: d}, func() {
			_ = covoverlay.BranchyOS("/mnt", flag)
		})
	}, homun.WithChecks(20), homun.WithWorkers(1), homun.WithNoCache(), homun.WithCoverageGuided(), homun.WithStats())
}
`

	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatal(err)
	}
	prodPath := filepath.Join(modDir, "cov.go")
	if err := os.WriteFile(prodPath, []byte(prodSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "cov_test.go"), []byte(testSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	// Build combined InjectSched + InjectOS + InjectCover overlay.
	outDir := filepath.Join(t.TempDir(), "ov")
	res, err := Build(Options{
		Dir:         modDir,
		Packages:    []string{"."},
		InjectOS:    true,
		InjectSched: true,
		InjectCover: true,
		OutDir:      outDir,
	})
	if err != nil {
		t.Fatalf("overlay.Build failed: %v", err)
	}
	absProd, _ := filepath.Abs(prodPath)
	replPath, ok := res.Replaced[absProd]
	if !ok {
		t.Fatalf("expected %s to be replaced in overlay", absProd)
	}
	rewritten, err := os.ReadFile(replPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count([]byte(prodSrc), []byte("\n")) != bytes.Count(rewritten, []byte("\n")) {
		t.Fatalf("newline count drifted")
	}
	rwText := string(rewritten)
	if !strings.Contains(rwText, "github.com/ironpark/homun/inject/cov") || !strings.Contains(rwText, ".Enable()") {
		t.Fatalf("expected inject/cov import and Enable() in rewritten file:\n%s", rwText)
	}
	// Ensure init() and //go:nosplit fastHelper were NOT instrumented with .Hit(.
	initIdx := strings.Index(rwText, "func init()")
	fastIdx := strings.Index(rwText, "func fastHelper")
	branchyIdx := strings.Index(rwText, "func BranchySched")
	if initIdx >= 0 && branchyIdx > initIdx && strings.Contains(rwText[initIdx:branchyIdx], ".Hit(") {
		t.Fatalf("expected init() and //go:nosplit fastHelper to skip coverage probes:\n%s", rwText[initIdx:branchyIdx])
	}
	if fastIdx < 0 || branchyIdx <= fastIdx {
		t.Fatalf("unexpected function layout in rewritten output")
	}

	cmd := exec.Command("go", "test", "-v", "-count=1", "-overlay="+res.OverlayFile, ".")
	cmd.Dir = modDir
	cmd.Env = append(os.Environ(), "HOMUN_COVERAGE_GUIDED=1", "HOMUN_STATS=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("overlaid go test failed: %v\noutput:\n%s\nrewritten:\n%s", err, string(out), rwText)
	}
	outStr := string(out)
	if !strings.Contains(outStr, "mode=overlay") {
		t.Fatalf("expected mode=overlay in test stats output, got:\n%s", outStr)
	}
	if !strings.Contains(outStr, "cov_hits=+") || strings.Contains(outStr, "cov_hits=+0,") {
		t.Fatalf("expected positive cov_hits in test stats output, got:\n%s", outStr)
	}
}
