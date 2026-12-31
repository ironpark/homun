package overlay_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/ironpark/homun/cmd/homun/internal/overlay"
	"golang.org/x/tools/go/packages"
)

// TestTrack2SchedShimAvailability verifies that github.com/ironpark/homun/sched exports
// every runtime helper referenced by Phase 2D select lowering and atomic callee wrapping.
func TestTrack2SchedShimAvailability(t *testing.T) {
	rootDir, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	pkgs, err := packages.Load(&packages.Config{
		Mode: packages.NeedTypes | packages.NeedName,
		Dir:  rootDir,
	}, "./sched")
	if err != nil || len(pkgs) != 1 || len(pkgs[0].Errors) > 0 {
		t.Fatalf("load ./sched: err=%v pkgs=%v", err, pkgs)
	}
	scope := pkgs[0].Types.Scope()
	want := []string{
		"SelectStart",
		"SelectEnterBlock",
		"SelectAbort",
		"Active",
		"AsRecv",
		"AsSend",
		"Zero",
		"ValFor",
		"AtomicPoint",
		"Wrap0R",
		"Wrap1V",
		"Wrap1R",
		"Wrap2V",
		"Wrap2R",
		"Wrap3R",
	}
	for _, sym := range want {
		obj := scope.Lookup(sym)
		if obj == nil || !obj.Exported() {
			t.Errorf("github.com/ironpark/homun/sched is missing required exported symbol %s", sym)
		}
	}
}

func TestTrack2SelectDeterministicMultiReadyAndReplay(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/selectdet")

	prodSrc := `package selectdet

import "context"

// PickReady selects between two simultaneously ready buffered channels.
func PickReady() int {
	a := make(chan int, 1)
	b := make(chan int, 1)
	a <- 1
	b <- 2
	select {
	case v := <-a:
		return v
	case v := <-b:
		return v
	}
}

// PickClosed selects between two simultaneously closed channels.
func PickClosed() int {
	a := make(chan struct{})
	b := make(chan struct{})
	close(a)
	close(b)
	select {
	case <-a:
		return 10
	case <-b:
		return 20
	}
}

// ProduceUntilCancel continuously sends on an always-ready buffered channel until ctx is canceled.
// Must NOT starve ctx.Done() on all-zero tape because SelectStart round-robins per worker.
func ProduceUntilCancel(ctx context.Context, out chan<- int) int {
	sent := 0
	for {
		select {
		case out <- sent:
			sent++
		case <-ctx.Done():
			return sent
		}
	}
}

// DrainWithCancel runs producer + consumer + cancellation concurrently.
func DrainWithCancel(parent context.Context) int {
	ctx, cancel := context.WithCancel(parent)
	out := make(chan int, 8)
	done := make(chan int, 1)
	go func() {
		done <- ProduceUntilCancel(ctx, out)
	}()
	// Consume a few items then cancel; producer must observe ctx.Done() cleanly.
	for range 3 {
		<-out
	}
	cancel()
	// Drain any buffered items while producer exits.
	for {
		select {
		case <-out:
		case n := <-done:
			return n
		}
	}
}

// SingleCommNotLowered has only 1 comm clause so it must NOT emit SelectStart.
func SingleCommNotLowered(ch <-chan int) int {
	select {
	case v := <-ch:
		return v
	default:
		return -1
	}
}
`
	testSrc := `package selectdet_test

import (
	"context"
	"testing"

	"example.com/selectdet"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

func TestBothMultiReadyCasesExplored(t *testing.T) {
	seenBuf := map[int]bool{}
	seenClosed := map[int]bool{}
	homun.Check(t, func(ht *homun.T) {
		sched.Run(ht, sched.Config{PCTDepth: 1}, func(ctx context.Context) {
			seenBuf[selectdet.PickReady()] = true
			seenClosed[selectdet.PickClosed()] = true
		})
	}, homun.WithChecks(32), homun.WithSeed(17), homun.WithNoCache())

	if !seenBuf[1] || !seenBuf[2] {
		t.Fatalf("expected both buffered select cases {1, 2}, got %v", seenBuf)
	}
	if !seenClosed[10] || !seenClosed[20] {
		t.Fatalf("expected both closed select cases {10, 20}, got %v", seenClosed)
	}
}

func TestProducerConsumerZeroTapeNoStarvation(t *testing.T) {
	// Zero-tape & seeded runs must drain cleanly with zero sched:max_steps or sched:leak.
	homun.Check(t, func(ht *homun.T) {
		var sent int
		sched.Run(ht, sched.Config{PCTDepth: 2, MaxSteps: 500}, func(ctx context.Context) {
			sent = selectdet.DrainWithCancel(ctx)
		})
		if sent < 3 {
			ht.Fatalf("expected at least 3 sent items, got %d", sent)
		}
	}, homun.WithChecks(16), homun.WithSeed(0), homun.WithNoCache())
}

// TestBuggySecondCaseFailsDeterministically fails whenever PickReady returns 2,
// letting the outer test extract and verify strict v1: replay.
func TestBuggySecondCaseFailsDeterministically(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		var got int
		sched.Run(ht, sched.Config{PCTDepth: 1}, func(ctx context.Context) {
			got = selectdet.PickReady()
		})
		if got == 2 {
			ht.Fatalf("second-case-picked: got=%d", got)
		}
	}, homun.WithChecks(64), homun.WithSeed(99), homun.WithNoCache())
}
`
	mustWrite(t, filepath.Join(modDir, "selectdet.go"), prodSrc)
	mustWrite(t, filepath.Join(modDir, "selectdet_test.go"), testSrc)

	res, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"."},
		InjectSched: true,
		OutDir:      filepath.Join(t.TempDir(), "out"),
	})
	if err != nil {
		t.Fatalf("overlay.Build: %v", err)
	}

	// Verify rewritten source lowers multi-comm selects with SelectStart, keeps zero-extra Point,
	// and does NOT lower SingleCommNotLowered.
	rewrittenPath := res.Replaced[filepath.Join(modDir, "selectdet.go")]
	if rewrittenPath == "" {
		t.Fatalf("expected selectdet.go in Replaced map: %v", res.Replaced)
	}
	rewrittenBytes, err := os.ReadFile(rewrittenPath)
	if err != nil {
		t.Fatalf("read rewritten selectdet.go: %v", err)
	}
	rewritten := string(rewrittenBytes)
	if !strings.Contains(rewritten, ".SelectStart(2)") {
		t.Fatalf("expected lowered selects to call SelectStart(2), got:\n%s", rewritten)
	}
	singleIdx := strings.Index(rewritten, "func SingleCommNotLowered")
	if singleIdx < 0 {
		t.Fatalf("missing SingleCommNotLowered in rewritten file")
	}
	if strings.Contains(rewritten[singleIdx:], "SelectStart") {
		t.Fatalf("SingleCommNotLowered (1-comm select) must not be lowered:\n%s", rewritten[singleIdx:])
	}

	// Run passing exploration + zero-tape non-starvation tests.
	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "-run", "^(TestBothMultiReadyCasesExplored|TestProducerConsumerZeroTapeNoStarvation)$", ".")
	cmd.Dir = modDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("passing select tests failed: %v\n%s", err, string(out))
	}

	// Trigger deterministic failure and extract v1: replay token.
	failCmd := exec.Command("go", "test", "-v", "-count=1", "-overlay="+res.OverlayFile, "-run", "^TestBuggySecondCaseFailsDeterministically$", ".")
	failCmd.Dir = modDir
	failOut, failErr := failCmd.CombinedOutput()
	if failErr == nil {
		t.Fatalf("expected TestBuggySecondCaseFailsDeterministically to fail, but it passed:\n%s", string(failOut))
	}
	if !strings.Contains(string(failOut), "second-case-picked") {
		t.Fatalf("expected second-case-picked failure, got:\n%s", string(failOut))
	}
	tokenRe := regexp.MustCompile(`v1:[^\s"']+`)
	token := tokenRe.FindString(string(failOut))
	if token == "" {
		t.Fatalf("failed to find v1: replay token in failure output:\n%s", string(failOut))
	}

	// Verify strict v1: replay reproduces the exact failure every time!
	for i := range 3 {
		replayCmd := exec.Command("go", "test", "-v", "-count=1", "-overlay="+res.OverlayFile, "-run", "^TestBuggySecondCaseFailsDeterministically$", ".")
		replayCmd.Dir = modDir
		replayCmd.Env = append(os.Environ(), "HOMUN_REPLAY="+token)
		replayOut, replayErr := replayCmd.CombinedOutput()
		if replayErr == nil || !strings.Contains(string(replayOut), "second-case-picked") {
			t.Fatalf("replay attempt %d did not reproduce second-case-picked:\nerr=%v\n%s", i, replayErr, string(replayOut))
		}
	}
}

