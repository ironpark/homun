# homun — Generators, Distributions & Targeted PBT

This document specifies the standard generator suite (`github.com/ironpark/homun/gen`), sampling distributions, shrinking encodings, and Targeted Property-Based Testing (`t.Target` / `t.TargetNamed`).

---

## 1. Standard Generators (`homun/gen`)

Every generator in `homun/gen` satisfies two invariants:
- **Zero-tape termination**: An all-zero tape (`[0, 0, ...]`) always decodes to a valid minimal value without discarding or panicking.
- **Monotonic Choice-Tape encoding**: Smaller choice values map to simpler values (closer to `0`, shorter lengths, ASCII before multi-byte UTF-8, IPv4 before IPv6, leaves before branches).

### 1.1 Signed & Unsigned Integers (`gen/numbers.go`)

- **Unsigned (`UintRange`, `UintMin`, `UintMax`, `Uint*`, `Uintptr`, `Byte`)**: Single choice `rank` in `[0, hi - lo]` decoded as `lo + rank`. In `ModeCheck`, `DrawBiasedUint64` mixes edge values (`0`, `1`, `max-1`, `max`) with log-uniform bit-width sampling. `UintMin[N](lo)` and `UintMax[N](hi)` provide half-bounded ranges (`[lo, MaxN]` and `[0, hi]`).
- **Signed (`IntRange`, `IntMin`, `IntMax`, `Int*`)**:
  - Single-sign intervals (`lo >= 0` or `hi <= 0`) map `rank = 0` to the endpoint closest to `0`. `IntMin[N](lo)` and `IntMax[N](hi)` provide half-bounded ranges (`[lo, MaxN]` and `[MinN, hi]`).
  - Zero-crossing intervals (`lo < 0 < hi`) use **zigzag ordering**: `0 -> 0`, `1 -> +1`, `2 -> -1`, `3 -> +2`, `4 -> -2`, ..., followed by the longer tail monotonically.
  - Because same-sign neighbors have stride 2 in zigzag space, `tape.Shrink` pairs parity-matched exponential probes, stride-2 binary search, and zigzag zero-crossing pair probes so signed thresholds converge reliably.

### 1.2 Floating-Point Distributions & Clean Shrinking (`gen/numbers.go`)

`FloatRange[F](minVal, maxVal)` uses a fixed **3-choice** `[tier, sign, mag]` encoding for both `float32` and `float64`:

1. **`tier`** (ascending complexity order):
   - **Decimal grids** (`1` = integers, `10` = tenths, `100` = hundredths): enabled whenever `[lo, hi]` intersects the precision-safe window `[-safeLimit/sc, safeLimit/sc]` (`safeLimit = 1e15` for `float64`, `1e6` for `float32`) with at least 2 distinct grid points AND linear resolution `maxAbs / (2^53 - 1) < 1/sc`. Values with `|raw| <= safeLimit/sc` round away from zero (falling back toward zero if needed to stay inside `[minVal, maxVal]`).
   - **Linear 53-bit continuum** (`sc == 0`): always active, mapping `u in [0, 2^53 - 1]` linearly across the sign half-interval.
   - **IEEE-754 exponent-ordered bit-space (`ieee-log`, `sc == -1`)**: enabled whenever the interval touches `0` or spans at least 2 binary exponents (`expHi - expLo >= 2` via `math.Frexp`). Maps `u in [0, hiBits - loBits]` directly over IEEE-754 unsigned bit order (`0 -> 0.0`, `1 -> SmallestNonzeroFloat*`, ..., `hiBits -> hi`), reaching subnormals, `1e-300..1e-4`, and `1..MaxFloat64`/`MaxFloat32`.
2. **`sign`**: `0` for non-negative `[0, hi]`, `1` for negative `[lo, 0]` when `lo < 0 < hi` (fixed `DrawUint64(0)` otherwise).
3. **`mag`**:
   - For decimal/linear tiers: `u in [0, 2^53 - 1]`.
   - For `ieee-log`: `u in [0, hiBits - loBits]` drawn via `DrawUniformEdges` (80% uniform bit-offset + 20% boundary edges `{0, 1, minNormalBits, span}`).

