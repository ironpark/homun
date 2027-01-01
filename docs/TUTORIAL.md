# homun Tutorial

English | [한국어](TUTORIAL.ko.md)

This hands-on guide walks through every layer of `homun` — from writing your first property test to verifying concurrent linearizability with Go 1.27 `testing/synctest` and generating zero-reflection test suites with `homun gen`.

All code patterns shown here have complete, runnable counterparts under [`examples/`](../examples/).

---

## Prerequisites

```bash
go version # Go 1.27+
go get github.com/ironpark/homun
go install github.com/ironpark/homun/cmd/homun@latest # optional: codegen & corpus CLI
```

---

## Part 1: Your First Property Test

Traditional unit tests check a handful of hand-picked inputs. A property test declares an **invariant** that must hold across *all* generated inputs:

```go
package mypkg_test

import (
	"slices"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestSortInvariants(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(-1000, 1000), 0, 64))

		sorted := slices.Clone(xs)
		slices.Sort(sorted)

		if len(sorted) != len(xs) {
			t.Fatalf("length changed: %d != %d", len(sorted), len(xs))
		}
		if !slices.IsSorted(sorted) {
			t.Fatalf("not sorted: %v", sorted)
		}
	})
}
```

### Why Shadow `t *homun.T`?

Always name the callback parameter `t *homun.T` (shadowing the outer `*testing.T`). Inside a property iteration:
- `t.Fatalf`, `t.Errorf`, `t.Cleanup`, and `t.Logf` are **isolated** to that single iteration so the shrinker can safely re-run the property hundreds of times.
- Calling the outer `*testing.T.Fatalf` directly invokes `runtime.Goexit()`, which aborts shrinking immediately.

### Reading Failures & Instant Replay

When a property fails, `homun` automatically shrinks the Choice-Tape to a minimal counterexample and prints a copy-pasteable replay command:

```text
homun: property failed after shrinking (assert(@calc_test.go:19), status=converged, runs=18, choices=25->3)
drawn:
  xs = []int{100}
failure:
  sum 100 >= 100
reproduce:
  HOMUN_REPLAY=v1:9f2a1c04:3:3a1204c98e71a021:01c80100 go test -run=^TestSum$
  HOMUN_NO_CACHE=1 HOMUN_SEED=42 go test -run=^TestSum$
```

`homun` also caches the last failing tape outside your repo (`os.UserCacheDir()/homun/`), so after fixing your bug, simply running `go test` immediately replays that minimal counterexample first!

### Differential Testing (`homun.CheckDiff`)

When you have a slow/simple reference implementation and an optimized candidate, use `homun.CheckDiff` (or `homun.DiffProperty` for `Fuzz`/`Replay`) to compare outputs and error parity automatically:

```go
homun.CheckDiff(t, homun.DiffSpec[[]byte, Parsed]{
	Gen:       gen.Bytes(0, 64),
	Clone:     slices.Clone[[]byte], // called twice before Reference/Candidate to prevent mutation leaks
	Reference: parseReference,
	Candidate: parseOptimized,
	Equal:     func(ref, cand Parsed) bool { return ref == cand },
})
```

Mismatches automatically receive directional failure IDs (`diff:value_mismatch`, `diff:ref_err_only`, `diff:cand_err_only`, or `diff:err_mismatch` when `EqualErr` is set) and classify `diff:ok` / `diff:both_err` under `HOMUN_STATS=1`.

---

## Part 2: Building Domain Generators

`homun` follows one simple Go 1.27 API rule:
- **Constructors & combinators** live in `homun/gen` (`gen.IntRange`, `gen.SliceOf`, `gen.MapOf`, `gen.PtrOrNil`, `gen.OneOf`, `gen.Weighted`, `gen.Recursive`, `gen.SortedSliceOf`).
- **Transformations** are generic methods on `homun.Gen[T]` (`g.Map`, `g.FlatMap`, `g.Filter`).

### Imperative Struct Generators (`homun.Custom`)

Use `homun.Custom` when combining multiple fields (note that `*homun.Source.Draw` takes only the generator — labels live on `*homun.T.Draw`):