func TestTrack2SelectGoSpecEdgeCasesAndLineNumbers(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/selectedges")

	// Helper package with unexported struct type returned via channel to test zero type spelling!
	extSrc := `package ext

type secret struct{ v int }

func MakeChan(v int) chan secret {
	ch := make(chan secret, 1)
	ch <- secret{v: v}
	return ch
}

func Read(s secret) int { return s.v }
`
	mustWrite(t, filepath.Join(modDir, "ext", "ext.go"), extSrc)

	prodSrc := `package selectedges

import (
	"runtime"

	"example.com/selectedges/ext"
)

type Flag bool
type MyCh chan int

// 1. Terminating select inside value-returning functions (no default, default first, default middle, default last).
func TermNoDefault(a, b <-chan int) int {
	select {
	case v := <-a:
		return v
	case v := <-b:
		return v * 2
	}
}

func TermDefaultFirst(a, b <-chan int) int {
	select {
	default:
		return 0
	case v := <-a:
		return v
	case v := <-b:
		return v * 2
	}
}

func TermDefaultMiddle(a, b <-chan int) int {
	select {
	case v := <-a:
		return v
	default:
		return 0
	case v := <-b:
		return v * 2
	}
}

// 2. Evaluated LHS runs ONLY when its case is chosen.
func EvaluatedLHS() (arr [2]int, idxCalls int, okFlag Flag) {
	a := make(chan int, 1)
	b := make(chan int) // unbuffered, never ready
	a <- 77
	nextIdx := func() int {
		idxCalls++
		return 0
	}
	badIdx := func() int {
		panic("unchosen LHS must never be evaluated")
	}
	select {
	case arr[nextIdx()], okFlag = <-a:
	case arr[badIdx()], okFlag = <-b:
	}
	return arr, idxCalls, okFlag
}

// 3. Untyped constants (1, nil, 1<<shift), nil-channel RHS side-effect order, and blank receives.
func UntypedAndNilOrder() (order []int, gotInt uint64, gotErr error, gotShift uint64) {
	var nilCh chan int
	chInt := make(chan uint64, 1)
	chErr := make(chan error, 1)
	chShift := make(chan uint64, 1)
	shift := uint(4)

	rec := func(id int) int {
		order = append(order, id)
		return id
	}
	select {
	case nilCh <- rec(1):
	case chInt <- 1:
	case chErr <- nil:
	case chShift <- 1 << shift:
	}

	// Ensure all three untyped send forms compile & work when individually ready.
	var nilU64 chan uint64
	chInt2 := make(chan uint64, 1)
	select {
	case nilU64 <- uint64(rec(2)):
	case chInt2 <- 1:
	}
	gotInt = <-chInt2

	var nilErr chan error
	chErr2 := make(chan error, 1)
	select {
	case nilErr <- nil:
	case chErr2 <- nil:
	}
	gotErr = <-chErr2

	chShift2 := make(chan uint64, 1)
	select {
	case nilU64 <- 0:
	case chShift2 <- 1 << shift:
	}
	gotShift = <-chShift2

	// Blank receives (_ = <-ch, _, _ = <-ch, _, ok := <-ch).
	c1 := make(chan int, 1)
	c2 := make(chan int)
	c1 <- 5
	select {
	case _ = <-c1:
	case _, _ = <-c2:
	}
	c1 <- 6
	var gotOk bool
	select {
	case _, ok := <-c1:
		gotOk = ok
	case _ = <-c2:
	}
	if !gotOk {
		panic("blank comma-ok mismatch")
	}
	return order, gotInt, gotErr, gotShift
}

// 4. Control flow: unlabeled break, labeled L: select + break L, goto G fallback,
//    forward goto over select, continue in enclosing for, nested select, go inside select,
//    select inside go func.
func ControlFlow() int {
	sum := 0
	// Forward goto jumping over lowered select (must not jump over enclosing declarations).
	skip := true
	if skip {
		goto AfterSkipped
	}
	{
		c1 := make(chan int, 1)
		c2 := make(chan int)
		c1 <- 999
		select {
		case v := <-c1:
			sum += v
		case <-c2:
		}
	}
AfterSkipped:

	// Unlabeled break exits select.
	c1 := make(chan int, 1)
	c2 := make(chan int)
	c1 <- 1
	select {
	case v := <-c1:
		sum += v
		break
		sum += 100
	case <-c2:
	}

	// Labeled L: select with break L from inside nested for.
	c1 <- 2
L:
	select {
	case v := <-c1:
		for range 3 {
			sum += v
			break L
		}
		sum += 100
	case <-c2:
	}

	// Labeled G: select targeted by goto G (must fall back cleanly to raw select).
	visitedG := false
G:
	select {
	case v := <-c1:
		sum += v
	case <-c2:
	default:
		if !visitedG {
			visitedG = true
			c1 <- 3
			goto G
		}
	}

	// continue inside for { select { ... } } targets enclosing for loop.
	items := make(chan int, 2)
	items <- 4
	items <- 5
	for i := 0; i < 2; i++ {
		select {
		case v := <-items:
			sum += v
			continue
		case <-c2:
		}
		sum += 1000
	}

	// Nested select + go inside select + select inside go.
	outer := make(chan int, 1)
	inner := make(chan int, 1)
	done := make(chan int, 1)
	outer <- 10
	inner <- 20
	select {
	case a := <-outer:
		select {
		case b := <-inner:
			go func(x int) {
				d1 := make(chan int, 1)
				d2 := make(chan int)
				d1 <- x
				select {
				case r := <-d1:
					done <- r
				case <-d2:
				}
			}(a + b)
		case <-c2:
		}
	case <-c2:
	}
	sum += <-done
	return sum // 1 + 2 + 3 + 4 + 5 + 30 = 45
}

// 5. Unexported external element type & generic channel types & defined channel type.
func GenericAndUnexported() int {
	s1 := ext.MakeChan(11)
	var s2 chan int
	var got int
	select {
	case v := <-s1:
		got = ext.Read(v)
	case <-s2:
	}

	mc1 := make(MyCh, 1)
	var mc2 MyCh
	mc1 <- 22
	select {
	case v := <-mc1:
		got += v
	case <-mc2:
	}

	g1 := make(chan int, 1)
	var g2 chan int
	g1 <- 33
	got += genericSelect(g1, g2)

	gp1 := make(MyCh, 1)
	var gp2 MyCh
	gp1 <- 4
	got += genericParamSelect(gp1, gp2)

	// 0-case select {} in an unreachable branch compiles cleanly without lowering.
	if got < 0 {
		select {}
	}
	return got // 11 + 22 + 33 + 4 = 70
}

func genericSelect[T any](a, b chan T) T {
	select {
	case v := <-a:
		return v
	case v := <-b:
		return v
	}
}

func genericParamSelect[C ~chan int](a, b C) int {
	select {
	case v := <-a:
		return v
	case v := <-b:
		return v
	}
}

// 6. Exact line-number preservation via runtime.Caller(0).
func LineCheck() (chLine, bodyLine, afterLine int) {
	c1 := make(chan int, 1)
	var c2 chan int
	c1 <- 1
	getCh := func() chan int {
		_, _, l, _ := runtime.Caller(1)
		chLine = l
		return c1
	}
	select {
	case
		_ = <-getCh():
		_, _, bodyLine, _ = runtime.Caller(0)
	case <-c2:
		_, _, bodyLine, _ = runtime.Caller(0)
	}
	_, _, afterLine, _ = runtime.Caller(0)
	return chLine, bodyLine, afterLine
}
`
	testSrc := `package selectedges_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"example.com/selectedges"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

func findLine(t *testing.T, needle string) int {
	t.Helper()
	b, err := os.ReadFile("selectedges.go")
	if err != nil {
		t.Fatalf("read selectedges.go: %v", err)
	}
	for i, line := range strings.Split(string(b), "\n") {
		if strings.Contains(line, needle) {
			return i + 1
		}
	}
	t.Fatalf("needle %q not found in selectedges.go", needle)
	return 0
}

func TestSelectGoSpecEdgeCases(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		sched.Run(ht, sched.Config{PCTDepth: 1}, func(ctx context.Context) {
			c1 := make(chan int, 1)
			c2 := make(chan int)
			c1 <- 7
			if got := selectedges.TermNoDefault(c1, c2); got != 7 {
				ht.Fatalf("TermNoDefault = %d, want 7", got)
			}
			if got := selectedges.TermDefaultFirst(c2, c2); got != 0 {
				ht.Fatalf("TermDefaultFirst = %d, want 0", got)
			}
			if got := selectedges.TermDefaultMiddle(c2, c2); got != 0 {
				ht.Fatalf("TermDefaultMiddle = %d, want 0", got)
			}

			arr, idxCalls, okFlag := selectedges.EvaluatedLHS()
			if arr[0] != 77 || idxCalls != 1 || !bool(okFlag) {
				ht.Fatalf("EvaluatedLHS = arr=%v idxCalls=%d ok=%v", arr, idxCalls, okFlag)
			}

			order, gotInt, gotErr, gotShift := selectedges.UntypedAndNilOrder()
			if len(order) != 2 || order[0] != 1 || order[1] != 2 || gotInt != 1 || gotErr != nil || gotShift != 16 {
				ht.Fatalf("UntypedAndNilOrder = order=%v int=%d err=%v shift=%d", order, gotInt, gotErr, gotShift)
			}

			if got := selectedges.ControlFlow(); got != 45 {
				ht.Fatalf("ControlFlow = %d, want 45", got)
			}

			if got := selectedges.GenericAndUnexported(); got != 70 {
				ht.Fatalf("GenericAndUnexported = %d, want 70", got)
			}

			chLine, bodyLine, afterLine := selectedges.LineCheck()
			wantCh := findLine(t, "_ = <-getCh():")
			wantBody := findLine(t, "_, _, bodyLine, _ = runtime.Caller(0)")
			wantAfter := findLine(t, "_, _, afterLine, _ = runtime.Caller(0)")
			if chLine != wantCh {
				ht.Fatalf("chLine = %d, want %d", chLine, wantCh)
			}
			if bodyLine != wantBody {
				ht.Fatalf("bodyLine = %d, want %d", bodyLine, wantBody)
			}
			if afterLine != wantAfter {
				ht.Fatalf("afterLine = %d, want %d", afterLine, wantAfter)
			}
		})
	}, homun.WithChecks(8), homun.WithSeed(42), homun.WithNoCache())
}
`
	mustWrite(t, filepath.Join(modDir, "selectedges.go"), prodSrc)
	mustWrite(t, filepath.Join(modDir, "selectedges_test.go"), testSrc)

	res, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"."},
		InjectSched: true,
		OutDir:      filepath.Join(t.TempDir(), "out"),
	})
	if err != nil {
		t.Fatalf("overlay.Build: %v", err)
	}

	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, ".")
	cmd.Dir = modDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("edge case select tests failed: %v\n%s", err, string(out))
	}
}

