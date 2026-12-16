# homun — Core Architecture & Choice-Tape Engine

This document describes the core architecture, invariants, and execution model of `github.com/ironpark/homun` (Go 1.27+).

### Documentation Map

| Document | Scope |
| --- | --- |
| **[DESIGN.md](DESIGN.md)** (this document) | Core principles, Go 1.27 API rules, module layout, Choice-Tape engine, two-stage shortlex shrinker, corpus/cache & `HOMUN_*` contracts |
| **[GENERATORS.md](GENERATORS.md)** | Standard generators (`homun/gen`), float/integer/recursive/regex/edge distributions, and Targeted PBT (`t.Target`, `ModeMutate`, `Cover`) |
| **[STATEFUL.md](STATEFUL.md)** | Sequential model-based testing (`stateful.Run`), Call/Step rules (`Rule`/`StaticRule`/`BundleRule`), dynamic resource pools (`stateful.Bundle[T]`), concurrent linearizability (`stateful.RunParallel`, `testing/synctest`, `internal/linearize`), and concurrency/fault/crash-recovery recipes |
| **[DST.md](DST.md)** | Deterministic Simulation Testing (`homun/sim`) on Go 1.27 `testing/synctest` bubbles: pull-driven `Network[M]`, quiescent sealing, `Endpoint[M]`, link-addressed `sim.Actions`, and virtual-time fault contracts |
| **[CODEGEN.md](CODEGEN.md)** | Static codegen CLI (`homun gen`), replay diagnostics (`homun replay`), corpus maintenance (`homun corpus`), and `homun version` |
| **[TUTORIAL.md](TUTORIAL.md)** ([한국어](TUTORIAL.ko.md)) | Step-by-step hands-on guide |

---

## 1. Design Principles

1. **Zero external runtime dependencies**: Root module `github.com/ironpark/homun` depends exclusively on the Go 1.27+ standard library. Codegen (`cmd/homun`), Porcupine differential tests (`internal/difftest`), and shrinking benchmarks (`bench/shrinking`) live in isolated nested Go modules so third-party packages never enter user dependency graphs.
2. **Zero runtime reflection in generation & shrinking**: Every generator is typed statically via Go generics (`homun.Gen[T]`), and struct/interface test harnesses are produced ahead of time by `homun gen`.
3. **Production zero-leak**: Domain structs and interfaces never import `homun`. Generated code is written strictly into `*_homun_test.go` files.
4. **Unified Choice-Tape engine**: A single normalized choice sequence drives random property checking (`Check`), coverage-guided fuzzing (`Fuzz`), targeted hill-climbing (`ModeMutate`), deterministic reproduction (`Replay`), local caching, regression corpora, and shortlex shrinking (`Shrink`) across scalar, recursive, and stateful properties.
5. **Strict separation of distribution vs. decoding**: Sampling probabilities, size ramps, and edge weights affect only `ModeCheck` (and `ModeMutate` suffix draws). Decoding from choice values is identical across all modes, guaranteeing deterministic `Replay` and sound shrinking.

---

## 2. Go 1.27+ API Rules & Compiler Constraints

`homun` relies on Go 1.27 language and standard library capabilities:

- **Generic methods on concrete types**: `(*homun.T).Draw[V any](label, g)`, `(*homun.Source).Draw[V any](g)`, `Gen[T].Map[U any](fn)`, `Gen[T].FlatMap[U any](fn)`, `Gen[T].Filter(pred)`.
- **Go 1.27 stdlib**: `math/rand/v2`, `testing/synctest`, `os.Root`, `encoding/json/v2`, `uuid`, `net/netip`, `testing.T.ArtifactDir()`.

### API Surface Convention

Because Go does not allow type-parameterized methods on interfaces and requires concrete generic receivers:

- **Transformations** (`Map`, `FlatMap`, `Filter`) are generic methods on `homun.Gen[T]`.
- **Constructors & combinators** (`SliceOf`, `SortedSliceOf`, `UniqueSliceOf`, `MapOf`, `PtrOrNil`, `OneOf`, `Weighted`, `Recursive`, `FloatRange`, ...) are free functions in package `homun/gen`.
- **Imperative composition** uses `homun.Custom(func(s *homun.Source) T { ... })`, where `*homun.Source` exposes primitive drawing and `Assume`, while assertions (`Fatalf`, `Errorf`, `Cleanup`, `Label`, `Cover`, `Target`) live exclusively on `*homun.T`.

---

## 3. Module & Package Layout

