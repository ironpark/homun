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

func TestOverlayInjectCover_CmpLogSyntaxEdgeCasesAndRedqueenE2E(t *testing.T) {
	modDir := t.TempDir()
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}

	goMod := `module example.com/cmplogoverlay

go 1.27

require github.com/ironpark/homun v0.0.0

replace github.com/ironpark/homun => ` + repoRoot + "\n"

	prodSrc := `package cmplogoverlay

import "sync"

type MyBool bool
type Tag string

const constCheck = 1 == 1

func init() {
	_ = constCheck
	x := 1
	if x == 2 {
		panic("never")
	}
}

//go:nosplit
func nosplitCmp(x int) bool {
	return x == 7
}

func GenericCmp[T ~int | ~string](a, b T) bool {
	return a == b
}

func SyntaxEdgeCases(x int, y uint32, n uint, tag Tag, ch <-chan int) (MyBool, bool) {
	var b1 MyBool = x == 5
	var b2 MyBool = !(x == 6)
	var b3 MyBool = (x == 1) && (y == 2)
	_ = b1
	_ = b2
	_ = b3
	_ = nosplitCmp(x)
	_ = GenericCmp(x, 3)
	_ = GenericCmp(string(tag), "ok")
	shiftCmp := y == 1<<n
	multiline := x == // inline comment before newline
		42 && tag !=
		"nope"
	tight := func(a int) bool { return(a)==9 }(x)
	chEq := <-ch == 11
	return MyBool(shiftCmp), multiline && tight && chEq
}

func CheckMagicProtocol(magic uint32, tag string) bool {
	var mu sync.Mutex
	mu.Lock()
	defer mu.Unlock()
	// Tight loop before the secret guards must not starve CmpLog.
	sum := 0
	for i := 0; i < 300; i++ {
		sum += i
	}
	if sum == -1 {
		return false
	}
	if magic == 0x51a7beef {
		if tag == "HOMUN_MAGIC" {
			return true
		}
	}
	return false
}
`

	testSrc := `package cmplogoverlay_test

import (
	"context"
	"testing"

	"example.com/cmplogoverlay"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/sched"
)

func TestSyntaxEdgeCasesRun(t *testing.T) {
	ch := make(chan int, 1)
	ch <- 11
	_, _ = cmplogoverlay.SyntaxEdgeCases(42, 4, 2, "ok", ch)
}

func TestRedqueenCracksMagicAndTag(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		magic := ht.Draw("magic", gen.Uint32())
		tag := ht.Draw("tag", gen.StringN(0, 24))
		sched.Run(ht, sched.Config{MaxSteps: 200}, func(_ context.Context) {
			if cmplogoverlay.CheckMagicProtocol(magic, tag) {
				ht.Fatal("cracked magic protocol")
			}
		})
	}, homun.WithSeed(42), homun.WithChecks(250), homun.WithWorkers(1), homun.WithNoCache(), homun.WithCoverageGuided(), homun.WithStats())
}
`

	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte(goMod), 0o600); err != nil {
		t.Fatal(err)
	}
	prodPath := filepath.Join(modDir, "proto.go")
	if err := os.WriteFile(prodPath, []byte(prodSrc), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "proto_test.go"), []byte(testSrc), 0o600); err != nil {
		t.Fatal(err)
	}

	outDir := filepath.Join(t.TempDir(), "ov")
	res, err := Build(Options{
		Dir:         modDir,
		Packages:    []string{"."},
		InjectSched: true,
		InjectCover: true,
		OutDir:      outDir,
	})
	if err != nil {
		t.Fatalf("overlay.Build failed: %v", err)
	}
	absProd, _ := filepath.Abs(prodPath)
	rewritten, err := os.ReadFile(res.Replaced[absProd])
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Count([]byte(prodSrc), []byte("\n")) != bytes.Count(rewritten, []byte("\n")) {
		t.Fatalf("newline count drifted in CmpLog rewritten file")
	}
	rwText := string(rewritten)
	if !strings.Contains(rwText, ".CmpEq(") || !strings.Contains(rwText, ".CmpStrEq(") {
		t.Fatalf("expected CmpEq and CmpStrEq instrumentation in rewritten output:\n%s", rwText)
	}

	// 1. Verify syntax edge cases compile and run cleanly under the combined overlay.
	syntaxCmd := exec.Command("go", "test", "-v", "-count=1", "-run=^TestSyntaxEdgeCasesRun$", "-overlay="+res.OverlayFile, ".")
	syntaxCmd.Dir = modDir
	if out, err := syntaxCmd.CombinedOutput(); err != nil {
		t.Fatalf("overlaid TestSyntaxEdgeCasesRun failed: %v\noutput:\n%s\nrewritten:\n%s", err, string(out), rwText)
	}

	// 2. Verify Redqueen CmpLog cracks magic == 0x51a7beef && tag == "HOMUN_MAGIC" within 250 checks.
	crackCmd := exec.Command("go", "test", "-v", "-count=1", "-run=^TestRedqueenCracksMagicAndTag$", "-overlay="+res.OverlayFile, ".")
	crackCmd.Dir = modDir
	crackCmd.Env = append(os.Environ(), "HOMUN_COVERAGE_GUIDED=1")
	out, err := crackCmd.CombinedOutput()
	outStr := string(out)
	if err == nil {
		t.Fatalf("expected TestRedqueenCracksMagicAndTag to fail by cracking magic+tag within 250 checks, but it passed:\n%s", outStr)
	}
	if !strings.Contains(outStr, "cracked magic protocol") || !strings.Contains(outStr, "HOMUN_MAGIC") {
		t.Fatalf("expected failure output to report cracked magic protocol + HOMUN_MAGIC, got:\n%s", outStr)
	}
}