func TestTrack2AtomicGranularityRaceAndReplay(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/atomicrace")

	// Lock-free lost-update bug using ONLY sync/atomic (no sync.Mutex or channels between Load and Store!).
	prodSrc := `package atomicrace

import (
	"sync"
	"sync/atomic"
)

func LostUpdateCounter() int64 {
	var cnt atomic.Int64
	var wg sync.WaitGroup
	wg.Add(2)
	for range 2 {
		go func() {
			defer wg.Done()
			v := cnt.Load()
			cnt.Store(v + 1)
		}()
	}
	wg.Wait()
	return cnt.Load()
}
`
	testSrc := `package atomicrace_test

import (
	"context"
	"testing"

	"example.com/atomicrace"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

func TestLostUpdateRace(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		var got int64
		sched.Run(ht, sched.Config{PCTDepth: 2, MaxSteps: 64}, func(ctx context.Context) {
			got = atomicrace.LostUpdateCounter()
		})
		if got != 2 {
			ht.Fatalf("atomic-lost-update: got=%d want=2", got)
		}
	}, homun.WithChecks(256), homun.WithSeed(42), homun.WithNoCache())
}
`
	mustWrite(t, filepath.Join(modDir, "atomicrace.go"), prodSrc)
	mustWrite(t, filepath.Join(modDir, "atomicrace_test.go"), testSrc)

	// 1. Default granularity ("sync") must NOT wrap sync/atomic calls.
	syncRes, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"."},
		InjectSched: true,
		Granularity: "sync",
		OutDir:      filepath.Join(t.TempDir(), "out-sync"),
	})
	if err != nil {
		t.Fatalf("overlay.Build(sync): %v", err)
	}
	syncRewritten, err := os.ReadFile(syncRes.Replaced[filepath.Join(modDir, "atomicrace.go")])
	if err != nil {
		t.Fatalf("read sync rewritten: %v", err)
	}
	if strings.Contains(string(syncRewritten), ".Wrap0R(") || strings.Contains(string(syncRewritten), ".Wrap1V(") {
		t.Fatalf("sync granularity must not wrap atomic calls:\n%s", string(syncRewritten))
	}

	// 2. Atomic granularity ("atomic") MUST wrap sync/atomic calls and catch the lost update deterministically!
	atomicRes, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"."},
		InjectSched: true,
		Granularity: "atomic",
		OutDir:      filepath.Join(t.TempDir(), "out-atomic"),
	})
	if err != nil {
		t.Fatalf("overlay.Build(atomic): %v", err)
	}
	atomicRewritten, err := os.ReadFile(atomicRes.Replaced[filepath.Join(modDir, "atomicrace.go")])
	if err != nil {
		t.Fatalf("read atomic rewritten: %v", err)
	}
	if !strings.Contains(string(atomicRewritten), ".Wrap0R(cnt.Load)()") || !strings.Contains(string(atomicRewritten), ".Wrap1V(cnt.Store)(") {
		t.Fatalf("expected Wrap0R/Wrap1V callee wrappers in rewritten file:\n%s", string(atomicRewritten))
	}

	failCmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+atomicRes.OverlayFile, ".")
	failCmd.Dir = modDir
	failOut, failErr := failCmd.CombinedOutput()
	if failErr == nil {
		t.Fatalf("expected TestLostUpdateRace to catch lost update under -inject-granularity=atomic, but it passed:\n%s", string(failOut))
	}
	if !strings.Contains(string(failOut), "atomic-lost-update: got=1 want=2") {
		t.Fatalf("expected atomic-lost-update failure, got:\n%s", string(failOut))
	}
	tokenRe := regexp.MustCompile(`v1:[^\s"']+`)
	token := tokenRe.FindString(string(failOut))
	if token == "" {
		t.Fatalf("expected v1: replay token in failure output:\n%s", string(failOut))
	}

	// Verify strict v1: replay reproduces the exact atomic lost-update failure!
	for i := range 3 {
		replayCmd := exec.Command("go", "test", "-v", "-count=1", "-overlay="+atomicRes.OverlayFile, ".")
		replayCmd.Dir = modDir
		replayCmd.Env = append(os.Environ(), "HOMUN_REPLAY="+token)
		replayOut, replayErr := replayCmd.CombinedOutput()
		if replayErr == nil || !strings.Contains(string(replayOut), "atomic-lost-update: got=1 want=2") {
			t.Fatalf("replay attempt %d did not reproduce atomic-lost-update:\nerr=%v\n%s", i, replayErr, string(replayOut))
		}
	}

	// 3. Validate invalid Granularity options.
	if _, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"."},
		InjectOS:    true,
		Granularity: "atomic",
		OutDir:      filepath.Join(t.TempDir(), "out-err1"),
	}); err == nil || !strings.Contains(err.Error(), "requires InjectSched") {
		t.Fatalf("expected error for Granularity=atomic without InjectSched, got: %v", err)
	}
	if _, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"."},
		InjectSched: true,
		Granularity: "bogus",
		OutDir:      filepath.Join(t.TempDir(), "out-err2"),
	}); err == nil || !strings.Contains(err.Error(), "unknown Granularity") {
		t.Fatalf("expected error for unknown Granularity, got: %v", err)
	}

	// Dot import of "sync/atomic" must be rejected under Granularity=atomic.
	dotDir := t.TempDir()
	writeGoMod(t, dotDir, "example.com/dotatomic")
	mustWrite(t, filepath.Join(dotDir, "dot.go"), `package dotatomic
import . "sync/atomic"
func Inc(x *Int64) int64 { return x.Add(1) }
`)
	if _, err := overlay.Build(overlay.Options{
		Dir:         dotDir,
		Packages:    []string{"."},
		InjectSched: true,
		Granularity: "atomic",
		OutDir:      filepath.Join(t.TempDir(), "out-dot"),
	}); err == nil || !strings.Contains(err.Error(), `dot import of "sync/atomic"`) {
		t.Fatalf("expected dot-import error for sync/atomic, got: %v", err)
	}
}

