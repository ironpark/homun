![homun](docs/assets/banner.webp)

[![CI](https://github.com/ironpark/homun/actions/workflows/ci.yml/badge.svg)](https://github.com/ironpark/homun/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/ironpark/homun.svg)](https://pkg.go.dev/github.com/ironpark/homun)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

English | [한국어](README.ko.md) | [日本語](README.ja.md) | [简体中文](README.zh-CN.md)

**Go 1.27+ Property-Based, Stateful, Linearizability, and Deterministic Simulation Testing (DST) Framework — zero-reflection generation & shrinking, 100% Go stdlib runtime.**

`homun` unifies property-based testing, model-based concurrency verification, and deterministic network/HTTP/disk/clock simulation on a single Choice-Tape engine — with two-stage shortlex shrinking, strict `v1:` replay, static codegen (`homun gen`), and a GPU visual trace inspector (`homun ui`).

> **New to `homun`?** Start with the **[Step-by-Step Tutorial](docs/TUTORIAL.md)** ([한국어 튜토리얼](docs/TUTORIAL.ko.md)) or run the live examples below with `go test -v -race ./examples/...`.

![homun detects a stale read in a parallel test. In a property test, it shrinks [157, 178] to [100] and replays the failure from the Choice-Tape.](docs/assets/homun.svg)

| Resource | What You'll Find |
| --- | --- |
| **[Tutorial](docs/TUTORIAL.md)** ([KO](docs/TUTORIAL.ko.md)) | 7-part hands-on guide: PBT → Generators → `Cover`/Stats → Fuzzing & Corpus → Stateful → Parallel & `synctest` → `homun gen` |
| **[Basic PBT & Fuzz Examples](examples/basic/basic_test.go)** | `homun.Check`, regex/recursive/stdlib generators, `t.Cover` & `WithStats`, shrinking demo, `homun.Fuzz` |
| **[Stateful & Parallel Examples](examples/stateful/)** | Sequential `stateful.Run`, Call/Step rules, concurrent `RunParallel` linearizability, `UseSyncTest`, and [recipes](examples/stateful/recipes_test.go) |
| **[End-to-End Showcases](examples/e2e/)** | 7 full-stack tests: [WAL KV](examples/e2e/wal_kv_e2e_test.go), [HTTP Session Gateway](examples/e2e/http_session_server_e2e_test.go), [Mini-Raft Lease DST](examples/e2e/dst_leader_lease_kv_e2e_test.go), [Crash-Consistent Disk WAL](examples/e2e/dst_wal_disk_e2e_test.go), [DST+Disk+Linearize Bundle](examples/e2e/dst_linearize_bundle_e2e_test.go), [Real `net/http` Transport DST](examples/e2e/dst_http_transport_e2e_test.go), [Per-Node Clock Lease DST](examples/e2e/dst_clock_lease_e2e_test.go) |
| **[Codegen Examples](examples/codegen/)** | Zero-production-edit structs (generics, recursion, stdlib domain types) & stateful interfaces (`ArgsGens`, strict & mixed `spec.Bundle`) via `homun/spec` |
| **[Architecture & Design](docs/DESIGN.md)** | [Core & Choice-Tape](docs/DESIGN.md) · [Generators & Targeting](docs/GENERATORS.md) · [Stateful & Linearize](docs/STATEFUL.md) · [DST (`sim`)](docs/DST.md) · [Controlled Concurrency (`sched`)](docs/SCHED.md) · [CLI & Codegen](docs/CODEGEN.md) · [CI & Nightly Exploration](docs/CI.md) · [Polyglot Draft RFC](docs/POLYGLOT_DRAFT.md) |
| **[Shrinking Benchmarks](bench/shrinking/REPORT.md)** | vs `rapid v1.3.0`: [jlink/shrinking-challenge](bench/shrinking/REPORT.md) (**99.5%**) & [Hypothesis quality suite](bench/shrinking/REPORT-quality.md) (**100.0%**) |
| **[AI Agent Skill](.agents/skills/homun/SKILL.md)** | Cross-agent skill (`agy`, Codex, Claude Code): `npx skills add ironpark/homun` |
| **[Changelog](CHANGELOG.md)** | Version history and Choice-Tape schema compatibility notes |

---

## Highlights

### Core Engine & Smart Exploration
- **100% Go Stdlib Runtime**: Root `github.com/ironpark/homun` (`gen`, `stateful`, `sim`) has **zero external dependencies**. The CLI (`cmd/homun`) lives in an isolated module so `x/tools` and `ggui` never enter your `go.mod`.
- **Go 1.27+ Ergonomics, Zero-Reflection Hot Path**: Concrete generic methods (`t.Draw("xs", gen.SliceOf(...))`, `g.Map`, `g.FlatMap`, `g.Filter`) with zero runtime reflection in generation and shrinking.
- **Unified Choice-Tape Shrinking & Strict Replay**: One two-stage shortlex shrinker works uniformly across scalar, recursive, differential, stateful, parallel, and DST tests — exporting deterministic `v1:` replay tokens, local failure caches, and `testdata/homun/` regression corpora.
- **Deep Bug-Finding Modes**:
  - **Multi-Core**: Deterministic `WithWorkers` / `HOMUN_WORKERS` (identical results across parallel worker counts) and `WithMaxFailures` multi-bug collection.
  - **Swarm, Coverage & CmpLog-Guided**: `WithSwarm()` (per-attempt branch subsetting), `WithCoverageGuided()` (live `testing.Coverage()` / `inject/cov` block + directed-edge counters + Redqueen `CmpLog` operand solving + structural/label novelty + `SpliceTape` crossover), and `homun explore -mode=adaptive` (UCB1 strategy scheduler) crack magic values and deep branches automatically.
  - **Targeted, Differential & Fuzzing**: `t.Target`/`t.TargetNamed` hill-climbing, `homun.CheckDiff` path-level structural diffs, and native `homun.Fuzz` (`testing.F`) integration.

### Stateful & Concurrent Linearizability
- **Write Rules Once, Run Sequentially & Concurrently**: Express Call/Step specs with `stateful.StaticRule`, `Rule`, or `BundleRule` (dynamic handle pools via `Bundle[T]` and ambiguous timeouts via `ObserveIndeterminate`).
- **Built-In Consistency Verifier**: `stateful.RunParallel` and `stateful.History` verify Linearizable, Sequential, and Causal (`CallWithDeps`/`RecordWithDeps`) histories with exact `BestPrefix` / `Blocked` failure diagnostics, `FinalSnapshot` crash checks, and `UseSyncTest` virtual-time bubbles.

### Full-Stack Deterministic Simulation (`homun/sim`)
Run multi-node distributed systems in milliseconds inside Go 1.27 `testing/synctest` bubbles with deterministic shrinking and strict replay:
- **Network (`sim.Network[M]`)**: Quiescent-sealed message routing with asymmetric cuts, delays, drops, reordering, duplicates, node crash/restart (`sim.Actions`), and post-fault liveness checks (`sim.HealAndConverge`).
- **TCP / HTTP (`sim.Transport`)**: Drop-in `net.Listener`, `net.Conn` (half-close, chunking, virtual deadlines, optional retransmission), and `http.Transport.DialContext` — test unmodified Go `net/http` servers & clients.
- **Virtual Disk (`sim.Disk`)**: Two-plane CoW crash-consistent filesystem with separate `File.Sync` vs `SyncDir`, `ArmPowerLoss`, exhaustive `CrashStates`, Linux `FsyncClearDirty`, torn writes, and `ENOSPC` (`sim.DiskActions`).
- **Per-Node Clocks (`sim.Clock`)**: Independent wall + monotonic clocks per node with skew, drift rates (`0.1x–10x`), NTP forward/backward wall jumps, and rate-aware timers (`sim.ClockActions`).
- **Async DST Linearizability (`stateful.History[M]`)**: Verify overlapping client RPCs at quiescence inside `Config.Final` without `RunParallel`.

### Zero-Leak Codegen & Visual Debugging
- **Production Zero-Leak `homun gen` (`homun/spec`)**: Declare struct and stateful specs programmatically in `*_test.go` via `github.com/ironpark/homun/spec` (zero tags, zero `//go:generate` in production files, full compile-time type safety & IDE rename refactoring). Generates `gen_homun_test.go` / `ext_gen_homun_test.go` for structs (generics, self & mutual recursion, `spec.Elem`/`spec.NullElem`, `spec.ComplexRange`) and interfaces (`ArgsGens`, strict & mixed `spec.Bundle`). Production code never imports `homun`.
- **GPU Trace Inspector & CI Triage (`homun ui`)**: Inspect unified `HOMUN_TRACE_JSON` bundles (`DST Sequence` + cluster topology, `Linearize Timeline` with virtual-time cross-linking, `Disk Trace`, `Concurrency`, `Corpus Explorer`) and `homun explore` CI reports (`homun ui -explore=artifacts/report.json` with baseline diffs, one-click trace loading, and `-emit-go` export commands) in one `CGO_ENABLED=0` app. Pair with the reusable [`.github/actions/explore`](.github/actions/explore/action.yml) GitHub Action ([CI Guide](docs/CI.md)).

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
| **Runtime & Go Version** | Stdlib-only root (`cmd/homun` isolated); Go 1.27+ | Stdlib-only; Go 1.23+ |
| **Struct & Interface Gen** | Zero-reflection `homun gen` + `homun/spec` (`*_test.go` specs, generics, self/mutual recursion, stateful & `spec.Bundle`) | Runtime reflection `rapid.Make[T]()` (no interface/stateful codegen) |
| **Shrinking Engine** | Two-stage Choice-Tape (99.5% / 100.0%, ~90–109 evals) | Bitstream (63.7% / 79.4%, ~4,340–4,529 evals) |
| **Stateful & Linearizability** | Sequential `Run`, Call/Step Rules, `Bundle[T]`, `RunParallel` & DST `History` linearizability (`BestPrefix`/`Blocked`) | Sequential `StateMachine`; no built-in linearizability checker |
| **Virtual Time & DST (`sim`)** | `SyncTest` + `sim.Network`, `sim.Transport` (`net.Conn`/`http`), `sim.Disk`, `sim.Clock` | `rapid.SyncTest` (Go 1.25+); no DST network/disk/clock packages |
| **Guided Exploration & Multi-Core** | `t.Target`, `WithSwarm`, `WithCoverageGuided`, `t.Cover` (Wilson UCB), `WithWorkers`, `WithMaxFailures` | Not built-in |
| **Differential Testing** | `homun.CheckDiff` / `DiffProperty` (double-clone isolation, path-level structural diffs) | Manual |
| **Fuzz, Replay, Corpus & UI** | `homun.Fuzz`, strict `v1:` `Replay`, local cache, `homun replay/corpus` & GPU `homun ui` | `rapid.MakeFuzz`, failfile save/replay, seed/checks flags |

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

### 6. Static Code Generation (`homun gen` + `homun/spec`)

Declare struct and stateful specs inside top-level `func _` / `func _[T any]` blocks in `*_test.go` — production files stay 100% untouched (zero `homun` imports, zero struct tags, zero `//go:generate` lines):

```go
// homun_spec_test.go
package shop

//go:generate homun gen

import (
	"time"

	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
)

func _(o *Order) {
	spec.Struct(o)
	spec.Len(&o.ID, 4, 16)
	spec.Custom(&o.Email, gen.Email)
	spec.Len(&o.Items, 1, 5)
	spec.Range(&o.Timeout, time.Second, 30*time.Second)
	spec.Ignore(&o.internalID)
}

func _(s SessionStore) {
	spec.Stateful(s)
	sessions := spec.Bundle("Sessions")
	sessions.Bind(s.Get, "id")
	sessions.BindMixed(s.Revoke, "id")
}
```

Then run `go generate ./...` (emits `gen_homun_test.go` / `ext_gen_homun_test.go`) and use the generated `DefaultOrderGens()` and `NewSessionStoreSuite(model)` in your tests:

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
| `-dir=<dir>` | Target package directory (default: `.`) |
| `-tags=<tags>` | Build tags passed to package loading/type-checking and emitted as `//go:build` header |
| `-check` | CI drift check: exit 1 if existing generated files differ or are orphaned |

#### `github.com/ironpark/homun/spec` Primitives

| Primitive | Description |
| --- | --- |
| `spec.Struct(x, opts...)` / `spec.Stateful(s, opts...)` | Mark a top-level `func _` / `func _[T any]` spec (options: `spec.Name("Stem")`, `spec.SkipUnexported()`) |
| `spec.Ignore(&x.F)` | Skip field (leaves zero value) |
| `spec.Range` / `Min` / `Max` | Closed compile-time numeric / `time.Duration` bounds |
| `spec.ComplexRange(&x.Z, minR, maxR, minI, maxI)` | Closed bounds for `complex64` / `complex128` |
| `spec.TimeRange` / `TimeMin` / `TimeMax` | Closed UTC bounds (`RFC3339` or `YYYY-MM-DD`) on `time.Time` |
| `spec.Len` / `MinLen` / `MaxLen` | Length bounds for `string`, slices, and maps |
| `spec.Regex(&x.S, pat)` / `spec.OneOf(&x.K, v...)` | Regex string generation or ordered discrete scalar set |
| `spec.Custom(&x.F, fn)` | Package-level or imported `func() homun.Gen[T]` (including generic helpers & `gen.Email` etc.) |
| `spec.Elem(&x.Ptr)` / `spec.NullElem(&x.Null)` | Unwrap `*T` or `sql.Null[T]` so any constraint applies to the inner element |
| `spec.Skip` / `CustomArgs` / `Bundle` (`Bind`, `BindMixed`) | Stateful method exclusion, custom arg hooks (`Prepare<M>`), and strict / mixed `Bundle.GenOr` handle pools |

#### Replay, Corpus, Visual Inspector & SVG CLI (`homun replay`, `homun corpus`, `homun ui`, `homun svg`)

```bash
homun replay <token-or-file>                                  # Decode & inspect replay metadata and choice values
homun replay -snippet=TestSortRegression <token-or-file>      # Emit copy-pasteable homun.Replay regression test
homun replay -run='^TestMyProp$' [-pkg=./...] <token-or-file> # Run isolated strict replay via go test
homun corpus list [-dir=testdata/homun]                       # Inspect committed .replay files
homun corpus prune [-dir=testdata/homun] [-dry-run]           # Safely remove corrupt v1 or duplicate entries
homun corpus prune -stale [-pkg=./...] [-dry-run]             # Run tests with HOMUN_CORPUS_PRUNE to prune schema-stale entries
homun ui [-corpus=testdata/homun] [trace.json]                # Launch GPU interactive DST / Linearize / Corpus / Disk / Concurrency inspector (Ctrl+E exports SVG)
homun ui -demo -lang=ko                                       # Override the system language with en, ko, or ja. English is the fallback.
homun ui -source-root=. trace.json                            # Play or pause with K and highlight recorded Go locations
homun svg [-o bug.svg] [-theme=auto|dark|light] trace.json    # Render self-contained GitHub-safe SVG diagrams for DST, Linearize, Concurrency & Disk traces (or -demo)
homun test -inject=os,time,sched,net,rand [-inject-cover] [-inject-deps] -v -race ./... # Run unmodified stdlib code against sim & sched via -overlay
homun explore -duration=15m -p=4 -frontier-dir=.homun-frontier -baseline=prev.json -sarif=explore.sarif -out=artifacts -summary=github ./... # Parallel continuous exploration with baseline diff, SARIF & persistent frontier
```

---

## Standard Generators (`homun/gen`)

- **Primitives**: `Bool`, `Byte`, `Rune`, `RuneFrom`, `ASCII`, `AlphaNumRune`
- **Integers**: `Int`, `Int8`, `Int16`, `Int32`, `Int64`, `IntRange`, `IntMin`, `IntMax`, `Uint`, `Uint8`, `Uint16`, `Uint32`, `Uint64`, `Uintptr`, `UintRange`, `UintMin`, `UintMax`
- **Floats & Complex**: `Float32`, `Float64` (`WithSpecialFloats()`), `FloatRange` (decimal grids + linear + IEEE-754 exponent-ordered subnormal/wide-range tier), `Complex64`, `Complex128`, `ComplexRange`
- **Strings & Bytes**: `String`, `StringN`, `StringOf`, `StringAlphaNum`, `StringUTF8`, `StringUTF8Edge`, `StringRegex`, `Bytes`, `BytesRegex`
- **Collections & Combinators**: `SliceOf`, `SortedSliceOf`, `UniqueSliceOf`, `UniqueSliceBy`, `Permutation`, `MapOf`, `MapOfValues`, `PtrOrNil`, `Const`, `OneOf`, `OneOfGen`, `Weighted` (`Weight`), `Recursive`
- **Stdlib Domain Types**: `UUIDv4`, `UUIDv7`, `Time`, `TimeZone`, `TimeWithZone`, `Duration`, `SQLNull` (`sql.Null[T]`), `BigInt`, `BigIntRange`, `BigRat` (`math/big`), `IPAddr` (`net/netip.Addr`), `IPPrefix` (`net/netip.Prefix`), `AddrPort` (`net/netip.AddrPort`), `NetIP`, `NetIPNet`, `MACAddr`, `URL`, `ParsedURL` (`*url.URL`), `URLValues`, `JSONValue` (`encoding/json/v2`), `JSONRawMessage`, `JSONTextValue` (`jsontext.Value`), `FSPath` (`fs.ValidPath`), `FileMode`, `HTTPMethod`, `HTTPHeader`, `HTTPCookie`, `Email`, `MailAddress` (`*mail.Address`)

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
- [`examples/e2e/`](examples/e2e/) — Full-stack showcases:
  - [`wal_kv_e2e_test.go`](examples/e2e/wal_kv_e2e_test.go) — CRC32-framed WAL + checkpoint compaction + fault injection + `t.TargetNamed` + crash recovery.
  - [`http_session_server_e2e_test.go`](examples/e2e/http_session_server_e2e_test.go) — HTTP session & wallet gateway (`Bundle[T]`, `UseSyncTest` 15m TTLs, `ObserveIndeterminate`, `t.Target`).
  - [`dst_leader_lease_kv_e2e_test.go`](examples/e2e/dst_leader_lease_kv_e2e_test.go) — 3-node Mini-Raft leader-lease KV simulation (`sim.Network` + `homun.SyncTest`).
  - [`dst_wal_disk_e2e_test.go`](examples/e2e/dst_wal_disk_e2e_test.go) — Crash-consistent WAL + checkpoint KV (`sim.Disk`, `DiskActions`, `ArmPowerLoss`, `CrashStates`).
  - [`dst_linearize_bundle_e2e_test.go`](examples/e2e/dst_linearize_bundle_e2e_test.go) — 3-replica KV combining `sim.Network`, `sim.Disk`, async `stateful.History` linearizability, and `homun ui` `kind: "bundle"` export.
  - [`dst_http_transport_e2e_test.go`](examples/e2e/dst_http_transport_e2e_test.go) — Unmodified Go `net/http.Server` + `http.Client` over `sim.Transport` (`net.Listener`/`net.Conn`) + `sim.Disk` + `stateful.History`.
  - [`dst_clock_lease_e2e_test.go`](examples/e2e/dst_clock_lease_e2e_test.go) — Per-node `sim.Clock` + `sim.ClockActions` catching wall-clock NTP jump and monotonic clock-drift lease split-brain bugs.
- [`examples/codegen/`](examples/codegen/) — Production zero-leak structs & stateful interfaces (`Cache`, `Repository[K, V]`, `BlobStore`, and `SessionStore` using `ArgsGens` & `-bundle`).

---

## Repository Structure

```text
.
├── homun.go, gen.go, t.go, corpus.go, diff.go, synctest.go # Core PBT/Diff/SyncTest runner, Gen[T], *homun.T, Swarm & Coverage-Guided
├── gen/                                # Zero-reflection standard generators
├── stateful/                           # Sequential & parallel linearizability runner, History[M], Call/Step Rules, Bundle[T]
├── sim/                                # Go 1.27 deterministic Network, TCP/HTTP Transport, virtual Disk & per-node Clock (DST)
├── internal/
│   ├── tape/                           # Choice-Tape codec, two-stage shortlex shrinker & Targeted/Coverage mutators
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
