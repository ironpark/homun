# homun v0.4.0 Design Specification

This document specifies **Stage 1 (`v0.4.0`)** enhancements for `github.com/ironpark/homun`, focusing on real-world developer ergonomics, generator distribution quality, and CLI/codegen completeness while preserving **zero external runtime dependencies** in the root module.

---

## 1. Pillar 1: `stateful.Bundle[T comparable]` (Dynamic Resource Pool)

### 1.1 Motivation
Stateful tests for APIs, databases, and storage engines frequently create runtime resources (`CreateUser() -> id`) and pass those handles into subsequent actions (`GetUser(id)`, `UpdateUser(id)`, `DeleteUser(id)`). Maintaining live-handle slices, `Pre` guards, empty-pool fallbacks, and deep clones by hand across every model is repetitive and error-prone.

### 1.2 Core Design & Parallel Safety
`stateful.Bundle[T comparable]` is a **copy-on-write value container embedded directly inside the user's reference model `M`**:

```go
type Bundle[T comparable] struct {
	items []T
}

func (b *Bundle[T]) Add(v T)                    // copy-on-write insert if absent (panics if v != v, e.g. NaN)
func (b *Bundle[T]) Remove(v T) bool            // copy-on-write remove preserving order of remaining items
func (b Bundle[T]) Contains(v T) bool           // membership test
func (b Bundle[T]) Len() int                    // number of live handles
func (b Bundle[T]) Empty() bool                 // b.Len() == 0
func (b Bundle[T]) Items() []T                  // defensive copy in insertion order
func (b Bundle[T]) Clone() Bundle[T]            // explicit slice copy for CloneModel
func (b Bundle[T]) Equal(other Bundle[T]) bool  // order-sensitive equality for EqualModel
func (b Bundle[T]) Gen() homun.Gen[T]           // choice-tape index draw (constant 1 choice!)
func (b Bundle[T]) GenOr(pickProb float64, fallback homun.Gen[T]) homun.Gen[T]
```

- **Copy-on-write safety**: `Add` and `Remove` always allocate a new backing slice so shallow struct copies (`b2 := b`) never alias or corrupt sibling branches during linearizer DFS. (If `T` itself is a pointer or holds mutable references, treat handles as immutable identifiers.)
- **Order-sensitive `Equal`**: `Equal` compares insertion order to match ordinal-index generation; linearizer memoization treats branches that inserted the same handles in different orders as distinct model states.
- **Parallel retry handle re-binding**: In `stateful.RunParallel`, attempt 0 captures each prefix and worker step's choice sub-tape; on `attempt >= 1` (`ParallelRetries` / `ShrinkRetries`), every prefix and worker action is re-drawn from its recorded choice sub-tape against the fresh attempt's advancing/post-prefix model so `Bundle[T]` ordinal draws always resolve to the current retry's live SUT handles. Within a parallel attempt, `Pre` gates step planning (not linearizer DFS), so concurrent actions must remain total operations.

### 1.3 Choice-Tape Shrinking & Replay Invariants
1. **Constant-width 1-choice index draw for `Bundle.Gen()`**:
   - When `!b.Empty()`: draws `idx := s.DrawUint64(uint64(len(b.items) - 1))` and returns `b.items[idx]`.
   - When `b.Empty()`: emits `_ = s.DrawUint64(0)` and returns the zero value of `T`.
   - `Bundle.Gen()` itself always consumes 1 choice regardless of emptiness; when `b.Len()` shrinks from `N` to `N-1`, `ModeShrink` clamps out-of-range indices `> max` to `max`. (Note: `BundleSpec` skips calling `build` when `b.Empty()`, and `GenOr` delegates to `fallback`, so downstream step choice counts still depend on `build`/`fallback` when an empty pool is reached.)
2. **Runtime-assigned handle determinism**:
   - Because `Bundle.Gen()` records the **ordinal index `idx`** on the Choice-Tape rather than the concrete handle value, strict `Replay` (and `RunParallel` retry re-binding) deterministically selects the same logical resource whenever insertion count/order and `build`/`Pre` control flow do not depend on the concrete handle value.
3. **Zero-tape termination for `Bundle.GenOr(pickProb, fallback)`**:
   - Choice 0 (`false`) ALWAYS selects `fallback` (and when `b.Empty()`, `_ = s.DrawUint64(0)` followed by `fallback`), guaranteeing all-zero tapes terminate cleanly and shrinking simplifies toward `fallback` or index `0`.
4. **Zero-boilerplate `BundleSpec` helper**:
   ```go
   // BundleSpec builds an ActionSpec that draws a handle from extract(m) and automatically
   // gates Pre on !extract(m).Empty() && extract(m).Contains(handle) (ANDed with action.Pre).
   func BundleSpec[S any, M any, T comparable, A Action[S, M]](
       name string,
       weight int,
       extract func(m M) Bundle[T],
       build func(handle T, m M) homun.Gen[A],
   ) ActionSpec[S, M]
   ```

---

## 2. Pillar 2: Generator Distribution Upgrades (`gen` 2nd-gen)