**Check-mode tier weights**:
- When decimals and `ieee-log` are both active: decimal grids share ~30%, linear continuum gets 50%, `ieee-log` gets 20%.
- When no decimal grids are active and `ieee-log` is active: linear 60%, `ieee-log` 40%.
- When `ieee-log` is inactive: decimal grids share 45%, linear gets 55%.

**Shrink hints (`ModeShrink` only)**:
Because `ieee-log` bit offsets do not share scale with linear `[0, 2^53 - 1]`, `FloatRange` checks the unwrapped tape source mode (`ModeShrink`, zero work and zero allocations in `ModeCheck`/`ModeReplay`/`ModeFuzz`/`ModeMutate`) and registers `ShrinkHint` candidates mapping decoded `ieee-log` values into equivalent `[lowerTier, sign, uFloor/uCeil]` tuples. Interior decimal failures (e.g., `0.5 < x < 0.6`) always snap cleanly to `0.51` while true subnormal failures stay in `ieee-log` and shrink to `SmallestNonzeroFloat*`.

**`Float64`, `Float32`, and Complex Numbers (`Complex64`, `Complex128`, `ComplexRange`)**:
- `Float64(opts...)` wraps `FloatRange[float64](-1e12, 1e12)`.
- `Float32(opts...)` wraps `FloatRange[float32](-1e12, 1e12)` directly (guaranteeing zero `-0.0` without `WithSpecialFloats()`, native `float32` subnormals, and clean integer/tenths/hundredths shrinking inside `[-1e6, 1e6]`).
- Pass `gen.WithSpecialFloats()` to include `-0.0`, `+Inf`, `-Inf`, and `NaN`.
- `FloatRange` normalizes `-0.0` to `+0.0` across all paths, including singleton `FloatRange(-0.0, 0.0)`.
- `Complex64(opts...)` and `Complex128(opts...)` pair real and imaginary draws via `Float32`/`Float64` (`WithSpecialFloats()` supported; minimal all-zero value `(0+0i)`). `ComplexRange[C Complex](minReal, maxReal, minImag, maxImag)` draws closed finite real and imaginary bounds via `FloatRange` for `~complex64` / `~complex128` types.

### 1.3 Recursive Structures & Depth Decay (`gen/combinators.go`)

`gen.Recursive(maxDepth, base, extend)`:
- Uses lazy per-level thunk construction (only builds `level + 1` when taken, avoiding O(`maxDepth`) upfront allocation).
- Wraps every recursion level in `s.Node("recursive", ...)` (`SpanNode`) with a depth-0 sentinel `DrawUint64(0)` so `tape.Shrink` Pass 2.5 unwraps deep trees directly to the minimal offending subtree.
- **Depth-decaying expansion probability** (ModeCheck only, zero schema change):
  ```go
  extendProb = 0.60 / (1.0 + 0.5*float64(level)) // capped at 0.50 when maxDepth == 1
  ```
  This keeps branching trees (binary trees, `JSONValue(64)`) subcritical from `level = 1` (`2 * 0.40 = 0.80 < 1`), cutting `MaxDraws` discard rates to `< 1%` without changing Choice-Tape layout. For deep linear/unary chains, prefer `gen.SliceOf`.

### 1.4 Strings, Regex & Stdlib Domain Generators

