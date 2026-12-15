# homun v0.2.0 Architecture & Design Specification (Revised)

> Revised incorporating architecture & empirical prototype reviews from Fable and Astra.

This document specifies the four major enhancements for `homun v0.2.0`, preserving all v0.1.0 core contracts:
- **Zero external runtime dependencies** in root `github.com/ironpark/homun` (100% Go 1.27+ stdlib).
- **Single Choice-Tape engine** with strict shortlex monotonicity, acyclicity, and strict `ModeReplay`.
- **Production Zero-Leak** code generation (`*_homun_test.go` default, `cmd/homun` isolated module).

---

## Pillar 1: Recursive Span Unwrap & Clean Float Shrinking

### 1.1 Recursive Span Unwrap (`SpanNode` + Shrinker Pass)

**Design:**
1. **New `tape.SpanKind` value `SpanNode`** (appended to the end of `SpanKind` enum):
   - Exposed via `(*homun.Source).Node(tag string, fn func())` (internally calls `BeginSpan(tape.SpanNode, tag)` / `EndSpan(id)`).
   - `gen.Recursive` wraps every recursive invocation in `s.Node("recursive", func() { ... })`.
2. **Self-similar frame invariant across ALL depths (including `depth == 0`)**:
   - At `depth > 0`: draws `s.DrawBool(extendProb)` (`0` = base, `1` = extend).
   - At `depth == 0`: emits a zero-max sentinel `s.DrawUint64(0)` (`Max = 0`, always `0`, consumes 0 bytes in `ModeFuzz`) before drawing `base`.
   - Every `SpanNode` at depths `0..maxDepth` therefore begins with the exact same branch choice (`0` for base, `1` for extend), so unwrapping any descendant `SpanNode` into any ancestor `SpanNode` preserves frame alignment.
3. **Shrinker Unwrap Pass (`runSpanUnwrap` in `internal/tape/shrink.go`)**:
   - Runs inside the outer fixpoint loop after Pass 1 (`runSpanDDMin`) / Pass 2 (`runSpanPairwise`).
   - Uses `Span.Parent` chains (avoiding $O(N^2)$ full pairwise scans) to find strictly nested descendant `SpanNode` spans sharing the same `Label` (`aS <= bS && bE <= aE && (bE-bS) < (aE-aS)`).
   - **Budget caps**: maximum **8 candidates per outer span** and **64 total candidates per pass** (mixing direct children and smallest/deepest descendants), checking budget before copying slices, and restarting the fixpoint loop immediately upon adoption.
   - **Soundness**: Every candidate satisfies `len(cand) < len(best)` strictly (`ShortlexLess`), re-runs through `tryCandidate` (which re-records canonical `Choices`/`Spans`), and rejects any type-incompatible cross-generator unwrap safely via `OutcomePass`/`OutcomeOverrun`/`FailureSig`.

### 1.2 Clean Float Shrinking (`[tier, sign, mag]` 3-Choice Encoding)

**Why `[tier, sign, mag]` instead of `[tier, rank]`:**
- Empirical prototyping showed `[tier, rank]` fails on narrow non-integer windows (`0.5 < x < 0.6`: only 7/100 converged) because lowering `tier` while keeping `rank` clamps `rank` to the new tier's maximum.
- Using **3 fixed choices `[tier, sign, mag]`** where `mag ∈ [0, 2^53-1]` represents the **same normalized position across every tier** keeps values in place when `tier` drops, achieving 100% convergence on integer thresholds and ~4x fewer shrink evaluations.

**Encoding for finite closed interval `[lo, hi]` (`lo < hi`):**
1. **`tier` (choice 0)**: dense index `0..len(activeTiers)-1` over active rounding modes:
   - **Integer (`scale = 1`)**: active only when the interval contains `>= 2` distinct integers AND `max(|lo|, |hi|) <= safeLimit` (`1e15` for `float64`, `1e6` for `float32`).
   - **Tenths (`scale = 10`)**: active only when `>= 2` distinct tenths AND `max(|lo|, |hi|) <= safeLimit/10`.
   - **Hundredths (`scale = 100`)**: active only when `>= 2` distinct hundredths AND `max(|lo|, |hi|) <= safeLimit/100`.
   - **Full (`scale = 0`, unrounded)**: ALWAYS active.
   - Check-mode weights: ~55% Full, remaining ~45% split evenly across active simpler tiers (if only Full is active — e.g., `[0, 1e-9]` or `[1e20, Nextafter(1e20, +Inf)]` — `Max = 0`, 100% Full).
