# Changelog

All notable changes to `homun` are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.3.0] - 2026-12-16

### Added
- **Targeted Property-Based Testing (`t.Target` / `t.TargetNamed`)**:
  - Choice-Tape hill-climbing with `ModeMutate`, adaptive line search (doubling/halving), structure-aware `RepeatMeta` mutations (duplicate/delete/flip-stop/swap/truncate), flat-score guard (`bestScore == minScore`), and deterministic multi-label round-robin — with zero external dependencies and zero overhead when unused.
  - `homun.WithNoTargeting()` / `HOMUN_NO_TARGET=1`, `Result.TargetBest`, `Result.CoverChecks`, `WithStats()` target summary, and `stateful.Config.AfterStep` hook for guiding stateful & parallel prefix exploration.
  - Low-discrepancy post-warmup unbiased `ModeCheck` sampling for `t.Cover` when targeting is active (eliminating both hill-climbing bias and warmup `size` skew, while merging warmup conditional `Cover` requirements).
- **Strict Corpus Validation (`HOMUN_CORPUS_STRICT=1`)**: fails loudly in CI when any `.replay` entry in an executed property's `testdata/homun/` directory is unverifiable (empty/unreadable/oversized/symlink), corrupt, has a mismatched `PropHash`, or is schema-stale (instead of skipping quietly).
- **`stateful.ParallelConfig.AbortSUT`**: optional concurrency-safe abort hook invoked on `AttemptTimeout` inside a unified grace window alongside worker join before `CloseSUT` runs (skipping `CloseSUT` if workers or `AbortSUT` fail to exit in time, and detecting `runtime.Goexit` inside `CloseSUT`/`AbortSUT`).
- **`homun gen` Extended Type Coverage**:
  - Fixed-length arrays (`[N]T`, `[0]T`, named array types like `type Digest [16]byte`) in structs and stateful parameters (capped at length 1024).
  - `time.Time` struct tag bounds (`min=`/`max=` in RFC3339 or `YYYY-MM-DD` UTC).
  - Go 1.24+ generic struct/interface type aliases (`type BoxAlias[T any] = Box[T]`) AND non-generic aliases to instantiated generics (`type ConcretePair = Pair[int, string]`).
- **`homun version` CLI subcommand** with release ldflags injection.
- **GoDoc Runnable Examples**: testable `Example*` functions across `homun`, `gen`, and `stateful`.
- **v0.2.0 / v0.3.0 Runnable Examples**: generic `Page[T]`/`Repository[K, V]`/`BlobStore` codegen showcase under `examples/codegen/`, `ObserveIndeterminate` under `examples/stateful/`, and clean float / `SpanNode` unwrap / targeted demos.
- **CI & Release Automation**: Linux + macOS CI matrix with minimal `contents: read` permissions, and split `build`/`publish` Linux cross-compilation release workflow (`.github/workflows/release.yml`) producing `CGO_ENABLED=0` binaries for `linux`/`darwin`/`windows` (`amd64`/`arm64`) with SHA-256 checksums.

### Fixed
- **Signed integer (`gen.Int`/`gen.Int64`) shrinking**: added parity-preserving binary search in `runValueShrink` so zigzag-encoded signed integers reliably converge to minimal thresholds without exhausting shrink budget.
- **Replay & corpus integrity**:
  - `Source.Repeat` now checks `AtReplayBoundary()` only when `i >= minLen`, preventing stale replays from returning shorter-than-`minLen` slices.
  - Prior `t.Error` assertions and cleanup panics now take precedence over subsequent `OverrunSignal` (tape EOF), protecting genuine regressions from accidental pruning.
  - `saveCorpusEntry` and `homun corpus prune` confine all operations inside `os.Root`; `homun corpus prune -stale` aggregates cross-subtest events after `go test` completes so shared `WithPropID` entries in later subtests are never prematurely deleted.
  - `HOMUN_REPLAY` checks `PropHash` before rejecting unrelated tests with smaller `WithMaxDraws`.