```go
type Request struct {
	ID       string
	ClientIP netip.Addr
	Endpoint string
	Body     []byte
}

reqGen := homun.Custom(func(s *homun.Source) Request {
	return Request{
		ID:       s.Draw(gen.UUIDv7()).String(),
		ClientIP: s.Draw(gen.IPAddr()),      // also: gen.IPPrefix(), gen.AddrPort()
		Endpoint: s.Draw(gen.URL()),         // also: gen.StringUTF8Edge(0, 64) for Unicode edge cases
		Body:     s.Draw(gen.JSONValue(3)),  // deterministic RFC 8259 JSON via encoding/json/v2
	}
})
```

### Dependent Generation (`FlatMap`)

When one value constrains another — such as picking a valid index into a generated slice — chain with `.FlatMap`:

```go
pairGen := gen.SliceOf(gen.IntRange(0, 100), 1, 20).FlatMap(func(xs []int) homun.Gen[SliceAndIndex] {
	return gen.IntRange(0, len(xs)-1).Map(func(idx int) SliceAndIndex {
		return SliceAndIndex{Items: xs, Index: idx}
	})
})
```

### Depth-Bounded Recursive Data (`gen.Recursive`)

`gen.Recursive(maxDepth, base, extend)` lazily builds recursive structures (ASTs, JSON trees, nested menus) while guaranteeing that all-zero tapes terminate at `base` and shrinking collapses deep trees to leaves:

```go
exprGen := gen.Recursive(3,
	gen.IntRange(-10, 10).Map(func(v int) *Expr { return &Expr{Val: v} }),
	func(sub homun.Gen[*Expr]) homun.Gen[*Expr] {
		return homun.Custom(func(s *homun.Source) *Expr {
			return &Expr{
				Op:    s.Draw(gen.OneOf[byte]('+', '-')),
				Left:  s.Draw(sub),
				Right: s.Draw(sub),
			}
		})
	},
)
```

---

## Part 3: Verifying Input Distributions (`Classify`, `Cover`, `WithStats`)

A dangerous failure mode in property testing is a **vacuously passing test** where your generator never actually produces the interesting edge cases (empty slices, negative numbers, cache hits).

Use `t.Classify` and `t.Cover`:

```go
homun.Check(t, func(t *homun.T) {
	xs := t.Draw("xs", gen.SliceOf(gen.IntRange(-100, 100), 0, 20))
	t.Classify("empty", len(xs) == 0)
	t.Cover("non_empty", 50, len(xs) > 0)
	t.Cover("has_negative", 30, slices.ContainsFunc(xs, func(v int) bool { return v < 0 }))
	// ... assertions ...
}, homun.WithChecks(100), homun.WithStats())
```

- **No flaky CI noise**: `t.Cover` uses a **99.95% Wilson upper confidence bound**. If you run a quick smoke pass with `HOMUN_CHECKS=10`, small-sample variance will emit a `[WARN]` instead of falsely failing your build, while a genuine coverage deficit fails reliably.
- Run `HOMUN_STATS=1 go test -v ./...` (or pass `homun.WithStats()`) to inspect the full distribution table:

```text
homun: label distribution (100 passing checks):
  [PASS] has_negative                81/100   ( 81.00%, required >= 30.00%, 99.95% UB 90.60%)
  [PASS] non_empty                   87/100   ( 87.00%, required >= 50.00%, 99.95% UB 94.50%)
  [INFO] empty                       13/100   ( 13.00%)
```

### Guiding Exploration Toward Extremes (`t.Target` / `t.TargetNamed`)

When pure random sampling struggles to reach buffer saturation, narrow numeric windows, or deep stateful queues, emit a finite heuristic score to **maximize** (pass `-metric` to minimize):

```go
homun.Check(t, func(t *homun.T) {
	xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 100), 0, 50))
	sum := 0
	for _, v := range xs {
		sum += v
	}
	t.Target(float64(sum)) // maximize sum via Choice-Tape hill-climbing
	// ... assertions ...
}, homun.WithChecks(300), homun.WithStats())
```

