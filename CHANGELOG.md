# Changelog

All notable changes to `homun` are documented in this file.

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and this project adheres to [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

## [0.18.0] - 2027-01-02

### Added
- **Overlay directed-edge coverage & Redqueen `CmpLog` guided mutation (`inject/cov`, `internal/injectrt`, `internal/tape`, `homun`, `cmd/homun/internal/overlay`)**:
  - Extended `inject/cov` with lock-free directed control-flow edge counters (`edgeCounters`, `SnapshotEdges`, `BeginIter`), per-iteration bounded `CmpLog` capture with per-site loop starvation caps (`DrainCmpLog`), and generic integer/string comparison probes (`CmpEq`/`CmpNe`/`CmpLt`/`CmpLe`/`CmpGt`/`CmpGe`, `CmpStrEq`/`CmpStrNe`).
  - Added `internal/tape.MutateCmpLog` solving `homun/gen` direct/unsigned, positive/negative offset `IntRange`, and symmetric ZigZag integer encodings as well as `Bytes`, `StringN`, `StringAlphaNum`, and `StringUTF8` `RepeatMeta` encodings while preserving downstream Choice-Tape alignment.
  - Wired directed edges (`edges=+N`), per-site CmpLog closeness breakthroughs (`cmp=+N`), and Redqueen candidate prioritization into `coverageEngine`, and extended `-inject-cover` AST rewriting to wrap non-constant concrete integer/string comparisons with zero-newline pinpoint patches.
- **Adaptive UCB1 exploration scheduler & coverage telemetry (`homun`, `cmd/homun/internal/explore`, `cmd/homun`)**:
  - Added `-mode=adaptive` to `homun explore` implementing a deterministic scale-normalized UCB1 multi-armed bandit over `default`, `swarm`, and `coverage` strategies driven by newly discovered findings, runtime coverage/edge/bucket/novelty/CmpLog progress, and frontier corpus growth (leaving `-mode=mixed` round-robin unchanged).
  - Emitted coverage, edge, bucket, novelty, CmpLog progress, and corpus size fields in `exploreEvent` JSONL telemetry and surfaced aggregated `coverage` & `strategy_stats` summaries in `report.json`, Console, and Markdown outputs.
- **Sequential & Causal consistency models (`internal/linearize`, `stateful`)**:
  - Added `ConsistencyModel` (`ConsistencyLinearizable`, `ConsistencySequential`, `ConsistencyCausal`) to `internal/linearize.Config` and exported it on `stateful.HistoryConfig` and `stateful.ParallelConfig`, disabling WGL earliest-return pruning for non-real-time models and adding Kahn topological cycle detection + transitive closure across single-word and `>64`-op multi-word bitsets.
  - Added `History.CallWithDeps` and `History.RecordWithDeps` with strict `Reset`-safe `OpID` validation and transitive dependency bridging across omitted unresolved read-only calls.
- **Distributed DST liveness convergence helper (`sim`)**:
  - Added `sim.HealAndConverge[M]` and `sim.ConvergeConfig` to deterministically heal partitions/delays, restart crashed nodes (all or selective), invoke optional per-step `Tick` hooks, and pump virtual time and message delivery until `Check()` succeeds or `MaxSteps` expires (wrapping `Check()`'s last error and `homun.WithFailureID`).
- **Multi-language expansion architecture draft (`docs/POLYGLOT_DRAFT.md`)**:
  - Added exploratory RFC comparing polyglot architectures (`homun engine` protocol + thin SDKs, shared wire specs + native ports, and WASI host DST).
- **CI adoption, GitHub Composite Action & workflow enhancements (`.github/actions/explore`, `.github/workflows`, `docs/CI.md`)**:
  - Added official reusable GitHub Composite Action `.github/actions/explore/action.yml` with SHA-256-verified release binary installation (plus `source` and `local` build modes), automatic `actions/cache@v4` frontier corpus persistence, safe env-var argument wiring, SARIF 2.1.0 Code Scanning upload, artifact upload, `$GITHUB_STEP_SUMMARY` reporting, and structured outputs (`exit-code`, `report-json`, `report-md`, `sarif-file`, finding/round/check counts).
  - Added dogfooding `.github/workflows/nightly-explore.yml` running adaptive exploration against example suites, updated `.github/workflows/ci.yml` to cache all nested module `go.sum` files, enforce `HOMUN_CORPUS_STRICT=1`, and test `bench/shrinking`, and added [docs/CI.md](docs/CI.md).
- **`homun ui` Explore Report Viewer & `ggui v0.47.0` window enhancements (`cmd/homun/internal/ui`, `cmd/homun`)**:
  - Added `-explore=<report.json>` to `homun ui` and a dedicated **Explore** tab (`Ctrl+6`) with baseline diff filtering (`All`, `New`, `Existing`, `Known`, `Verified`, `Resolved`), coverage & adaptive UCB1 telemetry display, confined trace path validation, one-click **Open Trace** loading directly into DST/Linearize/Disk/Concurrency tabs, and copyable `homun replay -emit-go` commands (with English, Korean, and Japanese localization).
  - Enabled `ggui v0.47.0` window `AppID`, `PlacementKey` geometry persistence, `IdleMotion` GPU idle power savings, and `ggui/inspect/panel` support for debug inspector builds.
- **`v1:` Choice-Tape golden replay stability regression suite (`gen`)**:
  - Added `gen/golden_replay_test.go` locking `v1:` Choice-Tape schema hashes, choice counts, and decoded values (both zero-tape minimal values and non-trivial multi-branch values) across 31 core `homun/gen` primitives and combinators so unintentional wire-format drift fails CI immediately.

### Changed
- **Pre-`v1.0` public API cleanup (`stateful`, `sched`, `cmd/homun/internal/codegen`)**:
  - Removed the shadowed `UseSyncTest` field from `stateful.ParallelConfig`; `RunParallel` now uses the embedded `Config.UseSyncTest` field directly (accessible as `cfg.UseSyncTest` on values, and set inside `Config: stateful.Config{..., UseSyncTest: true}` in struct literals).
  - Unexported the unused `sched.Scheduler` type (`sched.scheduler`), keeping `sched.Run` and `sched.Config` as the public scheduler entry points.
  - Omitted `With<Method>Args` generation (and its dead `Validate()` conflict check) on `spec.Bundle`-bound methods (`Bind`/`BindMixed`) in `homun gen`, turning invalid overrides into compile-time errors while keeping `With<Method>UnboundArgs` and `With<Method>MixedProb` for unbound and mixed fallback parameters.

### Fixed
- **`GOFLAGS=-trimpath` test portability (`cmd/homun/internal/explore`, `cmd/homun/internal/overlay`)**:
  - Resolved repository root via `os.Getwd()` walk in `explore_test.go` (falling back to `runtime.Caller(0)`) and loaded stdlib packages via `go/packages` instead of `go/importer.Default()` in `symbols_test.go`, so the full test suite passes cleanly under `GOFLAGS=-trimpath`.

## [0.17.0] - 2027-01-01

### Added
- **Parallel execution, baseline diff, and SARIF 2.1.0 (`cmd/homun/internal/explore`, `cmd/homun`)**:
  - Added `-p <n>` to execute up to `n` packages concurrently per round in isolated temp dirs while reconciling findings in deterministic package order.
  - Added `-baseline=<report.json>` (validated regular non-symlink `homun.explore.v1` JSON) to classify findings as `new`, `existing`, or `resolved`, display diff tables in Console/Markdown output, and scope `-fail-on=new` against the baseline.
  - Added `-sarif=<path>` pure-stdlib SARIF 2.1.0 exporter with rule definitions, severity levels, `partialFingerprints`, relative POSIX locations, and atomic non-symlink writes (usable with or without `-out`).
- **Persistent coverage-guided frontier corpus (`homun`, `cmd/homun/internal/explore`, `cmd/homun`)**:
  - Added `homun.WithFrontierDir(dir)`, `HOMUN_FRONTIER_DIR`, and `homun explore -frontier-dir=<dir>` to persist and reload bounded `os.Root`-confined `v1:` `*.frontier` replay tokens (up to 64 files / 64 KiB each per property) across runs without modifying `testdata/homun`.
- **Overlay-level coverage instrumentation for `-inject` (`inject/cov`, `internal/injectrt`, `homun`, `cmd/homun/internal/overlay`, `cmd/homun`)**:
  - Added stdlib-only lock-free `github.com/ironpark/homun/inject/cov` (`NumSlots = 65536`, `Enable`, `Hit`) bridged through `internal/injectrt.OverlayCovHooks` into `coverageEngine` (`mode=overlay` with new block hits and AFL hit-count buckets).
  - Added `-inject-cover` to `homun test` and automatic overlay coverage in `homun explore -inject=...` (`mixed`/`coverage` modes or explicit `-cover=true`) while preserving exact line numbers and skipping `init()`, `//go:nosplit`, `//go:noescape`, and synthetic `_testmain` cache artifacts.

### Changed
- **CLI UI dependency update (`cmd/homun`)**:
  - Updated `github.com/ironpark/ggui` from `v0.33.1` to `v0.47.0` and migrated direct imports from `github.com/ironpark/{ggfx,ggwd}` to `github.com/ggstaxx/ggfx v0.24.0` and `github.com/ggstaxx/ggwd v0.12.2`.

### Fixed
- **Windows process-tree cleanup (`oracle`)**:
  - Added stdlib-only Windows Job Object management (`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` + `TerminateJobObject`) in `oracle/proc_windows.go` so timed-out or closed external oracle subprocesses terminate their full descendant tree cleanly.
- **Directory ownership & symlink hardening (`internal/atomicfile`)**:
  - Rejected symlink target files, non-regular targets, and symlink or foreign-owned parent directories in `atomicfile.WriteFile` (allowing root-owned sticky system temp directories such as `/tmp`).
- **API & environment documentation (`homun`)**:
  - Documented `Branch.Weight == 0` defaulting to `1` on `Branch`/`(*T).Choose` and `HOMUN_*` environment variable precedence and option interactions in `options.go`.

### Schema Evolution Note
- **`sched.GenSchedule` monotone octave decoding (`sched`)**:
  - Unified priority-change step decoding to `off = (frac * span) / (scheduleMaxFrac + 1)` across all octaves `b ∈ [0..13]`, eliminating non-monotonicity from `frac % span` for `b ∈ [1..9]` while preserving `[span, 2*span-1]` coverage and `frac=0 -> span` zero-tape minimality. Existing `v1:` replay tokens that draw `sched:plan` with `b ∈ [1..9]` and non-zero `frac` may decode to different `ChangePoint.Step` values.
- **`gen.OrNil` / `gen.PtrOrNil` probability boundaries (`gen`)**:
  - Aligned `nilProb == 0` and `nilProb == 1` with `gen.SQLNull`: `nilProb == 0` skips the leading bool choice and draws directly from the inner generator (all-zero tape yields non-nil minimal value), and `nilProb == 1` returns `nil` with `0` draws without invoking the inner generator. Existing `v1:` replay tokens using `OrNil(0|1, ...)` or `PtrOrNil(0|1, ...)` change `Choice`/`SchemaHash` layout; interior `0 < nilProb < 1` schemas are unchanged.

## [0.16.2] - 2026-12-31

### Fixed
- **Core engine & formatter safety (`homun`, `internal/tape`, `internal/valfmt`)**:
  - Fixed `valfmt.GoLiteral` binary-search OOB panic on boundary-length strings, bounded quoting and map-key sorting (`maxSortScan` + value tie-breaker + `NaN`-safe `MapRange`), and preserved `diffMap` tie-group output lines with deterministic `largeMapsEqual` budgeting.
  - Prevented `startShrinkWorkerPool` permanent deadlock when `workerPropFactory` exits via `runtime.Goexit()`, validated non-nil property/callback arguments in `Check`/`Run`/`Fuzz`/`Replay`, wired `deadlockCount` exhaustion to `ShrinkBudgetExhausted`, reported `FailureSig: "gave_up"`, and preserved `WithSeed(0)` in failure reports.
  - Fixed `Source.Repeat` replay-boundary handling via an active-repeat stack, remapped `relParent` in `SubSchemaHash`, guarded `codec` hex length overflow, bounded `coverage_engine` seen sets, confined `loadCachedReplay` via `os.Root`, formatted panic/cleanup values safely via `formatPanicOrErr`, serialized `appendPruneReport`, and added `internal/tracesite` unit tests.
- **IPC, CLI & Explore hardening (`homun`, `cmd/homun`, `cmd/homun/internal/explore`)**:
  - Migrated `HOMUN_CORPUS_PRUNE_EVENTS` (including `DUP_PROPID`) and `HOMUN_REPLAY_EVENTS` to JSONL with strict single-segment `.replay` / non-symlink confinement in `removeStaleEventConfined`.
  - Eliminated PGID reuse kill races in `explore` (`verifyReplay` and `executePackageRound`), fixed `sigDone`/`signal.Stop` shutdown ordering and watcher joins, preserved caller `context.Canceled` instead of reporting `duration_elapsed`, rejected negative budgets, stripped ANSI escapes from all console fields, capped `test2json` state maps, and switched `homun replay -emit-go` import detection to AST selector analysis with atomic non-symlink writes.
- **Oracle, Chaos & Generator hardening (`oracle`, `chaos`, `gen`, `internal/regexgen`)**:
  - Eliminated post-`Wait` process-group kill races in `oracle`, returned `io.ErrUnexpectedEOF` on unterminated EOF, reset subprocesses on malformed JSON, distinguished `oracle:canceled` from `ErrTimeout`, and sanitized control characters in `stderrSuffix`.
  - Fixed `chaos/sql` `unpop` FIFO/epoch ordering and `chaosDriverConnector` close/lock races, `chaos/http` `truncatedReadCloser` close race, and zero-value `byKind` panics.
  - Stripped monotonic readings in `gen.Time`, cached `gen.TimeZone` locations, removed `*big.Int` fast-path allocations in `gen.TimeStep`, and capped `internal/regexgen` expansion estimates.
- **Stateful & Linearizability (`stateful`, `internal/linearize`, `internal/testhook`)**:
  - Unwrapped wrapped `IndeterminateResult` errors in rule observation, rejected copied `SeqRule` specs inside `RunParallel`, aligned `RunParallel` `UseSyncTest` bubble teardown/Windows warmup/close-`Goexit` detection and `t.Context()` cancellation ordering, avoided unnecessary timeline rendering on passing `History.Check`, fixed `Step error.Error` prefix matching, and removed redundant `Bundle.Items()` copies.
  - Enforced `maxBucketLen = 64` unconditionally on `linearize` cache buckets, removed redundant `CloneModel`/double bucket lookups on backtrack, amortized timeout polling, and guarded timeline/HTML/JSON rendering against extreme `int64` spans and negative bounds.
- **Deterministic Simulation (`sim`)**:
  - Made `NodeClock.Sleep` closed-check and timer arming atomic under one lock, added nil/zero-value guards on `Timer.{Stop,Reset}`, bounded `Conn.ooo` entries/bytes with overflow-safe sequence math and `O(K log K)` draining, added `Conn.readOff` cursor compaction, cleared acked `unacked` backing slots, fixed `Conn.Write` chunk math, normalized Windows device/extended path prefixes in `MountDisk`, avoided full-queue payload cloning in `hasFuturePending`/`PumpFiltered`, normalized `rootID` on `EventDropFull`, guarded `diskActionTornBytes` against huge `units`, and aligned `Disk.Truncate` POSIX slash handling.
- **Controlled Concurrency, Inject Shims & Overlay Compiler (`sched`, `inject/net`, `cmd/homun/internal/overlay`, `cmd/homun/test.go`)**:
  - Enforced 1-token serialization and abort/send-panic recovery across lowered multi-comm `select` statements (calling `Point()` before receive LHS assignment) and lowered `for range ch` loops via `sched.SelectEnterBlock`/`SelectAbort`.
  - Fixed `Tracked` aborted-before-finished precedence, joined the `sched.Run` watchdog goroutine cleanly, added zero-alloc `hasRunnableLocked`, tracked cross-bubble `sched.Map` ownership, corrected outside-bubble `Cond` diagnostics, bounded `lockdep` depth/edges/witnesses with memoized symbolization, and released `globalLockMu` before worker-local mutations in `sweepResidualLocksLocked`.
  - Panicked on nil `ctx` in bound `inject/net.ListenConfig.Listen` and preserved parent `context.Canceled` in `Dialer.DialContext`.
  - Closed `-inject=os`, `-inject=net`, and `-inject=rand` bypass gaps (`crypto/tls.LoadX509KeyPair`, `os/exec.{Command,CommandContext,LookPath}`, `crypto/tls.Dialer.{Dial,DialContext}`, `crypto/rand.{Int,Prime,Text,Read}`, dot-imports), linearized `applyBytePatches` to `O(L + P log P)` with identical tie-breaking, added GOPATH fallback, switched `verifyOverlaidPackages` to in-memory bytes without `NeedTypesInfo`, hardened overlay output permissions/atomicity (`0o700`/`0o600`, non-symlink), and hardened `homun test` (`GOFLAGS=-C`, `-cover=false`, `--` handling, 0-rewrite warning, `-keep-overlay` path on error).
- **Codegen, UI/SVG & Build (`cmd/homun/internal/codegen`, `cmd/homun/internal/ui`, `cmd/homun`, `Makefile`)**:
  - Replaced legacy `-skip-methods`/`-custom-args`/`-bundle`/`min_len`/`max_len` references in codegen diagnostics with `spec.*` APIs, included generic type-parameter args in `Default...ArgsGens(...)` hints, memoized `isMutableType`/`hasNoCopyLock`/`hasPtrOnlyLockUnlock`/`validateCloneableType`, aligned `sync/atomic.Value` no-copy handling across `spec.Struct` and `spec.Stateful`, hardened `isSyntheticTestMain`, extended `substituteTypeParams` to composite types, and handled multi-line block comments in `extractFileBuildConstraint`.
  - Replaced per-event `maps.Clone` snapshots in DST/Sched UI canvases with periodic checkpoints, prebuilt `dupLinks` once, capped/deduplicated topology nodes with set/map lookups, enforced regular-file/non-symlink checks and `SchemaVersion` validation in `ui.LoadFile`, moved CLI error prefixes to `cmd/homun/{ui,svg}.go`, fixed `svg_sections` duration overflow with section render caps and omission banners, fixed `svgWrap` ellipsis, rejected symlinks in `WriteSVG`, widened `canvas_disk` bin math to `int64`, and styled `"unknown"` linearize verdict badges in amber.
  - Updated `Makefile` formatting, vetting, test, and zero-dep targets to exclude non-repository directories (`./target`, `./drafts`, `docs`, `cmd`, `bench`).

## [0.16.1] - 2026-12-23

### Fixed
- **`sim.PipeHTTP.RoundTrip` fast-handler `select` race (`sim`)**:
  - Prioritized an already-closed `rw.headerReady` over `reqCtx.Done()` when a fast handler returns or panics (`http.ErrAbortHandler`) and invokes its deferred `cancel()` before `RoundTrip` enters `select`, eliminating intermittent `context canceled` failures under `-race`.

### Changed
- Surfaced `v0.16.0` APIs (`CheckDiffWithFixture`, `homun/oracle`, `ObserveNovelty`, `Config.CheckOnError`, `Config.HashModel`, `homun replay -emit-go`, `HOMUN_SHRINK_TIMEOUT`) in `.agents/skills/homun/SKILL.md` and `.agents/skills/homun/references/migration-triage.md`.

## [0.16.0] - 2026-12-23

### Added
- **Fixture-Backed Differential Testing & External Process Oracle (`homun`, `homun/oracle`)**:
  - Added `homun.DiffSpec.FormatDiff` (panic-safe, UTF-8-bounded custom mismatch diff hook with `valfmt.Diff` fallback) and `homun.DiffFixtureSpec[F, In, Out]` with `homun.CheckDiffWithFixture` / `homun.RunDiffWithFixture` for multi-worker fixture-backed differential testing.
  - Added infrastructure-error isolation in `DiffProperty` so external oracle faults are never silently masked as `diff:both_err` parity or passed to user `EqualErr` callbacks, while preserving `WithFailureID` propagation on directional error mismatches.
  - Added stdlib-only `github.com/ironpark/homun/oracle` (`Process[Req, Resp]`, `ProcessConfig`, `Start`, `Fixture`, `RunFixture`) managing persistent JSONL external oracle subprocesses with per-call timeouts, `ReadyLine` startup handshakes, bounded stderr tail capture, process-group cleanup, lazy auto-restart across shrinking, and distinct `oracle:{timeout,crash,decode,encode,closed}` failure IDs.
- **Stateful Novelty Guidance, Error-Atomicity & Blind-Spot Diagnostics (`homun`, `homun/stateful`)**:
  - Added `(*T).ObserveNovelty(kind, hash)` and `(*T).CoverageGuided()` for domain-specific novelty feedback into `WithCoverageGuided()` (zero-alloc no-op when disabled), bounded per-kind novelty tracking with low-cardinality hot-focus gating, and O(1) 3D slice indexing for `runtime/coverage.WriteCounters` in standalone `-covermode=atomic` binaries.
  - Added `stateful.Config.HashModel` (feeding model state hashes alongside automatic action bigram/trigram transitions into `WithCoverageGuided()`, and inherited by `ParallelConfig` when `ParallelConfig.HashModel` is nil).
  - Added `stateful.Config.CheckOnError` and `stateful.ObserveErr` to assert rollback/error-atomicity immediately after failed SUT calls (automatically wired for `RuleErr`/`StaticRuleErr`/`NoArgRuleErr` and single-`error` `Rule`/`StaticRule`/`NoArgRule`/`BundleRule`, reporting `stateful:error_atomicity:<action>`).
  - Added `HOMUN_STATS=1` stateful diagnostics reporting `[WARN] never-executed actions` (for both `Run` and `RunParallel`) and active action transition pair coverage (`A->B`).
- **Deterministic Parallel & Span-First Shrinking, `HOMUN_SHRINK_TIMEOUT`, & Flaky Diagnosis (`homun`, `internal/tape`)**:
  - Enabled deterministic speculative batch-parallel shrinking when `WithWorkers(n > 1)` is active (reusing a shared per-worker fixture pool across failures, committing strictly in lowest-index order to preserve identical minimal counterexamples across worker counts).
  - Added span-first full-group deletion in Pass 1 (`runSpanDDMin`) to collapse irrelevant slices/sequences in a single evaluation.
  - Added `HOMUN_SHRINK_TIMEOUT` environment variable support and actionable `flaky diagnosis:` details in failure reports distinguishing initial non-reproduction, signature drift, choice/schema divergence, and final-verification flakes.
- **Standalone Zero-`homun` Go Reproducer Export (`homun replay -emit-go`, `internal/valfmt`)**:
  - Added `homun replay -emit-go=<TestFunc> -run=<pattern> [-pkg=./...] [-out=<file>] <token-or-file>` to capture drawn values (`valfmt.GoLiteral`) and executed stateful steps via append-only JSONL replay traces and emit a `gofmt`-formatted standalone Go test function with zero `homun` imports.
- **Static SVG Bug Visualization (`homun svg`, `cmd/homun/internal/ui`)**:
  - Added pure-stdlib SVG 1.1 renderer (`RenderSVG`, `WriteSVG`, `DefaultSVGExportPath`) covering all five `homun.trace.v1` trace kinds (`dst`, `linearize`, `sched`, `disk`, and multi-section `bundle`) with zero external URLs, strict XML 1.0 escaping, hover `<title>` tooltips, event windowing banners, and `auto` (`prefers-color-scheme: dark`), `dark`, and `light` themes.
  - Added `homun svg [-o out.svg] [-theme=auto|dark|light] [-section=all|dst|linearize|disk|sched] [-width=1120] [-max-events=60] [-title=...] [-demo] [trace.json]` CLI subcommand for GitHub PRs, Issues, Markdown docs, and CI summaries.
  - Added **Export SVG** (`Ctrl+E`) header action and footer status feedback in `homun ui` (with English, Korean, and Japanese localization).

## [0.15.1] - 2026-12-19

### Fixed
- **Windows `sim.Root` Parity (`sim`)**:
  - Rejected `\` in `sim.Root.FS()` paths on Windows (matching Go 1.27 `os.isValidRootFSPath`) so `io/fs` operations do not translate literal backslashes into directory separators.
  - Preserved `syscall.ENOTDIR` in `(*sim.Root).RemoveAll` on Windows (where `syscall.ENOTDIR == ERROR_PATH_NOT_FOUND` matches `fs.ErrNotExist`).
- **CI & Windows Test Portability (`cmd/homun`, `inject/os`)**:
  - Cleared `CI` in `TestCorpusPruneStaleProtectDupPropIDDryRunAndSymlink` seeding subprocesses and aligned Windows host `Chmod`/`Chown`/`Lchown`/`Symlink` test expectations.

## [0.15.0] - 2026-12-19

### Added
- **Core PBT Safety & Ergonomics (`homun`)**:
  - Added `(*T).CoverOneOf` and `(*T).CoverBool` to register all expected variants upfront and prevent silent-pass dynamic-label coverage traps.
  - Added vacuous `Cover`/`Sometimes` observation diagnostics (`Result.VacuousWarnings`, `[WARN]` lines in `HOMUN_STATS=1`) and opt-in `homun.WithStrictCoverage()`.
  - Added deterministic Choice-Tape-seeded `(*T).RandReader()` / `(*Source).RandReader()` (`math/rand/v2` ChaCha8, mutex-guarded, strict `HOMUN_REPLAY` compatible) for `crypto/*` key generation and nonces.
  - Added `(*T).Scope(name, fn)` nested failure-ID scoping, `homun.WithFailureID(id, err)` / `homun.FailureIDOf(err)`, and named branch dispatch `(*T).Choose(label, homun.Case/WeightedCase...)`.
- **Generator Combinators (`homun/gen`)**:
  - Exposed `Source` primitives (`BoolP`, `Chance`, `WeightVal`, `WithEdges`, `IntRangeEdges`), rejection-free exclusion & distinctness (`NonZeroByte`, `Excluding`, `Different`, `DistinctIndexPair`, `DistinctPair`, `Sample`), byte mutation & fixed-size arrays (`BytesN`, `Bytes8`, `Bytes16`, `Bytes32`, `FlipBit`, `TamperBytes`), unit-aligned time/duration (`DurationStep`, `TimeStep`), and collection/tuple ergonomics (`RuneOf`, `StringFrom`, `Subset`, `Subsequence`, `OneOfSlice`, `Index`, `ElementOf`, `Pair`/`Tuple2`, `Map2`, `Cases`/`Case`/`WeightedCase`).
- **Generic Chaos Controller (`homun/chaos`)**:
  - Added `chaos.Controller[F comparable]` (`NewController`, `Arm`, `ArmFor`, `SetSchedule`, `Clear`, `Next`, `NextFor`, `Stats`) and `chaos.FaultAction[S, M, F]` for deterministic fault injection on custom domain interfaces.
- **Stateful Ergonomics & Model Helpers (`homun/stateful`)**:
  - Added unified `Config.Init func(t *homun.T) (S, M)` (with deterministic retry sub-tape replay in `ParallelProperty`) and `Config.CloseSUTErr func(S) error` teardown invariant assertions.
  - Propagated `homun.WithFailureID(id, err)` through `step`, `CheckInvariant`, `CloseSUTErr`, and `FinalSnapshot` (`FinalErr`).
  - Added `Cloner[T]` auto-detection in `Rule`, `StaticRule`, `BundleRule`, and `homun.CheckDiff`, functional options (`WithPre`, `WithFormat`, `WithCloneArgs`, `WithNoArgPre`/`Format`, `WithBundlePre`/`Format`/`CloneArgs`), ergonomic constructors (`StaticRuleErr`, `RuleErr`, `NoArgRule`, `NoArgRuleErr`, `VoidRule`, `StaticBundleRule`, `MixedBundleRule`, sequential-only `SeqRule`/`StaticSeqRule`), and deterministic `ModelHasher` (`HashSlice`, `HashMap`, `Bundle.Hash`).
- **Core Execution Model (`homun`)**:
  - Added per-worker lifecycle fixtures `homun.CheckWithFixture` / `homun.RunWithFixture` (one fixture per worker under `WithWorkers(n > 1)`, zero contention, deterministic cleanup).
  - Added bounded finite-domain exhaustive mode `homun.Exhaust` / `homun.RunExhaust` (lexicographic Choice-Tape DFS odometer supporting 0-draw properties, `Assume` subtree pruning, and strict `v1:` replay tokens) and verified 0-draw `Check`/`SyncTest`/`Replay`/corpus support.
  - Added a one-time diagnostic log when a single test invokes `homun.Check` multiple times without explicit `homun.WithPropID(...)` (keeping single-`Check` tests silent).
- **DST & `SyncTest` Helpers (`homun`, `sim`)**:
  - Added `homun.Settle()` and `homun.AdvanceUntil(target)` virtual-time helpers.
  - Added `sim.PipeHTTP` (`NewPipeHTTP`, `RoundTrip`, `Client`, `Wait`, `Close`) for zero-socket streaming HTTP tests inside `homun.SyncTest`, `(*sim.Network).DeliverAll`/`Pump`/`PumpFiltered` packet-pumping helpers, and `(*sim.Transport).ServeHTTP`/`HTTPClient` bubble-safe HTTP server fixtures.

### Fixed
- **Stdlib Compatibility Parity & Safety (`sim`, `sched`, `inject/time`, `overlay`)**:
  - Registered deterministic `homun.SyncTest` bubble-exit teardown hooks (`internal/injectrt`) so unstopped `sim.Ticker` / `inject/time.Tick` instances exit `homun.SyncTest` cleanly while still preserving `synctest` deadlock detection during the test.
  - Extended `sim.Disk` volatile GC reachability to include open directory inodes, keeping files created inside unlinked pinned `*sim.Root` handles alive until `Root.Close()` and reclaiming the unreachable subtree cleanly upon close.
  - Aligned `inject/time` `(*Timer).Stop`/`Reset` and `(*Ticker).Stop`/`Reset` nil-receiver and `d <= 0` panic ordering with Go 1.27 stdlib, and wired `sched.Cond` cross-bubble ownership tracking under `globalLockMu` (`FailureSharedLock` across parallel `WithWorkers` bubbles and `FailureUntracked` on concurrent outside-bubble use).
  - Blocked `net/http.{Dir,ServeFile,ServeTLS,ListenAndServeTLS}` and `(*net/http.Server).{ServeTLS,ListenAndServeTLS}` under `-inject=os`, and `(*net/http.Server).{ListenAndServe,ListenAndServeTLS}` method calls/expressions under `-inject=net` (while keeping `http.ServeFileFS`, `srv.Serve(ln)`, and `sim.NewHTTPClient(env).Get(...)` working).
- **Stateful, Explore, & UI Edge-Case Fixes**:
  - Preserved Attempt 0 `Config.Init` `t.Errorf` / custom `FailureID` when `CloseSUTErr` / `CloseSUT` / `t.Cleanup` also fails in `stateful.ParallelProperty`, and propagated `homun.WithFailureID` from `FinalErr` in `(*stateful.History).Check`.
  - Fixed `homun explore` Markdown cell/text escaping for backslash-pipe (`\|`) and full ECMA-48 ANSI CSI/OSC sequences, and fixed `homun ui` `eventPlayer` `Next`/`Prev` stepping from unselected (`-1`) or stale indices.

### Changed
- Audited and expanded `.agents/skills/homun/` (`SKILL.md` and `references/*.md`) with full coverage of the new APIs and anti-misuse checklists (`gen.BoolP`/`NonZeroByte`/`Excluding`/`DistinctIndexPair`, `t.RandReader`, `t.CoverOneOf`/`WithStrictCoverage`, `t.Assume` vs bare `return`, `t.TB()`, `CheckWithFixture` vs `WithWorkers(1)`, `Exhaust`, `Config.Init`/`CloseSUTErr`/`ModelHasher`, `PipeHTTP`/`DeliverAll`/`Pump`/`ServeHTTP`, `TransportConfig{RetransmitInterval: 0}`, and `-inject` HTTP bypasses), and added concise runnable examples in `examples/basic/ergonomics_test.go` and `examples/stateful/ergonomics_test.go`.

## [0.14.0] - 2026-12-19

### Added
- **Stdlib Compatibility Expansion for `inject` & `sched` (`sim`, `sched`, `inject/{time,sync,os,path/filepath}`, `cmd/homun/internal/overlay`)**:
  - **`time.Ticker`, `time.Tick`, `time.AfterFunc`**: Added `sim.Ticker` (`NodeClock.NewTicker`) with unbuffered `C()` (`cap == len == 0`), phase-aligned grid timestamps, canceling `Stop`/`Reset` waiting for in-flight delivery exit, and preserved `synctest` deadlock detection for unread tickers; added `NodeClock.AfterFunc` (always invokes `fn` unlocked, including immediate `d <= 0` and `Reset(<= 0)`); wired `inject/time` (`Ticker`, `NewTicker`, `Tick`, `AfterFunc` with `sched.Tracked`) and nil-safe `sched.TimeAfterFunc` / `sim.TimeAfterFunc` selector rewrites when `-inject=time` is off.
  - **`sync.Cond`, `sync.Map`, `sync.Pool`**: Added `sched.Cond` / `sched.NewCond` (`stateBlockedCond` / `"blocked_cond"` / `C1` lock IDs, dynamic forwarding `Locker`, atomic copy checking, abort/panic-safe waiter cleanup), `sched.Map` (all 10 Go 1.27 methods backed by owned storage + `defer Unlock` + insertion-sequence `Range` snapshots incl. `NaN` keys + `AtomicPoint` spin-wait demotion), and `sched.Pool` (per-run LIFO pool inside `sched.Run`, `sync.Pool` outside), exported through `inject/sync`.
  - **`os.DirFS`, `os.Root`, `os.OpenRoot`, `os.OpenInRoot`, `os.CopyFS`, `os.Truncate`, `os.SameFile`, `filepath.Walk`, `filepath.WalkDir`**: Added `Disk.Truncate`, `sim.SameFile` (`diskID` + `inodeID`), and inode-/BootGen-pinned `sim.Root` (`Disk.OpenRoot`, component-wise traversal checking `missing/../x` → `ENOENT`, `file/` → `ENOTDIR`, `RemoveAll(".")` → `EINVAL`, high perm rejection, `fs.ReadLinkFS`). Added `inject/os` shims (mount-root `Stat`/`Lstat`/`File.Stat` basename remapping, call-time `DirFS` returning `*inject/os.File` and `fs.ReadLinkFS`, destination-pinned `CopyFS` deferring directory creation until `"."` succeeds and returning `errors.ErrUnsupported` on symlinks) and new `github.com/ironpark/homun/inject/path/filepath` shim (`Walk`, `WalkDir`).
  - **Closed-world overlay enforcement**: Added `filepathSymbolPolicy`, `os.Root`/`time.Ticker` type-assertion escape guards in `overlay.go`, and bidirectional exported method-set, signature, object-kind, and field parity checks in `TestClosedWorldStdlibClassification` (including `sync.{Mutex,RWMutex,WaitGroup,Once}`).

### Changed
- Added generic `Queue[T]` and `Heap[T]` in `internal/collections` (and `cmd/homun/internal/collections.Heap`), replacing `sim.Listener.queue` slice shifts with O(1) queueing, unifying `sim.Disk` reachability BFS, and replacing `container/heap` usage in `cmd/homun/internal/ui/linear_layout.go`.
- Split large runtime and CLI modules (`sim/clock_ticker.go`, `sim/disk_root.go`, `sched/once_wg.go`, `sched/deadlock.go`, `cmd/homun/internal/explore/{build,reconcile}.go`, `cmd/homun/internal/overlay/patch.go`) and reorganized `.agents/skills/homun/references/` into focused guides.

### Fixed
- Replaced `synctest.Wait()` inside `sim`'s `verifyInBubble` with `goregistry.CurrentInfo().BubbleID == 0`, fixing `"wait already in progress"` panics when constructing `sim.NewClock` / `sim.New` / `sim.NewTransport` inside `sched.Run`.
- Fixed atomic copy-check loading in `sched.Cond` outside `sched.Run`, slow-rate overflow latching in `sim.Clock`/`sim.Ticker`, `Ticker.Stop`/`Reset` waiting for active delivery exit, `Root.Mkdir("missing/.")` / `Disk.Truncate("file/.")` / `Root.Stat("a/b/..")` edge cases, `goregistry.CurrentInfo` fallback slice bound, and `inject/os` `CopyFS`, `DirFS`, `File.Stat`, and closed/rebooted `Root` checks.
- Fixed `uint32` stride underflow in `gen.RuneFrom`, `goregistry.{Bind,PushNode}` active-counter race vs concurrent `DeleteNodeByGID`, `homun.SyncTest` preserving primary non-fatal failures over cleanup panics, `chaos/sql` connector `io.Closer` forwarding and `Commit` rollback after bad conn, `sched.Run` `probeFired` priority over untracked/panic checks, `inject/net` `DialContext` preserving `context.DeadlineExceeded`, `sim.Conn` rejecting unreceived post-close `SegFIN` with `SegRST`, `sim.Disk.RemoveAll` returning `syscall.ENOTDIR` under regular files, `inject/os` temp pattern error path preservation, `sim.Ticker.Reset` post-wait timestamp capture, and `sim.Disk.writeAt` double-fault stats accounting.
- Fixed `homun test` / `homun explore` rejecting `-test.coverprofile` and quoted `GOFLAGS` (`-cover`/`-overlay`), `-test.<flag>` value-flag parsing in `homun test`, `explore` package-level timeout/race/panic reconciliation after another failed test (without double-counting timeouts as panics), dynamic Markdown code-fence escaping in `report.md`, bounded `test2json` line reading, post-`Wait()` PGID-reuse signaling guard, `replaytoken.Parse` `int64` multiplication overflow, `os.OpenRoot`-scoped reads on non-Unix, `codegen` pointer-only `Lock`/`Unlock` detection, recursive unexported lock detection, and generic map key identity preservation, plus `homun ui` `LinearizeTrace.Workers` bounds, `Run(nil)` fallback, `moveEvent`/topology selection when `SelectedEvent == -1`, and `dstCanvas` cache reuse when `ev.ID == 0`.

## [0.13.1] - 2026-12-19

### Fixed
- With `homun.WithWorkers`, a speculative `runtime.Goexit` now cancels only later attempts. Earlier attempts that a worker has already dequeued still run and commit in index order, so the first failure is reported consistently.

## [0.13.0] - 2026-12-19

### Added
- `homun ui` selects English, Korean, or Japanese from the system language preferences and falls back to English. Use `-lang` to override the selection. The inspector adds a navigable disk activity strip and pinned worker headers with animated wait indicators and lock ownership intervals.
- `homun ui` draws filtered traces progressively during playback and supports stepping, seeking, and 0.5× to 4× speed controls. The inspector highlights Go syntax and replay commands, and loads recorded source lines with `-source-root`.
- Enabling `HOMUN_TRACE_JSON` before constructing a network, disk, or history adds optional Go call sites to `sim.TraceEvent.Location`, `sim.DiskTraceEvent.Location`, and linearization JSON from `stateful.History`.

### Changed
- `homun ui` uses square corners across controls, diagrams, and inspector panels in both themes.

### Fixed
- Linearize Timeline places overlapping calls from the same worker on separate rows. Each call keeps its row during playback and resizing, and the time axis stays visible while scrolling.
- Concurrency recognizes deadlocks when the final event is a blocking operation and the cycle is recorded in the trace header.

## [0.12.1] - 2026-12-19

### Fixed
- **Windows `homun.SyncTest` + `WithWorkers(n > 1)` Data Race (`homun`)**: Added a one-time `sync.Once` warm-up on Windows before concurrent `synctest.Test` bubbles execute, working around Go 1.27's non-atomic lazy initialization of `testing.queryPerformanceFrequency` in `testing/testing_windows.go`.
- **Windows Path Portability (`sim`, `cmd/homun/internal/explore`)**: Normalized `homun explore` `$(cat ...)` replay paths with `filepath.ToSlash`, replaced hardcoded Unix `sim.MountDisk("/mnt/override", ...)` in `sim/node_env_test.go` with a platform-absolute temp path, and normalized `go.mod` `replace` paths in `explore` E2E fixtures.

## [0.12.0] - 2026-12-19

### Added
- **Continuous Simulation & Exploration Runner (`homun explore`, `cmd/homun/internal/explore`, `homun`)**:
  - Added `homun explore [flags] [packages...]` compile-once, multi-round continuous exploration CLI supporting `-duration`, `-rounds`, `-mode=mixed|default|swarm|coverage`, `-checks`, `-workers`, `-max-failures`, `-max-findings`, `-seed`, `-round-timeout`, `-fail-fast`, `-fail-on=any|new`, `-out`, `-summary=github|<path>`, `-save-corpus`, `-cover`/`-coverpkg`, `-race`, `-tags`, and `-inject`/`-inject-pkg`/`-inject-deps`/`-inject-granularity`.
  - Added zero-overhead internal `HOMUN_EXPLORE_EVENTS` JSONL runtime bridge in `homun.Check` (100% stdlib, PID-scoped, basename-only per-failure trace files for `WithMaxFailures`, zero Choice-Tape impact) reconciled with direct test binary execution + `go tool test2json` streaming (`OutputType="error"` parent/leaf error separation, `TestMain` non-zero exits, `init()` panics, `DATA RACE`, and genuine timeouts without `-duration` false positives).
  - Added cross-round shortlex minimization, post-exploration strict replay verification (`REPLAY_FAIL` post-validation marker matching exact `FailureSig` and schema), deterministic `homun.explore.v1` `report.json` + HTML/ANSI-safe `report.md` / `$GITHUB_STEP_SUMMARY` export, and `os.Root`-confined `-save-corpus` promotion of verified primary non-flaky tokens.
  - Guarded both `homun explore` and `homun test -inject` against combining `-cover`/`-coverpkg`/`-coverprofile`/`-covermode` (CLI flags or `GOFLAGS`) with `-inject` overlays because Go's cover tool compiles original un-overlaid paths and bypasses `-overlay`.
- **Concurrency Schedule Visualization, Goodlock, Deterministic `select` & Atomic Granularity (`sched`, `trace_registry`, `overlay`, `homun ui`)**:
  - Enriched `sched.Event` (`PrevWorker`, `Preempted`, `LockID`, `Detail`) and `sched.Report` (`DeadlockCycle`, `PCTDepth`, `Workers`, `OmittedEvents`, `LockOrderWarnings`) with deterministic per-run lock ordinals (`M1`, `RW1`, `WG1`, `O1`), pre-abort trace freezing, and automatic `"sched"` `homun.trace.v1` JSON export (`kind: "sched"` standalone or embedded inside `kind: "bundle"`).
  - Added Tab 5 (**Concurrency**, `Ctrl+5`) to `homun ui` (upgraded to `ggui v0.33.1`) with a horizontally/vertically scrollable GPU worker-swimlane canvas (supporting 12+ workers × 256 events), lock badges, preemption arrows, wait-for deadlock cycle diagrams, Goodlock warnings inspector, `LoadBytes`, and `sched-trace*.png` offscreen rendering.
  - Added opt-in Goodlock potential deadlock detector (`sched.Config.DetectLockOrder` / `FailOnLockOrder` / `sched:lock_order`) tracking `Mutex` and `RWMutex` read/write holds, `TryLock` outer holds, cross-goroutine owner cleanup, and exclusive-write gate-lock filtering.
  - Added zero-reflection, line-preserving deterministic multi-ready `select` lowering under `-inject=sched` (`sched.Active()`, `sched.SelectStart(n)` fair shrink-monotone rotation with zero new `Point()` steps, `sched.AsRecv`/`AsSend` cross-type duplicate channel suppression, `sched.ValFor`/`Zero`, delayed LHS evaluation, terminating `default:` dispatch, `break L`/`goto` handling, and pure native `select` outside `sched.Run`).
  - Added opt-in `-inject-granularity=atomic` (requires `-inject=sched`) using type-preserving `sched.Wrap*` callee wrappers around `sync/atomic` calls + spin-wait priority demotion (`sched.AtomicPoint()`).
- **Multi-Node In-Process DST & Stdlib Overlay Injection (`sim`, `sched`, `inject/{net,math/rand,math/rand/v2}`, `homun test -inject=net,rand`)**:
  - Split `internal/goregistry` into independent `sched` and `node` maps/counters (`PushNode` LIFO swap, `NodeActive`, `DeleteNodeByGID`) with zero fast-path regression and leak-free `sched.abortAndDrain` cleanup.
  - Added goroutine-heritable `sim.NodeEnv{ID, Disk, Clock, Transport, Rand}`, `sim.WithNode`, `sim.CurrentNode`, `sim.Go`, `sim.BindFunc`, `sim.AfterFunc`, `sim.NewRand` / `sim.BindRand`, `(*sim.Transport).Node(id)` (`*sim.NodeTransport`) / `sim.BindTransport`, and explicit stdlib `net/http` helpers `sim.WrapHTTPHandler`, `sim.NewHTTPTransport`, `sim.NewHTTPClient` (parallel-safe under `homun.WithWorkers`).
  - Added 100%-stdlib shim packages `github.com/ironpark/homun/inject/math/rand/v2`, `github.com/ironpark/homun/inject/math/rand`, and `github.com/ironpark/homun/inject/net` with closed-world classification in `cmd/homun/internal/overlay` (including `crypto/tls`, `net/http` global helpers, `net/smtp`, and `net/rpc` bypass diagnostics), `-inject=net,rand` (and expanded `-inject=all`) in `homun test`, and automatic lightweight `go` / `wg.Go` / `context.AfterFunc` / `time.AfterFunc` `NodeEnv` inheritance without requiring `-inject=sched`.
- **Antithesis-Style Property Assertions & Stateful Liveness (`homun`, `stateful`)**:
  - Added `(*homun.T).Always`, `AlwaysOrUnreachable`, `Sometimes`, `Unreachable`, `homun.WithExpectReached`, and `Result.AlwaysCounts` / `SometimesCounts` (zero Choice-Tape draws; `Sometimes` integrated with `WithCoverageGuided()` novelty without disabling `WithSwarm()`).
  - Added sequential `stateful.LivenessSpec[S, M]` (`Config.Liveness`) with anti-truncation executed-step counting (`WithinSteps > 0`), `ResetOnCancel`, post-`Config.Final` evaluation (`WithinSteps == 0`), and `ParallelConfig` rejection.
- **Pointer-Target & Multi-Variant Static Codegen (`gen`, `spec`, `cmd/homun/internal/codegen`)**:
  - Added `gen.OrNil[T any](nilProb, homun.Gen[*T]) homun.Gen[*T]` (zero-copy nullable pointer combinator).
  - Added `spec.PtrStruct[T any]` emitting `Gen() homun.Gen[*T]` via in-place `new(T)` allocation (unblocking protobuf and lock-bearing structs while enforcing per-field `copylocks` checks and `gen.OrNil` for recursive/sibling `*T` fields).
  - Added support for multiple explicitly named variants (`spec.Name(...)`) per canonical type (with deterministic default-over-renamed sibling priority and SCC isolation) and concrete generic instantiations (`func _(p *Page[int]) { spec.Struct(p, spec.Name("IntPage")) }`).
- **100%-Stdlib Backend HTTP & SQL Chaos Adapters (`github.com/ironpark/homun/chaos`)**:
  - Added `chaos.HTTPController` / `RoundTripper` (with `CloseIdleConnections` delegation) / `GenHTTPFault` / `HTTPFaultAction` (`HTTPFaultNone`, `HTTPFaultStatus` with empty body on `HEAD`/1xx/204/304, `HTTPFaultConnReset`, `HTTPFaultTimeout`, `HTTPFaultTruncatedBody`, `HTTPFaultAmbiguousCommit`) with bounded body drain and close hygiene.
  - Added `chaos.SQLController` / `WrapConnector` / `WrapDriver` / `GenSQLFault` / `SQLFaultAction` (`SQLFaultNone`, `SQLFaultBadConn`, `SQLFaultSerialization`, `SQLFaultQueryTimeout`, `SQLFaultAmbiguousCommit` with `ErrSQLAmbiguousCommit` on autocommit `Exec` to prevent silent `database/sql` retry double-execution) with exact `database/sql/driver` `ErrSkip` / `NamedValueChecker` delegation and zero global `sql.Register` pollution.
- **Expanded Dogfooding PBT & Stateful Coverage**:
  - Added property-based and stateful test suites across `chaos`, `sim` (`NodeEnv`, `Rand`, `Clock`), `sched`, `gen` (`OrNil` & stdlib domain generators), `stateful` (`LivenessSpec` & assertion schema invariance), `inject/net`, `cmd/homun/internal/explore`, and `cmd/homun/internal/ui`.

### Changed
- Applied Go 1.27 `go fix ./...` modernizations across all modules and upgraded `cmd/homun` `ggui` dependency to `v0.33.1`.

### Schema Compatibility
Existing `v0.11.x` Choice-Tape `v1:` replay tokens, `sim` / `stateful` suites, and `homun.trace.v1` JSON artifacts remain 100% schema-compatible. `Always`/`Sometimes`/`Unreachable`, `LivenessSpec`, `HOMUN_EXPLORE_EVENTS`, and `sched.SelectStart` draw zero Choice-Tape entries.

## [0.11.1] - 2026-12-19

### Changed
- **`homun gen` Performance Optimization (`cmd/homun/internal/codegen`)**:
  - Removed `packages.NeedDeps` from Pass 1 discovery (`spec_runner.go`) so Go stdlib and external module dependencies load from cached export data instead of re-parsing full transitive ASTs and `TypesInfo` from source on every invocation (ignoring redundant `# <pkg>` `go list -export` summaries in Pass 1 when `go/types` populated `Syntax`/`TypesInfo`/`TypeErrors`).
  - Replaced Pass 2 overlay validation (`validate.go`) with `go list -overlay=... -compiled -test -export -e -json`, leveraging Go's incremental `GOCACHE` while preserving full multi-file compilation-unit and transitive-dependency error checks (~5–10× faster `homun gen` and `-race` CI execution).
- **Documentation & Agent Skill**:
  - Added [`docs/SCHED.md`](docs/SCHED.md), expanded [`docs/GENERATORS.md`](docs/GENERATORS.md), [`docs/CODEGEN.md`](docs/CODEGEN.md), [`docs/TUTORIAL.md`](docs/TUTORIAL.md), [`docs/TUTORIAL.ko.md`](docs/TUTORIAL.ko.md), [`README.ja.md`](README.ja.md), and [`README.zh-CN.md`](README.zh-CN.md) for `v0.11.0` features, split `.agents/skills/homun/references/sched-inject.md`, and extended `TestSkillIntegrity` to verify `homun test` flags and `spec` helpers.

### Fixed
- Updated `.github/workflows/ci.yml` codegen drift check to invoke `homun gen -dir=../../examples/codegen -check` (matching the unified `homun/spec` CLI).

## [0.11.0] - 2026-12-18

### Added
- **Programmatic Test-Side Codegen Specs (`github.com/ironpark/homun/spec`, replaces legacy struct tags & CLI flags)**:
  - Added 100%-stdlib `github.com/ironpark/homun/spec` package for compile-time-checked, zero-runtime-overhead struct and stateful codegen declarations inside top-level `func _` / `func _[T any]` blocks in `*_test.go` (`spec.Struct`, `spec.Stateful`, `spec.Name`, `spec.SkipUnexported`, `spec.Elem`, `spec.NullElem`, `spec.Ignore`, `spec.Range`/`Min`/`Max`, `spec.ComplexRange`, `spec.TimeRange`/`TimeMin`/`TimeMax`, `spec.Len`/`MinLen`/`MaxLen`, `spec.Regex`, `spec.OneOf`, `spec.Custom`, `spec.Skip`, `spec.CustomArgs`, `spec.Bundle` + `Bind`/`BindMixed`).
  - `homun gen [-dir] [-tags] [-check]` auto-discovers `homun/spec` declarations via `go/packages` + `go/types` with positive Pass 1 validation and multi-file Pass 2 verification, emitting fixed `gen_homun_test.go` (in-package) / `ext_gen_homun_test.go` (external `_test` package), rejecting production imports of `homun/spec`, platform-suffixed spec files, orphaned outputs, and `copylocks`-violating lock-bearing value structs.
  - **Breaking Change (pre-1.0)**: Removed legacy `homun:"..."` struct tag parsing and `-type`, `-stateful`, `-bundle`, `-skip-methods`, `-custom-args`, `-out`, `-pkg` CLI flags in favor of `github.com/ironpark/homun/spec` in `*_test.go`. Migrated `examples/codegen/` to zero-production-edit specs.
- **Zero-Leak Compiler Overlay Injection (`homun test -inject=os,time,sched`, `inject/{os,time,sync}`, `sim`, `sched`)**:
  - Added `homun test -inject=os,time,sched|all [-inject-pkg=...] [-inject-deps] [-keep-overlay] [-dry-run]` subcommand in `cmd/homun` generating type-checked, line-number-preserving `go test -overlay` mappings backed by stdlib-shaped shim packages `github.com/ironpark/homun/inject/os`, `github.com/ironpark/homun/inject/time`, and `github.com/ironpark/homun/inject/sync` (preserving embedded field names like `struct{ *os.File }` and `struct{ sync.Mutex }`, closed-world stdlib classification, cgo package skipping, build-flag mirroring, `:=`-hoisted parent-evaluated `go` statements, expression-level `<-ch` / `ch <- v` rewrites, `runtime.Gosched()` → `sched.Yield()`, `context.AfterFunc` tracking, and post-rewrite re-typechecking).
  - Added 100%-stdlib deterministic controlled concurrency scheduler `github.com/ironpark/homun/sched` (`sched.Run`, `sched.Config`, `sched.GenSchedule`, `sched.Go`, `sched.Tracked`, `sched.Point`, `sched.Yield`, `sched.Recv`, `sched.Recv2`, `sched.Send`, `sched.Sleep`, `sched.Mutex`, `sched.RWMutex`, `sched.WaitGroup`, `sched.Once`, `sched.OnceFunc`, `sched.OnceValue`, `sched.OnceValues`) layered on Go 1.27 `testing/synctest.Wait()` quiescence, upfront constant-Max Choice-Tape PCT scheduling, abortable teardown, progress-based watchdog, and exact deadlock / leak / untracked / shared-lock diagnostics.
  - Added `sim.MountDisk(absPrefix, d)` (disjoint absolute clean roots, component-wise traversal escape checks via `sim.ErrMountEscape`, cross-mount `*os.LinkError` wrapping `sim.ErrCrossDevice`), `sim.SetStrictDiskMount(bool)` (`sim.ErrUnmountedPath`), `sim.BindDisk(d)` / `sim.BoundDisk()`, and `sim.BindClock(nc)` / `sim.BoundClock()`.
  - Added `Disk.Chmod`, `Disk.CreateTemp`, `Disk.MkdirTemp`, `File.Name`, `File.Chmod`, and `File.Readdirnames` (with crash-durable `Chmod` journaling and deterministic monotonic temp naming).
- **Expanded Stdlib Domain & Complex Generators (`homun/gen`, `cmd/homun/internal/codegen`)**:
  - Added complex number generators (`gen.Complex64`, `gen.Complex128`, `gen.ComplexRange[C Complex]`) and 20 stdlib domain generators in `homun/gen` (100% Go 1.27 stdlib only, zero-tape valid): `SQLNull[T]` (`database/sql.Null[T]`), `BigInt`, `BigIntRange`, `BigRat` (`math/big`), `ParsedURL` (`*net/url.URL`), `URLValues`, `JSONRawMessage` (`encoding/json.RawMessage`), `JSONTextValue` (`encoding/json/jsontext.Value`), `NetIP`, `NetIPNet`, `MACAddr`, `FSPath` (`io/fs.ValidPath`), `FileMode`, `HTTPMethod`, `HTTPHeader`, `HTTPCookie`, `Email`, `MailAddress` (`*net/mail.Address`), `TimeZone` (`*time.Location`), and `TimeWithZone`.
  - Updated `homun gen` (`typegen.go`, `clone.go`) to auto-map `complex64`/`complex128`, `sql.Null[T]` & `sql.Null*`, `*big.Int`/`*big.Rat` (with stateful deep-cloning), `*url.URL`/`url.URL`/`url.Values`, `json.RawMessage`/`jsontext.Value`, `net.IP`/`*net.IPNet`/`net.HardwareAddr`, `fs.FileMode`, `http.Header`/`*http.Cookie`, `*mail.Address`, and `*time.Location` (immutable pointer handling).
- **Internal Property-Based & Stateful Test Coverage**:
  - Added dogfooded PBT, stateful, and differential test suites across 11 packages: `internal/tape`, `cmd/homun/internal/replaytoken`, `internal/valfmt`, `internal/linearize`, `sim` (`Disk`), `inject/os`, `inject/time`, `internal/regexgen`, `internal/goregistry`, `internal/atomicfile`, and `cmd/homun/internal/overlay` (`typeset`).

### Changed
- **Internal Architecture Modularization**: Decomposed `homun.go` (`executeCheck` → `checkStats`/`checkRunner`), split `sim/disk.go` into `disk.go` + `disk_file.go`, split `cmd/homun/internal/overlay/sched_rewrite.go` into `sched_rewrite.go` + `typeset.go` + `go_hoist.go`, and modularized `cmd/homun/internal/codegen` (`spec_runner.go`, `spec_scan.go`, `spec_discover.go`, `spec_struct.go`, `spec_stateful.go`, staged `emitStateful`, and table-driven stdlib mappings in `typegen.go`).

### Fixed
- `sim.Timer.Stop()` and `Reset()` now return `true` when draining an unread buffered tick (e.g., after `NewTimer(0)`), matching Go 1.23+ `time.Timer` semantics, and `sim.File.ReadDir(n)` avoids integer overflow for large `n`.
- Fixed `internal/valfmt` (`formatMap` and `largeMapsEqual`) map-iteration-order non-determinism when scratch or node budgets are reached on the final visited entry.
- Fixed `cmd/homun/internal/overlay` (`unionTypeSets`) dropping the `comparable` constraint when unioning `comparable` with an empty or comparable finite term set.

### Schema Compatibility
Existing `v0.10.0` Choice-Tape `v1:` replay tokens, `sim` / `stateful` suites, and `homun.trace.v1` JSON artifacts remain 100% schema-compatible. Equivalent `homun/spec` declarations emit identical Choice-Tape draw layouts as prior tag-based generators.

## [0.10.0] - 2026-12-18

### Added
- **Deterministic `net.Listener` / `net.Conn` & `net/http` Transport (`github.com/ironpark/homun/sim`)**:
  - Added `sim.Transport` (`sim.NewTransport(TransportConfig)`), `sim.Listener`, `sim.Conn`, `sim.Segment`, `sim.SegmentKind`, `sim.Addr`, and `sim.ConnInfo` layered directly over `*sim.Network[sim.Segment]`, allowing unmodified Go `net/http.Server`, `http.Client` (via drop-in `tr.Dialer(node)` for `http.Transport.DialContext`), and custom TCP protocols to run deterministically inside `homun.SyncTest` with `sim.Actions`, `AttachTrace`, and `homun ui`.
  - Supports deterministic write chunking (`MaxSegmentSize`), TCP receive-window byte-stream reassembly (`[readSeq, readSeq + MaxRecvBuffer)`), duplicate/out-of-order deduplication, `CloseRead`/`CloseWrite` half-close, `testing/synctest` virtual-time `SetDeadline`/`SetReadDeadline`/`SetWriteDeadline`, optional ACK + per-segment virtual-time retransmission with TCP `FIN_WAIT_1` linger (`RetransmitInterval > 0`, failing open connections on `MaxRetransmits` exhaustion), `ResetConn`/`ResetNodeConns`, `ActiveConns`, and immediate `ErrNodeCrashed` teardown on `Network.Crash`.
  - Added E2E showcase in `examples/e2e/dst_http_transport_e2e_test.go` running a real `net/http` payment ledger service backed by `sim.Disk` and verified with `stateful.History` linearizability (catching non-idempotent retry double-debit bugs, exporting `kind: "bundle"` JSON traces, and verifying 3x strict `homun.Replay` stability).
- **Per-Node Virtual Clocks (`github.com/ironpark/homun/sim`)**:
  - Added `sim.Clock` (`sim.NewClock(ClockConfig)`), `sim.NodeClock`, `sim.Timer`, `sim.ClockStats`, `sim.ClockTraceEvent`, `sim.ErrClockClosed`, and shrink-friendly `sim.ClockActions` (`DefaultClockFaultConfig`: `sim:ClockResetAll`, `sim:ClockResetNode`, `sim:ClockSetRate`, `sim:ClockJumpWall`, `sim:ClockJumpMono`).
  - Layers exact 128-bit integer PPM piecewise-linear dual clocks per node (`Now()` wall clock stripped of Go's hidden monotonic reading via `.Round(0)` + strictly non-decreasing `Mono()` monotonic clock with exact `fracPPM` sub-nanosecond preservation) over a single `testing/synctest` bubble, supporting initial skew, drift rates (`[0.1, 10.0]`), forward/backward NTP wall jumps (isolated from `Mono()` and timers), forward monotonic jumps (settling woken waiters via `synctest.Wait()`), saturating overflow protection, and rate-aware `NewTimer`/`After`/`Sleep`/`SleepContext`.
  - Added E2E showcase in `examples/e2e/dst_clock_lease_e2e_test.go` catching both wall-clock NTP backward-jump split-brain and monotonic clock-drift lease overlap split-brain with 3x strict `homun.Replay`.
- **Swarm Testing & Coverage-Guided Choice-Tape Exploration (`homun`, `internal/tape`)**:
  - Added `homun.WithSwarm()` / `HOMUN_SWARM=1` for deterministic per-attempt Swarm Testing (compact `k`-subsets, 50% coin-flip subsets, focused boosts, and ~25% full-feature baseline iterations across `DrawWeighted`, plus varied sequence-length and edge-bias profiles) with zero Choice-Tape schema drift and full `WithWorkers` worker-count invariance.
  - Added `homun.WithCoverageGuided()` / `HOMUN_COVERAGE_GUIDED=1` combining zero-alloc `testing.Coverage()` deltas under `go test -cover` (`set`/`count`/`atomic`, never calling `ClearCounters()`), `runtime/coverage.WriteCounters` + AFL-style power-of-2 bucket deltas in standalone `go build -cover -covermode=atomic` binaries, and always-on `t.Label`/`t.Cover`/`SchemaHash` novelty with an energy-weighted hot-frontier corpus, `tape.MutateCoverageTape`, and `tape.SpliceTape` crossover.
- **Multi-Language Documentation & Readability Overhaul**:
  - Added Japanese (`README.ja.md`) and Simplified Chinese (`README.zh-CN.md`) READMEs and restructured `README.md` / `README.ko.md` Highlights, resource tables, and runnable E2E showcases for scannability.

### Schema Compatibility
Existing `v0.9.0` Choice-Tape `v1:` replay tokens, `sim.Network` / `sim.Actions`, `sim.Disk` / `sim.DiskActions`, generated `homun gen` suites, and `homun.trace.v1` JSON artifacts remain 100% schema-compatible. `WithSwarm()` and `WithCoverageGuided()` never alter `Choice.Max` or `SchemaHash`.

## [0.9.0] - 2026-12-18

### Added
- **Deterministic Crash-Consistent Virtual Disk (`github.com/ironpark/homun/sim`)**:
  - Added zero-dependency two-plane copy-on-write virtual disk `sim.Disk` / `sim.File` (`sim.NewDisk(DiskConfig)`) with volatile page cache, inode-keyed durable plane, ordered dirty journal, separate `File.Sync()` vs `SyncDir(dir)` / `Open(dir).Sync()` durability boundaries, atomic single-record `Rename`, strict unsupported-flag validation, and `AsFS()` (`io/fs.FS` view verified with `testing/fstest.TestFS` and `homun.CheckDiff` against real `os`).
  - Unified pure crash projection shared by `PowerLoss(plan)`, intra-operation `ArmPowerLoss(after, plan)` + `Reboot()`, `CloneAfterPowerLoss(plan)`, and tape-free `CrashStates()` iterator (`iter.Seq2[CrashPlan, *Disk]`) with monotone shrink-friendly `CrashPlan{Keep, Skip, Torn}`, metadata dependency closure, forward-closure `FsyncClearDirty` (Linux 4.13+ default) / `FsyncKeepDirty`, truncate-generation fencing, and unreachable-inode GC.
  - Added runtime fault injection (`SetReadOnly`, `SetCapacity`/`ErrNoSpace`, `FailNextWrite`, `FailNextSync`, `FailNextRead`, `CorruptByte`, `ClearFaults`), `DiskStats`, `DiskTraceEvent`, `FormatTrace`, `TraceSnapshot`, `AttachTrace(t, node)`, and shrink-friendly `sim.DiskActions` / `DefaultDiskFaultConfig`.
  - Added zero-leak WAL + atomic checkpoint compaction KV E2E showcase in `examples/e2e/dst_wal_disk_e2e_test.go` covering 4 seeded durability bugs (missing `SyncDir`, rename before `fsync(tmp)`, ignored `fsync` error, and mid-checkpoint power loss) with converged shrinking and strict replay.
- **Deterministic DST Linearizability & Unified Trace Bundles (`stateful`, `sim`, `homun`)**:
  - Added `stateful.History[M]` (`NewHistory`, `HistoryConfig[M]`, `Call`, `Return`, `Record`, `Check`, `Verify`, `Reset`, `Len`, `Snapshot`, `TraceSnapshot`) for recording asynchronous client histories on the DST driver goroutine (guarded against concurrent misuse and stale `OpID` reuse across `Reset`) and verifying linearizability via `internal/linearize` with monotonic `MaxNodes` budget (default `200_000`), omitted unresolved read filtering with original-index remapping, and optional virtual-time `Now` stamps (`call_at`/`return_at` + `"clock":"virtual"`).
  - Added `stateful.Config.Final func(t *homun.T, sut S, m M)` for sequential end-of-iteration verification (e.g., settling a simulated cluster and calling `h.Check(t, final)`; rejected in `ParallelConfig` where `FinalSnapshot` applies) and lock-free `(*sim.Network[M]).Elapsed() time.Duration`.
  - Replaced single-slot trace export overwrite with keyed lazy trace sections (`trace_registry.go`), composing `sim.Network.AttachTrace`, `sim.Disk.AttachTrace`, and `stateful.History.Check` automatically into `homun.trace.v1` `kind: "bundle"` JSON (while preserving byte-identical flat `"dst"` / `"linearize"` documents when only one section is registered) and snapshotting live traces via `t.Cleanup` on failure.
  - Added `examples/e2e/dst_linearize_bundle_e2e_test.go` demonstrating ACK-before-stale-read linearizability violation discovery, bundle trace emission, and strict replay stability.
- **`homun ui` Disk Trace Tab & Bidirectional Virtual-Time Cross-Linking (`cmd/homun`)**:
  - Added the **Disk Trace (`Ctrl+4`)** tab to `homun ui` for inspecting `kind: "bundle"` `disks` traces with per-node switching, generation/boot tags, filterable op rows, failure banner, and detail inspector.
  - Added bidirectional virtual-time cross-linking between **DST Sequence (`Ctrl+1`)** and **Linearize Timeline (`Ctrl+2`)** when traces carry `"clock": "virtual"` and `call_at`/`return_at` stamps.

### Changed
- **Performance & Internal Data Structures (`homun`, `internal/collections`, `internal/tape`, `internal/runeset`, `stateful`, `sim`)**:
  - Replaced `map[int]` reordering in parallel `WithWorkers` execution with fixed-window `internal/collections.ReorderBuffer[T]` (~18% faster, -34% allocated bytes, -12% allocs on worker benchmarks).
  - Combined duplicate shrinker cache hash lookups into `tapeCache.SeenOrAdd` (-4% to -8% shrink time), consolidated shared `internal/collections.RingBuffer[T]` and `internal/runeset`, extracted zero-alloc identity `stateful/history_projection.go`, and decomposed large monoliths across root `homun`, `internal/tape`, `sim`, `stateful`, and `cmd/homun`.
  - Removed the remaining `reflect` dependency from `gen/numbers.go` (unifying `Float64`/`Float32`) and refined documentation (`README.md`, `README.ko.md`, `homun.go`, `.agents/skills/homun/SKILL.md`) to accurately describe zero-reflection generation & shrinking (noting reflection is used only in `internal/valfmt` failure formatting/diffing).
  - Added hero banner artwork to `README.md` and `README.ko.md`.

### Fixed
- Hardened `homun.SyncTest` scope restoration, cleanup error propagation, `Assume`/`Skip`/`Overrun` parity, `shrinkFailure` best-so-far replay tracking, `HOMUN_TRACE_JSON` wiring across all failure paths, `os.Root` corpus size bounds, `valfmt` NaN map keys and output budgets, `gen` defensive slice copies and `RuneFrom` `Range32.Hi` clamping, `linearize` incomplete-first-op timeline scaling, and `cmd/homun` POSIX tag parsing and UI focus/scroll/truncation edge cases.
- Hardened `sim.Disk` `jRename` stale-source and subtree-cycle checks, dead-disk `CloneAfterPowerLoss`/`CrashStates` handling, torn-write overflow safety, and `stateful.History` panic atomicity and remapped `ModelPanic` diagnostics.

### Schema Compatibility
Existing `v0.8.0` Choice-Tape `v1:` replay tokens, `sim.Network` / `sim.Actions`, generated `homun gen` suites, and single-section `homun.trace.v1` `"dst"` / `"linearize"` JSON artifacts remain 100% schema-compatible.

## [0.8.0] - 2026-12-18

### Added
- **Direct `(*homun.T).TempDir()` Helper (`homun`)**:
  - Promoted iteration-scoped `t.TempDir()` directly onto `*homun.T` alongside `t.Context()` and `t.Output()` (automatically cleaned up via `t.Cleanup` after every iteration, including shrinking and replay).
- **Virtual-Time Helper `homun.Advance(d)` (`homun`)**:
  - Added `homun.Advance(d time.Duration)` wrapping Go 1.27's `synctest.Sleep(d)` (and `synctest.Wait()` for `d == 0`) with immediate bubble-membership verification so virtual-time advancement inside `homun.SyncTest` avoids real-time `time.Sleep` lint false positives and panics immediately in O(1) if called outside a bubble or with `d < 0` (single goroutine per bubble; use `time.Sleep` or channel serialization inside concurrent `RunParallel` workers).
- **Symmetric `stateful.Config.UseSyncTest` (`stateful`)**:
  - Added `UseSyncTest bool` to sequential `stateful.Config[S, M]` (automatically wrapping `stateful.Property(cfg)` in `homun.SyncTest` without manual boilerplate) while preserving 100% compatibility with `ParallelConfig.UseSyncTest` (`ParallelConfig` honors `cfg.UseSyncTest || cfg.Config.UseSyncTest`).
- **Multi-Failure Collection Mode (`homun.WithMaxFailures`, `HOMUN_MAX_FAILURES`)**:
  - Added `homun.WithMaxFailures(n int)`, `HOMUN_MAX_FAILURES=<n>`, `homun.FailureSummary`, and `Result.Failures` to discover and independently shrink up to `n` distinct `FailureSig` counterexamples in a single sequential or `WithWorkers` run (default `1` preserves fail-fast behavior; non-discard iterations are bounded by `WithChecks` and already-collected failures are preserved even if `WithMaxDiscards` is later reached).

### Changed
- **Readable Formatting & Diffs for Unexported Well-Known Stdlib Types (`internal/valfmt`, `cmd/homun`)**:
  - `valfmt.Format` and `valfmt.Diff` now cleanly format and atomically diff `netip.AddrPort`, `netip.Addr`, `netip.Prefix`, `time.Time`, `time.Duration`, and `uuid.UUID` even inside unexported struct fields (including nested structs, arrays, slices, pointers, interfaces, and maps) without dumping internal `uint128`/`unique.Handle`/`wall` fields and without invoking arbitrary user `String()`/`Error()`/`MarshalText()` methods on unexported values.
  - Generated `Action.String()` in `homun gen -stateful` now formats well-known immutable stdlib types (`time.Duration`, `time.Time`, `netip.*`, `uuid.UUID`) with `%v` instead of `%#v`.
- **Smart Local Failure Cache Invalidation (`homun`)**:
  - Local out-of-tree failure cache files now store the shrunk `FailureSig` (quoted safely for multiline IDs) alongside the `v1:` replay token (backward compatible with legacy 1-line cache files). When a cached tape still fails with the exact same schema and signature, `Check` reports the fast cache hit as before; if a still-failing cached tape shifted to a different failure signature or generator schema after model/test edits, `Check` never silently skips the failure — it automatically re-shrinks to the new minimal counterexample and updates the cache; if a stale tape passes or overruns under a new schema, the cache is removed cleanly for fresh exploration.

## [0.7.0] - 2026-12-18

### Added
- **Interactive GPU Visual Trace Inspector (`homun ui`, `cmd/homun`)**:
  - New `homun ui [flags] [trace.json]` subcommand powered by `github.com/ironpark/ggui v0.32.0` (`CGO_ENABLED=0` across all 6 Linux/macOS/Windows amd64/arm64 release targets, isolated inside `cmd/homun` so the root module remains 100% Go stdlib-only).
  - Three unified workspaces with Dark/Light mode toggle, resizable inspector pane, and keyboard navigation (`Ctrl+1/2/3`, arrows, `Home`/`End`):
    - **DST Sequence**: causal `SEND`/`DELIVER`/`DROP`/`DUP` arcs, failure jump, omitted-event counter, and live GPU cluster topology view reflecting asymmetric cuts, delays, and node crash state at the selected step.
    - **Linearize Timeline**: interactive worker swimlanes synchronized with `BestPrefix` playback, concurrent overlap bands, hover details, and clickable `Blocked` op quick-jumps.
    - **Corpus Explorer**: live search over `testdata/homun/*.replay`, `v1:` token anatomy breakdown, and one-click replay command copy.
- **Unified `HOMUN_TRACE_JSON` Export & `sim` HTML/JSON Trace Artifacts (`homun`, `sim`, `stateful`, `internal/linearize`)**:
  - Added `HOMUN_TRACE_JSON=1|<dir>|<file.json>` environment variable and `(*homun.T).AttachTraceJSON(fn)` emitting `homun.trace.v1` JSON artifacts once on the final shrunk failure (consumed directly by `homun ui`).
  - Wired `HOMUN_TRACE_JSON` automatically in `stateful.RunParallel` (`internal/linearize.MarshalTraceJSON`).
  - Added `(*sim.Network[M]).TraceSnapshot()`, `(*sim.Network[M]).MarshalTraceJSON`, `(*sim.Network[M]).FormatHTMLTrace`, `sim.FormatHTMLTraceSnapshot`, and `(*sim.Network[M]).AttachTrace(t, title)` to defer HTML (`HOMUN_HTML_TIMELINE`) and `homun ui` JSON (`HOMUN_TRACE_JSON`) snapshot/formatting until final DST failures.
- **Deterministic Multi-Core Property Exploration (`homun.WithWorkers`, `HOMUN_WORKERS`)**:
  - Added `homun.WithWorkers(n int)` option and `HOMUN_WORKERS=<n>` environment variable for deterministic parallel `ModeCheck` exploration using per-attempt seeded PRNGs and a bounded (`<= 2*n`) sliding window committing strictly in logical index order (`0, 1, 2, ...`), so counterexamples, `LabelCounts`, `CoverCounts`, and `TargetBest` are identical across all parallel worker counts (`n >= 2`; `n <= 1` uses the standard sequential stream). Explicit `WithWorkers(1)` pins sequential execution even when `HOMUN_WORKERS` is set; properties run under `n > 1` must be concurrency-safe and avoid outer `*testing.T` calls (worker `runtime.Goexit()` exits cleanly without hanging).
  - When targeting (`t.Target`/`t.TargetNamed`) is active, workers drain cleanly at the first committed targeted pass and hand off deterministically to the sequential targeted hill-climbing loop; shrinking remains sequential for deterministic convergence.
- **`homun gen` Mutual Recursion & Mixed `-bundle` `GenOr` Handles (`cmd/homun`)**:
  - Guarded non-generic mutually recursive struct cycles (`A <-> B`, `A -> B -> C -> A`, e.g., `Expr <-> CallExpr`) are now detected via Tarjan's SCC analysis and emitted automatically using shared depth-bounded helpers with `s.Node(...)` structural spans, configurable `MaxDepth` (default `4`), eager `nil` hook validation, and guaranteed all-zero tape termination (unguarded mutual cycles, `min_len > 0` cycles, and generic mutual cycles remain cleanly rejected).
  - `-bundle` now supports opt-in mixed live+synthetic handles via trailing `?` (`-bundle=Sessions:Get.id?,Copy.from,Copy.to?`), drawing via `Bundle.GenOr(prob, fallback)` without empty-bundle or `Contains` `Pre` gating on `?` parameters, and emitting `With<Method>MixedProb(p float64)` (default `0.75`, validated in `[0, 1]`) plus `With<Method>UnboundArgs` for customizing synthetic fallback generators.

### Changed
- Parallelized `cmd/homun/internal/codegen` `-race` tests (`t.Parallel()`) to cut CI wall-clock time while maintaining full race coverage.

### Schema Compatibility
Existing `v0.6.0` Choice-Tape `v1:` replay tokens, non-recursive and direct self-recursive struct generators, and strict `-bundle` suites remain 100% schema-compatible with zero codegen drift.

## [0.6.0] - 2026-12-16

### Added
- **`testing/synctest`-Based Deterministic Simulation Testing (`github.com/ironpark/homun/sim`)**:
  - New zero-dependency `sim` package providing pull/step-driven `sim.Network[M]`, generation-bound `Endpoint[M]` (invalidated on `Crash`), canonical **quiescent sealing** (`Settle()` / `Advance(d)` via Go 1.27 `synctest.Sleep(d)` sorting concurrent same-timestamp timer sends by `(SentAt, From, To, LinkSeq)` to eliminate runtime timer tie-break flakiness), asymmetric `Cut`/`Heal`, `Partition`/`Isolate`/`HealAll`, `SetDelay`/`ClearDelays`, `Deliver`/`DeliverDue(limit)` (settling between every delivery), `Drop`/`Duplicate`, `Crash`/`Restart`, `Stats()`, and bounded address-free `FormatTrace()`.
  - Single-constructor `sim.Actions[S, Model, Msg](getNet, FaultConfig)` / `sim.DefaultFaultConfig` generating shortlex-ordered, link-addressed `(linkIdx, k)` `stateful.ActionSpec` rules for sequential `stateful.Property` runs wrapped in `homun.SyncTest`.
  - Added flagship 3-node Mini-Raft Leader-Lease Replicated KV DST showcase in `examples/e2e/dst_leader_lease_kv_e2e_test.go` (verifying the fixed log-slice Raft Figure 2 + send-time lease + follower durable lease promise cluster passes directed regression schedules and randomized DST under `-race` with non-vacuous `t.Cover` checks, and automatically discovering, shrinking with `status=converged`, tracing, and strictly replaying an ack-time lease split-brain bug) plus `docs/DST.md`.
- **Linearization Failure Diagnostics & WGL Solver Optimization (`internal/linearize`, `stateful`)**:
  - `linearize.Result` now captures `BestPrefix` (valid linearization prefix maximizing completed operations first, breaking ties by total length including incomplete operations) and `Blocked` (`[]BlockedOp{OpIdx, Err}` — eligible next completed operations whose `Step` failed at that prefix, with `FinalErr`/`Reason` aligned to `BestPrefix` and `recover`-protected `error.Error()`).
  - ASCII failure timelines (`FormatTimelineWithResult`, used automatically by `stateful.RunParallel`) annotate `[ok #k]` / `[BLOCKED]` on worker bars and append the best valid prefix and blocked next operations with per-op errors; HTML timelines (`HOMUN_HTML_TIMELINE=1`) highlight `.op-prefix-ok` / `.op-blocked` bars, display a diagnostic summary box, and include status details in the op table.
  - Optimized `internal/linearize` with `sorted`-indexed `uint64` single-word bitmasks (`n <= 64`) using `math/bits.TrailingZeros64`, O(1) WGL earliest-return real-time bound pruning, and zero-allocation inline FNV-1a cache hashing (~2.3× faster with -61% allocations on the cached 12-op benchmark, ~3.0× faster without cache, with 0 disagreements on the 500-history Porcupine differential suite).
- **Structural Diff Output for `CheckDiff` / `DiffProperty` (`internal/valfmt`, `homun`)**:
  - Added cycle-safe, depth/node/line/byte-bounded, panic-recovering, address-free `internal/valfmt.Diff(ref, cand)` producing deterministic path-level diffs (`.Field`, `[i]`, `["key"]`, slice length mismatches, missing/extra map keys with deterministic summary for maps `> 128` entries, interface concrete type mismatches) for composite values (structs, slices, arrays, maps, pointers) while keeping top-level scalar/`[]byte` mismatches concise.
  - Wired structural diff output directly into `homun.DiffProperty` / `homun.CheckDiff` `diff:value_mismatch` failure reports.
- **`homun gen` Self-Recursive Structs & `-bundle` Unbound Parameter Overrides (`cmd/homun`)**:
  - Direct self-recursive structs (`*Node`, `[]Node`, `map[K]*Node`, `[N]*Node`, uniform generic `Tree[T]`, and concrete instantiated aliases like `type IntTree = Tree[int]`) are now generated automatically via `gen.Recursive(g.MaxDepth, base, extend)` with configurable `MaxDepth` (default `4`, escaping to `RecursiveMaxDepth` if the struct already has a `MaxDepth` field), eager `nil` hook validation in `Gen()`, and per-field `func(homun.Gen[S]) homun.Gen[FieldType]` hooks while still rejecting non-terminable `min_len > 0` recursive slices/maps, non-uniform generic recursion, and mutual cycles (`A <-> B`).
  - For `-bundle`-bound stateful methods that also have unbound parameters (e.g., `Touch(ctx, id, ttl)`), `homun gen` now emits `With<Method>UnboundArgs(fn func(M, *<Iface><Method>ArgsGens))` (escaping cleanly if another method already claims that builder name) on `<Iface>SuiteBuilder` to customize unbound parameters dynamically while keeping `-bundle` handle binding and `Bundle.Contains` strict.
- **Cross-Platform Windows CI (`.github/workflows/ci.yml`, `.gitattributes`)**:
  - Added `windows-latest` alongside `ubuntu-latest` and `macos-latest` in GitHub Actions CI with portable bash verification steps, `.gitattributes` LF line-ending normalization (`*.go text eol=lf`), and Windows-safe guards for Unix-only `chmod 000`, `0600`/`0644` mode bit, and symlink privilege assertions in tests.

### Schema Compatibility
Existing `v0.5.0` Choice-Tape `v1:` replay tokens, non-recursive struct generators, and generated stateful suites remain 100% schema-compatible.

## [0.5.0] - 2026-12-16

### Added
- **Call/Step Stateful Rule API (`stateful`)**:
  - `stateful.Rule`, `stateful.StaticRule`, and `stateful.BundleRule` with optional `RuleOpts[M, A]` / `BundleRuleOpts[M, T, A]` (`Pre`, `Format`, `CloneArgs`), enabling zero-explicit-type-parameter rule definitions on the common path, double-clone `CloneArgs` isolation (at draw/rebind and immediately pre-call), immediate observation description capture, `gen.Const(struct{}{})` 0-arg formatting, `BundleRule` empty-bundle sentinel handling, and optional `stateful.IndeterminateResult` (`IsIndeterminate() bool`) for seamless `ObserveIndeterminate` support inside `Rule` / `StaticRule` / `BundleRule`.
  - Shared active-cycle-detecting (`<cycle>`), depth/node/output-budget-bounded (`maxDepth = 8`, `maxCollectionElems = 64`, `maxTotalNodes = 256`, `maxOutputBytes = 8192`), address-free, panic-recovering value formatter (`internal/valfmt`) shared by root `homun` (`formatDrawnValue`) and `stateful` Call/Step rules (`Rule`, `StaticRule`, `BundleRule`).
- **API Consistency & `pkg.go.dev` Runnable Examples**:
  - Added `(homun.Gen[T]).IsZero() bool` (unifying eager zero-value `Gen` validation across `homun`, `homun/gen`, and `homun/stateful`), `homun.WithStrictCorpus()` (`Option` parity with `HOMUN_CORPUS_STRICT=1`), complete GoDoc coverage across all primitive integer generators, and expanded runnable `Example*` tests across `homun`, `homun/gen`, and `homun/stateful` (28 verified `// Output:` examples).
- **Flagship End-to-End Showcases (`examples/e2e/`)**:
  - `examples/e2e/wal_kv_e2e_test.go`: CRC32-framed WAL + atomic batching + checkpoint compaction KV engine combining `CloneArgs`, fault injection, `t.TargetNamed`, `stateful.RunParallel`, and quiescent crash-recovery `FinalSnapshot` (plus unfsynced checkpoint bug detection).
  - `examples/e2e/http_session_server_e2e_test.go`: HTTP session & wallet gateway combining `Bundle[T]` + `BundleRule`, `UseSyncTest: true` (15-minute virtual-time TTLs + background ticker reaper), `IndeterminateResult`/`ObserveIndeterminate` 504 timeouts, and `t.Target` (plus concurrent double-spend bug detection).
- **Iteration Context, Output & `testing/synctest` Helper (`homun`)**:
  - `(*homun.T).Context() context.Context` (iteration-scoped cancellation before cleanups, derived from parent `testing.TB.Context()` when available) and `(*homun.T).Output() io.Writer` (forwards writes to `t.Log`, compatible with `slog`).
  - `homun.SyncTest(t *homun.T, fn func(t *homun.T))` wrapping Go 1.27 `testing/synctest.Test` with bubble-associated `t.Context()` / `t.Cleanup` draining, preserved inner panic stacks & locations, full Choice-Tape shrinking on assertion/panic failures, bounded (`<= 32` evals) deadlock shrinking (`homun:synctest:deadlock`) with safe bubble-cleanup truncation when `fn` itself blocks, and `Assume` discard support.
- **Additional Standard Generators (`homun/gen`)**:
  - `gen.Permutation`, `gen.UniqueSliceBy`, `gen.MapOfValues` (`gen/collections.go`).
  - `gen.StringOf`, `gen.RuneFrom` (explicit runes + `*unicode.RangeTable`s), `gen.BytesRegex` (`gen/strings.go`).
  - `gen.IntMin`, `gen.IntMax`, `gen.UintMin`, `gen.UintMax`, `gen.Uintptr` (`gen/numbers.go`).
- **Stateful Concurrency, Fault Injection & Crash-Recovery Recipes**:
  - Added runnable `-race`-clean recipes in `examples/stateful/recipes_test.go` covering cooperative `runtime.Gosched()` yield gaps, per-action fault enums (`0 = FaultNone`) with shortlex fault shrinking and partial-write modeling, and quiescent crash-recovery via `FinalSnapshot` (cloning `finalM` before `onModelCrash(&m)` to preserve linearizer DFS branches).
- **`homun gen` Per-Method `ArgsGens` & Strict `-bundle` Flag (`cmd/homun`)**:
  - Unconditional `<Iface><Method>ArgsGens`, `Default<Iface><Method>ArgsGens(...)`, and `.Gen()` generation for stateful methods with non-context parameters (zero schema drift; parameters named `gen` escape only the `ArgsGens` field to `Gen2` while preserving `Args.Gen`), enabling single-field overrides and mixed `Bundle.GenOr` customization inside `With<Method>Args`.
  - Explicit strict `-bundle=Pool:Method.param` flag (repeatable or `;`-separated for multiple pools) emitting compile-time `Bundle<Pool>(m M) stateful.Bundle[T]` methods on `<Iface>Model`, all-or-nothing empty-pool sentinels for multi-parameter methods, pointer handle `==` identity preservation, safe value-comparable ID validation (rejecting interfaces, floats, complex numbers, channels, slices, maps, funcs, and nested generic instantiations such as `Box[Box[float64]]` statically and at `Validate()` runtime for generics), positional `argN` ambiguity detection, and `With<Method>Args` conflict checks in `Validate()`.
  - Added `SessionStore` `-bundle` & `ArgsGens` example under `examples/codegen/` with `make codegen-check` coverage.
- **Minimal Differential Testing (`homun`)**:
  - `homun.DiffSpec[In, Out]`, `homun.DiffProperty`, and `homun.CheckDiff` comparing `Reference` vs `Candidate` with double-clone `Clone` isolation, directional `FailureID` tagging (`diff:value_mismatch`, `diff:ref_err_only`, `diff:cand_err_only`, `diff:err_mismatch`), and `diff:ok` / `diff:both_err` classification labels.
- **`homun.Fuzz` Regression Corpus Saving (`HOMUN_SAVE_CORPUS=1`)**:
  - Non-fuzzing `go test` runs of `homun.Fuzz` now support `HOMUN_SAVE_CORPUS=1` (outside `CI=true`, never during active `-fuzz` runs), validating shrunk tapes via strict `ModeReplay` pre-save verification before persisting `v1:` `.replay` files to `testdata/homun/` (and sharing corpora with `homun.Check` via matching `WithPropID`).

### Changed
- **Automatic Stateful Execution Labels in `HOMUN_STATS=1`**: `stateful.Property` and `stateful.ParallelProperty` now emit `[INFO]` execution labels on every passing run — `action:<name>` for each executed action spec, `stateful:empty_plan` when 0 steps were planned, and `stateful:all_pre_skipped` when all planned steps were skipped by `Pre` — visible under `HOMUN_STATS=1` / `WithStats()` and `Result.LabelCounts`.

### Fixed
- **Active `-fuzz` regex detection**: `homun.Fuzz` now treats any non-empty `-test.fuzz` value (including `-fuzz=false`, which is a valid regex matching e.g. `FuzzCheckfalse`) as active fuzzing, ensuring shrinking and `HOMUN_SAVE_CORPUS=1` writes are never triggered during active fuzzing.
- **Stateful `Rule` pre-call `CloneArgs` panic attribution**: panics thrown by `RuleOpts.CloneArgs` immediately before `Call` are now attributed to `stateful:model_panic:*` rather than SUT panics across both `stateful.Run` and `stateful.RunParallel`.

### Schema Compatibility
Existing `v0.4.0` Choice-Tape `v1:` replay tokens, generated suites (without `-bundle`), and committed `.replay` corpus entries remain 100% schema-compatible in `v0.5.0`.

## [0.4.0] - 2026-12-16

### Added
- **Dynamic Stateful Resource Pools (`stateful.Bundle[T]`)**:
  - Copy-on-write ordered, deduplicated handle container (`Add`, `Remove`, `Contains`, `Len`, `Empty`, `Items`, `Clone`, `Equal`, `Gen`, `GenOr`) plus `stateful.BundleSpec` helper for zero-boilerplate lifecycle testing (`Create -> Update -> Delete`) with ordinal-index deterministic `Replay` across fresh runtime IDs and non-reflexive (`NaN`) guard on `Add`.
  - `stateful.RunParallel` now captures per-step choice sub-tapes on attempt 0 and re-draws prefix and worker actions against each retry's fresh model (`ParallelRetries` / `ShrinkRetries`), binding `Bundle[T]` handles to every retry's live SUT.
- **2nd-Gen Generator Distributions & Domain/Edge Generators (`homun/gen`)**:
  - IEEE-754 exponent-ordered (`ieee-log`) tier in `gen.FloatRange[F]` (plus direct `FloatRange[float32]` backing for `gen.Float32()`, eliminating `-0.0` underflow and reaching `float32`/`float64` subnormals and full exponent spans up to `MaxFloat32`/`MaxFloat64`) with shrink-only tier-conversion hints preserving clean decimal shrinking (`500`, `-500`, `0.51`).
  - Depth-decaying expansion probability in `gen.Recursive` (`0.60 / (1 + 0.5*level)`), cutting `MaxDraws` discards on deep binary trees (`Recursive(64)`) and `JSONValue(64)` to `< 1%` with zero schema changes.
  - New generators & source primitive: `gen.IPPrefix()` (`net/netip.Prefix`), `gen.AddrPort()` (`net/netip.AddrPort`), `gen.StringUTF8Edge(minRunes, maxRunes)` (NUL, CR/LF, quotes, `U+2028`/`U+2029`, BOM, ZWSP/ZWJ, combining marks, RTL override, CJK, 4-byte emoji, `U+FFFD`, `utf8.MaxRune`), and `(*homun.Source).DrawUniformEdges`.
- **2nd-Gen Choice-Tape Shrinker Passes (`internal/tape`)**:
  - Restructured `tape.Shrink` into Stage 1 (core fast passes: ddmin, pairwise, `SpanNode` unwrap, `ShrinkHint`, value reduction, equal-value reduction) and Stage 2 (5 bounded relational/structural passes: `runSpanMerge`, `runLengthElemShrink`, `runSpanDeleteReindex`, `runPairDeltaAndRedistribute`, and concatenation-lex `runSpanOrderNormalize`) capped to 25% of `MaxRuns` (skipped when `MaxRuns < 100`, reserving `>= 20%` for Stage 1 & final verification) to improve minimization of nested sequences, `FlatMap` length-prefixed slices, indexed graphs, correlated scalar pairs, and unordered elements without regressing low-budget PBT/stateful tests.
- **Failure Diagnostics CLI & `homun gen` Ergonomics (`cmd/homun`)**:
  - New `homun replay` subcommand: inspect inline `v1:` tokens or `.replay` files (TOCTOU-safe, symlink-rejecting, non-blocking regular file reader), generate Go regression snippets (`-snippet=TestFoo`), and execute isolated strict replays (`-run=<pattern> [-pkg=./...]`, stripping inherited `HOMUN_*` prune/seed/checks vars and failing loudly when no tests match).
  - `homun version` fallback to `debug.ReadBuildInfo()` so `go install github.com/ironpark/homun/cmd/homun@v0.4.0` prints the module version automatically.
  - `homun gen` upgrades: `-tags=<tags>` build-tag loading and `//go:build` header emission (compatible with `-check` and overwrite guards), generated `<Iface>SuiteBuilder.AfterStep(...)`, sibling type alias chain delegation (`Other = ItemAlias = Item`), automatic `netip.Prefix`/`netip.AddrPort` codegen, strict `-pkg` Go identifier validation, and struct tag parser fixes (grammar-accurate `LookupHomunStructTag` for `myhomun:"..."`/`json:"ends homun:"`/`json:"a"homun:"\d+"`/`broken homun:"..."` and regex-only nesting in `splitTagSegments` for `oneof=a[|b` & `regex =a{1,2}`).

### Fixed
- **Exploration `size` ramp under `t.Assume`**: when consecutive `Assume`/`Filter` discards stall progress (`>= 3` consecutive discards), sweep `size` bidirectionally across `[0, 1)` via golden-ratio steps (bit-for-bit unchanged when `discards == 0`), fixing stalls on both large-input preconditions (`t.Assume(len(xs) >= 10/30/60)`) and small-input preconditions (`t.Assume(len(xs) <= 2)`, `t.Assume(IsSorted(xs))`) while preserving unbiased `t.Cover` distributions.
- **`HOMUN_MAX_DRAWS` environment variable**: parsed in `resolveConfig` so `HOMUN_MAX_DRAWS=<n> homun replay -run ...` works end-to-end for large replay tokens.

### Schema Evolution Note
`gen.FloatRange` added the `ieee-log` tier (`tier Max += 1` whenever the range touches `0` or spans at least 2 binary exponents, including `gen.Float64` and `gen.JSONValue` paths that draw floats), updated decimal-tier precision-window checks for wide `float32` ranges, and `gen.Float32` now draws directly from `FloatRange[float32]` instead of mapping `Float64`. Existing `v0.3.x` committed `.replay` corpus entries or hardcoded `homun.Replay` literals that exercise affected float ranges will report `schema_mismatch` (and fail under `HOMUN_CORPUS_STRICT=1`), whereas narrow non-zero `float64` `FloatRange` intervals (e.g. `[10, 11]`) keep their existing schema. Re-verify or re-capture affected failures (`homun.Check` prints a re-encoded replay token when a failure still reproduces, or use `HOMUN_SAVE_CORPUS=1`) before cleaning stale entries with `homun corpus prune -stale`.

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
