package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestParseTestArgs(t *testing.T) {
	opts, err := parseTestArgs([]string{
		"-inject=os,time",
		"-inject-pkg=./internal/wal,./internal/kv",
		"-inject-deps",
		"-tags", "integration",
		"-v",
		"-race",
		"-buildvcs",
		"-mod=readonly",
		"-run", "TestWAL",
		"-count=1",
		"./...",
		"-args",
		"-tags=ignored",
		"-race",
	})
	if err != nil {
		t.Fatalf("parseTestArgs: %v", err)
	}
	if !opts.injectOS || !opts.injectTime || !opts.injectDeps {
		t.Fatalf("expected injectOS && injectTime && injectDeps, got os=%v time=%v deps=%v", opts.injectOS, opts.injectTime, opts.injectDeps)
	}
	wantInjectPkgs := []string{"./internal/wal", "./internal/kv"}
	if !slices.Equal(opts.injectPkgs, wantInjectPkgs) {
		t.Fatalf("injectPkgs = %v, want %v", opts.injectPkgs, wantInjectPkgs)
	}
	wantBuildFlags := []string{"-tags", "integration", "-race", "-mod=readonly"}
	if !slices.Equal(opts.buildFlags, wantBuildFlags) {
		t.Fatalf("buildFlags = %v, want %v", opts.buildFlags, wantBuildFlags)
	}
	wantGoArgs := []string{"-tags", "integration", "-v", "-race", "-buildvcs", "-mod=readonly", "-run", "TestWAL", "-count=1", "./...", "-args", "-tags=ignored", "-race"}
	if !slices.Equal(opts.goTestArgs, wantGoArgs) {
		t.Fatalf("goTestArgs = %v, want %v", opts.goTestArgs, wantGoArgs)
	}
	gotPkgs := extractPackageArgs(opts.goTestArgs)
	if !slices.Equal(gotPkgs, []string{"./..."}) {
		t.Fatalf("extractPackageArgs = %v, want [./...]", gotPkgs)
	}

	// Verify -inject=net,rand enables only net and rand.
	optsNR, err := parseTestArgs([]string{"-inject=net,rand", "./..."})
	if err != nil {
		t.Fatalf("parseTestArgs(-inject=net,rand): %v", err)
	}
	if !optsNR.injectNet || !optsNR.injectRand || optsNR.injectOS || optsNR.injectTime || optsNR.injectSched {
		t.Fatalf("expected -inject=net,rand to enable net and rand only; got %+v", optsNR)
	}

	// Verify -inject=all enables os, time, sched, net, and rand together.
	optsAll, err := parseTestArgs([]string{"-inject=all", "./..."})
	if err != nil {
		t.Fatalf("parseTestArgs(-inject=all): %v", err)
	}
	if !optsAll.injectOS || !optsAll.injectTime || !optsAll.injectSched || !optsAll.injectNet || !optsAll.injectRand {
		t.Fatalf("expected -inject=all to enable os, time, sched, net, and rand; got %+v", optsAll)
	}
	if optsAll.injectGranularity != "sync" {
		t.Fatalf("expected default injectGranularity=sync, got %q", optsAll.injectGranularity)
	}

	// Verify -inject-granularity=sync and -inject-granularity=atomic (in either flag order).
	optsSync, err := parseTestArgs([]string{"-inject=sched", "-inject-granularity=sync", "./..."})
	if err != nil {
		t.Fatalf("parseTestArgs(-inject-granularity=sync): %v", err)
	}
	if optsSync.injectGranularity != "sync" {
		t.Fatalf("injectGranularity = %q, want sync", optsSync.injectGranularity)
	}
	optsAtomic, err := parseTestArgs([]string{"-inject-granularity", "atomic", "-inject=sched", "./..."})
	if err != nil {
		t.Fatalf("parseTestArgs(-inject-granularity atomic): %v", err)
	}
	if optsAtomic.injectGranularity != "atomic" {
		t.Fatalf("injectGranularity = %q, want atomic", optsAtomic.injectGranularity)
	}
	optsAllAtomic, err := parseTestArgs([]string{"-inject=all", "-inject-granularity=atomic", "./..."})
	if err != nil {
		t.Fatalf("parseTestArgs(-inject=all -inject-granularity=atomic): %v", err)
	}
	if optsAllAtomic.injectGranularity != "atomic" {
		t.Fatalf("injectGranularity = %q, want atomic", optsAllAtomic.injectGranularity)
	}

	// Also verify `-- ./... -args -tags=ignored` stops mirroring at -args even after `--`.
	opts2, err := parseTestArgs([]string{"-inject=os", "--", "./...", "-args", "-tags=ignored"})
	if err != nil {
		t.Fatalf("parseTestArgs after --: %v", err)
	}
	if len(opts2.buildFlags) != 0 {
		t.Fatalf("expected no mirrored buildFlags after -args, got %v", opts2.buildFlags)
	}
}