```text
github.com/ironpark/homun (root module — Go stdlib only)
├── homun.go, gen.go, t.go, corpus.go, diff.go, synctest.go # Check, Run, Fuzz, Replay, CheckDiff, SyncTest, Gen[T], *homun.T, corpus/cache
├── gen/                                 # Zero-reflection standard generators
├── stateful/                            # Sequential Run, Call/Step Rules, Bundle[T], concurrent RunParallel
├── sim/                                 # testing/synctest deterministic virtual network & shrink-friendly fault actions
└── internal/
    ├── tape/                            # Choice-Tape Source, codec, two-stage shrinker, target engine, internal bridge
    ├── linearize/                       # Backtracking linearizability checker, incomplete ops, ASCII & HTML timelines
    ├── regexgen/                        # regexp/syntax-driven sound string generator
    ├── valfmt/                          # Safe depth-bounded value formatting shared by root and stateful rules
    └── testhook/                        # Internal-only evaluation hooks for meta-tests

Isolated nested modules (never imported by root):
├── cmd/homun/                           # `homun` CLI (gen, replay, corpus, version; uses golang.org/x/tools)
├── internal/difftest/                   # Differential oracle tests against Porcupine
└── bench/shrinking/                     # Shrinking quality benchmark harness vs rapid
```

Internal coordination between `homun`, `gen`, and `stateful` (shrink hints, sub-tape choice capture, and exact sub-tape replay) uses callback hooks in `internal/tape/bridge.go` registered by `package homun`'s `init()`, keeping `homun.Source`'s public API minimal.

---

## 4. Choice-Tape Engine (`internal/tape`)

### 4.1 Execution Modes

| Mode | Source Backend | Out-of-Range / EOF Handling | Used By |
| --- | --- | --- | --- |
| `ModeCheck` | `math/rand/v2` + `size` ramp + edge/log biases | Generates fresh choices up to `Limits.MaxDraws` | `Check`, `Run` |
| `ModeMutate` | Seed choice prefix (`min(v, max)` clamp) + `ModeCheck` suffix past EOF | Clamps prefix, seamlessly generates live suffix | Targeted PBT (`t.Target`) |
| `ModeFuzz` | Go `testing.F` `[]byte` stream | Reads minimal bytes per `max`; pads 0 past EOF | `Fuzz` |
| `ModeShrink` | Candidate `[]uint64` tape | Clamps `v > max` to `max`; 0-fills or stops cleanly | `tape.Shrink` |
| `ModeReplay` | Decoded `v1:` replay tape | **Strict**: `v > max` or mid-step EOF panics with `OverrunSignal` | `Replay`, `HOMUN_REPLAY`, corpus/cache, parallel step rebinding |

### 4.2 Canonical Trace & Structural Spans

Every draw records a `Choice{Value, Max}` and optional structural `Span{Kind, Start, End, Parent, Label}`:

- **`SpanElement`**: Uniform `[continueBit, body...]` frames emitted by `(*Source).Repeat(minLen, maxLen, body)` whenever `minLen < maxLen`. For `i < minLen`, the continue bit is read and ignored so all-zero tapes always terminate with `minLen` valid elements while keeping frame boundaries uniform for deletion. At `i == maxLen`, a trailing `Draw(0)` stop marker is always emitted.
- **`SpanNode`**: Recursive tree/AST frames emitted by `(*Source).Node(label, body)` (used by `gen.Recursive` and `gen.JSONValue`), enabling direct subtree unwrapping during shrinking.
- **`AtReplayBoundary()`**: In strict `ModeReplay`, a recorded failure that aborted mid-`Repeat` lacks a trailing stop bit; once the bug is fixed, `Repeat` checks `i >= minLen && s.inner.AtReplayBoundary()` before reading the next continue bit so fixed-SUT strict replays validate and pass cleanly without permitting mid-step truncation. For exact sub-tape rebinding (parallel retries), `NewExactReplaySource` disables `AtReplayBoundary()` and verifies `SubSchemaHash` equality.

### 4.3 Replay Token Format (`v1`)

```text
v1:<propHash:8hex>:<count:dec>:<schemaHash:16hex>:<uvarint-payload-hex>
```

- `propHash`: FNV-32a of the property identifier (`WithPropID` if set, otherwise `t.Name()` with call-ordinal suffix `#2`, `#3`, ... for multi-`Check` tests).
- `schemaHash`: FNV-64a over every `(Choice.Max)` and `(Span.Kind, Start, End, Parent, Label)` in the trace.
- `payload`: Concatenated unsigned varints (`binary.PutUvarint`) of `Choice.Value`.

