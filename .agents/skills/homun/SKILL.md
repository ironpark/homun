---
name: homun
description: >-
  Writes, migrates, and debugs Go 1.27+ property-based, differential, stateful,
  and concurrent linearizability tests with github.com/ironpark/homun. Use when
  writing homun.Check, homun.CheckDiff, homun.Fuzz, homun.SyncTest, t.Target,
  t.Cover, stateful.Run, stateful.RunParallel (StaticRule, Rule, BundleRule,
  Bundle, IndeterminateResult, UseSyncTest), running homun gen (-type, -stateful,
  -bundle, homun struct tags), or reproducing failures with HOMUN_REPLAY,
  homun replay, and homun corpus.
license: MIT
compatibility: Go 1.27+ projects using github.com/ironpark/homun (and optionally github.com/ironpark/homun/cmd/homun CLI).
---

# homun — Go 1.27+ PBT, Stateful & Linearizability Testing

`homun` is a zero-reflection, stdlib-only Go 1.27+ testing framework built on a unified Choice-Tape engine. Follow the decision table, strict invariants, and verification loop below; load only the reference file needed for the current task.

## 1. Pick the Right API

| Goal | Use | Reference |
| --- | --- | --- |
| Property invariants over random inputs | `homun.Check(t, func(t *homun.T) { ... })` | [references/generators.md](references/generators.md) |
| Compare Candidate vs Reference oracle | `homun.CheckDiff(t, homun.DiffSpec[In, Out]{...})` | [references/cli-codegen-debug.md](references/cli-codegen-debug.md) |
| Reach extreme values / deep states | `t.Target(score)` / `t.TargetNamed(label, score)` (maximize; negate to minimize) | [references/generators.md](references/generators.md) |
| Guard against vacuous passes | `t.Classify(name, cond)` + `t.Cover(name, minPct, cond)` + `HOMUN_STATS=1` | [references/generators.md](references/generators.md) |
| Virtual-time property (TTL, timers, deadlines) | `homun.SyncTest(t, func(t *homun.T) { ... })` | [references/cli-codegen-debug.md](references/cli-codegen-debug.md) |
| Sequential / concurrent stateful & linearizability | `stateful.StaticRule` / `Rule` / `BundleRule` + `stateful.Run` / `RunParallel` | [references/stateful-parallel.md](references/stateful-parallel.md) |
| Deterministic network/fault simulation (DST) | `homun.SyncTest(t, stateful.Property(cfg))` + `sim.New` / `sim.Actions` / `net.AttachTrace` | [references/stateful-parallel.md](references/stateful-parallel.md) |
| Visual inspection of DST / Linearize / Corpus | `HOMUN_TRACE_JSON=1` + `homun ui [trace.json]` | [references/cli-codegen-debug.md](references/cli-codegen-debug.md) |
| Dynamic runtime handles (sessions, IDs, FDs) | `stateful.Bundle[T]` + `stateful.BundleRule` (or `homun gen -bundle`) | [references/stateful-parallel.md](references/stateful-parallel.md) |
| Ambiguous RPC timeouts in parallel tests | Implement `stateful.IndeterminateResult` (`IsIndeterminate() bool`) or `ObserveIndeterminate` | [references/stateful-parallel.md](references/stateful-parallel.md) |
| Zero-leak struct & interface test generation | `//go:generate homun gen -type=... / -stateful=... / -bundle=... -out=..._homun_test.go` | [references/cli-codegen-debug.md](references/cli-codegen-debug.md) |
| Coverage-guided fuzzing + corpus sharing | `homun.Fuzz(f, prop, homun.WithPropID("id"))` + matching `WithPropID` in `Check` | [references/cli-codegen-debug.md](references/cli-codegen-debug.md) |

## 2. Non-Negotiable Rules

### Core & Generators
1. **Shadow `*testing.T` with `t *homun.T`**: Always name the callback parameter `t *homun.T` inside `Check`/`Fuzz`/`Replay`/`SyncTest`. Calling the outer `*testing.T`'s `Fatalf` triggers `runtime.Goexit`, bypassing shrinking.
2. **Go 1.27 API split**:
   - **Transformations** are methods on `homun.Gen[T]`: `g.Map(fn)`, `g.FlatMap(fn)`, `g.Filter(pred)`, `g.IsZero()`, `g.Example(seed...)`.
   - **Constructors/combinators** are free functions in `github.com/ironpark/homun/gen`: `gen.SliceOf`, `gen.Permutation`, `gen.UniqueSliceBy`, `gen.MapOfValues`, `gen.RuneFrom`, `gen.StringOf`, `gen.FloatRange`, `gen.Recursive`, etc.
