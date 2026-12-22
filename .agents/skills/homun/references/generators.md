# homun Generators, Coverage & Targeted PBT

## 1. Standard Generators (`github.com/ironpark/homun/gen`)

All generators guarantee **zero-tape termination** (all-zero tape yields a valid minimal value without discarding) and **monotonic Choice-Tape encoding** (smaller choices shrink toward simpler values). Zero-value `homun.Gen[T]{}` panics eagerly at combinator construction (`g.IsZero()`).

| Category | Functions | Minimal (All-Zero) Value / Notes |
| --- | --- | --- |
| **Primitives** | `Bool`, `BoolP(p)`, `Chance(num, denom)`, `Byte`, `NonZeroByte()`, `Rune`, `ASCII`, `AlphaNumRune`, `RuneOf(alphabet)`, `RuneFrom(runes, tables...)` | `false`, `0` (`NonZeroByte()` → `1`), `'a'`. `BoolP(p)` / `Chance(num, denom)` shrink toward `false` (unlike `IntRange(0,9)==0`). `RuneFrom(runes)` needs **no** trailing `, nil` (`tables...` is variadic); prefer `RuneOf(alphabet)` for string alphabets. |
| **Signed Ints** | `Int`, `Int8`, `Int16`, `Int32`, `Int64`, `IntRange(lo, hi)`, `IntRangeEdges(lo, hi, edges...)`, `IntMin(lo)`, `IntMax(hi)`, `Excluding(lo, hi, excluded...)` | `0` when in range, else endpoint closest to `0`; generic over `~int*` named types. `IntRangeEdges` biases edge values; `Excluding` skips forbidden values without discarding. |
| **Unsigned Ints** | `Uint`, `Uint8`, `Uint16`, `Uint32`, `Uint64`, `Uintptr`, `UintRange(lo, hi)`, `UintMin(lo)`, `UintMax(hi)` | `lo` (or `0`); generic over `~uint*` / `~uintptr` named types |
| **Floats & Complex** | `Float32(opts...)`, `Float64(opts...)`, `FloatRange(lo, hi)`, `Complex64(opts...)`, `Complex128(opts...)`, `ComplexRange(rLo, rHi, iLo, iHi)` | `0.0`, `(0+0i)`. Clean decimal shrinking (`500`, `0.51`) + IEEE-754 subnormal/wide-range tier. Pass `gen.WithSpecialFloats()` for `-0.0`, `±Inf`, `NaN` |
| **Strings & Bytes** | `String`, `StringN`, `StringAlphaNum(min, max)`, `StringFrom(alphabet, min, max)`, `StringUTF8`, `StringUTF8Edge`, `StringOf(runeGen, min, max)`, `StringRegex(pat)`, `Bytes(min, max)`, `BytesN(n)`, `Bytes8()`, `Bytes16()`, `Bytes32()`, `BytesRegex(pat)`, `FlipBit(b)`, `TamperBytes(b)` | `""` or `'a'` × `min`. Prefer `StringFrom(alphabet, min, max)` / `StringAlphaNum(min, max)` over verbose `StringOf(RuneFrom(...))`. `StringN` bounds **byte** len; `StringUTF8`/`StringUTF8Edge` bound **rune** count. `FlipBit`/`TamperBytes` mutate a cloned byte slice deterministically. |
| **Collections & Pairs** | `SliceOf`, `SortedSliceOf`, `UniqueSliceOf`, `UniqueSliceBy(elem, min, max, keyFn)`, `Permutation(xs)`, `Subset(xs)`, `Subsequence(xs, min, max)`, `Sample(xs, k)`, `Index(n)`, `ElementOf(xs)`, `DistinctIndexPair(n)`, `DistinctPair(g, eq)`, `Pair(a, b)` (`Tuple2`), `Map2(a, b, fn)`, `MapOf`, `MapOfValues(valGen, min, max, keyFn)` | Empty (or `minLen`). `Permutation` preserves named slice types `~[]E` and shrinks toward input order without mutating `xs`. `Subset`/`Subsequence`/`Sample` draw without replacement; `DistinctIndexPair`/`DistinctPair` avoid retries/discards. |
| **Combinators** | `Const(v)`, `PtrOrNil(nilProb, elem)`, `OrNil(nilProb, ptrGen)`, `OneOf(vals...)`, `OneOfSlice(xs, extras...)`, `OneOfGen(gens...)`, `Weighted(Weight(w, g)...)`, `WeightVal(w, v)`, `Cases(Case/WeightedCase...)`, `WithEdges(g, edges...)`, `Different(g, avoid)`, `Recursive(maxDepth, base, extend)` | `PtrOrNil`/`OrNil` prefer `nil` (`OrNil` takes `Gen[*T]` with zero value copies); `OneOf`/`Weighted`/`Cases` prefer index `0`; `WithEdges` mixes explicit edge values; `Different` draws a value `!= avoid`; `Recursive` unwraps nested trees via `SpanNode` and decays branching probability with depth |
| **Stdlib Domain** | `UUIDv4`, `UUIDv7`, `Time(min, max)`, `TimeStep(min, max, step)`, `TimeZone`, `TimeWithZone(min, max)`, `Duration(min, max)`, `DurationStep(min, max, step)`, `SQLNull`, `BigInt`, `BigIntRange`, `BigRat`, `IPAddr`, `IPPrefix`, `AddrPort`, `NetIP`, `NetIPNet`, `MACAddr`, `URL`, `ParsedURL`, `URLValues`, `JSONValue`, `JSONRawMessage`, `JSONTextValue`, `FSPath`, `FileMode`, `HTTPMethod`, `HTTPHeader`, `HTTPCookie`, `Email`, `MailAddress` | Zero-tape minimal: `0.0.0.0`, `0.0.0.0/0`, `0.0.0.0:0`, `00:00:00:00:00:00`, `http://a.com`, `null`, `{Valid:false}`, `0`, `0/1`, `"."`, `0`, `"GET"`, `a@a.com`, `time.UTC` (`*time.Location` is immutable, no deep clone needed); `TimeStep`/`DurationStep` quantize onto `step` multiples (`TimeStep` strips monotonic clocks so values compare safely with `==` / `reflect.DeepEqual`) |