### 2.1 Float Exponent-Space (`ieee-log`) Tier (`gen/numbers.go`)
- **Problem**: Linear continuum `(u / (2^53-1)) * hi` in `FloatRange` cannot emit any value in `(0, hi / 2^53)`. Consequently `Float64()` (`[-1e12, 1e12]`) never reached `|v| < 1.1e-4` or subnormals, and `FloatRange(0, MaxFloat64)` had smallest non-zero value `~2e292`.
- **Design**:
  - Keep `[tier, sign, mag]` 3-choice layout in `FloatRange[F]`, and implement `Float32()` directly via `FloatRange[float32](-1e12, 1e12)` (preventing `-0.0` underflow from tiny negative `float64` values and unlocking genuine `float32` subnormals).
  - Enable the IEEE-754 bit-ordered `ieee-log` tier (highest tier index) whenever the finite range touches `0` or spans at least 2 binary exponents (`expHi - expLo >= 2` via `math.Frexp`), supporting both `float64` (`math.Float64bits`/`Float64frombits`) and `float32` (`math.Float32bits`/`Float32frombits`).
  - Check-mode weights: decimal grids ~30% (when active), linear continuum 50% (60% without decimals), `ieee-log` tier 20% (40% without decimals). Inside `ieee-log`, `DrawUniformEdges` mixes 80% uniform bit-offset sampling + 20% boundary edges (`{0, 1, minNormalBits, span}`).
  - Shrinking: monotonic within each tier toward `0` (or closest endpoint to `0`). During `ModeShrink` only (zero overhead in Check/Replay/Mutate/Fuzz, no impact on `SchemaHash`), `FloatRange` registers internal `ShrinkHint` candidates mapping decoded `ieee-log` values into equivalent `[lowerTier, sign, uLinear]` tuples so `ieee-log` counterexamples cleanly snap down to decimal grids (`0.5000000000000001 -> 0.51`, 500/500 seeds) while genuine subnormal counterexamples stay in `ieee-log` and shrink to `SmallestNonzeroFloat*`.
  - **Schema Evolution Note**: `FloatRange` (`Float32`, `Float64`, `JSONValue`) adds one tier choice value (`tier Max += 1`) when `ieee-log` is active and `Float32` now uses `FloatRange[float32]` directly; documented in `CHANGELOG.md`.

### 2.2 Depth-Decaying `gen.Recursive` (`gen/combinators.go`)
- **Problem**: Constant `extendProb = 0.6` is supercritical for binary trees (`2 * 0.6 = 1.2`) and `JSONValue(64)` (up to 4 children), causing 17–31% `MaxDraws` discards at large `maxDepth`.
- **Design**:
  - Decay `ModeCheck` expansion probability with recursion level `level = maxDepth - depth`:
    `extendProb = 0.60 / (1.0 + 0.5*float64(level))` (`level=0: 0.60`, `level=1: 0.40`, `level=2: 0.30`, `level=4: 0.20`, ..., capped at `0.50` when `maxDepth == 1`).
  - Binary trees become subcritical immediately at `level=1` (`2 * 0.40 = 0.80 < 1`), cutting discard rate on `Recursive(64, binary)` and `JSONValue(64)` to `< 1%` (measured `0/200` on default `MaxDraws`) with **zero Choice-Tape schema changes** (same `DrawBool`, choice 0 = base, choice 1 = extend). Note: for deep unary chains (linked lists), prefer `gen.SliceOf` if large linear depths are required.

### 2.3 New Domain & Edge Generators (`gen/stdlib.go`, `gen/strings.go`)
- `gen.IPPrefix() homun.Gen[netip.Prefix]`: valid zone-free IPv4 (`/0../32`) & IPv6 (`/0../128`) prefixes (may include non-zero host bits to test CIDR normalization; call `.Masked()` for canonical network prefixes); all-zero tape -> `0.0.0.0/0`. Auto-supported by `homun gen`.
- `gen.AddrPort() homun.Gen[netip.AddrPort]`: valid IP + port (`0..65535`, edge-biased `{0, 80, 443, 8080, 65535}`); all-zero tape -> `0.0.0.0:0`. Auto-supported by `homun gen`.
- `gen.StringUTF8Edge(minRunes, maxRunes int) homun.Gen[string]`: valid UTF-8 strings combining ASCII, control/null (`\x00`, `\r`, `\n`), quotes/escapes, `U+2028`/`U+2029` line/paragraph separators, BOM (`\uFEFF`), zero-width chars (`\u200B`, `\u200D`), combining marks (`\u0301`), RTL override (`\u202E`), CJK, 4-byte emoji (`🚀`), and `\uFFFD`. All-zero tape produces minimal ASCII `'a'` repeated `minRunes` times (empty string if `minRunes == 0`).

---

## 3. Pillar 3: Failure Diagnostics CLI & `homun gen` Ergonomics