func TestParseTestArgsErrors(t *testing.T) {
	cases := [][]string{
		{"-inject=bogus"},
		{"-inject=os", "-overlay=/tmp/x.json"},
		{"-inject=os", "--", "-overlay=/tmp/x.json"},
		{"-inject=os", "-test.coverprofile=c.out"},
		{"-inject=os", "--", "-test.coverprofile=c.out"},
		{"-inject=os", "-C", "sub"},
		{"-inject=os", "--", "-C", "sub"},
		{"-inject"},
		{"-inject-pkg"},
		{"-inject-granularity"},
		{"-inject=sched", "-inject-granularity=bogus"},
		{"-inject=os", "-inject-granularity=atomic"},
		{"-inject-granularity=atomic"},
		{"-dry-run=maybe"},
		{"-inject-deps=maybe"},
		{"-tags"},
		{"-inject=os", "--", "-tags"},
	}
	for _, tc := range cases {
		if _, err := parseTestArgs(tc); err == nil {
			t.Errorf("parseTestArgs(%v) expected error, got nil", tc)
		}
	}
}

func TestRunTestCLI(t *testing.T) {
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	modDir := t.TempDir()
	goMod := fmt.Sprintf(`module example.com/homuntestcli

go 1.27

require github.com/ironpark/homun v0.0.0

replace github.com/ironpark/homun => %q
`, filepath.ToSlash(root))
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	prodSrc := `package demo

import (
	"os"
	"time"
)

func WriteNow(name string) error {
	return os.WriteFile(name, []byte(time.Now().Format(time.RFC3339)), 0o644)
}
`
	if err := os.WriteFile(filepath.Join(modDir, "demo.go"), []byte(prodSrc), 0o644); err != nil {
		t.Fatalf("write demo.go: %v", err)
	}
	testSrc := `package demo_test

import (
	"testing"
	"testing/synctest"
	"time"

	"example.com/homuntestcli"
	"github.com/ironpark/homun/sim"
)

func TestCLIInjection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		disk := sim.NewDisk(sim.DiskConfig{})
		clk := sim.NewClock(sim.ClockConfig{Nodes: []sim.NodeID{"n0"}})
		defer clk.Close()
		defer sim.BindDisk(disk)()
		defer sim.BindClock(clk.Node("n0"))()

		clk.JumpWall("n0", 2*time.Hour)
		if err := demo.WriteNow("ts.txt"); err != nil {
			t.Fatalf("WriteNow: %v", err)
		}
		got, err := disk.ReadFile("ts.txt")
		if err != nil || len(got) == 0 {
			t.Fatalf("disk.ReadFile = %q err=%v", got, err)
		}
	})
}
`
	if err := os.WriteFile(filepath.Join(modDir, "demo_test.go"), []byte(testSrc), 0o644); err != nil {
		t.Fatalf("write demo_test.go: %v", err)
	}

	var dryOut, dryErr bytes.Buffer
	if err := runTestInDir([]string{"-inject=os,time", "-dry-run", "."}, modDir, &dryOut, &dryErr); err != nil {
		t.Fatalf("runTestInDir dry-run: %v\nstderr=%s", err, dryErr.String())
	}
	if !strings.Contains(dryOut.String(), "instrumented 1 file(s), 2 rewrite(s)") {
		t.Fatalf("unexpected dry-run output:\n%s", dryOut.String())
	}

	var runOut, runErr bytes.Buffer
	if err := runTestInDir([]string{"-inject=os,time", "-v", "-count=1", "./..."}, modDir, &runOut, &runErr); err != nil {
		t.Fatalf("runTestInDir exec: %v\nstdout=%s\nstderr=%s", err, runOut.String(), runErr.String())
	}
	if !strings.Contains(runOut.String(), "PASS: TestCLIInjection") {
		t.Fatalf("expected PASS: TestCLIInjection in output:\n%s", runOut.String())
	}

	// Also exercise `-inject=all` (os + time + sched together) end-to-end through runTestInDir.
	schedProd := `package demo

import "sync"

func AddConcurrent(n int) int {
	var mu sync.Mutex
	var wg sync.WaitGroup
	sum := 0
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			mu.Lock()
			sum++
			mu.Unlock()
		}()
	}
	wg.Wait()
	return sum
}
`
	if err := os.WriteFile(filepath.Join(modDir, "sched_demo.go"), []byte(schedProd), 0o644); err != nil {
		t.Fatalf("write sched_demo.go: %v", err)
	}
	schedTest := `package demo_test

import (
	"context"
	"testing"

	"example.com/homuntestcli"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

func TestCLISchedInjection(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		var got int
		sched.Run(ht, sched.Config{PCTDepth: 1}, func(ctx context.Context) {
			got = demo.AddConcurrent(3)
		})
		if got != 3 {
			ht.Fatalf("AddConcurrent(3) = %d, want 3", got)
		}
	}, homun.WithChecks(4), homun.WithSeed(7), homun.WithNoCache())
}
`
	if err := os.WriteFile(filepath.Join(modDir, "sched_demo_test.go"), []byte(schedTest), 0o644); err != nil {
		t.Fatalf("write sched_demo_test.go: %v", err)
	}

	var allOut, allErr bytes.Buffer
	if err := runTestInDir([]string{"-inject=all", "-v", "-count=1", "-race", "./..."}, modDir, &allOut, &allErr); err != nil {
		t.Fatalf("runTestInDir -inject=all: %v\nstdout=%s\nstderr=%s", err, allOut.String(), allErr.String())
	}
	if !strings.Contains(allOut.String(), "PASS: TestCLIInjection") || !strings.Contains(allOut.String(), "PASS: TestCLISchedInjection") {
		t.Fatalf("expected both tests to pass under -inject=all:\n%s", allOut.String())
	}

	// Verify -inject-granularity=atomic works end-to-end through runTestInDir.
	var atomicDryOut, atomicDryErr bytes.Buffer
	if err := runTestInDir([]string{"-inject=sched", "-inject-granularity=atomic", "-dry-run", "."}, modDir, &atomicDryOut, &atomicDryErr); err != nil {
		t.Fatalf("runTestInDir -inject-granularity=atomic -dry-run: %v\nstderr=%s", err, atomicDryErr.String())
	}
	if !strings.Contains(atomicDryOut.String(), "sched_demo.go") {
		t.Fatalf("expected sched_demo.go in dry-run output:\n%s", atomicDryOut.String())
	}
}