2. **`sign` (choice 1)**:
   - When `lo < 0 && hi > 0`: `0` = non-negative `[0, hi]`, `1` = negative `[lo, 0]` (separating sign from magnitude so binary search on `mag` is strictly monotonic!).
   - Otherwise (`lo >= 0` or `hi <= 0`): `Max = 0` (always `0`).
3. **`mag` (choice 2)**: `u ∈ [0, (1<<53)-1]` drawn with edge bias in Check mode:
   - Maps `u` monotonically from the point closest to `0` (`0` if `0 ∈ [lo, hi]`, `lo` if `lo > 0`, `hi` if `hi < 0`) toward the far endpoint (`u == maxSteps` returns the exact endpoint without IEEE-754 overshoot!).
   - When `tier` selects `scale ∈ {1, 10, 100}`, computes `r = math.Round(v*scale) / scale` (using `float32` rounding when `F` is `float32`). If `r >= lo && r <= hi && !math.IsNaN(r) && !math.IsInf(r, 0)`, returns `F(r)`; otherwise falls back to clamped `F(v)`.
4. **Invariants**:
   - Strictly within closed `[lo, hi]` for both `float32` and `float64`.
   - All-zero tape (`[0, 0, 0]`) produces the point closest to `0` (`0.0` when `0 ∈ [lo, hi]`).
   - **Schema Evolution Note (v0.2.0)**: `FloatRange`, `Float32`, `Float64`, `Recursive`, and `JSONValue` change Choice-Tape layout in v0.2.0. Existing v0.1.0 `.replay` corpus files for properties using these generators will report `overrun`/`schema_mismatch`; regenerate or migrate them with `v0.1.0` before pruning with Pillar 4.

---

## Pillar 2: `homun gen` Generic Structs/Interfaces & Partial Method Customization

### 2.1 Generic Structs (`type Page[T any] struct`, `type Pair[A, B comparable] struct`)

- Emit `<Type>Gens[T Constraint]`, `Default<Type>Gens[T Constraint](genT homun.Gen[T]) <Type>Gens[T]`, and `func (g <Type>Gens[T]) Gen() homun.Gen[Page[T]]`.
- Constraints are formatted via `types.TypeString` + import qualifier (never raw AST text), verifying visibility from `outPkg` (`-pkg=foo_test` rejects unexported constraints).
- Reject polymorphic recursion (e.g., `type Nest[T any] struct{ Inner *Nest[[]T] }`).
- Concrete or parameterized sibling struct fields (`Users Page[User]`, `Nested Box[T]`) recursively resolve `named.TypeArgs()` into `DefaultPageGens[User](DefaultUserGens().Gen()).Gen()`.
- Field `homun:"custom=fn"` on a generic struct supports `fn()` (non-generic) or `fn[T]()` if the field references type params? Keep `custom=fn` simple: `fn()` must return `homun.Gen[FieldType]` (or users override `g.Field` on `Default<Type>Gens(...)`).

### 2.2 Generic Interfaces (`type Repo[K comparable, V any] interface`)

- All generated per-interface types (`<Iface><Method>Args[...]`, `<Iface>Model[..., M any]`, `<Iface><Method>Action[..., M any]`, `<Iface>SuiteBuilder[..., M any]`, `New<Iface>Suite[..., M any]`) uniformly carry all interface type parameters `[K comparable, V any]` (preserving dependent constraints like `[S ~[]E, E any]` and keeping type arg arity stable).
- Avoid model type parameter collision: pick `M`, `Model`, `Model2`, ... not colliding with any interface name or interface type parameter.
- `New<Iface>Suite(spec, genK, genV, ...)` accepts one `homun.Gen[P]` per interface type parameter (and any `-custom-args` method generators — see 2.3).
- **Safe `WithClone<T>` / `NoClone<T>` contract for generic type parameters**:
  - Builder provides `WithClone<T>(fn func(T) T)` and `NoClone<T>()`.
  - When `WithClone<T>` is set, `Invoke` deep-clones `T` values (and `[]T`, `map[K]T`, `*T`) on both SUT inputs and returned results.
  - When neither `WithClone<T>` nor `NoClone<T>()` is set, `Config()` runs a one-time `reflect.TypeFor[T]()` mutability check (test code only): immutable types (`int`, `string`, `time.Time`, `netip.Addr`, pure-value structs) pass with zero boilerplate; mutable types (`[]byte`, `map[...]`, `*T`, mutable structs) panic loudly instructing the user to pass `WithClone<T>(...)` or opt out with `NoClone<T>()`.