func TestTrack2AtomicGranularityAllTypesSpinWaitAndBoundary(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/atomicall")

	prodSrc := `package atomicall

import (
	"sync"
	"sync/atomic"
)

type Item struct {
	Label string
}

type EmbeddedCounter struct {
	atomic.Int64
}

var initFlag atomic.Bool

func init() {
	initFlag.Store(true)
}

//go:nosplit
func nosplitLoad(x *atomic.Int64) int64 {
	return x.Load()
}

// ExerciseAllTypes exercises atomic.Bool, Int64, Pointer[T], Value, package-level funcs,
// method values, method expressions, embedded atomics, chained atomics, and external handles.
func ExerciseAllTypes(extCounter *atomic.Int64, extPtr *atomic.Pointer[Item]) int64 {
	var b atomic.Bool
	b.Store(true)
	if !b.Load() || !b.Swap(false) || !b.CompareAndSwap(false, true) {
		panic("atomic.Bool mismatch")
	}

	// Method value & method expression.
	loadFn := extCounter.Load
	storeFn := extCounter.Store
	storeFn(10)
	if loadFn() != 10 {
		panic("method value mismatch")
	}
	if (*atomic.Int64).Add(extCounter, 5) != 15 {
		panic("method expression Add mismatch")
	}
	if !(*atomic.Int64).CompareAndSwap(extCounter, 15, 20) {
		panic("method expression CAS mismatch")
	}

	// Package-level functions (Wrap1R, Wrap2V, Wrap2R, Wrap3R).
	var raw int64
	atomic.StoreInt64(&raw, 4)
	atomic.AddInt64(&raw, 6)
	if !atomic.CompareAndSwapInt64(&raw, 10, 12) {
		panic("pkg CAS mismatch")
	}
	if atomic.LoadInt64(&raw) != 12 {
		panic("pkg Load mismatch")
	}

	// atomic.Pointer[Item] across package boundary + chained atomic.Pointer[atomic.Int64].
	it := &Item{Label: "ok"}
	extPtr.Store(it)
	if extPtr.Load() != it {
		panic("atomic.Pointer mismatch")
	}
	var nested atomic.Pointer[atomic.Int64]
	nested.Store(extCounter)
	nested.Load().Add(3) // 20 + 3 = 23

	// atomic.Value.
	var val atomic.Value
	val.Store("hello")
	if val.Load() != "hello" {
		panic("atomic.Value mismatch")
	}

	// Embedded atomic.Int64.
	var emb EmbeddedCounter
	emb.Add(7)

	// Chained atomic inside channel send (*chPtr.Load() <- 9).
	ch := make(chan int64, 1)
	var chPtr atomic.Pointer[chan int64]
	chPtr.Store(&ch)
	*chPtr.Load() <- 9
	fromCh := <-ch

	// Verify init() ran and nosplit helper works.
	if !initFlag.Load() || nosplitLoad(extCounter) != 23 {
		panic("init/nosplit mismatch")
	}
	return extCounter.Load() + raw + emb.Load() + fromCh // 23 + 12 + 7 + 9 = 51
}

// SpinWaitMustNotLivelock starts a high-priority spinner waiting on an atomic.Bool while a
// second goroutine sets it. AtomicPoint demotes after 16 consecutive atomic spins so this
// completes cleanly under sched.Run!
func SpinWaitMustNotLivelock() int64 {
	var ready atomic.Bool
	var result atomic.Int64
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for !ready.Load() {
		}
		result.Store(42)
	}()
	go func() {
		defer wg.Done()
		ready.Store(true)
	}()
	wg.Wait()
	return result.Load()
}
`
	testSrc := `package atomicall_test

import (
	"context"
	"sync/atomic"
	"testing"

	"example.com/atomicall"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

func TestAtomicAllTypesBoundaryAndSpinWait(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		var sum, spin int64
		var extCounter atomic.Int64
		var extPtr atomic.Pointer[atomicall.Item]
		sched.Run(ht, sched.Config{PCTDepth: 2, MaxSteps: 1000}, func(ctx context.Context) {
			sum = atomicall.ExerciseAllTypes(&extCounter, &extPtr)
			spin = atomicall.SpinWaitMustNotLivelock()
		})
		if sum != 51 {
			ht.Fatalf("ExerciseAllTypes = %d, want 51", sum)
		}
		if extCounter.Load() != 23 || extPtr.Load() == nil || extPtr.Load().Label != "ok" {
			ht.Fatalf("external atomic boundary mismatch: counter=%d ptr=%v", extCounter.Load(), extPtr.Load())
		}
		if spin != 42 {
			ht.Fatalf("SpinWaitMustNotLivelock = %d, want 42", spin)
		}
	}, homun.WithChecks(16), homun.WithSeed(7), homun.WithNoCache())
}
`
	mustWrite(t, filepath.Join(modDir, "atomicall.go"), prodSrc)
	mustWrite(t, filepath.Join(modDir, "atomicall_test.go"), testSrc)

	res, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"."},
		InjectSched: true,
		Granularity: "atomic",
		OutDir:      filepath.Join(t.TempDir(), "out"),
	})
	if err != nil {
		t.Fatalf("overlay.Build: %v", err)
	}

	// Verify init() and //go:nosplit functions were NOT wrapped with Wrap*.
	rewrittenBytes, err := os.ReadFile(res.Replaced[filepath.Join(modDir, "atomicall.go")])
	if err != nil {
		t.Fatalf("read rewritten atomicall.go: %v", err)
	}
	rewritten := string(rewrittenBytes)
	initStart := strings.Index(rewritten, "func init()")
	nosplitEnd := strings.Index(rewritten, "func ExerciseAllTypes")
	if initStart < 0 || nosplitEnd < 0 || initStart >= nosplitEnd {
		t.Fatalf("unexpected function layout in rewritten atomicall.go")
	}
	if strings.Contains(rewritten[initStart:nosplitEnd], ".Wrap") {
		t.Fatalf("init() and //go:nosplit functions must not be atomic-wrapped:\n%s", rewritten[initStart:nosplitEnd])
	}

	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, ".")
	cmd.Dir = modDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("atomic all-types + spin-wait test failed: %v\n%s", err, string(out))
	}
}