- Use `t.TargetNamed("label", score)` to optimize multiple objectives (recommended: `<= 3` labels for default check budgets).
- In `stateful.Config`, use `AfterStep: func(t *homun.T, sut S, m M) { t.Target(float64(len(m))) }` to drive deep state-machine paths.
- When `t.Cover` is used alongside `t.Target`, `Cover` is evaluated over the unbiased post-warmup random sample (`Result.CoverChecks`) so hill-climbing bias never causes false coverage failures. Disable targeting anytime with `homun.WithNoTargeting()` or `HOMUN_NO_TARGET=1`.

---

## Part 4: Native Go Fuzzing & Regression Corpora

### Bridging into `go test -fuzz`

Any `homun` property plugs directly into Go's coverage-guided fuzzer:

```go
func FuzzDecode(f *testing.F) {
	homun.Fuzz(f, func(t *homun.T) {
		doc := t.Draw("doc", gen.JSONValue(3))
		// test your parser/decoder...
	}, homun.WithPropID("decode_json"))
}
```

- During `go test -fuzz=FuzzDecode`, `homun` skips its own shrinker (and never writes corpus files) so Go's native fuzzer runs at full speed.
- During regular `go test`, failing seeds are automatically shrunk by `homun`. Running with `HOMUN_SAVE_CORPUS=1` (outside `CI=true`) verifies the shrunk tape via strict `ModeReplay` and persists it under `testdata/homun/`. If a companion `homun.Check` test passes the same `homun.WithPropID("decode_json")`, it automatically replays every regression saved by `homun.Fuzz`.

### Permanent Regression Corpora

To lock a discovered counterexample into git as a permanent regression test:

```bash
HOMUN_SAVE_CORPUS=1 go test -run '^TestMyProp$'
# Saves to testdata/homun/<TestMyProp>_<hash>/<tapeHash>.replay (disabled automatically when CI=true)
```

Committed `.replay` files are always replayed **before** random exploration by `homun.Check` (while `homun.Fuzz` natively replays `testdata/fuzz/<FuzzName>/` and shares saved `.replay` regressions with `homun.Check` when both pass the same `homun.WithPropID`). When a test has multiple `homun.Check` calls, give each a stable ID via `homun.WithPropID("my_prop")` so inserting a new `Check` never shifts corpus identities. Inspect or clean up corrupt, duplicate, or schema-stale entries with the CLI:

```bash
homun replay <token-or-file>                                  # Inspect metadata & decoded choices
homun replay -snippet=TestMyPropRegression <token-or-file>    # Emit copy-pasteable homun.Replay test
homun replay -run='^TestMyProp$' <token-or-file>              # Execute strict replay via go test
homun corpus list
homun corpus prune -dry-run
homun corpus prune -stale -dry-run
homun corpus prune -stale
```

---

## Part 5: Sequential Stateful Testing (`stateful.Run`)

Model-based testing compares your real **System Under Test (SUT)** against a tiny in-memory **reference model** across random sequences of operations.

For the common case, define actions concisely with Call/Step rules (`stateful.StaticRule`, `stateful.Rule`, and `stateful.BundleRule`) — Go 1.27 infers all type parameters automatically:

```go
getSpec := stateful.StaticRule(
	"Get", 2, keyGen,
	func(sut *KVStore, key string) getResult {
		val, ok := sut.Get(key)
		return getResult{val: val, ok: ok}
	},
	func(m *kvModel, key string, got getResult) error {
		wantVal, wantOK := m.data[key]
		if got.ok != wantOK || got.val != wantVal {
			return fmt.Errorf("got (%d, %v), want (%d, %v)", got.val, got.ok, wantVal, wantOK)
		}
		return nil
	},
)
```

Use `gen.Const(struct{}{})` for 0-arg rules, pass `stateful.RuleOpts[M, A]{Pre: ..., CloneArgs: ...}` when you need preconditions or double-clone isolation for mutable arguments, or implement `stateful.Action[S, M]` directly when you need `stateful.ObserveIndeterminate`.

Wire rules into `stateful.Run`:

```go
stateful.Run(t, stateful.Config[*KVStore, kvModel]{
	MaxSteps: 30,
	NewSUT:   NewKVStore,
	NewModel: newKVModel,
	Actions: []stateful.ActionSpec[*KVStore, kvModel]{
		putSpec,
		getSpec,
		delSpec,
	},
	CheckInvariant: func(sut *KVStore, m kvModel) error {
		if !maps.Equal(sut.Snapshot(), m.data) {
			return fmt.Errorf("state diverged")
		}
		return nil
	},
})
```

Because `stateful.Run` executes on top of `homun`'s unified Choice-Tape engine, a 35-step failing sequence automatically shrinks to the minimal 2–4 step trigger and gets `HOMUN_REPLAY`, corpus saving, and `Fuzz` support for free. Passing runs also emit automatic `action:<name>` (plus `stateful:empty_plan` / `stateful:all_pre_skipped`) labels visible under `HOMUN_STATS=1`.

### Dynamic Resource Pools (`stateful.Bundle[T]`)

When your SUT mints opaque handles at runtime (session tokens, row IDs, file descriptors), store them in a `stateful.Bundle[ID]` inside your model and wire dependent actions with `stateful.BundleRule` (or `BundleSpec`):

```go
type sessionModel struct {
	sessions stateful.Bundle[string]
	active   map[string]bool
}

// Inside Create step: m.sessions.Add(id)
// Inside Close step:  m.sessions.Remove(id)

readSpec := stateful.BundleRule(
	"Read", 3,
	func(m sessionModel) stateful.Bundle[string] { return m.sessions },
	nil, // 0 extra args beyond the handle
	func(sut *SessionMgr, id string, _ struct{}) bool { return sut.IsActive(id) },
	func(m *sessionModel, id string, _ struct{}, got bool) error {
		if got != m.active[id] {
			return fmt.Errorf("session %q active=%v, want %v", id, got, m.active[id])
		}
		return nil
	},
)
```

`Bundle[T]` is copy-on-write and draws an ordinal index in a single choice. In `stateful.RunParallel`, every retry replays the prefix on a fresh SUT and automatically re-binds worker actions to the newly minted handles.

---

## Part 6: Concurrent Linearizability & `testing/synctest`

Because `Action.Invoke` and `Observation.Step` are cleanly separated, you can feed the **exact same actions** into `stateful.RunParallel` to find race conditions and non-linearizable interleavings:

```go
baseCfg.UseSyncTest = true // Go 1.27 testing/synctest virtual time bubble!
stateful.RunParallel(t, stateful.ParallelConfig[*KVStore, kvModel]{
	Config:           baseCfg,
	Workers:          3,
	MaxPrefixSteps:   3,
	MaxParallelSteps: 4,
	ParallelRetries:  5,
	AttemptTimeout:   2 * time.Second, // catches mutex/channel deadlocks without hanging `go test`
	CloneModel:       cloneKVModel,
	EqualModel:       equalKVModel,    // enables collision-safe backtracking cache (10x+ faster)
	HashModel:        hashKVModel,
	FinalSnapshot: func(sut *KVStore) func(kvModel) error {
		// Captured ONCE at quiescence before CloseSUT; returned closure never touches sut,
		// so linearizability search runs outside the synctest bubble with real LinearizeTimeout!
		snap := sut.Snapshot()
		return func(finalM kvModel) error {
			if !maps.Equal(snap, finalM.data) {
				return fmt.Errorf("final snapshot %v != model %v", snap, finalM.data)
			}
			return nil
		}
	},
})
```

