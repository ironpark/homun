package overlay_test

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/ironpark/homun/cmd/homun/internal/overlay"
)

func TestOverlaySchedE2EUnmodifiedStdlibConcurrency(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/schedpoc")

	// Unmodified production Go code importing ONLY stdlib ("context", "runtime", "sync", "sync/atomic").
	// ZERO homun or sched imports!
	bankSrc := `package bank

import (
	"context"
	"runtime"
	"sync"
	"sync/atomic"
)

// Account embeds sync.Mutex directly (testing embedded field name fidelity under -inject=sched).
type Account struct {
	sync.Mutex
	balance int
	paid    atomic.Int32
}

func NewAccount(initial int) *Account {
	return &Account{balance: initial}
}

// WithdrawBuggy has a classic TOCTOU check-then-act race (releases Mutex between check and debit).
func (a *Account) WithdrawBuggy(amount int) {
	a.Mutex.Lock()
	cur := a.balance
	a.Mutex.Unlock()

	runtime.Gosched()

	if cur >= amount {
		a.Lock()
		a.balance -= amount
		a.Unlock()
		a.paid.Add(1)
	}
}

func (a *Account) RunConcurrentWithdrawals(n, amount int) (int, int32) {
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func(amt int) {
			defer wg.Done()
			a.WithdrawBuggy(amt)
		}(amount)
	}
	wg.Wait()
	return a.balance, a.paid.Load()
}

// DeadlockABBA has a classic two-goroutine AB-BA mutex lock-order inversion using stdlib sync.Mutex & go.
func DeadlockABBA() {
	var muA, muB sync.Mutex
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		muA.Lock()
		defer muA.Unlock()
		muB.Lock()
		defer muB.Unlock()
	}()
	go func() {
		defer wg.Done()
		muB.Lock()
		defer muB.Unlock()
		muA.Lock()
		defer muA.Unlock()
	}()
	wg.Wait()
}

type helper struct {
	add int64
}

func (h *helper) sendSum(out chan<- int64, a, b int64) {
	out <- a + b + h.add
}

func makeTriple(out chan<- int64) (chan<- int64, int64, int64) { return out, 3, 4 }

func consumePair(out chan<- int64, a, b int64) {
	out <- a * b
}

// Pipeline exercises:
// - method-value go h.sendSum(ch, x, y) (parent evaluation of receiver & args!)
// - multi-value go consumePair(ch, makePair())
// - untyped constant & nil channel sends (ch <- 0, ptrCh <- nil)
// - <-ch, v, ok := <-ch, for v := range ch, select, sync.OnceValue, context.AfterFunc
func Pipeline(ctx context.Context) int64 {
	getBase := sync.OnceValue(func() int64 { return 10 })
	h := &helper{add: getBase()}

	ch := make(chan int64, 4)
	ptrCh := make(chan *int, 1)
	var wg sync.WaitGroup

	// Hoisted method value with mutable variable mutated right after go!
	x := int64(5)
	wg.Add(1)
	go func() {
		defer wg.Done()
		h.sendSum(ch, 1, 2)
	}()
	// Method value direct go call: x must be evaluated as 5 in parent, NOT 999!
	go h.sendSum(ch, x, 0)
	x = 999

	// Multi-value tuple expansion in go statement.
	go consumePair(makeTriple(ch))

	// Untyped constant and nil channel sends.
	go func() {
		ch <- 0
		ptrCh <- nil
	}()

	wg.Wait()
	if p := <-ptrCh; p != nil {
		panic("expected nil ptr")
	}

	var sum int64
	for range 4 {
		v, ok := <-ch
		if !ok {
			panic("unexpected closed ch")
		}
		sum += v
	}

	// Select + range over channel + context.AfterFunc.
	stream := make(chan int64, 2)
	stream <- 1
	stream <- 2
	close(stream)
	for v := range stream {
		sum += v
	}

	selCh := make(chan int64, 1)
	selCh <- 7
	select {
	case v := <-selCh:
		sum += v
	default:
	}

	var afterRan atomic.Bool
	context.AfterFunc(ctx, func() {
		afterRan.Store(true)
	})
	_ = &afterRan
	return sum
}
`
	mustWrite(t, filepath.Join(modDir, "bank.go"), bankSrc)

	testSrc := `package bank_test

import (
	"context"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"testing"

	"example.com/schedpoc"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

var tokRe = regexp.MustCompile("v1:[0-9a-f]+:[0-9]+:[0-9a-f]+:[0-9a-f]*")

func runSubFail(t *testing.T, prop func(*homun.T), opts ...homun.Option) (string, string) {
	t.Helper()
	if os.Getenv("SCHED_E2E_SUB") == "1" {
		if tok := os.Getenv("SCHED_E2E_REPLAY"); tok != "" {
			homun.Replay(t, tok, prop, homun.WithPropID(t.Name()))
			return "", ""
		}
		homun.Check(t, prop, append([]homun.Option{homun.WithPropID(t.Name()), homun.WithNoCache()}, opts...)...)
		return "", ""
	}
	cmd := exec.Command(os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
	cmd.Env = append(os.Environ(), "SCHED_E2E_SUB=1")
	out, err := cmd.CombinedOutput()
	rep := string(out)
	if err == nil {
		t.Fatalf("expected failure, got pass:\n%s", rep)
	}
	tok := tokRe.FindString(rep)
	if tok == "" {
		t.Fatalf("missing replay token:\n%s", rep)
	}
	return rep, tok
}

func TestUnmodifiedBankTOCTOURaceCaughtAndReplayed(t *testing.T) {
	prop := func(ht *homun.T) {
		var bal int
		var paid int32
		sched.Run(ht, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			acc := bank.NewAccount(100)
			bal, paid = acc.RunConcurrentWithdrawals(2, 80)
		})
		if bal < 0 || paid > 1 {
			ht.FailureID("bank:double_spend")
			ht.Fatalf("unmodified stdlib TOCTOU caught: bal=%d paid=%d", bal, paid)
		}
	}
	rep, tok := runSubFail(t, prop, homun.WithSeed(42), homun.WithChecks(64))
	if os.Getenv("SCHED_E2E_SUB") == "1" {
		return
	}
	if !strings.Contains(rep, "unmodified stdlib TOCTOU caught") {
		t.Fatalf("unexpected report:\n%s", rep)
	}
	// Strict 3x replay!
	for i := range 3 {
		cmd := exec.Command(os.Args[0], "-test.run=^"+regexp.QuoteMeta(t.Name())+"$", "-test.v")
		cmd.Env = append(os.Environ(), "SCHED_E2E_SUB=1", "SCHED_E2E_REPLAY="+tok)
		out, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(out), "unmodified stdlib TOCTOU caught") {
			t.Fatalf("replay #%d failed to reproduce:\n%s", i+1, string(out))
		}
	}
}

func TestUnmodifiedABBADeadlockCaughtImmediately(t *testing.T) {
	prop := func(ht *homun.T) {
		sched.Run(ht, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			bank.DeadlockABBA()
		})
	}
	rep, _ := runSubFail(t, prop, homun.WithSeed(7), homun.WithChecks(64))
	if os.Getenv("SCHED_E2E_SUB") == "1" {
		return
	}
	if !strings.Contains(rep, "lock wait-for cycle") {
		t.Fatalf("expected wait-for cycle in report:\n%s", rep)
	}
	if !strings.Contains(rep, "bank.go:") {
		t.Fatalf("expected original bank.go:line in deadlock dump:\n%s", rep)
	}
}

func TestUnmodifiedPipelineAndParentArgEvaluation(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		var got int64
		sched.Run(ht, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			got = bank.Pipeline(ctx)
		})
		// Expected: (1+2+10)=13 + (5+0+10)=15 + (3*4)=12 + 0 + (1+2)=3 + 7 = 50!
		// If x had been captured by reference instead of parent-evaluated, sum would be 1044!
		if got != 50 {
			ht.Fatalf("Pipeline() = %d, want 50", got)
		}
	}, homun.WithChecks(12), homun.WithSeed(19), homun.WithNoCache())
}

func TestUnboundFallbackUsesRealSyncAndGo(t *testing.T) {
	got := bank.Pipeline(context.Background())
	if got != 50 {
		t.Fatalf("unbound Pipeline() = %d, want 50", got)
	}
}
`
	mustWrite(t, filepath.Join(modDir, "bank_test.go"), testSrc)

	res, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"."},
		BuildFlags:  []string{"-race"},
		InjectSched: true,
		OutDir:      filepath.Join(t.TempDir(), "overlay"),
	})
	if err != nil {
		t.Fatalf("overlay.Build(-inject=sched): %v", err)
	}
	if len(res.Replaced) != 1 {
		t.Fatalf("expected 1 replaced production file (bank.go), got %d: %v", len(res.Replaced), res.Replaced)
	}

	// Verify exact line count preservation on bank.go!
	for orig, repl := range res.Replaced {
		ob, _ := os.ReadFile(orig)
		rb, _ := os.ReadFile(repl)
		if bytes.Count(ob, []byte("\n")) != bytes.Count(rb, []byte("\n")) {
			t.Fatalf("line count drifted: orig=%d repl=%d\n%s",
				bytes.Count(ob, []byte("\n")), bytes.Count(rb, []byte("\n")), string(rb))
		}
	}

	// Execute real `go test -v -count=1 -race -overlay=... ./...`!
	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "./...")
	cmd.Dir = modDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test -overlay -race failed: %v\n%s", err, string(out))
	}
}