func TestTestFlagRegressions(t *testing.T) {
	// Quoted GOFLAGS and -test.coverprofile must be rejected.
	for _, gf := range []string{
		`'-cover'`,
		`"-overlay=x.json"`,
		`'-test.coverprofile=c.out'`,
		`-tags='a b' "-cover"`,
	} {
		t.Setenv("GOFLAGS", gf)
		var stdout, stderr bytes.Buffer
		err := runTestInDir([]string{"-inject=os", "-dry-run", "."}, t.TempDir(), &stdout, &stderr)
		if err == nil {
			t.Errorf("GOFLAGS=%s: expected error, got nil", gf)
		}
	}
	t.Setenv("GOFLAGS", "")

	// Unmatched quote falls back to strings.Fields.
	if got := splitQuotedGOFLAGS(`'-cover`); !slices.Equal(got, []string{`'-cover`}) {
		t.Fatalf("splitQuotedGOFLAGS unmatched quote = %v, want [\"'-cover\"]", got)
	}
	if got := splitQuotedGOFLAGS(`'-cover' "-tags=a b"`); !slices.Equal(got, []string{"-cover", "-tags=a b"}) {
		t.Fatalf("splitQuotedGOFLAGS quoted = %v, want [-cover -tags=a b]", got)
	}

	// -test.<flag> value flags must consume their following argument in both mirrorGoTestFlag
	// and extractPackageArgs.
	opts, err := parseTestArgs([]string{"-inject=os", "-test.run", "TestFoo", "./pkg"})
	if err != nil {
		t.Fatalf("parseTestArgs(-test.run TestFoo ./pkg): %v", err)
	}
	wantGoArgs := []string{"-test.run", "TestFoo", "./pkg"}
	if !slices.Equal(opts.goTestArgs, wantGoArgs) {
		t.Fatalf("goTestArgs = %v, want %v", opts.goTestArgs, wantGoArgs)
	}
	if gotPkgs := extractPackageArgs(opts.goTestArgs); !slices.Equal(gotPkgs, []string{"./pkg"}) {
		t.Fatalf("extractPackageArgs = %v, want [./pkg]", gotPkgs)
	}

	// Cover flags (-coverpkg, -coverprofile, -covermode=atomic) must be rejected before and after `--`.
	coverErrCases := [][]string{
		{"-inject=os", "-coverpkg=./..."},
		{"-inject=os", "-coverpkg", "./..."},
		{"-inject=os", "--", "-coverpkg=./..."},
		{"-inject=os", "-coverprofile=c.out"},
		{"-inject=os", "-coverprofile", "c.out"},
		{"-inject=os", "--", "-coverprofile=c.out"},
		{"-inject=os", "-covermode=atomic"},
		{"-inject=os", "-covermode", "atomic"},
		{"-inject=os", "--", "-covermode=atomic"},
	}
	for _, tc := range coverErrCases {
		if _, err := parseTestArgs(tc); err == nil {
			t.Errorf("parseTestArgs(%v) expected cover conflict error, got nil", tc)
		}
	}

	// `-args -cover` (both directly and after `--`) is passed to the test binary and MUST be accepted.
	for _, tc := range [][]string{
		{"-inject=os", ".", "-args", "-cover"},
		{"-inject=os", "--", ".", "-args", "-cover"},
	} {
		got, err := parseTestArgs(tc)
		if err != nil {
			t.Fatalf("parseTestArgs(%v) unexpectedly failed: %v", tc, err)
		}
		if !slices.Contains(got.goTestArgs, "-cover") {
			t.Fatalf("parseTestArgs(%v) dropped -cover after -args: %v", tc, got.goTestArgs)
		}
	}

	// Space-separated `-inject os,time` and `-inject-pkg ./a,./b`.
	spaceOpts, err := parseTestArgs([]string{"-inject", "os,time", "-inject-pkg", "./a,./b", "."})
	if err != nil {
		t.Fatalf("parseTestArgs space-separated inject flags: %v", err)
	}
	if !spaceOpts.injectOS || !spaceOpts.injectTime || spaceOpts.injectSched {
		t.Fatalf("unexpected inject targets: %+v", spaceOpts)
	}
	if !slices.Equal(spaceOpts.injectPkgs, []string{"./a", "./b"}) {
		t.Fatalf("injectPkgs = %v, want [./a ./b]", spaceOpts.injectPkgs)
	}

	// -keep-overlay preserves overlay.json on disk after dry-run completes.
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	modDir := t.TempDir()
	goMod := fmt.Sprintf("module example.com/keepov\n\ngo 1.27\n\nrequire github.com/ironpark/homun v0.0.0\n\nreplace github.com/ironpark/homun => %q\n", filepath.ToSlash(root))
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "a.go"), []byte("package keepov\nimport \"os\"\nfunc F(p string) ([]byte, error) { return os.ReadFile(p) }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	var keepOut, keepErr bytes.Buffer
	if err := runTestInDir([]string{"-inject=os", "-keep-overlay", "-dry-run", "."}, modDir, &keepOut, &keepErr); err != nil {
		t.Fatalf("runTestInDir -keep-overlay: %v\nstderr=%s", err, keepErr.String())
	}
	var overlayPath string
	for line := range strings.SplitSeq(keepOut.String(), "\n") {
		if after, ok := strings.CutPrefix(strings.TrimSpace(line), "homun test: overlay written to "); ok {
			overlayPath = strings.TrimSpace(after)
			break
		}
	}
	if overlayPath == "" {
		t.Fatalf("expected overlay: path in output:\n%s", keepOut.String())
	}
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(overlayPath)) })
	if fi, err := os.Stat(overlayPath); err != nil || fi.Size() == 0 {
		t.Fatalf("expected -keep-overlay to preserve non-empty overlay.json at %q, err=%v", overlayPath, err)
	}
}