Key tips for `RunParallel`:
- **Always set `EqualModel` (and `HashModel`)**: enables the collision-safe memoization cache (often reducing backtracking nodes by >10x).
- **Prefer `FinalSnapshot` over `CheckInvariant`** for parallel final-state verification: it captures the quiescent SUT state once and runs the backtracking check purely in memory.
- **Ambiguous timeouts (`stateful.ObserveIndeterminate`)**: If a concurrent RPC times out and may or may not have taken effect on the server, return `stateful.ObserveIndeterminate("timeout", step)` so the checker explores both outcomes.
- **Visual HTML timeline**: Run with `HOMUN_HTML_TIMELINE=1` (or `HOMUN_HTML_TIMELINE=/tmp/out`) to save a single self-contained HTML swimlane report for the final shrunk counterexample.
- **Virtual-time TTLs with `UseSyncTest: true` (or `homun.SyncTest(t, fn)`)**: a `time.Sleep(2 * time.Hour)` inside an action finishes in microseconds inside a Go 1.27 `synctest` bubble! For standalone non-stateful properties that need virtual time or bubble-scoped `t.Context()` / `t.Cleanup`, wrap the body in `homun.SyncTest(t, func(t *homun.T) { ... })` (failures and bubble deadlocks shrink normally). Remember `CloseSUT` must stop/join any background goroutines before returning.
- **Concurrency, fault-injection & crash-recovery recipes**: See [`examples/stateful/recipes_test.go`](../examples/stateful/recipes_test.go) (and [`docs/STATEFUL.md`](STATEFUL.md)) for cooperative `runtime.Gosched()` yield gaps, per-action fault enums (`0 = FaultNone` for clean shortlex shrinking), and quiescent crash-recovery via `FinalSnapshot` (cloning `finalM` before `onModelCrash(&m)` so DFS branches are never mutated in place).

---

## Part 7: Static Code Generation (`homun gen`) & CI

Avoid writing generator or stateful action boilerplate by hand. Declare specs programmatically in `*_test.go` using `github.com/ironpark/homun/spec` — **production files stay 100% untouched** (zero `homun` imports, zero struct tags, zero `//go:generate` lines):

```go
//go:generate homun gen

package shop

import (
	"time"

	"github.com/ironpark/homun/spec"
)

func _(o *Order) {
	spec.Struct(o)
	spec.Len(&o.ID, 4, 16)
	spec.Regex(&o.Email, `^[a-z]{3,10}@[a-z]{3,8}\.(com|io)$`)
	spec.OneOf(&o.Tier, "FREE", "PRO", "ENTERPRISE")
	spec.Custom(&o.CouponCode, genCouponCode)
	spec.Len(&o.Items, 1, 5)
	spec.Range(&o.Timeout, time.Second, 30*time.Second)
	spec.Ignore(&o.internalID)
}

func _(c Cache) {
	spec.Stateful(c)
}
```

Run `go generate ./...` to emit `gen_homun_test.go` (and `ext_gen_homun_test.go` for `package shop_test` specs), validated via `go/types` before writing to disk.

### Generics, `ArgsGens`, `spec.Bundle`, `spec.Skip`, and `spec.CustomArgs`

`homun gen` also supports generic structs (`func _[T any](p *Page[T])`), generic interfaces (`func _[K comparable, V any](r Repo[K, V])`), pointer/nullable element constraints (`spec.Elem`, `spec.NullElem`), `spec.ComplexRange`, per-method `ArgsGens` builders, explicit strict & mixed `spec.Bundle` resource pools, skipping methods (`spec.Skip`), and methods with arbitrary non-primitive parameters like `io.Reader` or callbacks (`spec.CustomArgs`):

```go
func _[T any](p *Page[T])              { spec.Struct(p) }
func _[K comparable, V any](r Repo[K, V]) { spec.Stateful(r) }

func _(b BlobStore) {
	spec.Stateful(b)
	spec.Skip(b.Close)
	spec.CustomArgs(b.Put)
}

func _(s SessionStore) {
	spec.Stateful(s)
	sessions := spec.Bundle("Sessions")
	sessions.Bind(s.Get, "id")
	sessions.Bind(s.Touch, "id")
	sessions.BindMixed(s.Revoke, "id")
}
```