func TestOverlaySchedEdgeCasesAndExactLineNumbers(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/schededges")

	// Helper subpackage with package-level func variables, indexed slices, imported Flag,
	// and an unexported integer type (to exercise unnameable-type shift fallback + line restore!).
	depSrc := `package dep

type DepFlag bool
type hiddenFlag bool
type HiddenBoolHolder struct{ Ok hiddenFlag }
type hiddenU64 uint64

var Hook func(int)
var Handlers []func(int)

func TakeHidden(v hiddenU64, out chan<- uint64) { out <- uint64(v) }
func TakeHiddenBoth(_ func(), v hiddenU64, out chan<- uint64) { out <- uint64(v) }
`
	mustWrite(t, filepath.Join(modDir, "dep", "dep.go"), depSrc)

	// Separate file declaring a type alias to dep.Flag, plus a second file using it WITHOUT importing dep,
	// plus a third file using a non-stdlib dot import of dep.
	mustWrite(t, filepath.Join(modDir, "alias_decl.go"), `package edges

import "example.com/schededges/dep"

type AliasDepFlag = dep.DepFlag
`)
	mustWrite(t, filepath.Join(modDir, "alias_use.go"), `package edges

func recvAliasDepFlag(ch <-chan int) AliasDepFlag {
	var arr [1]AliasDepFlag
	_, arr[0] = <-ch
	return arr[0]
}
`)
	mustWrite(t, filepath.Join(modDir, "dot_use.go"), `package edges

import . "example.com/schededges/dep"

func recvDotImportedFlag(ch <-chan int) DepFlag {
	var arr [1]DepFlag
	_, arr[0] = <-ch
	return arr[0]
}
`)

	// Separate file where "context" is ONLY used by context.AfterFunc (tests in-place blanking).
	ctxOnlySrc := `package edges

import "context"

func RegisterOnlyAfterFunc(ctx context.Context, fn func()) func() bool {
	af := context.AfterFunc
	return af(ctx, fn)
}
`
	mustWrite(t, filepath.Join(modDir, "ctxonly.go"), ctxOnlySrc)

	// Main production file exercising every AST/compiler/line-number edge case.
	// IMPORTANT: keep the exact line numbers marked with `// LINE:NN` comments!
	edgesSrc := `package edges

import (
	"context"
	"io"
	"runtime"
	"strings"
	"sync"

	"example.com/schededges/dep"
)

type myErr struct{ msg string }

func (e *myErr) Error() string { return e.msg }

type MyBytes []byte
type Flag bool
type Cfg struct {
	A int
	B string
}

func identity[T any](x T) T { return x }
func consumeGen(fn func(int) int, out chan<- int) { out <- fn(7) }
func takeFlag(f Flag, out chan<- bool) { out <- bool(f) }
func takeU64(v uint64, out chan<- uint64) { out <- v }
func makeCtxFn(ctx context.Context, fn func()) (context.Context, func()) { return ctx, fn }
func runCB(_ context.Context, _ int, fn func()) { fn() }

type ChConstraint interface {
	~chan int
}

func drainGeneric[C ~chan int](ch C) int {
	sum := 0
	for v := range ch {
		sum += v
	}
	return sum
}

func drainNestedConstraint[C interface{ ChConstraint }](ch C) int {
	sum := 0
	for v := range ch {
		sum += v
	}
	return sum
}

func drainIntersectionConstraint[C interface {
	ChConstraint
	comparable
}](ch C) int {
	sum := 0
	for v := range ch {
		sum += v
	}
	return sum
}

func drainMultiUnionIntersection[C interface {
	~chan int | ~string
	~chan int | ~int
}](ch C) int {
	sum := 0
	for v := range ch {
		sum += v
	}
	return sum
}

type C1 interface{ ~chan int }
type C2 interface{ chan int }
type CUnion interface{ C1 | C2 }

func drainUnionOfChanIfaces[C CUnion](ch C) int {
	sum := 0
	for v := range ch {
		sum += v
	}
	return sum
}

type GenFlag[T any] bool
type GenU64[T any] uint64
type B1 interface{ ~bool }
type B2 interface{ B1 }
type B3 interface{ B1 }
type BFlagOnly interface{ Flag }
type BUnionIfaces interface{ B1 | BFlagOnly }
type BDiamond interface {
	B2
	B3
	comparable
}

func takeGenU64Chan(v GenU64[chan (<-chan int)], out chan<- uint64) { out <- uint64(v) }
func takeGenU64Mutex(v GenU64[sync.Mutex], out chan<- uint64)        { out <- uint64(v) }

func recvCompSliceBool[B interface {
	~bool | ~[]byte
	comparable
}](ch <-chan int, p *B) {
	_, *p = <-ch
}

func drainCompSliceChan[C interface {
	~chan int | ~[]int
	comparable
}](ch C) int {
	sum := 0
	for v := range ch {
		sum += v
	}
	return sum
}

func recvGenericBool[B BDiamond](ch <-chan int, p *B) (int, B) {
	var b B
	v, b := <-ch
	_, *p = <-ch
	return v, b
}

func recvMultiUnionBool[B interface {
	~bool | ~string
	~bool | ~int
}](ch <-chan int, p *B) {
	_, *p = <-ch
}

func recvUnionOfBoolIfaces[B BUnionIfaces](ch <-chan int) B {
	var b B
	_, b = <-ch
	return b
}

// deepExprs tests O(N) memoization on 35 chained additions and 35 nested min calls.
func deepExprs(s uint, x int) {
	go func(int) {}((1 << s) + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1 + 1)
	go func(int) {}(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(min(x, 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1), 1))
}

func chainNoSpaceSend(c chan chan int) {
	<-c<-1
}

func recvNoSpace(ch <-chan int) int {
	return<-ch
}

func init() {
	// Excluded from concurrency hooks; sync types still work.
	var mu sync.Mutex
	mu.Lock()
	mu.Unlock()
}

//go:nosplit
func nosplitHelper(x int) int {
	return x + 1
}

// ExerciseAll verifies interface sends, hoisting of pkg vars & indexed slices, non-void/variadic
// func literals, contextual typing (generics, untyped bool, untyped shifts, min/max, short-circuit,
// parent-side negative shift panic), defined-bool comma-ok, no-space <-c<-1, multiline () on Fast Path 1,
// named embedded channel constraints, parenthesized receives, token pasting, zero-width patch order,
// hygienic prefix collision, multiline runtime.Gosched/context.AfterFunc, and EXACT runtime.Caller lines.
func ExerciseAll(ctx context.Context) (fast2Line, genCBLine, iifeArgLine, afterFallbackLine int) {
	// 1. Concrete-to-interface & defined-slice channel sends via curried SendTo.
	errCh := make(chan error, 1)
	anyCh := make(chan any, 1)
	rdrCh := make(chan io.Reader, 1)
	bytCh := make(chan []byte, 1)
	go func() {
		errCh <- &myErr{msg: "boom"}
		anyCh <- 42
		rdrCh <- io.NopCloser(strings.NewReader("hi"))
		bytCh <- MyBytes{1, 2}
	}()
	if e := <-errCh; e == nil || e.Error() != "boom" {
		panic("errCh mismatch")
	}
	if a := <-anyCh; a != 42 {
		panic("anyCh mismatch")
	}
	if r := <-rdrCh; r == nil {
		panic("rdrCh mismatch")
	}
	if b := <-bytCh; len(b) != 2 {
		panic("bytCh mismatch")
	}

	// 2. Package-qualified func var & indexed slice hoisting (mutated immediately after go!).
	resCh := make(chan int, 2)
	dep.Hook = func(v int) { resCh <- v }
	dep.Handlers = []func(int){func(v int) { resCh <- v * 10 }}
	idx := 0
	go dep.Hook(3)
	dep.Hook = func(int) { panic("child read mutated dep.Hook!") }
	go dep.Handlers[idx](4)
	idx = 99
	dep.Handlers = nil
	if (<-resCh)+(<-resCh) != 43 {
		panic("pkg var/index hoist mismatch")
	}

	// 3. Non-void & variadic zero-arg func literals + parenthesized func literal + multiline ().
	done3 := make(chan int, 4)
	go func() int { done3 <- 1; return 99 }()
	go func(...int) { done3 <- 2 }()
	go (func() { done3 <- 3 })()
	go func() {
		done3 <- 4
	}(
	)
	if (<-done3)+(<-done3)+(<-done3)+(<-done3) != 10 {
		panic("func literal forms mismatch")
	}

	// 4. Contextual typing: generic func arg, parenthesized generic callee, untyped bool,
	//    short-circuit preservation, untyped shift (incl. min/max), and parent negative-shift panic.
	gCh := make(chan int, 1)
	go consumeGen(identity, gCh)
	if <-gCh != 7 {
		panic("generic arg mismatch")
	}
	go (identity[int])(1)

	fCh := make(chan bool, 2)
	n := 5
	go takeFlag(n > 0, fCh)
	n = -1
	sideEffects := 0
	sideFn := func() uint {
		sideEffects++
		return 1
	}
	go takeFlag(false && 1<<sideFn() == 1, fCh)
	if sideEffects != 0 {
		panic("short-circuit side effect was evaluated!")
	}
	b1, b2 := <-fCh, <-fCh
	if b1 == b2 {
		panic("untyped bool Flag mismatch")
	}

	uCh := make(chan uint64, 6)
	sh := uint(40)
	go takeU64(1<<sh, uCh)
	go takeU64(^(1<<sh), uCh)
	go takeU64(min(1, 2)<<sh, uCh)
	go takeU64(max(1, 2), uCh)
	go takeU64(min(1, 2)+(1<<sh), uCh)
	go takeU64((min(1, 2)+1)<<sh, uCh)
	sh = 1
	u1, u2, u3, u4, u5, u6 := <-uCh, <-uCh, <-uCh, <-uCh, <-uCh, <-uCh
	wantU := ^uint64(0)
	wantU += (uint64(1) << 40) + 2 + (1 + (uint64(1) << 40)) + (uint64(2) << 40)
	if u1+u2+u3+u4+u5+u6 != wantU {
		panic("untyped shift / min / max uint64 mismatch")
	}

	// Parent-side negative shift & divide-by-zero panics (incl. min(1<<s, 4) and 1/(1<<s))
	// must all be recoverable in the parent goroutine!
	assertParentPanic := func(label string, fn func()) {
		recovered := false
		func() {
			defer func() {
				if recover() != nil {
					recovered = true
				}
			}()
			fn()
		}()
		if !recovered {
			panic("expected parent panic for " + label)
		}
	}
	assertParentPanic("1<<-1", func() {
		neg := -1
		go takeU64(1<<neg, uCh)
	})
	assertParentPanic("min(1<<-1,4)", func() {
		neg := -1
		go func(int) {}(min(1<<neg, 4))
	})
	assertParentPanic("1/(1<<64)", func() {
		big := uint(64)
		go func(uint64) {}(1 / (1 << big))
	})
	assertParentPanic("dep.TakeHidden(1/(1<<64))", func() {
		big := uint(64)
		go dep.TakeHidden(1/(1<<big), uCh)
	})
	// Local shadowing of uint64 + strict left-to-right arg panic ordering!
	assertParentPanic("shadowed_uint64_dep.TakeHidden(1/(1<<64))", func() {
		calledLater := false
		laterArg := func() chan<- uint64 {
			calledLater = true
			return uCh
		}
		uint64 := 0
		_ = uint64
		big := uint(64)
		go dep.TakeHidden(1/(1<<big), laterArg())
		if calledLater {
			panic("laterArg should not have run before earlier panic")
		}
	})
	// Nested untyped shift RHS (1<<(1<<sh)) with sh=63 must keep uint RHS typing (NO false panic!).
	nestedShiftCh := make(chan uint64, 3)
	sh63 := uint(63)
	go dep.TakeHidden(1<<(1<<sh63), nestedShiftCh)
	sh3 := uint(3)
	go takeGenU64Chan(1<<sh3, nestedShiftCh)
	go takeGenU64Mutex(1<<sh3, nestedShiftCh)
	if (<-nestedShiftCh)+(<-nestedShiftCh)+(<-nestedShiftCh) != 16 {
		panic("nestedShift / GenU64[chan (<-chan int)] / GenU64[sync.Mutex] mismatch")
	}

	// min(100, 2<<sh) must hoist sh in parent (no data race or stale value).
	minCh := make(chan int, 1)
	shMin := uint(1)
	go func(v int) { minCh <- v }(min(100, 2<<shMin))
	shMin = 10
	if got := <-minCh; got != 4 {
		panic("min(100, 2<<sh) did not evaluate in parent")
	}

	// O(N) deep chained addition + nested min calls.
	deepExprs(1, 2)

	// 5. Parenthesized receives, defined ~bool comma-ok (var v, _ Flag; local array; imported;
	//    generic diamond+comparable; shadowed nil), no-space <-c<-1, token pasting.
	pCh := make(chan int, 9)
	pCh <- 11
	pCh <- 22
	pCh <- 33
	pCh <- 55
	pCh <- 66
	pCh <- 77
	pCh <- 88
	pCh <- 99
	pCh <- 100
	if recvNoSpace(pCh) != 11 {
		panic("recvNoSpace mismatch")
	}
	v1, ok1 := (<-pCh)
	var v2, ok2 = (<-pCh)
	var okFlag Flag
	_, okFlag = <-pCh
	if !ok1 || !ok2 || !bool(okFlag) || v1 != 22 || v2 != 33 {
		panic("paren/defined-bool comma-ok mismatch")
	}
	// var v, _ Flag = <-ch (explicit ValueSpec type with blank second name)
	flagCh := make(chan Flag, 1)
	flagCh <- Flag(true)
	var vf, _ Flag = <-flagCh
	if !bool(vf) {
		panic("var v, _ Flag mismatch")
	}
	// Function-local Flag array & pointer + imported dep.Flag + shadowed (nil := 1)!
	func() {
		nil := 1
		_ = nil
		type localFlag bool
		var arr [1]localFlag
		_, arr[0] = <-pCh
		var st struct{ ok dep.DepFlag }
		_, st.ok = <-pCh
		var pkgArr [1]Flag
		_, pkgArr[0] = <-pCh
		if !bool(arr[0]) || !bool(st.ok) || !bool(pkgArr[0]) {
			panic("local/imported/shadowed-nil defined-bool mismatch")
		}
	}()
	// Generic diamond + comparable ~bool, multi-union intersection, union of interfaces,
	// instantiated generic GenFlag[int], cross-file alias, dot-import, and unexported external bool!
	var genFlag Flag
	if gv, gb := recvGenericBool(pCh, &genFlag); gv != 99 || !bool(gb) || !bool(genFlag) {
		panic("recvGenericBool mismatch")
	}
	extraB := make(chan int, 9)
	for i := range 9 {
		extraB <- i
	}
	var gfArr [1]GenFlag[int]
	_, gfArr[0] = <-extraB
	var gfChanArr [1]GenFlag[chan (<-chan int)]
	_, gfChanArr[0] = <-extraB
	var gfMuArr [1]GenFlag[sync.Mutex]
	_, gfMuArr[0] = <-extraB
	var compSliceFlag Flag
	recvCompSliceBool(extraB, &compSliceFlag)
	var muFlag Flag
	recvMultiUnionBool(extraB, &muFlag)
	ubFlag := recvUnionOfBoolIfaces[Flag](extraB)
	af := recvAliasDepFlag(extraB)
	df := recvDotImportedFlag(extraB)
	var hs dep.HiddenBoolHolder
	_, hs.Ok = <-extraB
	syncFlagCh := make(chan GenFlag[sync.Mutex], 1)
	syncFlagCh <- GenFlag[sync.Mutex](true)
	var _, okSyncSpec GenFlag[sync.Mutex] = <-syncFlagCh
	if !bool(gfArr[0]) || !bool(gfChanArr[0]) || !bool(gfMuArr[0]) || !bool(compSliceFlag) ||
		!bool(muFlag) || !bool(ubFlag) || !bool(af) || !bool(df) || !bool(hs.Ok) || !bool(okSyncSpec) {
		panic("advanced defined-bool comma-ok mismatch")
	}
	cc := make(chan chan int, 1)
	innerC := make(chan int, 1)
	cc <- innerC
	chainNoSpaceSend(cc)
	if <-innerC != 1 {
		panic("<-c<-1 chain send mismatch")
	}
	boolCh := make(chan bool, 1)
	boolCh <- true
	if<-boolCh{}
	pch := &pCh
	if(*pch)<-44; true {}
	selOut := make(chan int, 2)
	neverCh := make(chan int)
	select {
	case v := (<-pCh):selOut <- v
	case (<-neverCh):
	}
	if <-selOut != 44 {
		panic("select paren + zero-width order mismatch")
	}
	// Empty same-line default followed immediately by another case (default:case (<-neverCh):).
	select {
	default:case (<-neverCh):
	}
	// Same-line default:go f() and for range ch{out <- v} / for range ch{go f()}.
	sameDone := make(chan int, 2)
	select {
	default:go func() { sameDone <- 1 }()
	}
	stream := make(chan int, 1)
	stream <- 2
	close(stream)
	for v := range stream{sameDone <- v}
	if (<-sameDone)+(<-sameDone) != 3 {
		panic("same-line select/range mismatch")
	}

	// 6. Generic channel range (direct & named embedded constraint).
	gStream := make(chan int, 2)
	gStream <- 5
	gStream <- 6
	close(gStream)
	if drainGeneric(gStream) != 11 {
		panic("drainGeneric mismatch")
	}
	gStream2 := make(chan int, 2)
	gStream2 <- 7
	gStream2 <- 8
	close(gStream2)
	if drainNestedConstraint(gStream2) != 15 {
		panic("drainNestedConstraint mismatch")
	}
	gStream3 := make(chan int, 2)
	gStream3 <- 9
	gStream3 <- 10
	close(gStream3)
	if drainIntersectionConstraint(gStream3) != 19 {
		panic("drainIntersectionConstraint mismatch")
	}
	gStream4 := make(chan int, 2)
	gStream4 <- 11
	gStream4 <- 12
	close(gStream4)
	if drainMultiUnionIntersection(gStream4) != 23 {
		panic("drainMultiUnionIntersection mismatch")
	}
	gStream5 := make(chan int, 2)
	gStream5 <- 13
	gStream5 <- 14
	close(gStream5)
	if drainUnionOfChanIfaces(gStream5) != 27 {
		panic("drainUnionOfChanIfaces mismatch")
	}
	gStream6 := make(chan int, 2)
	gStream6 <- 15
	gStream6 <- 16
	close(gStream6)
	if drainCompSliceChan(gStream6) != 31 {
		panic("drainCompSliceChan mismatch")
	}

	// 7. Multiline runtime.Gosched + context.AfterFunc variants (including nil stopped before cancel).
	runtime.
		Gosched()
	subCtx, cancel := context.WithCancel(ctx)
	stopNil := context.
		AfterFunc(subCtx, nil)
	if !stopNil() {
		panic("expected stopNil true")
	}
	cancel()
	afCount := make(chan int, 3)
	(context.AfterFunc)(ctx, func() { afCount <- 1 })
	context.AfterFunc(makeCtxFn(ctx, func() { afCount <- 1 }))
	RegisterOnlyAfterFunc(ctx, func() { afCount <- 1 })
	_ = afCount

	// 8. Hygienic prefix collision: user already owns __homun_go_a0 and __homun_go_f!
	__homun_go_a0 := 42
	__homun_go_f := 99
	hygCh := make(chan int, 1)
	y := 8
	go func(x int) {
		hygCh <- x + __homun_go_a0 + __homun_go_f
	}(y)
	y = 0
	if <-hygCh != 149 {
		panic("hygienic prefix shadowed user variable")
	}

	// 9. Exact in-body runtime.Caller line numbers across multiline hoisted go statements!
	lineCh := make(chan int, 1)
	go func(c Cfg) {
		_, _, ln, _ := runtime.Caller(0)
		lineCh <- ln + c.A*0
	}(Cfg{
		A: 1,
		B: ` + "`" + `raw
multiline` + "`" + `,
	})
	fast2Line = <-lineCh

	go runCB(ctx,
		nosplitHelper(1),
		func() {
			_, _, ln, _ := runtime.Caller(0)
			lineCh <- ln
		})
	genCBLine = <-lineCh

	go func(n int) {
		lineCh <- n
	}(func() int {
		_, _, ln, _ := runtime.Caller(0)
		return ln
	}())
	iifeArgLine = <-lineCh

	// Verify unnameable external unexported integer fallback does NOT shift subsequent file lines!
	hidCh := make(chan uint64, 1)
	shHid := uint(3)
	go dep.TakeHiddenBoth(
		func() { _ = 1 },
		1<<shHid,
		hidCh,
	)
	if <-hidCh != 8 {
		panic("TakeHiddenBoth mismatch")
	}
	_, _, afterFallbackLine, _ = runtime.Caller(0)
	return fast2Line, genCBLine, iifeArgLine, afterFallbackLine
}
`
	edgesPath := filepath.Join(modDir, "edges.go")
	mustWrite(t, edgesPath, edgesSrc)

	// Compute the EXACT expected line numbers of the four `runtime.Caller(0)` calls in edges.go!
	var callerLines []int
	for idx, line := range strings.Split(edgesSrc, "\n") {
		if strings.Contains(line, "runtime.Caller(0)") {
			callerLines = append(callerLines, idx+1)
		}
	}
	if len(callerLines) != 4 {
		t.Fatalf("expected 4 runtime.Caller lines in edges.go, found %d", len(callerLines))
	}
	wantFast2Line, wantGenCBLine, wantIIFEArgLine, wantAfterFallbackLine := callerLines[0], callerLines[1], callerLines[2], callerLines[3]

	testSrc := `package edges_test

import (
	"context"
	"testing"

	"example.com/schededges"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

func TestAllEdges(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		var l1, l2, l3, l4 int
		sched.Run(ht, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			l1, l2, l3, l4 = edges.ExerciseAll(ctx)
		})
		if l1 != ` + itoa(wantFast2Line) + ` {
			ht.Fatalf("FastPath2 runtime.Caller line = %d, want exact %d", l1, ` + itoa(wantFast2Line) + `)
		}
		if l2 != ` + itoa(wantGenCBLine) + ` {
			ht.Fatalf("General FuncLit arg runtime.Caller line = %d, want exact %d", l2, ` + itoa(wantGenCBLine) + `)
		}
		if l3 != ` + itoa(wantIIFEArgLine) + ` {
			ht.Fatalf("Hoisted multiline IIFE arg runtime.Caller line = %d, want exact %d", l3, ` + itoa(wantIIFEArgLine) + `)
		}
		if l4 != ` + itoa(wantAfterFallbackLine) + ` {
			ht.Fatalf("Post-fallback runtime.Caller line = %d, want exact %d", l4, ` + itoa(wantAfterFallbackLine) + `)
		}
	}, homun.WithChecks(6), homun.WithSeed(31), homun.WithNoCache())
}
`
	mustWrite(t, filepath.Join(modDir, "edges_test.go"), testSrc)

	res, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"."},
		BuildFlags:  []string{"-race"},
		InjectSched: true,
		OutDir:      filepath.Join(t.TempDir(), "overlay"),
	})
	if err != nil {
		t.Fatalf("overlay.Build(-inject=sched) on edge cases: %v", err)
	}
	for orig, repl := range res.Replaced {
		ob, _ := os.ReadFile(orig)
		rb, _ := os.ReadFile(repl)
		if bytes.Count(ob, []byte("\n")) != bytes.Count(rb, []byte("\n")) {
			t.Fatalf("line count drifted for %s: orig=%d repl=%d\n%s",
				orig, bytes.Count(ob, []byte("\n")), bytes.Count(rb, []byte("\n")), string(rb))
		}
	}

	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "./...")
	cmd.Dir = modDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test -overlay -race on edge cases failed: %v\n%s", err, string(out))
	}
}