3. **Imperative struct composition**: Use `homun.Custom(func(s *homun.Source) T { ... })`. Never put test assertions inside generators; keep all-zero tapes terminating cleanly without discarding.
4. **Input isolation for mutable types**:
   - In `CheckDiff`, set `DiffSpec.Clone` whenever `In` is a slice/map/pointer so neither `Reference` nor `Candidate` can mutate the other's copy or corrupt drawn failure logs.
   - In `stateful.Rule` / `StaticRule` / `BundleRule`, set `CloneArgs` in `RuleOpts` / `BundleRuleOpts` for mutable slice/map/pointer args.

### Stateful, Parallel & `testing/synctest`
5. **Prefer Call/Step rules over manual `Action` structs**: Use `stateful.StaticRule`, `stateful.Rule`, and `stateful.BundleRule` (zero explicit type parameters on the common path). Use `gen.Const(struct{}{})` for 0-arg rules. For ambiguous RPC timeouts, implement `IsIndeterminate() bool` (`stateful.IndeterminateResult`) on the rule return type `R` instead of abandoning `Rule`/`BundleRule`.
6. **Parallel total operations**: Under `stateful.RunParallel`, `Pre` gates step planning against the post-prefix model; worker steps are NOT re-gated during linearizer DFS. Every concurrent action must handle concurrent deletion/expiry cleanly in `step` (never panic).
7. **Always set `EqualModel` + `HashModel` and prefer `FinalSnapshot`**: `FinalSnapshot` captures quiescent SUT state ONCE before `CloseSUT` and returns a pure `func(finalM M) error` closure. If simulating a crash inside `FinalSnapshot`, **always `m := cloneModel(finalM)` before mutating `m`** so backtracking DFS branches are never corrupted in place.
8. **`UseSyncTest: true` bubble contracts**:
   - `CloseSUT` must stop and join all SUT background goroutines before returning.
   - Never hold a `sync.Mutex` across `time.Sleep` or channel waits inside a synctest bubble; use a 1-buffered channel semaphore (`make(chan struct{}, 1)`) for serializing virtual-time sleeps.
   - For HTTP/service tests in synctest bubbles, invoke `http.Handler` in-process via `httptest.NewRequest` / `httptest.NewRecorder` (no OS sockets).

### Codegen, Replay & Corpus
9. **Production zero-leak**: Never import `homun` in production `.go` files. Annotate structs with `homun:"..."` tags and emit generated code strictly into `*_homun_test.go`.
10. **`-bundle` vs `With<Method>Args` / `With<Method>UnboundArgs`**: Methods bound via `-bundle=Pool:Method.param` reject `With<Method>Args` in `Validate()`. Append `?` (`-bundle=Pool:Method.param?`) to opt into mixed live+synthetic handles via `Bundle.GenOr` (no `Pre` `Contains` gate, customizable with `With<Method>MixedProb(p)` and `With<Method>UnboundArgs`), or use `With<Method>UnboundArgs(func(m M, gens *...ArgsGens) { ... })` to customize unbound/fallback parameters.
11. **Replay & corpus hygiene**: Never manually edit `.replay` tokens. Use `HOMUN_REPLAY='<token>' go test -run '^TestName$'` or `homun replay -run`. Assign `homun.WithPropID("stable_id")` whenever a test calls `homun.Check` multiple times or shares a corpus with `homun.Fuzz`.

## 3. References (Load Only What You Need)

- **[references/generators.md](references/generators.md)** — Full `homun/gen` catalog, Choice-Tape shrinking rules, `Custom`, `Cover`, and `Target` / `TargetNamed`.
- **[references/stateful-parallel.md](references/stateful-parallel.md)** — `StaticRule`/`Rule`/`BundleRule`/`Bundle[T]`/`IndeterminateResult` patterns, `RunParallel`, `UseSyncTest`, fault injection, and crash-recovery `FinalSnapshot`.
- **[references/cli-codegen-debug.md](references/cli-codegen-debug.md)** — `homun gen` flags/tags/`-bundle`/`ArgsGens`, `CheckDiff`, `Fuzz`, `SyncTest`, `homun replay` / `homun corpus`, and `HOMUN_*` env vars.

## 4. Mandatory Verification Loop

After writing or editing `homun` tests or generated files, run and verify:

```bash
# 1. Run with race detector and no cached result
go test -count=1 -race ./...

# 2. Check for vacuous tests or Pre-starved stateful actions
HOMUN_STATS=1 go test -v -count=1 -run '^TestTargetName$' ./...

# 3. If using homun gen, verify zero drift against checked-in *_homun_test.go
go generate ./... && homun gen <same flags> -check

# 4. When fixing a reported failure, reproduce strictly with the printed token
HOMUN_REPLAY='v1:...' go test -count=1 -run '^TestTargetName$' ./...
```