### 4.4 Exploration `size` Ramp & `Assume` Anti-Stall

During `ModeCheck`, `size` ramps linearly from `0.0` to `1.0` over `passed / (checks - 1)` so early checks explore small, fast counterexamples and later checks explore larger structures.

If `>= 3` consecutive `Assume`/`Filter` discards stall progress — whether because a precondition rejects small inputs (`Assume(len(xs) >= 20)` at `size = 0`) or rejects large inputs (`Assume(len(xs) <= 2)` / `Assume(IsSorted(xs))` at `size = 1`) — `size` sweeps bidirectionally across `[0, 1)` via golden-ratio low-discrepancy steps:

```go
size = math.Mod(size + float64(consecDiscards-2)*goldenRatioFrac, 1.0)
```

When `discards == 0`, check-mode RNG and `size` progression are bit-for-bit unaffected. Because golden-ratio sweeps are uniform over `[0, 1)`, unbiased `t.Cover` distributions are preserved even under size-independent `Assume` predicates.

### 4.5 Per-Iteration Isolation (`*homun.T`)

Each property evaluation runs in a fresh `*homun.T` on the caller's goroutine with sentinel panic isolation (`FailNowSignal`, `SkipNowSignal`, `DiscardSignal`, `OverrunSignal`):

- **Iteration-scoped `t.Context()` and `t.Output()`**: `t.Context()` returns a `context.Context` cancelled right before per-iteration cleanups run (derived from the parent `*testing.T.Context()` when available); `t.Output()` returns an `io.Writer` forwarding writes to `t.Log` (usable with `slog.NewTextHandler(t.Output(), nil)`).
- **Virtual-time bubbles (`homun.SyncTest(t, fn)`)**: Wraps Go 1.27 `testing/synctest.Test` inside a property iteration (requires a real `*testing.T` via `Check`/`Fuzz`/`Replay`). Derives a bubble-scoped `t.Context()` from the bubble's `*testing.T.Context()`, drains bubble-registered `t.Cleanup` hooks before bubble exit, preserves inner panic stacks and `file:line` failure signatures across bubble boundaries, propagates `Assume` discards cleanly, and captures bubble deadlocks with `FailureID("homun:synctest:deadlock")` (bounded to `<= 32` shrink evaluations; if `fn` itself deadlocks before returning, bubble-scoped `Cleanup` hooks are skipped safely rather than run outside the dead bubble).
- Registered `t.Cleanup` hooks run in LIFO order after every iteration.
- Cleanup panics always promote to `OutcomeFail`; non-panic cleanup assertions are ignored after `OutcomeDiscard`/`OutcomeOverrun` so mock expectations in `Cleanup` do not create false failures on discarded inputs.
- Previously recorded `t.Error` assertions take precedence over subsequent `OverrunSignal` (tape EOF), preventing schema extensions after an existing regression from masking or pruning the failure.
- Accidental `runtime.Goexit` (e.g., calling outer `*testing.T.Fatal` inside a property) is detected via defer and surfaces a diagnostic hint with the replay command.

### 4.6 Differential Testing (`DiffSpec`, `DiffProperty`, `CheckDiff`)

`diff.go` provides a minimal differential testing helper layered directly on top of `homun.Check`, `homun.Fuzz`, and `homun.Replay`:

- **`DiffSpec[In, Out]`**: 6 fields — `Gen` (required), optional `Clone func(In) In`, `Reference func(In) (Out, error)` (required), `Candidate func(In) (Out, error)` (required), `Equal func(ref, cand Out) bool` (required), and optional `EqualErr func(refErr, candErr error) bool` (defaults to error-presence parity when `nil`).
- **`DiffProperty(spec)`** validates required fields eagerly and returns a standard `func(*homun.T)` property; **`CheckDiff(t, spec, opts...)`** is a thin `t.Helper()` wrapper around `Check(t, DiffProperty(spec), opts...)`.
- **Double-clone isolation**: When `Clone != nil`, `Clone(in)` is called twice *before* invoking either `Reference` or `Candidate`, preventing cross-contamination between implementations and keeping the original drawn `in` untouched for failure reports.
- **Directional `FailureID` & classification**: Emits `t.Classify("diff:ok", ...)` and `t.Classify("diff:both_err", ...)`, and sets `t.FailureID` only after a mismatch is confirmed (`diff:value_mismatch`, `diff:ref_err_only`, `diff:cand_err_only`, or `diff:err_mismatch`) so shrinking preserves the exact divergence category. Panics in `Reference`, `Candidate`, `Clone`, or `Equal` propagate normally.