| Generator | Output & Guarantees | All-Zero Minimal Value |
| --- | --- | --- |
| `RuneFrom(runes, tables...)` | Valid Unicode scalar values from explicit rune slices and/or `*unicode.RangeTable`s (single choice; first valid non-surrogate rune in `runes` sits at rank `0` when provided, remaining intervals deduplicated and surrogate-filtered; invalid `RangeTable` entries with `Stride == 0` or `Lo > Hi` panic) | First valid rune in `runes` or smallest scalar in `tables` |
| `String`, `StringN`, `StringAlphaNum`, `StringUTF8` | Valid ASCII / UTF-8 strings over `[minLen, maxLen]` | `""` or `'a'` × `minLen` |
| `StringOf(runeGen, minRunes, maxRunes)` | Valid UTF-8 string built from `runeGen` over `[minRunes, maxRunes]` | `""` or minimal `runeGen` × `minRunes` |
| `StringUTF8Edge(minRunes, maxRunes)` | Valid UTF-8 biased toward parser/codec breakers: NUL, `\r`, `\n`, `\t`, quotes, `\`, `<>&/`, NBSP, combining accent (`\u0301`), ZWSP/ZWJ, `U+2028`/`U+2029`, RTL override (`\u202E`), BOM (`\uFEFF`), `\uFFFD`, CJK, 4-byte emoji (`🚀`), `utf8.MaxRune` | `""` or `'a'` × `minRunes` |
| `StringRegex(pattern)`, `BytesRegex(pattern)` | `internal/regexgen` compiles `regexp/syntax` AST into valid Unicode scalar intervals and verifies every emission with `\A(?:...)\z` (`BytesRegex` returns UTF-8 encoded `[]byte` following Go `regexp` rune semantics) | Lexicographically smallest match |
| `Time(min, max)` | Second + bounded nanosecond encoding strictly inside `[min, max]` (handles sub-second, pre-epoch, zero, and far-future bounds) | `min` (or epoch when spanning epoch) |
| `TimeZone()`, `TimeWithZone(min, max)` | `TimeZone()` picks deterministic `*time.Location` values (`UTC` at rank 0 plus fixed/IANA zones); `TimeWithZone` combines `Time` with `TimeZone` | `time.UTC`, `min` in `UTC` |
| `Duration(min, max)` | `int64` nanosecond range via `IntRange` | `0` (when `0` in range) or closest bound |
| `UUIDv4()`, `UUIDv7()` | RFC 9562 valid `uuid.UUID` | Minimal valid v4/v7 UUID |
| `SQLNull[T](nullProb, elem)` | Generic `database/sql.Null[T]` (null at choice 0, valid `elem` otherwise) | `sql.Null[T]{Valid: false}` |
| `BigInt()`, `BigIntRange(lo, hi)`, `BigRat()` | Arbitrary-precision `*math/big.Int` (including >64-bit multi-limb values) and canonical reduced `*math/big.Rat` (non-zero denominator) | `0`, `lo` (or `0`), `0/1` |
| `IPAddr()` | Valid zone-free IPv4 and IPv6 `netip.Addr` | `0.0.0.0` |
| `IPPrefix()` | Valid zone-free IPv4 (`/0../32`) and IPv6 (`/0../128`) `netip.Prefix`; may include non-zero host bits (call `.Masked()` for canonical network prefixes) | `0.0.0.0/0` |
| `AddrPort()` | Valid IPv4/IPv6 `netip.AddrPort` with edge-biased ports (`{0, 80, 443, 8080, 65535}`) | `0.0.0.0:0` |
| `NetIP()`, `NetIPNet()`, `MACAddr()` | Valid `net.IP`, `*net.IPNet`, and 6-byte `net.HardwareAddr` | `0.0.0.0`, `0.0.0.0/0`, `00:00:00:00:00:00` |
| `URL()`, `ParsedURL()`, `URLValues()` | Valid `http`/`https` URL strings, parsed `*net/url.URL`, and `net/url.Values` maps | `http://a.com`, `&url.URL{Scheme:"http", Host:"a.com"}`, empty `url.Values` |
| `HTTPMethod()`, `HTTPHeader()`, `HTTPCookie()` | Standard HTTP methods, canonical `net/http.Header`, and valid `*net/http.Cookie` | `"GET"`, empty `http.Header`, minimal valid cookie |
| `Email()`, `MailAddress()` | Valid RFC-style email strings and `*net/mail.Address` (passing `mail.ParseAddress`) | `"a@a.com"`, `&mail.Address{Address:"a@a.com"}` |
| `FSPath(maxDepth)`, `FileMode()` | Valid `io/fs.ValidPath` paths (`"."` at all-zero) and `io/fs.FileMode` permission/type bits | `"."`, `0` |
| `JSONValue(maxDepth)`, `JSONRawMessage(maxDepth)`, `JSONTextValue(maxDepth)` | Valid deterministic RFC 8259 JSON as `[]byte`, `encoding/json.RawMessage`, or `encoding/json/jsontext.Value` (sorted object keys, capped at Go's nesting limit) | `null` |

### 1.5 Collections & Permutations (`gen/collections.go`)

- **`SliceOf`, `SortedSliceOf`**: Variable-length slices over `[minLen, maxLen]` framed with `SpanElement` for `ddmin` and structural shrinking.
- **`UniqueSliceOf`, `UniqueSliceBy(elem, minLen, maxLen, keyFn)`**: Slices whose elements are unique by value or derived key `keyFn(e)` (with bounded retry per element and `Assume` discard if uniqueness cannot be satisfied).
- **`Permutation(xs)`**: Uniform Fisher-Yates permutation of a copy of `xs` (never mutates the input slice; all-zero choices yield the identity order `xs`, so shrinking naturally collapses swaps back toward the original order).
- **`MapOf`, `MapOfValues(valGen, minLen, maxLen, keyFn)`**: Maps drawn either from `(keyGen, valGen)` pairs or from values deduplicated by `keyFn(v)`.

---

## 2. Targeted Property-Based Testing (`t.Target`)

Targeted PBT guides Choice-Tape exploration toward extreme values (buffer saturation, narrow boundary thresholds, deep stateful queues) using finite heuristic scores to **maximize** (negate `-metric` to minimize).

### 2.1 Public API

```go
t.Target(score float64)                // default label ""
t.TargetNamed(label string, score float64)
```

- **Zero overhead when unused**: The targeting engine (`internal/tape/target.go`) is instantiated lazily only after a property actually calls `t.Target` / `t.TargetNamed`.
- **Validation**: Non-finite scores (`NaN`, `+Inf`, `-Inf`) fail the property immediately (`t.Fatalf`) across all modes. Duplicate calls to the same label within one iteration keep the maximum finite score (`max`).
- **Disablement**: `homun.WithNoTargeting()` or `HOMUN_NO_TARGET=1` disables hill-climbing while still validating scores and recording `Result.TargetBest`.
- **Stateful integration**: Wire `t.Target(...)` inside `stateful.Config.AfterStep` (or `<Iface>SuiteBuilder.AfterStep` in generated code) to drive stateful prefixes toward deep or boundary states.

### 2.2 Search Algorithm (`internal/tape/target.go`)

1. **Warmup**: Collects initial random `ModeCheck` runs (default `min(max(10, checks/10), 40)`) to seed per-label frontiers with `RepeatMeta` structural metadata.
2. **Flat-score guard**: Tracks per-label `minScore` and `bestScore`. A frontier with `bestScore == minScore` (no observed gradient) is never selected for mutation, preventing random-exploration regression on constant/flat targets.
3. **Strict greedy hill-climbing + adaptive line search**:
   - Multi-label targets round-robin across active frontiers.
   - Single-choice perturbations that strictly improve score engage **adaptive line search** (doubling step size along the winning direction until non-improving, then halving until `0`), converging 15–64 bit scalar thresholds quickly.
   - Structure-aware `RepeatMeta` mutations (duplicate element, delete element, flip optional stop bit, swap elements, truncate) grow or reshape variable-length sequences and stateful action histories cleanly (normalizing mandatory `minLen` continue bits on insertion).
   - Pure random exploration (`pRandom = 0.10`) and stagnation restarts prevent permanent trapping in local optima.
4. **ModeMutate execution**: Replays the mutated choice prefix (clamping `v > max`), falls back to live `ModeCheck` distributions past EOF, and records the canonical consumed trace. Only tapes within the storage cap (`16,384` choices) update the frontier atomically.
5. **Determinism & Shrinking**: The target engine derives its own deterministic PRNG stream from `cfg.seed`. Any discovered failure feeds into the exact same `tape.Shrink` pipeline and `v1:` strict `Replay` format as untargeted failures.

### 2.3 Unbiased Coverage (`t.Cover`) Under Targeting

Because hill-climbing intentionally skews the input distribution, `t.Cover` statistics separate targeted runs from unbiased random verification:
- Mutated (`ModeMutate`) iterations are never counted in `Cover` numerators or denominators.
- Once targeting activates, post-warmup unbiased `ModeCheck` slots are sampled using a golden-ratio low-discrepancy `size` sequence over `[0, 1)`, eliminating warmup `size` skew.
- `t.Cover` thresholds use a one-sided **Wilson score 99.95% upper confidence bound** (`z ≈ 3.2905`, `< 0.05%` false-positive rate per requirement) so tests only fail when coverage shortfall is statistically clear rather than due to small-sample noise.