## 2. Composing Generators, `Assume`, `Scope`, `Choose` & `RandReader`

```go
// Transform with Gen[T] methods: Map, FlatMap, Filter, IsZero, Example
evenID := gen.IntRange(0, 100).
	Filter(func(n int) bool { return n%2 == 0 }).
	Map(func(n int) string { return fmt.Sprintf("id-%d", n) })

// Imperative composition for multi-field structs (no assertions inside Custom)
reqGen := homun.Custom(func(s *homun.Source) Request {
	lo := s.Draw(gen.IntRange(0, 100))
	hi := s.Draw(gen.IntRange(lo, 100))
	return Request{
		ID:    s.Draw(gen.UUIDv7()),
		Min:   lo,
		Max:   hi,
		Email: s.Draw(gen.StringRegex(`^[a-z]{3,8}@example\.com$`)),
	}
})
```

- **`t.Assume(cond)` vs bare `return`**: Use `t.Assume(cond)` to discard an invalid generated input cleanly (tracked against `WithMaxDiscards`). **Never** use a bare `return` to skip unwanted inputs — bare `return` silently counts as a passing iteration and skews `t.Cover` denominators. Prefer constructive generation (`FlatMap`, `homun.Custom`, `Excluding`, `Different`, `DistinctPair`) over filtering away >90% of inputs via `.Filter` or `t.Assume`.
- **Deterministic crypto randomness**: Use `t.RandReader()` (inside `Check`) or `s.RandReader()` (inside `homun.Custom`) for a deterministic ChaCha8 `io.Reader` suitable for `crypto/*` key/nonce generation (`ed25519.GenerateKey`, `ecdsa.GenerateKey`, `rand.Read`) without leaking wall-clock or OS entropy.
- **Scoped failure logs & branch dispatch**:
  - `t.Scope(name, fn)` pushes `name` onto the failure-scope stack (assigning colon-joined `FailureID`s on untagged failures/panics) and groups nested logs; like `Draw`/`Repeat`, `t.Scope` is **main-goroutine only**.
  - `t.Choose(label, homun.Case(name, fn), homun.WeightedCase(name, weight, fn), ...)` dispatches shrinkable labeled branches directly inside a property (zero-tape selects index `0`; `homun.WeightedCase` and `gen.WeightedCase` panic on `weight <= 0`).