func TestTrack2SelectDuplicateAliasOver16ShadowingUnboundAndControlFlow(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/selectdeep")

	prodSrc := `package selectdeep

import "sync"

type ChanA chan int
type ChanB chan int

// 1. Blocking select on duplicate recv/send channels and distinct defined channel types
// aliasing the same underlying channel.
func DuplicateAndAliasedSelect() (int, int) {
	ch := make(chan int)
	var a ChanA = ch
	var b ChanB = ch

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ch <- 10
		ch <- 20
	}()

	// Duplicate recv cases on same channel via distinct defined channel types A & B.
	firstChoice := 0
	select {
	case v := <-a:
		firstChoice = 100 + v
	case v := <-b:
		firstChoice = 200 + v
	}

	// Duplicate recv cases on identical channel variable.
	secondChoice := 0
	select {
	case v := <-ch:
		secondChoice = 100 + v
	case v := <-ch:
		secondChoice = 200 + v
	}
	wg.Wait()
	return firstChoice, secondChoice
}

// Blocking duplicate send on same unbuffered channel.
func DuplicateSendSelect() int {
	ch := make(chan int)
	done := make(chan int, 1)
	go func() {
		done <- <-ch
	}()
	select {
	case ch <- 1:
	case ch <- 2:
	}
	return <-done
}

// 2. >16 comm clauses (20 cases) in a blocking select (exercises heap slice allocation).
func Over16Select(readyIdx int) int {
	var chs [20]chan int
	for i := range chs {
		chs[i] = make(chan int)
	}
	go func() {
		chs[readyIdx] <- 1000 + readyIdx
	}()
	select {
	case v := <-chs[0]:
		return v
	case v := <-chs[1]:
		return v
	case v := <-chs[2]:
		return v
	case v := <-chs[3]:
		return v
	case v := <-chs[4]:
		return v
	case v := <-chs[5]:
		return v
	case v := <-chs[6]:
		return v
	case v := <-chs[7]:
		return v
	case v := <-chs[8]:
		return v
	case v := <-chs[9]:
		return v
	case v := <-chs[10]:
		return v
	case v := <-chs[11]:
		return v
	case v := <-chs[12]:
		return v
	case v := <-chs[13]:
		return v
	case v := <-chs[14]:
		return v
	case v := <-chs[15]:
		return v
	case v := <-chs[16]:
		return v
	case v := <-chs[17]:
		return v
	case v := <-chs[18]:
		return v
	case v := <-chs[19]:
		return v
	}
}

// 3. Predeclared identifier shadowing (bool, true, false, nil, int) around a lowered select.
func ShadowedPredeclared(c1, c2 chan string) string {
	type bool int
	type int string
	true := bool(1)
	false := bool(0)
	nil := int("shadow-nil")
	_ = true
	_ = false
	_ = nil

	var out string
	select {
	case v, ok := <-c1:
		if ok {
			out = v
		}
	case v := <-c2:
		out = v
	}
	return out
}

// 4. Labeled break (Outer: for { L: select { ... } }, L: select with default),
// empty same-line clauses, and nested select in channel expression.
func LabeledAndNestedControlFlow() int {
	c1 := make(chan int, 2)
	c2 := make(chan int, 2)
	c1 <- 1
	c2 <- 2

	sum := 0
	iters := 0
Outer:
	for {
		iters++
	L:
		select {
		case v := <-c1:
			sum += v
			break L
		case v := <-c2:
			sum += v
			break Outer
		}
		if iters > 5 {
			break
		}
	}

	// L: select with default and labeled break inside both comm case and default.
	var emptyCh1, emptyCh2 chan int
LDef:
	select {
	case <-emptyCh1:
		sum += 100
		break LDef
	case <-emptyCh2:
		sum += 200
	default:
		sum += 7
		break LDef
	}

	// Empty same-line clauses.
	ready := make(chan int, 1)
	ready <- 1
	var never chan int
	select {
	case <-ready: case <-never:
	}

	// Nested select inside a channel expression (IIFE returning chan int).
	inner1 := make(chan int, 1)
	inner1 <- 55
	var inner2 chan int
	outerGot := 0
	select {
	case v := <-func() chan int {
		select {
		case x := <-inner1:
			r := make(chan int, 1)
			r <- x
			return r
		case <-inner2:
			return inner2
		}
	}():
		outerGot = v
	case <-never:
	}
	return sum + outerGot
}
`
	testSrc := `package selectdeep_test

import (
	"context"
	"os"
	"testing"

	"example.com/selectdeep"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

func TestSelectDeepSemanticsAndUnbound(t *testing.T) {
	// Unbound execution OUTSIDE sched.Run exercises the native else branch of lowered selects!
	c1 := make(chan string, 1)
	var c2 chan string
	c1 <- "unbound-ok"
	if got := selectdeep.ShadowedPredeclared(c1, c2); got != "unbound-ok" {
		t.Fatalf("unbound ShadowedPredeclared = %q, want unbound-ok", got)
	}
	if got := selectdeep.Over16Select(18); got != 1018 {
		t.Fatalf("unbound Over16Select(18) = %d, want 1018", got)
	}
	if got := selectdeep.DuplicateSendSelect(); got != 1 && got != 2 {
		t.Fatalf("unbound DuplicateSendSelect = %d, want 1 or 2", got)
	}
	if got := selectdeep.LabeledAndNestedControlFlow(); got < 62 {
		t.Fatalf("unbound LabeledAndNestedControlFlow = %d", got)
	}

	// Under sched.Run: verify all constructs execute cleanly under -race.
	homun.Check(t, func(ht *homun.T) {
		sched.Run(ht, sched.Config{PCTDepth: 2, MaxSteps: 200}, func(ctx context.Context) {
			a, b := selectdeep.DuplicateAndAliasedSelect()
			if (a != 110 && a != 210) || (b != 120 && b != 220) {
				ht.Fatalf("unexpected DuplicateAndAliasedSelect = (%d, %d)", a, b)
			}
			if got := selectdeep.DuplicateSendSelect(); got != 1 && got != 2 {
				ht.Fatalf("unexpected DuplicateSendSelect = %d", got)
			}
			if got := selectdeep.Over16Select(19); got != 1019 {
				ht.Fatalf("Over16Select(19) = %d, want 1019", got)
			}
			sc1 := make(chan string, 1)
			var sc2 chan string
			sc1 <- "sched-ok"
			if got := selectdeep.ShadowedPredeclared(sc1, sc2); got != "sched-ok" {
				ht.Fatalf("ShadowedPredeclared = %q", got)
			}
			if got := selectdeep.LabeledAndNestedControlFlow(); got != 64 && got != 65 {
				// sum is either (1+2+7)=10 or (2+7)=9 depending on which case ran first, + 55 = 65 or 64.
				ht.Fatalf("LabeledAndNestedControlFlow = %d, want 64 or 65", got)
			}
		})
	}, homun.WithChecks(16), homun.WithSeed(101), homun.WithNoCache())
}

func TestSelectDuplicateAliasReplayDeterminism(t *testing.T) {
	if os.Getenv("RUN_DUP_BUG") != "1" {
		t.Skip("only run in replay sub-invocation")
	}
	homun.Check(t, func(ht *homun.T) {
		var a, b, send int
		sched.Run(ht, sched.Config{PCTDepth: 2, MaxSteps: 200}, func(ctx context.Context) {
			a, b = selectdeep.DuplicateAndAliasedSelect()
			send = selectdeep.DuplicateSendSelect()
		})
		if a == 210 && b == 120 && send == 2 {
			ht.Fatalf("dup-alias-bug: a=%d b=%d send=%d", a, b, send)
		}
	}, homun.WithChecks(200), homun.WithSeed(7), homun.WithNoCache())
}
`
	mustWrite(t, filepath.Join(modDir, "selectdeep.go"), prodSrc)
	mustWrite(t, filepath.Join(modDir, "selectdeep_test.go"), testSrc)

	res, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"."},
		InjectSched: true,
		OutDir:      filepath.Join(t.TempDir(), "out"),
	})
	if err != nil {
		t.Fatalf("overlay.Build: %v", err)
	}

	// 1. Passing semantics & unbound native-else tests under -race.
	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-run", "^TestSelectDeepSemanticsAndUnbound$", "-overlay="+res.OverlayFile, ".")
	cmd.Dir = modDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("TestSelectDeepSemanticsAndUnbound failed: %v\n%s", err, string(out))
	}

	// 2. Discover duplicate/alias blocking-select branch combination and verify strict v1: replay 3x!
	failCmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-run", "^TestSelectDuplicateAliasReplayDeterminism$", "-overlay="+res.OverlayFile, ".")
	failCmd.Dir = modDir
	failCmd.Env = append(os.Environ(), "RUN_DUP_BUG=1")
	failOut, failErr := failCmd.CombinedOutput()
	if failErr == nil || !strings.Contains(string(failOut), "dup-alias-bug: a=210 b=120 send=2") {
		t.Fatalf("expected dup-alias-bug failure, err=%v\n%s", failErr, string(failOut))
	}
	tokenRe := regexp.MustCompile(`v1:[^\s"']+`)
	token := tokenRe.FindString(string(failOut))
	if token == "" {
		t.Fatalf("expected v1: replay token in output:\n%s", string(failOut))
	}
	for i := range 3 {
		repCmd := exec.Command("go", "test", "-v", "-count=1", "-run", "^TestSelectDuplicateAliasReplayDeterminism$", "-overlay="+res.OverlayFile, ".")
		repCmd.Dir = modDir
		repCmd.Env = append(os.Environ(), "RUN_DUP_BUG=1", "HOMUN_REPLAY="+token)
		repOut, repErr := repCmd.CombinedOutput()
		if repErr == nil || !strings.Contains(string(repOut), "dup-alias-bug: a=210 b=120 send=2") {
			t.Fatalf("replay #%d failed to reproduce dup-alias-bug: err=%v\n%s", i+1, repErr, string(repOut))
		}
	}
}