func TestOverlaySchedInPackageTestInstrumentation(t *testing.T) {
	modDir := t.TempDir()
	writeGoMod(t, modDir, "example.com/inpkgsched")

	prodSrc := `package work

import "sync"

func Increment(mu *sync.Mutex, wg *sync.WaitGroup, dst *int) {
	defer wg.Done()
	mu.Lock()
	*dst++
	mu.Unlock()
}
`
	mustWrite(t, filepath.Join(modDir, "work.go"), prodSrc)

	// In-package test (`package work`) sharing *sync.Mutex / *sync.WaitGroup and using raw `go`!
	inPkgTestSrc := `package work

import (
	"context"
	"sync"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/sched"
)

func TestInPackageSyncAndGoTracked(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		var total int
		sched.Run(ht, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
			var mu sync.Mutex
			var wg sync.WaitGroup
			for range 3 {
				wg.Add(1)
				go Increment(&mu, &wg, &total)
			}
			wg.Wait()
		})
		if total != 3 {
			ht.Fatalf("total = %d, want 3", total)
		}
	}, homun.WithChecks(6), homun.WithSeed(5), homun.WithNoCache())
}
`
	mustWrite(t, filepath.Join(modDir, "work_test.go"), inPkgTestSrc)

	res, err := overlay.Build(overlay.Options{
		Dir:         modDir,
		Packages:    []string{"."},
		BuildFlags:  []string{"-race"},
		InjectSched: true,
		OutDir:      filepath.Join(t.TempDir(), "overlay"),
	})
	if err != nil {
		t.Fatalf("overlay.Build on in-package test: %v", err)
	}
	if len(res.Replaced) != 2 {
		t.Fatalf("expected both work.go and in-package work_test.go to be instrumented (2 files), got %d: %v", len(res.Replaced), res.Replaced)
	}

	cmd := exec.Command("go", "test", "-v", "-count=1", "-race", "-overlay="+res.OverlayFile, "./...")
	cmd.Dir = modDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go test -overlay -race on in-package test failed: %v\n%s", err, string(out))
	}
}