### 2.3 Partial / Custom Method Overrides (`-skip-methods` & `-custom-args`)

- **`-skip-methods=Method` / `Iface.Method`**:
  - Unqualified `Method` allowed ONLY when a single `-stateful` interface is specified; otherwise require `Iface.Method`.
  - Rejects unknown methods, duplicate entries, overlap with `-custom-args`, or skipping all methods of an interface.
- **`-custom-args=Method` / `Iface.Method`**:
  - Allows methods with unsupported param types (e.g. `io.Reader`, `func(...)`, external structs) without blocking the whole interface!
  - `New<Iface>Suite` requires the custom arg generator `gen<Method> func(M) homun.Gen[<Iface><Method>Args]` as a **compile-time constructor argument** (and validates non-nil in `Config()` / `Validate() error`).
  - Builder also provides `Prepare<Method>(fn func(Args) Args)` invoked immediately before `sut.<Method>(...)` on every retry (solving single-use `io.Reader` exhaustion across `ParallelRetries` without mutating `a.args`!).
- Generated file header records `-skip-methods` and `-custom-args` flags and skipped method names for transparent auditability and `-check` reproducibility.

---

## Pillar 3: Linearizability Incomplete Operations & HTML Timeline

### 3.1 User-Facing Indeterminate Observations & Incomplete-Op Search

1. **Public API (`stateful/stateful.go`)**:
   - Add `stateful.ObserveIndeterminate[M any](desc string, step func(m *M) error) Observation[M]`: marks an operation whose outcome is ambiguous (e.g. timed-out RPC / ambiguous write) — if it took effect, `step` describes its deterministic model transition; if it did not take effect, it is omitted.
   - `stateful/parallel.go`: records indeterminate observations as `linearize.Op{Incomplete: true, CallSeq: callSeq, ReturnSeq: 0, Desc: ..., Step: obs.Step}`.
   - Opaque incomplete ops (`Incomplete: true, Step: nil`, such as panicked/deadlocked workers) still return `Unknown` in `linearize.Check` and report `sut_panic`/`deadlock` directly in `RunParallel`.
2. **Algorithm (`internal/linearize/linearize.go`)**:
   - Completed ops $C$ (`!Incomplete`) MUST all be linearized exactly once.
   - Precedence `preds[j]`: bit `i` set iff `!ops[i].Incomplete && ops[i].ReturnSeq < ops[j].CallSeq`.
   - When `doneCompleted == numCompleted`:
     - If `FinalCheck == nil`: immediately return `Linearizable` (remaining incomplete ops did not take effect).
     - If `FinalCheck != nil`: run `FinalCheck(state)`. If `nil`, return `Linearizable`; if error, record `lastFinalErr` and continue DFS trying remaining eligible incomplete ops (so an in-flight write can take effect to satisfy `FinalCheck`, backtracking cleanly if a branch fails).
   - Memoization cache `(completed_bitset, model_state)` remains sound (tracks exact executed subset of $C \cup I$; never caches aborted/timed-out branches).