- **Quick sanity check & failure classes**: Call `g.Example()` (outside `Check`) to preview a generator's minimal/sample output. Tag bug classes with `t.FailureID("domain:kind")` before `t.Fatalf`, or wrap returned errors with `homun.WithFailureID(id, err)` and extract via `homun.FailureIDOf(err)` so Choice-Tape shrinking keeps distinct bug classes separated (unless `WithShrinkAnyFailure()` is enabled).
- **Recursive trees**: Use `gen.Recursive(maxDepth, baseGen, extendFn)` with `maxDepth <= 8` for branching ASTs; prefer `gen.SliceOf` for deep linear chains.

### Anti-Misuse Checklist (Common Generator & Coverage Traps)
- **Inverted boolean shrink (`IntRange(0, 9) == 0`)**: `0` is the shrunk minimal value, so `IntRange(0, 9) == 0` shrinks toward `true` (injecting faults on minimal tapes!). Use `gen.BoolP(0.1)` or `gen.Chance(1, 10)` so all-zero tapes shrink to `false`.
- **All-zero discard (`Byte().Filter(func(b byte) bool { return b != 0 })`)**: Breaks zero-tape termination because `Byte()` decodes `0` on an all-zero tape. Use `gen.NonZeroByte()` or `gen.Excluding(lo, hi, excluded...)`.
- **Distinct pair shrink collision**: Drawing two keys independently from the same generator (`k1 := t.Draw(...); k2 := t.Draw(...)`) collapses `k1 == k2` during shrinking. Use `gen.DistinctIndexPair(n)` or `gen.Sample(xs, 2)` for zero-discard distinct picks; use `gen.DistinctPair(g, eq)` only for randomized `Check` (it uses rejection sampling on the second draw, so avoid it in `homun.Exhaust` or where all-zero tapes must not discard).
- **OS entropy breaking replay (`crypto/rand.Reader`)**: Never read from `crypto/rand.Reader` or `math/rand` inside a property or generator. Use `t.RandReader()` (in `Check`) or `s.RandReader()` (in `homun.Custom`).
- **Dynamic-label `t.Cover("k:"+v, ...)` or branch-local `t.Cover`/`t.Sometimes`**: Emits labels that are only ever observed with `cond=true` (vacuous 100% hit rate). Call `t.CoverOneOf(prefix, minPct, got, all...)` (ensure `%v` uniquely distinguishes every variant in `all`) or `t.CoverBool(name, minTrue, minFalse, cond)` unconditionally, and enable `homun.WithStrictCoverage()` in CI/tests to catch vacuous guards.
- **Values vs generators (`gen.OneOf` vs `gen.OneOfGen`) & `homun.Custom`**: `gen.OneOf(vals...)` selects among fixed **values** `T`; `gen.OneOfGen(gens...)` selects among **generators** `homun.Gen[T]` and draws from the chosen one (passing generators to `gen.OneOf` yields `Gen[Gen[T]]`). Inside `homun.Custom(func(s *homun.Source) T)`, draw sub-generators with `s.Draw(g)`.
- **Goroutine & argument contracts**: `t.Scope` is main-goroutine only (like `Draw`/`Repeat`); `homun.WeightedCase(name, weight, fn)` / `gen.WeightedCase(name, weight, g)` panic on `weight <= 0`.
- **Timestamp equality**: `gen.TimeStep(min, max, step)` strips monotonic clock readings, making generated `time.Time` values safe for `==` and `reflect.DeepEqual`.

## 3. Distribution Guarantees (`Classify` / `Cover`) & `t.Target`

```go
homun.Check(t, func(t *homun.T) {
	xs := t.Draw("xs", gen.SliceOf(gen.IntRange(-100, 100), 0, 32))
	t.Classify("empty", len(xs) == 0)
	t.Cover("has_negative", 30, slices.ContainsFunc(xs, func(v int) bool { return v < 0 }))
	t.CoverBool("non_empty", 50, 5, len(xs) > 0)
	t.CoverOneOf("mode", 10, mode, modeRead, modeWrite, modeDelete)

	// Targeted PBT: maximize a finite heuristic score (negate -metric to minimize).
	sum := 0
	for _, v := range xs {
		sum += v
	}
	t.Target(float64(sum)) // or t.TargetNamed("sum", float64(sum))
}, homun.WithChecks(300), homun.WithStats())
```

