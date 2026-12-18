![homun](docs/assets/banner.webp)

# homun

[![CI](https://github.com/ironpark/homun/actions/workflows/ci.yml/badge.svg)](https://github.com/ironpark/homun/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/ironpark/homun.svg)](https://pkg.go.dev/github.com/ironpark/homun)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

English | [한국어](README.ko.md)

**Go 1.27+ Property-Based, Stateful, Linearizability, and Deterministic Simulation Testing (DST) Framework with zero-reflection generation & shrinking.**

`homun` brings unified Choice-Tape shrinking, deterministic multi-core property exploration, model-based stateful testing, concurrent linearizability verification, Go 1.27 `testing/synctest` deterministic network/fault simulation (`homun/sim`), native `testing.F` fuzzing integration, `go generate` static code generation, and a GPU interactive trace inspector (`homun ui`) to Go — with **zero external runtime dependencies**.

> **New to `homun`?** Start with the **[Step-by-Step Tutorial](docs/TUTORIAL.md)** ([한국어 튜토리얼](docs/TUTORIAL.ko.md)) or run the live examples below with `go test -v -race ./examples/...`.

![homun detects a stale read in a parallel test. In a property test, it shrinks [157, 178] to [100] and replays the failure from the Choice-Tape.](docs/assets/homun.svg)

| Resource | What You'll Find |
| --- | --- |
| **[Tutorial](docs/TUTORIAL.md)** ([KO](docs/TUTORIAL.ko.md)) | 7-part hands-on guide: PBT → Generators → `Cover`/Stats → Fuzzing & Corpus → Stateful → Parallel & `synctest` → `homun gen` |
| **[Basic PBT & Fuzz Examples](examples/basic/basic_test.go)** | `homun.Check`, `gen.StringRegex`/`Recursive`/`IPAddr`/`URL`/`JSONValue`, `t.Cover` & `WithStats`, shrinking demo, `homun.Fuzz` |
| **[Stateful & Parallel Examples](examples/stateful/)** | Sequential `stateful.Run`, Call/Step `StaticRule`/`BundleRule`, concurrent `stateful.RunParallel` with `FinalSnapshot` & `AttemptTimeout`, `UseSyncTest` virtual-time TTL, and concurrency/fault/crash-recovery [recipes](examples/stateful/recipes_test.go) |
| **[End-to-End Showcases](examples/e2e/)** | Flagship full-stack tests: [CRC-framed WAL + Checkpointed KV](examples/e2e/wal_kv_e2e_test.go) (`CloneArgs`, fault injection, `t.TargetNamed`, crash recovery), [HTTP Session & Wallet Gateway](examples/e2e/http_session_server_e2e_test.go) (`Bundle[T]` + `UseSyncTest` + `ObserveIndeterminate` + `t.Target`), [3-Node Mini-Raft Leader-Lease KV DST](examples/e2e/dst_leader_lease_kv_e2e_test.go) (`sim.Network` + `homun.SyncTest` + `AttachTrace`), [Crash-Consistent Disk WAL + Checkpoint KV](examples/e2e/dst_wal_disk_e2e_test.go) (`sim.Disk` + `DiskActions` + `ArmPowerLoss` + `CrashStates`), and [Replicated KV DST + Disk + Linearizability Bundle](examples/e2e/dst_linearize_bundle_e2e_test.go) (`stateful.History` + `Config.Final` + `homun ui` bundle) |
| **[Codegen Examples](examples/codegen/)** | Production zero-leak structs (`regex=`, `oneof=`, `netip.Addr`, `[N]T`, `time.Time` bounds, `Page[T]`) & stateful interfaces (`Cache`, `Repository[K, V]`, `BlobStore`, and `SessionStore` with `ArgsGens` & `-bundle`) |
| **[Architecture & Design](docs/DESIGN.md)** | Modular specs: [Core & Choice-Tape](docs/DESIGN.md), [Generators & Targeted PBT](docs/GENERATORS.md), [Stateful & Linearizability](docs/STATEFUL.md), [Deterministic Simulation Testing (DST)](docs/DST.md), [CLI & Codegen](docs/CODEGEN.md) |
| **[Shrinking Benchmarks](bench/shrinking/REPORT.md)** | Head-to-head results vs `rapid v1.3.0` on [jlink/shrinking-challenge](bench/shrinking/REPORT.md) (`99.5%`) and [Hypothesis quality suite](bench/shrinking/REPORT-quality.md) (`100.0%`) |
| **[AI Agent Skill](.agents/skills/homun/SKILL.md)** | Cross-agent Agent Skills package (`agy`, Codex, Claude Code) for writing & debugging `homun` tests (`npx skills add ironpark/homun`) |
| **[Changelog](CHANGELOG.md)** | Release notes and schema evolution notes across versions |

---

## Highlights

- **Zero External Runtime Dependencies**: `github.com/ironpark/homun` (including `gen`, `stateful`, and `sim`) depends exclusively on the Go standard library. The CLI lives in an isolated module (`cmd/homun`) so `golang.org/x/tools` and `ggui` never enter your application's `go.mod`.
- **Go 1.27+ Ergonomics**: Generic methods on concrete types (`t.Draw("xs", gen.SliceOf(...))`, `g.Map(...)`, `g.FlatMap(...)`, `g.Filter(...)`) with zero runtime reflection in generation and shrinking (`reflect` is confined to failure-report formatting/diffs and static rule validation).
- **Unified Choice-Tape Engine, Multi-Core Exploration, Targeted PBT & Differential Testing**: One representation drives `Check` (with deterministic multi-core `WithWorkers` / `HOMUN_WORKERS`), `CheckDiff` (`DiffSpec` / `DiffProperty` with structural path-level diffs), `Fuzz` (`HOMUN_SAVE_CORPUS=1` + `WithPropID` corpus sharing), strict `Replay`, local failure caching, permanent regression corpora, and Choice-Tape hill-climbing (`t.Target` / `t.TargetNamed`). A two-stage shortlex shrinker (`ddmin`, `SpanNode` subtree unwrap, clean decimal float shrinking, binary value reduction, span merge/reindex/reorder, coupled delta lowering, and value redistribution) works uniformly across scalar, recursive tree/JSON, nested struct, targeted, differential, stateful, and DST tests.
- **Sequential & Concurrent Stateful Linearizability**: Write Call/Step rules once with `stateful.StaticRule` / `Rule` / `BundleRule` (zero explicit type parameters on the common path) or custom `Action` / `Observation` types, and run both sequential model-based tests (`stateful.Run`) and concurrent linearizability checks (`stateful.RunParallel`, with `stateful.Bundle[T]` dynamic resource pools & retry handle re-binding, `ObserveIndeterminate` in-flight op exploration, `BestPrefix`/`Blocked` failure localization, automatic `action:<name>` execution labels under `HOMUN_STATS=1`, Go 1.27 `testing/synctest` virtual-time bubbles, and `HOMUN_HTML_TIMELINE` / `HOMUN_TRACE_JSON` export).
- **Deterministic Simulation Testing (`homun/sim`) & GPU Trace Inspector (`homun ui`)**: Simulate multi-node distributed protocols in milliseconds using Go 1.27 `testing/synctest` bubbles with quiescent sealing, asymmetric partitions, delays, message drops/duplications, and crash/restarts (`sim.Network[M]`, `sim.Actions`, `AttachTrace`), deterministic POSIX crash-consistency virtual disks (`sim.Disk`, `sim.DiskActions`, `ArmPowerLoss`, `CrashStates`, Linux `FsyncClearDirty`, torn writes, `ENOSPC`), and async overlapping DST linearizability (`stateful.History[M]` + `Config.Final`). Inspect unified `kind: "bundle"` traces (DST sequence, cluster topology, linearizability swimlanes with bidirectional virtual-time cross-linking, disk traces, and `.replay` corpora) interactively in `homun ui` (`CGO_ENABLED=0` across Linux/macOS/Windows).
- **Production Zero-Leak Codegen**: `homun gen` generates `*_homun_test.go` files from domain structs (including Go generics, guarded self-recursion, and guarded mutual recursion `A <-> B`), Go interfaces (including generic interfaces with `WithClone<T>`/`NoClone<T>` guards), per-method `ArgsGens` builders, strict and mixed `GenOr` (`?`) `-bundle=Pool:Method.param[?]` resource pools (`With<Method>UnboundArgs`, `With<Method>MixedProb`), and partial overrides (`-skip-methods`, `-custom-args`, `Prepare<Method>`). Production files never import `homun`.

---

## Shrinking Quality Benchmarks

Measured on identical generators, seeds (`1..100`), and default shrink budgets (`go1.27.4 darwin/arm64`, `make bench-shrinking`):

| Suite | Optimal (`homun` vs `rapid v1.3.0`) | Always Optimal Challenges | Mean Shrink Evals | Total Time | Report |
| --- | --- | --- | --- | --- | --- |
| **jlink/shrinking-challenge** (13 × 100 seeds) | **99.5%** (1293/1300) vs 63.7% | **11/13** vs 4/13 | **109** vs 4,529 | **0.34s** vs 10.91s | [`REPORT.md`](bench/shrinking/REPORT.md) |
| **Hypothesis `test_shrink_quality`** (46 × 100 seeds) | **100.0%** (4600/4600) vs 79.4% | **46/46** vs 34/46 | **90** vs 4,340 | **1.75s** vs 39.51s | [`REPORT-quality.md`](bench/shrinking/REPORT-quality.md) |

### Feature Comparison (`homun` vs `rapid v1.3.0`)

| Capability | `homun` | `rapid v1.3.0` |
| --- | --- | --- |
| **Runtime Dependencies & Go Version** | Stdlib-only root (`cmd/homun` isolated); Go 1.27+ | Stdlib-only; Go 1.23+ |
| **Struct & Interface Generation** | Zero-reflection `homun gen` (`*_homun_test.go`, struct tags, generics, self & mutual recursion, stateful suites, strict & `?` mixed `-bundle`) | Runtime reflection `rapid.Make[T]()` (primitives/collections/pointers/structs; no interface or stateful codegen) |
| **Shrinking Engine** | Two-stage Choice-Tape shrinker (99.5% / 100.0%, ~90–109 evals) | Bitstream shrinker (63.7% / 79.4%, ~4,340–4,529 evals) |
| **Stateful & Concurrent Testing** | Sequential `stateful.Run`, Call/Step Rules, `Bundle[T]` pools, concurrent `RunParallel` linearizability (`BestPrefix`/`Blocked`), HTML & JSON timelines | Sequential `rapid.StateMachine` (`t.Repeat`); no built-in linearizability checker |
| **Virtual Time & DST (`testing/synctest`)** | `homun.SyncTest(t, fn)`, `RunParallel` `UseSyncTest: true`, and `homun/sim` deterministic network/fault simulation (DST) | `rapid.SyncTest(t, fn)` (Go 1.25+); no concurrent linearizability or DST network package |
| **Iteration `Context()` / `Output()`** | Built-in `(*homun.T).Context()` & `(*homun.T).Output()` | `(*rapid.T).Context()` & `(*rapid.T).Output()` |
| **Targeted PBT, Coverage & Multi-Core** | `t.Target` / `t.TargetNamed` hill-climbing; `t.Cover` (Wilson UCB), `HOMUN_STATS=1`, deterministic `WithWorkers` / `HOMUN_WORKERS` | Not built-in |
| **Differential Testing** | `homun.CheckDiff` / `DiffProperty` (double-clone isolation, directional failure IDs, structural path-level diffs) | Manual |
| **Fuzzing, Replay, Corpus & Visual CLI** | `homun.Fuzz` (`HOMUN_SAVE_CORPUS=1` + `WithPropID` sharing), strict `v1:` `Replay`, local cache, `homun replay` / `corpus` / GPU `homun ui` CLI | `rapid.MakeFuzz`, automatic failfile save/replay (`-rapid.failfile`, `-rapid.nofailfile`), `-rapid.seed` / `-rapid.checks` flags |

---

## Requirements & Installation

Requires **Go 1.27+**.

```bash
# Runtime library (stdlib-only)
go get github.com/ironpark/homun

# Optional: CLI for codegen, replay, corpus & GPU visual inspector (`homun gen/replay/corpus/ui`)
go install github.com/ironpark/homun/cmd/homun@latest

# Optional: install shared AI coding agent skill (agy, Codex, Claude Code)
npx skills add ironpark/homun
```

---

## Quick Start

### 1. Property-Based Testing

Shadow the outer `t *testing.T` with `t *homun.T` inside `homun.Check` so failures, logs, and cleanups are isolated per iteration and safely re-evaluated during shrinking:

```go
package mypkg_test

import (
	"slices"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestSortIdempotent(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(-1000, 1000), 0, 64))

		sorted := slices.Clone(xs)
		slices.Sort(sorted)

		if !slices.IsSorted(sorted) {
			t.Fatalf("not sorted: %v", sorted)
		}
	})
}
```

### 2. Composing Generators

API rule: **constructors/combinators** are free functions in `gen` (`gen.SliceOf`, `gen.MapOf`, `gen.PtrOrNil`, `gen.OneOf`, `gen.Weighted`), and **transformations** are generic methods on `homun.Gen[T]` (`Map`, `FlatMap`, `Filter`). Use `homun.Custom` for imperative struct construction:

```go
windowGen := homun.Custom(func(s *homun.Source) TimeWindow {
	return TimeWindow{
		ID:       s.Draw(gen.UUIDv7()).String(),
		Email:    s.Draw(gen.StringRegex(`[a-z]{3,10}@[a-z]{3,8}\.(com|dev)`)),
		Start:    s.Draw(gen.Time(start, end)),
		Duration: s.Draw(gen.Duration(time.Second, 24*time.Hour)),
	}
})
```

### 3. Targeted Property-Based Testing (`t.Target`)

Guide exploration toward extreme inputs (buffer saturation, worst-case thresholds, or deep stateful queues) by emitting a finite heuristic score to **maximize** (pass `-metric` to minimize). `homun` automatically switches from warmup random checks into Choice-Tape hill-climbing with adaptive line search and structure-aware `Repeat` mutations, while preserving full shrinking and strict `Replay`:

```go
homun.Check(t, func(t *homun.T) {
	xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 100), 0, 50))
	sum := 0
	for _, v := range xs {
		sum += v
	}
	t.Target(float64(sum)) // maximize sum; use t.TargetNamed("label", score) for multiple metrics
	// assert invariant...
}, homun.WithChecks(300))
```

In stateful tests, use `stateful.Config.AfterStep` (`func(t *homun.T, sut S, m M)`) to call `t.Target(float64(len(m)))` after each executed step. Disable targeting at any time via `homun.WithNoTargeting()` or `HOMUN_NO_TARGET=1`. For automatic deep exploration without hand-crafted target metrics, enable **Swarm Testing** (`homun.WithSwarm()` / `HOMUN_SWARM=1`) and/or **Coverage-Guided Choice-Tape Exploration** (`homun.WithCoverageGuided()` / `HOMUN_COVERAGE_GUIDED=1`, leveraging live `testing.Coverage()` under `go test -cover` plus structural/label novelty and `SpliceTape` crossover).

### 4. Differential Testing (`homun.CheckDiff`) & Native Go Fuzzing

Compare a `Candidate` implementation against a `Reference` oracle with double-clone input isolation and directional failure signatures (`diff:value_mismatch`, `diff:ref_err_only`, `diff:cand_err_only`, `diff:err_mismatch`):

```go
homun.CheckDiff(t, homun.DiffSpec[[]byte, Parsed]{
	Gen:       gen.Bytes(0, 64),
	Clone:     slices.Clone[[]byte],
	Reference: parseSlow,
	Candidate: parseFast,
	Equal:     func(ref, cand Parsed) bool { return ref == cand },
})
```

Any `homun` property (including `homun.DiffProperty(spec)`) also plugs directly into Go's coverage-guided `testing.F` fuzzer. During `go test -fuzz=...`, shrinking is skipped for maximum throughput; during normal `go test`, failing seeds are automatically shrunk — and with `HOMUN_SAVE_CORPUS=1` (outside CI), verified via strict `ModeReplay` and saved under `testdata/homun/`. Pass the same `homun.WithPropID("...")` to both `homun.Fuzz` and `homun.Check` to share regression corpora across both:

```go
func FuzzReverseRoundTrip(f *testing.F) {
	homun.Fuzz(f, func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(-50, 50), 0, 32))
		cp := slices.Clone(xs)
		slices.Reverse(cp)
		slices.Reverse(cp)
		if !slices.Equal(xs, cp) {
			t.Fatalf("mismatch: %v != %v", cp, xs)
		}
	}, homun.WithPropID("reverse_roundtrip"))
}
```

### 5. Stateful & Concurrent Linearizability Testing

Separate side-effecting SUT calls from pure reference model transitions using concise Call/Step rules (`stateful.StaticRule`, `stateful.Rule`, `stateful.BundleRule` — zero explicit type parameters on the common path). The exact same rules run both sequentially and concurrently:

```go
putSpec := stateful.StaticRule(
	"Put", 3, putArgsGen,
	func(sut *KVStore, args putArgs) struct{} {
		sut.Put(args.key, args.val)
		return struct{}{}
	},
	func(m *kvModel, args putArgs, _ struct{}) error {
		m.data[args.key] = args.val
		return nil
	},
)
```

Run sequentially (`stateful.Run`) or concurrently with linearizability verification (`stateful.RunParallel`):

```go
// Sequential model-based testing
stateful.Run(t, baseCfg)

// Concurrent linearizability testing (+ optional Go 1.27 testing/synctest bubble)
stateful.RunParallel(t, stateful.ParallelConfig[*KVStore, kvModel]{
	Config:           baseCfg,
	Workers:          3,
	MaxPrefixSteps:   3,
	MaxParallelSteps: 4,
	ParallelRetries:  5,
	CloneModel:       cloneKVModel,
	EqualModel:       equalKVModel, // enables collision-safe backtracking cache
	HashModel:        hashKVModel,
	UseSyncTest:      true,         // virtualizes time.Sleep / timers inside synctest.Test
})
```

When a concurrency bug is detected, `homun` shrinks the parallel schedule and renders an ASCII operation timeline showing the exact overlapping calls that have no valid sequential linearization. Set `HOMUN_HTML_TIMELINE=1` (or `HOMUN_HTML_TIMELINE=/path/to/dir`) to export a self-contained HTML swimlane timeline once for the final shrunk failure. Passing runs automatically emit `action:<name>` (plus `stateful:empty_plan` / `stateful:all_pre_skipped`) execution labels visible under `HOMUN_STATS=1`. For ambiguous RPC timeouts or dropped responses, return `stateful.ObserveIndeterminate(desc, step)` from a custom `Action`. For SUTs that allocate dynamic handles (session IDs, file descriptors, rows), embed `stateful.Bundle[ID]` in your model and wire dependent actions with `stateful.BundleRule` (or `BundleSpec`) — `RunParallel` automatically re-binds fresh handles across every retry attempt. See [`examples/stateful/recipes_test.go`](examples/stateful/recipes_test.go) for runnable concurrency yield-gap, fault-injection, and crash-recovery recipes.

### 6. Static Code Generation (`homun gen`)

Annotate production structs with `homun:"..."` tags and add `//go:generate` directives — zero `homun` imports in production files:

```go
//go:generate homun gen -type=Order,LineItem -out=order_homun_test.go
//go:generate homun gen -stateful=Cache -out=cache_homun_test.go

type Order struct {
	ID         string        `homun:"min_len=4,max_len=16"`
	Email      string        `homun:"custom=genEmail"`
	Items      []LineItem    `homun:"min_len=1,max_len=5"`
	Timeout    time.Duration `homun:"min=1s,max=30s"`
	internalID int           `homun:"-"`
}
```

Then use the generated `DefaultOrderGens()` and `NewCacheSuite(spec)` in your `*_test.go` files:

```go
gens := DefaultOrderGens()
gens.Timeout = gen.Duration(2*time.Second, 10*time.Second) // override individual fields

homun.Check(t, func(t *homun.T) {
	order := t.Draw("order", gens.Gen())
	// assert domain invariants...
})
```

#### CLI Flags (`homun gen`)

| Flag | Description |
| --- | --- |
| `-type=A,B` | Generate `<Type>Gens` and `Default<Type>Gens(...)` for structs (including generics, guarded self-recursion, and guarded mutual recursion `A <-> B`) |
| `-stateful=IfaceA,IfaceB` | Generate `<Iface>Model`, `<Iface><Method>Args/ArgsGens/Action`, and `New<Iface>Suite` builder (including generic interfaces like `Repo[K, V]` with `WithClone<T>`/`NoClone<T>` safety guards) |
| `-bundle=Pool:Method.param[?],...` | Bind stateful method parameters to a compile-time `Bundle<Pool>(m M) stateful.Bundle[T]` method on `<Iface>Model` (append `?` for mixed live+synthetic `Bundle.GenOr` with `With<Method>MixedProb`; repeatable or `;`-separated) |
| `-skip-methods=M1,I.M2` | Skip specific stateful interface methods (unqualified only when one `-stateful` target is given) |
| `-custom-args=M1,I.M2` | Allow arbitrary parameter types (e.g. `io.Reader`, `func(...)`) by requiring a custom arg generator and providing an optional `Prepare<M>` per-retry hook |
| `-out=<file>` | Output path (default: `<first_type>_homun_test.go`) |
| `-pkg=<name>` | Output package name (default: source package name; supports `_test` external test packages) |
| `-dir=<dir>` | Target package directory (default: `.`) |
| `-tags=<tags>` | Build tags passed to package loading/type-checking and emitted as `//go:build` header |
| `-check` | CI drift check: exit 1 if the existing generated file differs |

#### Supported `homun` Struct Tags

| Tag | Applies To | Description |
| --- | --- | --- |
| `-` | Any field | Skip field (leaves zero value) |
| `min=<v>`, `max=<v>` | Int/Uint/Float, `time.Duration`, `time.Time` | Closed range bounds (e.g. `min=1,max=99`, `min=1s,max=30s`, `min=2025-01-01,max=2025-12-31` or RFC3339) |
| `min_len=<n>`, `max_len=<n>` | `string`, slices, maps | Length bounds (e.g. `min_len=1,max_len=16`) |
| `regex=<pat>` | `string` (and named strings) | Regex-driven string generation via `gen.StringRegex` (use `\\d` inside backtick tags) |
| `oneof=A\|B\|C` | `string`, Int/Uint (and named types) | Discrete value set via `gen.OneOf` |
| `custom=<fn>` | Any field | Call local zero-arg function `fn() homun.Gen[FieldType]` |

#### Replay, Corpus & Visual Inspector CLI (`homun replay`, `homun corpus`, `homun ui`)

```bash
homun replay <token-or-file>                                  # Decode & inspect replay metadata and choice values
homun replay -snippet=TestSortRegression <token-or-file>      # Emit copy-pasteable homun.Replay regression test
homun replay -run='^TestMyProp$' [-pkg=./...] <token-or-file> # Run isolated strict replay via go test
homun corpus list [-dir=testdata/homun]                       # Inspect committed .replay files
homun corpus prune [-dir=testdata/homun] [-dry-run]           # Safely remove corrupt v1 or duplicate entries
homun corpus prune -stale [-pkg=./...] [-dry-run]             # Run tests with HOMUN_CORPUS_PRUNE to prune schema-stale entries
homun ui [-corpus=testdata/homun] [trace.json]                # Launch GPU interactive DST / Linearize / Corpus / Disk inspector
```

---

## Standard Generators (`homun/gen`)

- **Primitives**: `Bool`, `Byte`, `Rune`, `RuneFrom`, `ASCII`, `AlphaNumRune`
- **Integers**: `Int`, `Int8`, `Int16`, `Int32`, `Int64`, `IntRange`, `IntMin`, `IntMax`, `Uint`, `Uint8`, `Uint16`, `Uint32`, `Uint64`, `Uintptr`, `UintRange`, `UintMin`, `UintMax`
- **Floats**: `Float32`, `Float64` (`WithSpecialFloats()`), `FloatRange` (decimal grids + linear + IEEE-754 exponent-ordered subnormal/wide-range tier)
- **Strings & Bytes**: `String`, `StringN`, `StringOf`, `StringAlphaNum`, `StringUTF8`, `StringUTF8Edge`, `StringRegex`, `Bytes`, `BytesRegex`
- **Collections & Combinators**: `SliceOf`, `SortedSliceOf`, `UniqueSliceOf`, `UniqueSliceBy`, `Permutation`, `MapOf`, `MapOfValues`, `PtrOrNil`, `Const`, `OneOf`, `OneOfGen`, `Weighted` (`Weight`), `Recursive`
- **Stdlib Domain Types**: `UUIDv4`, `UUIDv7`, `Time`, `Duration`, `IPAddr` (`net/netip.Addr`), `IPPrefix` (`net/netip.Prefix`), `AddrPort` (`net/netip.AddrPort`), `URL`, `JSONValue` (`encoding/json/v2`)

---

## Reproducing Failures, Cache & Regression Corpus

When a property fails, `homun` shrinks the counterexample and prints a single-line replay command:

```bash
HOMUN_REPLAY='v1:<propHash>:<count>:<schemaHash>:<hex>' go test -run '^TestMyProp$'
```

- **Local failure cache**: Outside CI, failures are cached under `os.UserCacheDir()/homun/` so re-running `go test` immediately re-checks the last failing counterexample first without polluting your git working tree.
- **Permanent regression corpus (opt-in)**: Run with `HOMUN_SAVE_CORPUS=1` (outside CI) to persist a failing tape under `testdata/homun/<test>/`. Committed `.replay` files are automatically replayed by `homun.Check` before random exploration on every test run (while `homun.Fuzz` replays `testdata/fuzz/<FuzzName>/` and shares saved `.replay` regressions with `homun.Check` via matching `homun.WithPropID`).

### Environment Variables

| Variable | Effect |
| --- | --- |
| `HOMUN_CHECKS=<n>` | Override number of checks per `homun.Check` (default `100`) |
| `HOMUN_WORKERS=<n>` | Deterministic multi-core `ModeCheck` worker count (`homun.WithWorkers(n)`, identical across parallel `n >= 2` with bounded `<= 2*n` window; properties must be concurrency-safe, or pin `WithWorkers(1)`) |
| `HOMUN_SEED=<uint64>` | Pin the PRNG seed for deterministic exploration |
| `HOMUN_REPLAY=<token>` | Strictly replay a single encoded Choice-Tape token |
| `HOMUN_SAVE_CORPUS=1` | Save shrunk failing tapes into `testdata/homun/` in `Check` and non-fuzzing `Fuzz` (strict `ModeReplay`-verified; ignored when `CI=true`) |
| `HOMUN_CORPUS_PRUNE=1\|dry-run` | Prune (or preview) confirmed schema-stale corpus entries during `go test` (ignored when `CI=true`; use `homun.WithPropID` in multi-`Check` tests) |
| `HOMUN_CORPUS_STRICT=1` | Fail `go test` if any entry in an executed property's `testdata/homun/` directory is unverifiable, corrupt, has a mismatched `PropHash`, or is schema-stale (recommended in CI) |
| `HOMUN_HTML_TIMELINE=1\|<dir>` | Export a self-contained HTML timeline once for the final shrunk parallel or DST (`sim.Network.AttachTrace`) failure (`1` writes to `t.ArtifactDir()` with `-artifacts`, or `os.TempDir()/homun-timelines` otherwise) |
| `HOMUN_TRACE_JSON=1\|<dir>\|<file.json>` | Export a `homun.trace.v1` JSON trace once for the final shrunk parallel or DST failure (open directly in `homun ui`) |
| `HOMUN_NO_CACHE=1` | Bypass local out-of-tree failure cache |
| `HOMUN_NO_TARGET=1` | Disable targeted hill-climbing (`t.Target`/`t.TargetNamed`) while keeping score validation and passive `Result.TargetBest` recording |
| `HOMUN_SWARM=1` | Enable deterministic per-attempt Swarm Testing (`homun.WithSwarm()`, varied weighted branch subsets, sequence lengths, and edge bias with zero Choice-Tape schema drift; may lower multi-branch `t.Cover` hit rates unless paired with guided mode) |
| `HOMUN_COVERAGE_GUIDED=1` | Enable coverage-guided Choice-Tape exploration (`homun.WithCoverageGuided()`, tracking live `testing.Coverage()` under `go test -cover` plus structural/label novelty and `SpliceTape` crossover; forces sequential execution overriding `WithWorkers`) |
| `HOMUN_STATS=1` | Log sorted `Label` (including automatic stateful `action:<name>` labels) / `Classify` / `Cover` / `Target` distribution table via `t.Logf` (visible with `go test -v` or on failure; `Cover` threshold failures always print the table automatically) |
| `HOMUN_MAX_SHRINKS=<n>` | Override maximum shrink evaluations (default `1000`) |
| `HOMUN_MAX_DRAWS=<n>` | Override maximum choice draws per property iteration (default `100000`) |
| `HOMUN_MAX_FAILURES=<n>` | Collect and independently shrink up to `n` distinct failure signatures per run (`homun.WithMaxFailures(n)`, default `1`) |
| `HOMUN_SHRINK=any` | Allow shrinking across different failure signatures (default preserves original signature) |

---

## Runnable Examples

All examples live under `examples/` and are verified continuously with `go test -race ./examples/...`:

- [`examples/basic/basic_test.go`](examples/basic/basic_test.go) — Core PBT, `gen.StringRegex`/`UUIDv7`/`Time`/`Duration`, `FlatMap` dependent generation, shrinking demo, and `homun.Fuzz`.
- [`examples/stateful/`](examples/stateful/) — Sequential `stateful.Run`, concurrent `stateful.RunParallel`, `UseSyncTest` virtual-time TTL testing, lost-update race detection, and [`recipes_test.go`](examples/stateful/recipes_test.go) (cooperative yield gaps, per-action fault injection, and `FinalSnapshot` crash recovery).
- [`examples/e2e/`](examples/e2e/) — End-to-end showcases: [`wal_kv_e2e_test.go`](examples/e2e/wal_kv_e2e_test.go) (CRC32-framed WAL + atomic batching + checkpoint compaction + fault injection + `t.TargetNamed` + crash recovery), [`http_session_server_e2e_test.go`](examples/e2e/http_session_server_e2e_test.go) (HTTP session & wallet gateway combining `Bundle[T]`, `UseSyncTest` virtual-time 15m TTLs & ticker reaper, `IndeterminateResult`/`ObserveIndeterminate` 504 timeouts, and `t.Target`), [`dst_leader_lease_kv_e2e_test.go`](examples/e2e/dst_leader_lease_kv_e2e_test.go) (3-node Leader-Lease Replicated KV deterministic simulation with `sim.Network` + `homun.SyncTest`), [`dst_wal_disk_e2e_test.go`](examples/e2e/dst_wal_disk_e2e_test.go) (crash-consistent WAL + checkpoint KV engine with `sim.Disk`, `DiskActions`, `ArmPowerLoss`, and `CrashStates`), [`dst_linearize_bundle_e2e_test.go`](examples/e2e/dst_linearize_bundle_e2e_test.go) (3-replica KV combining `sim.Network`, per-node `sim.Disk`, async overlapping `stateful.History` linearizability, and `homun ui` `kind: "bundle"` export), and [`dst_http_transport_e2e_test.go`](examples/e2e/dst_http_transport_e2e_test.go) (unmodified Go `net/http.Server` + `http.Client` over `sim.Transport` `net.Listener`/`net.Conn` backed by `sim.Disk` and `stateful.History`).
- [`examples/codegen/`](examples/codegen/) — Production zero-leak structs & stateful interfaces (`Cache`, `Repository[K, V]`, `BlobStore`, and `SessionStore` using `ArgsGens` & `-bundle`).

---

## Repository Structure

```text
.
├── homun.go, gen.go, t.go, corpus.go, diff.go, synctest.go # Core PBT/Diff/SyncTest runner, Gen[T], *homun.T, corpus/cache
├── gen/                                # Zero-reflection standard generators
├── stateful/                           # Sequential & parallel linearizability runner, Call/Step Rules, Bundle[T]
├── sim/                                # Go 1.27 deterministic network & virtual disk crash simulation (DST)
├── internal/
│   ├── tape/                           # Choice-Tape codec, two-stage shortlex shrinker & Targeted PBT mutator
│   ├── linearize/                      # Backtracking linearizability checker + ASCII/HTML timelines
│   ├── regexgen/                       # Sound regexp/syntax-driven string generator
│   ├── valfmt/                         # Safe cycle/budget-bounded value formatting
│   └── difftest/                       # Isolated nested module: differential tests vs porcupine
├── cmd/homun/                          # Isolated nested module: `homun` CLI (gen, replay, corpus, ui, version)
├── bench/shrinking/                    # Isolated nested module: shrinking quality benchmarks vs rapid
├── examples/                           # Runnable examples (basic, stateful, e2e, codegen)
└── docs/                               # Tutorials & modular design specs (DESIGN, GENERATORS, STATEFUL, DST, CODEGEN)
```

See [`docs/TUTORIAL.md`](docs/TUTORIAL.md) for a step-by-step hands-on tutorial and [`docs/DESIGN.md`](docs/DESIGN.md) for the modular architecture documentation ([Generators & Targeted PBT](docs/GENERATORS.md), [Stateful & Linearizability](docs/STATEFUL.md), [Deterministic Simulation Testing](docs/DST.md), [CLI & Codegen](docs/CODEGEN.md)).