### 3.1 `homun replay` Subcommand (`cmd/homun/replay.go`)
- `homun replay <token-or-file>`: decodes and inspects a `v1:` replay token or `.replay` file (prints version, `propHash`, choice count, `schemaHash`, and raw choice preview). Uses TOCTOU-safe, symlink-rejecting, non-blocking regular file open (`O_NOFOLLOW|O_NONBLOCK` on Unix + `f.Stat()`/`os.SameFile` + 4 MiB bounded read) and inspects tokens with arbitrary valid choice counts (not capped at default `100,000`).
- `homun replay -snippet=<TestName> <token-or-file>`: prints a copy-pasteable Go regression test function calling `homun.Replay(t, ..., prop)` (validating Go `Test*` naming).
- `homun replay -run=<TestPattern> [-pkg=./...] <token-or-file>`: strips inherited `HOMUN_*` env vars (except `HOMUN_MAX_DRAWS`) so `HOMUN_CORPUS_PRUNE`/`HOMUN_CHECKS`/`HOMUN_SEED` cannot hijack replay, runs `HOMUN_REPLAY=<token> HOMUN_NO_CACHE=1 go test -count=1 -v -run=<TestPattern> <pkg>`, and returns an error if no tests matched.

### 3.2 `homun version` BuildInfo Fallback (`cmd/homun/main.go`)
- When `version == "dev"`, read `debug.ReadBuildInfo()` and use `bi.Main.Version` when non-empty and not `"(devel)"`, so `go install github.com/ironpark/homun/cmd/homun@v0.4.0` (requiring tag `cmd/homun/v0.4.0` alongside `v0.4.0`) reports `homun v0.4.0`. (Note: local Go 1.24+ VCS builds report a VCS pseudo-version unless overridden via `-ldflags`.)

### 3.3 `homun gen` Ergonomics & Edge-Case Fixes (`cmd/homun/internal/codegen/`)
1. **`-tags=<tags>` flag**: validates non-empty Unicode build tags with `go/build/constraint`, passes `-tags=<tags>` via `packages.Config.BuildFlags` during both initial load and `validateGeneratedWithTypes`, and emits a `//go:build` constraint line (recognizing `//go:build` + `generatedHeader` in overwrite/overlay guards). Note that emitted `//go:build` uses AND across specified tags, so generated tests will only compile when those tags are active.
2. **`<Iface>SuiteBuilder.AfterStep(fn func(*homun.T, <Iface>, M))`**: fluent chaining method wiring directly into `stateful.Config.AfterStep`.
3. **Sibling type alias chains (`-type=ItemAlias,Container`, `Other = ItemAlias = Item`)**: walk `*types.Alias` chains step-by-step BEFORE calling `types.Unalias` in both `collectSiblingRefs` and `genExprForType`.
4. **Tag parser fixes (`tags.go`)**:
   - `LookupHomunStructTag`: scans Go struct tag `key:"value"` pairs per `reflect.StructTag` grammar so `myhomun:"\d+"` and `json:"ends homun:"` are ignored while `json:"a"homun:"\d+"` is diagnosed as malformed.
   - `splitTagSegments`: applies regex bracket/brace/paren nesting ONLY inside `regex=` segments (with whitespace-trimmed keys like `regex =a{1,2}`) so `oneof=a[|b` parses cleanly.
5. **`-pkg` validation**: reject invalid Go package identifiers (`!token.IsIdentifier(outPkg) || outPkg == "_"`) with a clear error.
6. **`netip.Prefix` & `netip.AddrPort`**: auto-generate `gen.IPPrefix()` and `gen.AddrPort()` in structs and stateful parameters.

---

## 4. Verification & Acceptance Criteria
1. **`stateful.Bundle[T]`**:
   - Sequential & parallel (`RunParallel` with `CloneModel`/`EqualModel`) tests demonstrating dynamic resource lifecycle (`Create -> Update -> Delete` with runtime-generated IDs), shrinking to minimal 2–3 step counterexamples, and strict `Replay` determinism even with fresh random IDs per run.
2. **Generator distributions**:
   - `Float64()` reaches `|v| < 1e-4` and subnormals; `FloatRange(0, MaxFloat64)` reaches `< 1.0` and `> 1e100`; `FloatRange[float32]` reaches subnormals and stays within closed `[lo, hi]`; decimal shrinking (`500`, `-500`, `0.51`) still passes 100%.
   - `gen.Recursive(64, binaryTree)` and `gen.JSONValue(64)` achieve `< 2%` discard rate over 200 checks (down from 17–31%).
   - `IPPrefix`, `AddrPort`, `StringUTF8Edge` satisfy validity, all-zero tape minimality, shrinking, and strict `Replay`.
3. **CLI & Codegen**:
   - `homun replay` inspect / `-snippet` / `-run` tests; `homun gen` tests for `-tags`, `AfterStep`, sibling alias, `netip.Prefix`/`AddrPort`, `oneof=a[|b`, `myhomun:"x"`, and invalid `-pkg`.
4. **Full `make ci`**: zero external root deps, `gofmt`, `go vet`, `codegen-check`, and `-race` across root, `cmd/homun`, and `internal/difftest`.