- `t.Cover` uses a one-sided **99.95% Wilson upper confidence bound**, avoiding flaky failures on small `HOMUN_CHECKS` runs while failing reliably on genuine shortfalls.
- **Coverage helpers**:
  - `t.CoverOneOf(prefix, minPct, got, all...)`: checks `>= minPct` coverage for every expected variant in `all` under `prefix + ":" + fmt.Sprint(v)` (ensuring no enum/case goes unexercised).
  - `t.CoverBool(name, minTruePct, minFalsePct, cond)`: checks both true (`name + ":true"`) and false (`name + ":false"`) branches in one call.
  - **Vacuous `Cover`/`Sometimes` checks**: `HOMUN_STATS=1` warns when a `Cover` or `Sometimes` condition is never reached (`0` hits) or vacuous; enable `homun.WithStrictCoverage()` to fail tests on vacuous coverage guards automatically.
- **When to use `t.Sometimes` + `t.Target`/`WithCoverageGuided` vs `t.Cover`**:
  - `t.Cover` is evaluated **strictly on unbiased post-warmup random `ModeCheck` iterations** (`Result.CoverChecks`), never polluted by hill-climbing or coverage-guided mutations.
  - Therefore, use `t.Cover` for baseline distribution sanity checks on unbiased random draws, and pair **`t.Sometimes`** with **`t.Target` / `WithCoverageGuided()`** when steering search toward rare multi-condition paths (`t.Sometimes` counts hits across all passing iterations including guided/targeted runs).
- Keep `t.TargetNamed` to `<= 3` labels for default check budgets; non-finite (`NaN`/`±Inf`) scores fail immediately. Disable targeting globally with `HOMUN_NO_TARGET=1` or `homun.WithNoTargeting()`.
- **Swarm Testing** (`homun.WithSwarm()` / `HOMUN_SWARM=1`): deterministically activates varied weighted-branch subsets, length scales, and edge biases per attempt (~25% keep all branches enabled) with zero Choice-Tape schema drift. Note: omitting weighted branches can lower multi-branch `t.Cover` hit rates unless paired with `WithCoverageGuided()`/`t.Target` (whose unbiased post-warmup `Cover` sample disables Swarm).
- **Coverage-Guided Exploration** (`homun.WithCoverageGuided()` / `HOMUN_COVERAGE_GUIDED=1`): tracks `testing.Coverage()` under `go test -cover` (any mode; never clears counters) plus always-on `t.Label`/`t.Cover`/`t.Sometimes`/`SchemaHash` and custom `t.ObserveNovelty(kind, hash)` novelty (guard expensive hashes with `if t.CoverageGuided()`), evolving a bounded frontier via `MutateCoverageTape` and `SpliceTape`. Forces sequential execution (overriding `WithWorkers`); under `-cover`, `testing.Coverage()` is process-global while `v1:` replay remains 100% deterministic.
- **Antithesis-Style Property Assertions (`Always`, `AlwaysOrUnreachable`, `Sometimes`, `Unreachable`, `WithExpectReached`)**:
  - `t.Always(name, cond, msgAndArgs...)` / `t.AlwaysOrUnreachable(name, cond, msgAndArgs...)`: fail immediately on `!cond` with `FailureID("always:" + name)` (preserving any prior failure ID); record reach counts in `Result.AlwaysCounts` and `HOMUN_STATS=1`.
  - `t.Sometimes(name, cond)`: existential reachability (`hits >= 1` across all passing runs, including guided/targeted runs; rewarded by `WithCoverageGuided()` without disabling `WithSwarm()`); fails post-run if seen with `0` hits.
  - `t.Unreachable(name, msgAndArgs...)`: fails immediately with `FailureID("unreachable:" + name)`.
  - `homun.WithExpectReached(names...)`: upfront dead-branch registration — fails post-run if any registered `name` was neither reached via `Always` nor hit via `Sometimes` across passing iterations (disabled in `Replay`/`Fuzz`).