---

## 5. Two-Stage Shortlex Shrinker (`internal/tape/shrink.go`)

`tape.Shrink` minimizes any failing tape strictly under **shortlex order** (shorter length first, then lexicographically smaller choice-by-choice). Because every candidate is checked against `ShortlexLess` both before evaluation and on the post-evaluation canonical tape (and deduplicated via a byte-capped, collision-safe `tapeCache`), shrinking is strictly monotonic and guaranteed to terminate.

By default, shrinking preserves the original `FailureSig` (`ID`, `Kind`, `Location`, `PanicType`) and tracks the smallest failure of any *different* signature as `AlsoFound` (override with `WithShrinkAny()` / `HOMUN_SHRINK=any`).

### Stage 1 — Core Fast Passes (run first every iteration)

| Pass | Operation | Target Pattern |
| --- | --- | --- |
| **1 (`runSpanDDMin`)** | Delta-debugging (`ddmin`) chunk deletion over sibling `SpanElement` groups | Long slices, strings, maps, stateful step histories |
| **2 (`runSpanPairwise`)** | Adjacent sibling `SpanElement` pair deletion (`k=2`) | Coupled step pairs (e.g., `Put` + `Delete`) |
| **2.5 (`runSpanUnwrap`)** | Replace outer `SpanNode` with a descendant `SpanNode` of matching label | Deep `gen.Recursive` ASTs and `gen.JSONValue` trees |
| **2.75 (`runShrinkHints`)** | Generator-supplied `ShrinkHint` replacements (recorded only in `ModeShrink`) | `FloatRange` `ieee-log` → decimal grid conversion (`0.5000000000000001` → `0.51`) |
| **3 (`runValueShrink`)** | Try `0`, parity-matched exponential upper-bound probes (`{16, 256, 65536} \| (hi&1)`), binary search, zigzag stride-2 search, and `v-1` | All integers, floats, strings, enum indices (collapses 64-bit small-threshold values in ~6–18 evals) |
| **4 (`runEqualValueShrink`)** | Simultaneous binary search over choices sharing `(Value, Max)` | Duplicated values, equal keys/IDs (`x == y`) |

### Stage 2 — Bounded Relational & Structural Polishing

Skipped when `MaxRuns < 100`. Otherwise capped at **`MaxRuns / 4`** total runs (both successful and failed evaluations) while reserving at least **`max(4, MaxRuns / 5)`** runs for Stage 1 cleanup and final verification. Any improvement restarts at Pass 1.

| Pass | Operation | Target Pattern |
| --- | --- | --- |
| **5A (`runSpanMerge`)** | Splice later sibling `SpanElement` `B` into earlier `A` (both containing child `SpanElement`s), normalizing moved inner child continue bits `0 → 1` | Nested sequences `[][]T`, sets-of-sets (`minLen >= 0/1/2`) |
| **5B (`runLengthElemShrink`)** | Couple decrementing a prefix count choice `c` with halving/endpoint/interior block deletion of inferred stride `w` | `IntRange(1, N).FlatMap(n -> SliceOf(..., n, n))` |
| **5C (`runSpanDeleteReindex`)** | Zero-alloc pre-checked deletion of element `k` while decrementing index-domain payloads `> k` by 1 | Index arrays, graph adjacency lists, permutations |
| **5D (`runPairDeltaAndRedistribute`)** | For same-`Max` scalar pairs (adjacent first, max 32 pairs): simultaneous `(-d, -d)` delta search (stride 1/2 + zigzag zero-crossing), swap `(vi, vj) → (vj, vi)` (including `vj == 0`), and `(-d, +d)` redistribution + `(parityMin, maxV)` saturation | `\|x - y\| == c`, `x + c == y`, `a + b >= k`, int16 overflow redistribution |
| **5E (`runSpanOrderNormalize`)** | Sort contiguous sibling `SpanElement` runs by concatenation-lex order (`a\|\|b < b\|\|a`) in 1 eval, with bounded pairwise inversion fallback | Unordered sets, lists, and variable-width elements |

### Flaky Verification

1. **Initial verification**: Before shrinking, `initial.Canonical` is re-evaluated once in `ModeShrink`; if it fails to reproduce with identical `SchemaHash`, shrinking terminates immediately with `ShrinkFlaky`.
2. **Final verification**: If `Best` was mutated and Stage 1 converged (`ShrinkConverged`), `Best` is re-evaluated once bypassing `seen` to verify both failure reproduction and exact `SchemaHash`; otherwise status becomes `ShrinkFlaky` (or `ShrinkBudgetExhausted` if no budget remains). Flaky results are never written to local cache or regression corpora.