func TestRunTestInDirHardening(t *testing.T) {
	// 1. GOFLAGS=-C must be rejected.
	t.Setenv("GOFLAGS", "-C /tmp")
	var out, errBuf bytes.Buffer
	if err := runTestInDir([]string{"-inject=os", "."}, t.TempDir(), &out, &errBuf); err == nil || !strings.Contains(err.Error(), "-C") {
		t.Fatalf("expected GOFLAGS=-C rejection, got err=%v", err)
	}
	t.Setenv("GOFLAGS", "")

	// 2. -cover=false must be accepted (both CLI and GOFLAGS).
	if _, err := parseTestArgs([]string{"-inject=os", "-cover=false", "."}); err != nil {
		t.Fatalf("expected -cover=false to be accepted, got %v", err)
	}
	if goflagsCoverEnabled("-cover=false") {
		t.Fatal("expected goflagsCoverEnabled(\"-cover=false\") == false")
	}
	if !goflagsCoverEnabled("-cover=true") || !goflagsCoverEnabled("-cover") {
		t.Fatal("expected goflagsCoverEnabled true for -cover / -cover=true")
	}

	// 3. extractPackageArgs stops at `--`.
	if pkgs := extractPackageArgs([]string{"./a", "--", "./b", "-flag"}); !slices.Equal(pkgs, []string{"./a"}) {
		t.Fatalf("extractPackageArgs after -- = %v, want [./a]", pkgs)
	}

	// 4. 0-rewrite warning emitted on non-dry-run.
	root, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	modDir := t.TempDir()
	goMod := fmt.Sprintf("module example.com/norewrite\n\ngo 1.27\n\nrequire github.com/ironpark/homun v0.0.0\n\nreplace github.com/ironpark/homun => %q\n", filepath.ToSlash(root))
	if err := os.WriteFile(filepath.Join(modDir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "p.go"), []byte("package norewrite\nfunc Add(a, b int) int { return a + b }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(modDir, "p_test.go"), []byte("package norewrite\nimport \"testing\"\nfunc TestAdd(t *testing.T) { if Add(1,2) != 3 { t.Fatal() } }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	errBuf.Reset()
	if err := runTestInDir([]string{"-inject=os", "."}, modDir, &out, &errBuf); err != nil {
		t.Fatalf("runTestInDir 0-rewrite: %v\nstderr=%s", err, errBuf.String())
	}
	if !strings.Contains(errBuf.String(), "0 rewrites applied") {
		t.Fatalf("expected 0-rewrite warning on stderr, got:\n%s", errBuf.String())
	}
}