- **Single-field / `Bundle.GenOr` overrides via `ArgsGens`**: Every non-custom stateful method with parameters emits `Default<Iface><Method>ArgsGens(...)` and `.Gen()`, so inside `With<Method>Args` you can override a single parameter (e.g., mixing live `m.sessions.GenOr(...)` handles with synthetic IDs) while keeping defaults for every other parameter with zero schema drift.
- **Explicit strict & mixed `spec.Bundle` pools**: Adds compile-time `Bundle<Pool>(m M) stateful.Bundle[T]` to `<Iface>Model`, handles multi-parameter empty-pool sentinels automatically, enforces safe value-comparable ID types (rejecting interfaces/floats), and omits `With<Method>Args` at compile time on bundle-bound methods (use `With<Method>UnboundArgs` for unbound or mixed fallback params). See `SessionStore` in [`examples/codegen/`](../examples/codegen/).
- For generic interfaces, `SuiteBuilder` guards mutable type parameters (like `[]byte`) via `WithClone<T>(slices.Clone)` or explicit `NoClone<T>()` opt-out; immutable types (`string`, `int`, value structs) require zero boilerplate.
- For `spec.CustomArgs` methods taking single-use handles (such as `io.Reader`), configure `.Prepare<Method>(func(args Args) Args { ... })` to build a fresh reader before every retry while preserving deep-cloning on other fields.
- Pass `-tags=integration` to load build-tagged packages and emit matching `//go:build` headers, and wire `.AfterStep(fn)` on generated suite builders to call `t.Target(...)` after every executed step.

### CI Drift Check

In CI, pass `-check` to guarantee generated test files stay strictly in sync with domain types:

```bash
homun gen -dir=./shop -check
```

---

## Part 8: Deterministic Simulation (`sim`), Overlay Injection (`homun test -inject`) & `homun ui`

Test distributed protocols, crash-consistent storage engines, and subtle concurrency interleavings in milliseconds with strict `v1:` replay — without changing production code:

1. **Deterministic Network / HTTP / Disk / Clock (`homun/sim`)**:
   - Wrap a sequential `stateful.Property(cfg)` inside `homun.SyncTest(t, ...)` and combine `sim.New` + `sim.Actions` (partitions, asymmetric delays, drops, crash/restart), `sim.NewTransport` (unmodified `net/http.Server` / `http.Client`), `sim.NewDisk` + `sim.DiskActions` (`PowerLoss`, `ArmPowerLoss`, `CrashStates`), and `sim.NewClock` + `sim.ClockActions` (drift rates, NTP jumps).
   - Call `net.AttachTrace(t, "Title")` and `disk.AttachTrace(t, node)` (plus `stateful.History` inside `Config.Final`) so any failing run emits a unified `homun.trace.v1` bundle:
     ```bash
     HOMUN_TRACE_JSON=/tmp/trace.json go test -run '^TestMyDST$' ./...
     homun ui /tmp/trace.json
     ```
2. **Zero-Leak Stdlib Overlay (`homun test -inject=os,time,sched`)**:
   - Keep production packages 100% stdlib (`os`, `time`, `sync`, `go`, channels) and bind `sim.MountDisk` / `sim.BindClock` / `sched.Run` in tests:
     ```go
     func TestUnmodifiedCache(t *testing.T) {
     	homun.Check(t, func(t *homun.T) {
     		disk := sim.NewDisk(sim.DiskConfig{})
     		defer sim.MountDisk("/data", disk)()
     		sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
     			// Calls unmodified production code using os.WriteFile, sync.Mutex, go ...
     		})
     	}, homun.WithWorkers(1)) // required when using global MountDisk/BindClock
     }
     ```
   - Execute via:
     ```bash
     homun test -inject=os,time,sched -v ./...
     ```

---

## Next Steps

- Explore the runnable examples in [`examples/basic`](../examples/basic/basic_test.go), [`examples/stateful`](../examples/stateful/), [`examples/e2e`](../examples/e2e/), and [`examples/codegen`](../examples/codegen/).
- Dive into the modular architecture specs: [`docs/DESIGN.md`](DESIGN.md) (Choice-Tape & Shrinker), [`docs/GENERATORS.md`](GENERATORS.md) (Distributions & Targeted PBT), [`docs/STATEFUL.md`](STATEFUL.md) (`Bundle[T]` & Linearizability), [`docs/DST.md`](DST.md) (`sim` Network/Transport/Disk/Clock), [`docs/SCHED.md`](SCHED.md) (`sched` & `-inject`), and [`docs/CODEGEN.md`](CODEGEN.md) (`homun` CLI).
- Inspect shrinking quality benchmarks in [`bench/shrinking/REPORT.md`](../bench/shrinking/REPORT.md) and [`bench/shrinking/REPORT-quality.md`](../bench/shrinking/REPORT-quality.md).