func TestTrack2AtomicShadowingGoSelectAndGo123Methods(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/atomicextra")

	prodSrc := `package atomicextra

import (
	"sync"
	"sync/atomic"
	"unsafe"
)

type fakeAtomic struct{ v int64 }

func (f *fakeAtomic) Load() int64     { return f.v }
func (f *fakeAtomic) Store(v int64)   { f.v = v }

// ShadowedAtomicAndUserStruct must NOT wrap user struct or shadowed local "atomic".
func ShadowedAtomicAndUserStruct() int64 {
	atomic := &fakeAtomic{}
	atomic.Store(99)
	return atomic.Load()
}

// ExerciseGo123AndComposites tests Go 1.23+ And/Or, Pointer[T].CAS/Swap, Value.CAS/Swap,
// unsafe.Pointer funcs, and atomic calls inside go arguments & select operands.
func ExerciseGo123AndComposites() int64 {
	var i64 atomic.Int64
	i64.Store(0b1100)
	if old := i64.Or(0b0011); old != 0b1100 {
		panic("Int64.Or mismatch")
	}
	if old := i64.And(0b1010); old != 0b1111 {
		panic("Int64.And mismatch")
	}
	if i64.Load() != 0b1010 {
		panic("Int64 after And mismatch")
	}

	// Pointer[T].CompareAndSwap & Swap.
	a, b, c := 1, 2, 3
	var gp atomic.Pointer[int]
	gp.Store(&a)
	if !gp.CompareAndSwap(&a, &b) {
		panic("Pointer.CAS mismatch")
	}
	if prev := gp.Swap(&c); prev != &b || gp.Load() != &c {
		panic("Pointer.Swap mismatch")
	}

	// Value.CompareAndSwap & Swap.
	var val atomic.Value
	val.Store("v1")
	if !val.CompareAndSwap("v1", "v2") {
		panic("Value.CAS mismatch")
	}
	if prev := val.Swap("v3"); prev != "v2" || val.Load() != "v3" {
		panic("Value.Swap mismatch")
	}

	// Package-level *Pointer funcs.
	var raw unsafe.Pointer
	atomic.StorePointer(&raw, unsafe.Pointer(&a))
	if atomic.LoadPointer(&raw) != unsafe.Pointer(&a) {
		panic("LoadPointer mismatch")
	}
	if !atomic.CompareAndSwapPointer(&raw, unsafe.Pointer(&a), unsafe.Pointer(&b)) {
		panic("CASPointer mismatch")
	}
	if prev := atomic.SwapPointer(&raw, unsafe.Pointer(&c)); prev != unsafe.Pointer(&b) {
		panic("SwapPointer mismatch")
	}
	if *(*int)(atomic.LoadPointer(&raw)) != 3 {
		panic("final LoadPointer mismatch")
	}

	// Atomic inside go arguments and select operands.
	var goRes atomic.Int64
	var wg sync.WaitGroup
	wg.Add(1)
	go func(x int64) {
		defer wg.Done()
		goRes.Store(x)
	}(i64.Load())
	wg.Wait()

	ch1 := make(chan int64, 1)
	var ch2 chan int64
	select {
	case ch1 <- goRes.Load():
	case ch2 <- 0:
	}
	return <-ch1 + int64(*gp.Load()) // 10 + 3 = 13
}
`
	testSrc := `package atomicextra_test

import (
	"context"
	"testing"

	"example.com/atomicextra"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

func TestAtomicExtra(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		sched.Run(ht, sched.Config{PCTDepth: 2, MaxSteps: 300}, func(ctx context.Context) {
			if got := atomicextra.ShadowedAtomicAndUserStruct(); got != 99 {
				ht.Fatalf("ShadowedAtomicAndUserStruct = %d, want 99", got)
			}
			if got := atomicextra.ExerciseGo123AndComposites(); got != 13 {
				ht.Fatalf("ExerciseGo123AndComposites = %d, want 13", got)
			}
		})
	}, homun.WithChecks(8), homun.WithSeed(19), homun.WithNoCache())
}
`
	mustWrite(t, filepath.Join(modDir, "atomicextra.go"), prodSrc)
	mustWrite(t, filepath.Join(modDir, "atomicextra_test.go"), testSrc)

	res, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"."},
		InjectSched: true,
		Granularity: "atomic",
		OutDir:      filepath.Join(t.TempDir(), "out"),
	})
	if err != nil {
		t.Fatalf("overlay.Build: %v", err)
	}

	rewrittenBytes, err := os.ReadFile(res.Replaced[filepath.Join(modDir, "atomicextra.go")])
	if err != nil {
		t.Fatalf("read rewritten atomicextra.go: %v", err)
	}
	rewritten := string(rewrittenBytes)
	shadowStart := strings.Index(rewritten, "func ShadowedAtomicAndUserStruct")
	exStart := strings.Index(rewritten, "func ExerciseGo123AndComposites")
	if shadowStart < 0 || exStart < 0 || shadowStart >= exStart {
		t.Fatalf("unexpected function layout:\n%s", rewritten)
	}
	if strings.Contains(rewritten[shadowStart:exStart], ".Wrap") {
		t.Fatalf("shadowed local atomic / user struct must NOT be wrapped:\n%s", rewritten[shadowStart:exStart])
	}
	for _, wantWrap := range []string{"i64.Or", "i64.And", "gp.CompareAndSwap", "gp.Swap", "val.CompareAndSwap", "val.Swap", "atomic.LoadPointer", "atomic.StorePointer", "atomic.SwapPointer", "atomic.CompareAndSwapPointer"} {
		if !strings.Contains(rewritten[exStart:], "("+wantWrap+")") {
			t.Fatalf("expected atomic wrapper around %s in:\n%s", wantWrap, rewritten[exStart:])
		}
	}

	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, ".")
	cmd.Dir = modDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("TestAtomicExtra failed: %v\n%s", err, string(out))
	}
}