- **Generators & regex**: excluded zero-weight indices from `DrawWeighted`'s choice space in all modes, anchored `gen.StringRegex` validation with `\A(?:...)\z`, and rejected `NaN` in `gen.PtrOrNil`.
- **Stateful parallel teardown**: `CloseSUT` panics, `Goexit`, and deadlocks are no longer swallowed on `Assume(false)` or `prefixIndeterminate` discards.
- **Codegen safety**: enforced `os.Lstat` regular-file checks before reading `-out` (blocking FIFOs/symlinks/unreadable files), `os.SameFile` directory comparison, lazy `homun/gen` import for `[N]T` structs, and declared-package-name import alias handling.

## [0.2.0] - 2026-12-15

### Added
- **Recursive Subtree Unwrap (`SpanNode`)**: `(*homun.Source).Node`, `gen.Recursive` depth-0 sentinel, and Choice-Tape shrinker Pass 2.5 collapse deeply nested recursive trees and `gen.JSONValue` counterexamples to minimal offending subtrees/scalars.
- **Clean Decimal Float Shrinking**: `gen.FloatRange` `[tier, sign, mag]` encoding shrinks floating-point counterexamples cleanly to integers, tenths, or hundredths (`500`, `-500`, `0.51`, `-0.51`) while guaranteeing closed `[lo, hi]` bounds for both `float32` and `float64`.
- **`homun gen` Generics & Partial Method Overrides**:
  - Generic structs (`Page[T]`, `Pair[K, V]`) and nested generic sibling instantiations (`Page[Item]`, `Box[Box[int]]`).
  - Generic stateful interfaces (`Repo[K, V]`) with `WithClone<T>` / `NoClone<T>` and automatic `reflect.TypeFor[P]()` mutability guards.
  - `-skip-methods` and `-custom-args` flags plus `Prepare<Method>` per-retry hook for non-primitive/single-use parameters (`io.Reader`, `func(...)`).
- **Linearizability Incomplete Operations & HTML Timeline**:
  - `stateful.ObserveIndeterminate(desc, step)` and incomplete-op search in `internal/linearize` (verified against 500 Porcupine subset-OR differential histories with 0 disagreements).
  - Self-contained, XSS-escaped HTML swimlane timeline export via `HOMUN_HTML_TIMELINE=1|<dir>` written once on the final shrunk failure.
- **Runtime-Coupled Stale Corpus Pruning**:
  - `homun.WithPropID(id)` stable property identities across `Check`, `Run`, `Fuzz`, and `Replay`.
  - `HOMUN_CORPUS_PRUNE=1|dry-run` and `homun corpus prune -stale` with Go 1.27 `os.Root` symlink confinement, `os.SameFile` + byte re-verification, and deferred `t.Cleanup` safety guards.

### Schema Evolution Note
`gen.FloatRange` (`Float32`, `Float64`), `gen.Recursive`, and `gen.JSONValue` changed Choice-Tape layout in `v0.2.0`. Re-capture any committed `v0.1.0` corpus entries for properties using these generators before pruning with `homun corpus prune -stale`.

## [0.1.0] - 2026-12-15

### Added
- Initial release of `homun` (zero-external-dependency Go 1.27+ stdlib root module + isolated `cmd/homun` codegen/corpus CLI).
- Unified 3-mode Choice-Tape engine (`Check`, `Fuzz`, strict `Replay`) with shortlex shrinking (`ddmin`, pairwise, value, equal-value, and repair passes).
- Standard generators (`gen`), Wilson-bounded `t.Cover` & `WithStats`, local out-of-tree failure cache, and permanent regression corpus (`HOMUN_SAVE_CORPUS=1`).
- Model-based sequential (`stateful.Run`) and concurrent linearizability (`stateful.RunParallel` with Go 1.27 `testing/synctest`, `FinalSnapshot`, `AttemptTimeout`, and `MaxUnknownRatio`) testing.
- Production zero-leak static code generator (`homun gen`) with struct tags (`min`, `max`, `min_len`, `max_len`, `regex`, `oneof`, `custom`, `-`) and CI drift check (`-check`).