func TestOverlaySchedNegativeChecks(t *testing.T) {
	cases := []struct {
		name    string
		src     string
		wantErr string
	}{
		{
			name: "dot_import_context",
			src: `package neg
import . "context"
func f() { _ = Background() }
`,
			wantErr: `dot import of "context" is unsupported`,
		},
		{
			name: "dot_import_sync",
			src: `package neg
import . "sync"
func f() { var m Mutex; m.Lock(); m.Unlock() }
`,
			wantErr: `dot import of "sync" is unsupported`,
		},
		{
			name: "dot_import_runtime",
			src: `package neg
import . "runtime"
func f() { Gosched() }
`,
			wantErr: `dot import of "runtime" is unsupported`,
		},
		{
			name: "type_assert_sync_mutex",
			src: `package neg
import "sync"
func f(x any) bool { _, ok := x.(*sync.Mutex); return ok }
`,
			wantErr: `type assertion/switch on sync.Mutex is unsupported under -inject=sched`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			modDir := t.TempDir()
			writeGoMod(t, modDir, "example.com/schedneg")
			mustWrite(t, filepath.Join(modDir, "neg.go"), tc.src)
			_, err := overlay.Build(overlay.Options{
				Dir:         modDir,
				Packages:    []string{"."},
				InjectSched: true,
				OutDir:      filepath.Join(t.TempDir(), "overlay"),
			})
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tc.wantErr, err)
			}
		})
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