---

## 6. Failure Cache, Regression Corpus & Environment Variables

### Execution Order in `homun.Check`

1. **`HOMUN_REPLAY` override**: Intercepts only the property matching `PropHash` (unless `WithIgnorePropHash()`). When triggered via `HOMUN_REPLAY`, writes a `REPLAY_RUN\t<sha256(token)>\t<propID>` event if `HOMUN_REPLAY_EVENTS` is set.
2. **Committed regression corpus (`testdata/homun/<prop>/`)**: Always replayed before random exploration (outside the `WithChecks` budget). Entries are read inside Go 1.27 `os.Root` confinement rejecting symlinks and oversized files (`> 4 MiB`).
   - `HOMUN_CORPUS_STRICT=1` / `homun.WithStrictCorpus()`: Fails tests loudly on any unverifiable, corrupt, mismatched-`PropHash`, or schema-stale corpus file (recommended in CI).
   - `HOMUN_CORPUS_PRUNE=1|dry-run`: Safely prunes confirmed stale entries (ignored in CI; deferred to `t.Cleanup` and protected against shared `WithPropID` or multi-`Check` ordinal shifts; cross-subtest pruning is orchestrated via `homun corpus prune -stale`).
3. **Local out-of-tree failure cache (`os.UserCacheDir()/homun/`)**: Replayed outside CI when no corpus entry failed; never dirties the git working tree.
4. **Random / Targeted exploration** up to `WithChecks(N)` (default `100`).

### `homun.Fuzz` & `HOMUN_SAVE_CORPUS=1`

During **non-fuzzing** `go test` seed execution (outside active `-fuzz` workers and when `CI != true`), `homun.Fuzz` supports `HOMUN_SAVE_CORPUS=1`:

1. After shrinking a failing seed (`sRes.Status != tape.ShrinkFlaky`), `homun.Fuzz` runs a **strict `ModeReplay` pre-save verification** against `sRes.Best` checking `OutcomeFail`, exact choice count + `SchemaHash` (`ValidateReplay`), and matching `FailureSig` (unless `WithShrinkAny`).
2. Only verified tapes are encoded as `v1:` and written to `testdata/homun/` via `saveCorpusEntry`; if strict replay diverges (for example, a property that branches on `t.Replaying()`), saving is skipped cleanly with a log note without masking the failure.
3. Active `-fuzz` workers never shrink or write corpus files.
4. **Cross-mode sharing via `WithPropID`**: Committed `testdata/homun/` `.replay` entries are automatically replayed by `homun.Check` (while `homun.Fuzz` natively replays `testdata/fuzz/<FuzzName>/`). Passing the same `homun.WithPropID("...")` to both `homun.Fuzz` and `homun.Check` lets `homun.Check` automatically load and replay `.replay` regressions saved from `homun.Fuzz`.

### Environment Variable Reference

| Variable | Effect |
| --- | --- |
| `HOMUN_CHECKS=<n>` | Override checks per `homun.Check` (default `100`) |
| `HOMUN_SEED=<uint64>` | Pin PRNG seed |
| `HOMUN_MAX_SHRINKS=<n>` | Override shrink evaluation budget (default `1000`) |
| `HOMUN_MAX_DRAWS=<n>` | Override maximum choices/steps per run (default `100000`) |
| `HOMUN_REPLAY=<token>` | Strictly replay a single `v1:` token |
| `HOMUN_SHRINK=any` | Allow shrinking across different failure signatures |
| `HOMUN_SAVE_CORPUS=1` | Persist shrunk failure tapes to `testdata/homun/` in `Check` and non-fuzzing `Fuzz` (strict `ModeReplay`-verified; ignored when `CI=true`) |
| `HOMUN_CORPUS_PRUNE=1\|dry-run` | Prune or preview confirmed schema-stale corpus entries (ignored when `CI=true`) |
| `HOMUN_CORPUS_STRICT=1` | Fail on corrupt, unverifiable, mismatched, or stale corpus entries |
| `HOMUN_NO_CACHE=1` | Bypass local out-of-tree failure cache |
| `HOMUN_NO_TARGET=1` | Disable targeted hill-climbing while keeping passive `Result.TargetBest` recording |
| `HOMUN_STATS=1` | Log `Label` / `Classify` / `Cover` / `Target` distribution table |
| `HOMUN_HTML_TIMELINE=1\|<dir>` | Export self-contained HTML swimlane timeline for final shrunk parallel failure |