3. **Differential Verification (`internal/difftest`)**:
   - Because `porcupine v1.3.1` treats unmatched `CallEvent`s (`match == nil`) as returns rather than optional pending calls, the differential oracle enumerates every subset $I' \subseteq I$ (for small $|I| \le 4$), constructs a complete Porcupine history with $C \cup I'$ (giving each $i \in I'$ a synthetic `Return = maxSeq + 1`), and asserts `homunLinearizable == any(porcupineLinearizable(subset))`.
   - `FinalCheck` + incomplete ops are verified against an independent exhaustive permutation oracle in `internal/linearize/linearize_test.go`.

### 3.2 Self-Contained HTML Timeline (`internal/linearize/html.go`)

- Zero external JS/CSS/CDN links; built with `html.EscapeString` + `strings.Builder` (no `html/template` bloat).
- `FormatHTMLTimeline[M any](title string, prefixLogs []string, ops []Op[M], checked bool, res Result[M]) string` & `WriteHTMLTimeline(...)` (atomic `0600` write).
- Properly distinguishes `checked == false` (panic/deadlock before linearizability search -> `"Not Checked"` badge, never mislabeled `"Linearizable"`!).
- Shows completed vs executed-incomplete vs omitted-incomplete ops, proportional swimlanes, hover tooltips, and linearization witness order indices when `Linearizable`.
- **Single write on final failure only**: `stateful.RunParallel` attaches timeline metadata to the failure payload; HTML is written **once** when `Check` reports the final shrunk counterexample (never overwritten during shrinking!).
- Activated via `HOMUN_HTML_TIMELINE=1` (writes to `t.ArtifactDir()` in Go 1.27!) or `HOMUN_HTML_TIMELINE=<dir>` (unique sanitized filename per test). Write errors are logged without masking the actual test failure.

---

## Pillar 4: Runtime-Coupled Stale Corpus Pruning (`HOMUN_CORPUS_PRUNE`)

### 4.1 Runtime Pruning Semantics (`homun.go`, `corpus.go`)

- Controlled **exclusively via environment variable** (no `WithPruneCorpus` code option so auto-deletion is never accidentally committed):
  - `HOMUN_CORPUS_PRUNE=1` (or `true`): prunes confirmed stale entries (ignored automatically when `CI=true`!).
  - `HOMUN_CORPUS_PRUNE=dry-run`: previews stale entries without deleting any file (also disables cache/corpus/HTML writes).
  - `HOMUN_CORPUS_PRUNE_REPORT=<path>`: optional report file where `Check` appends one line per pruned/previewed entry so `homun corpus prune -stale` displays exact results even without `go test -v`.
- **Optional stable property ID**: `homun.WithPropID(id string)` lets multi-`Check` tests assign stable corpus/replay identities unaffected by inserting new `Check` calls above them.
- **Conservative Stale Classification (matching `PropHash` only!)**:
  - **NEVER prune**:
    - `OutcomeFail` (always fails test!)
    - `OutcomePass && schemaOK` (valid regression guard!)
    - **`OutcomeDiscard`** (even when `!schemaOK` — `Assume(false)` / flaky `RunParallel` all-Unknown is not proof of staleness; log warning only!)
    - `PropHash` mismatch (could belong to another property; log warning only!)
    - Unknown future versions (`v2:...`), `count > cfg.maxDraws`, symlinks, read errors, or `CI=true`.
  - **Prune ONLY**:
    1. Confirmed corrupt `v1:` syntax (starts with `v1:` and fails format/varint decoding — excluding `count > maxDraws`).
    2. Confirmed structural stale for THIS exact `PropHash`: `OutcomeOverrun` OR (`OutcomePass && !schemaOK`).
  - Re-verifies `Lstat` regular file + original bytes immediately before `os.Remove`; removes parent `<propDir>` only if emptied by this prune.

### 4.2 CLI Integration (`homun corpus prune -stale`)

- `homun corpus prune [-dir=testdata/homun] [-dry-run] [-stale] [-pkg=./...]`:
  - Without `-stale`: static pruning of corrupt `v1:` and duplicate files (unchanged from v0.1.0).
  - With `-stale`: rejects flag-like `-pkg` values (`strings.HasPrefix(pkg, "-")`), runs static prune first, then executes `go test -count=1 <pkg>` with `HOMUN_CORPUS_PRUNE=1` (or `dry-run`), `HOMUN_NO_CACHE=1`, and a temp `HOMUN_CORPUS_PRUNE_REPORT` file, streaming pruned/previewed lines cleanly and propagating any `go test` exit error.
