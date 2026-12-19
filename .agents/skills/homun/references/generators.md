# homun Generators, Coverage & Targeted PBT

## 1. Standard Generators (`github.com/ironpark/homun/gen`)

All generators guarantee **zero-tape termination** (all-zero tape yields a valid minimal value without discarding) and **monotonic Choice-Tape encoding** (smaller choices shrink toward simpler values). Zero-value `homun.Gen[T]{}` panics eagerly at combinator construction (`g.IsZero()`).

| Category | Functions | Minimal (All-Zero) Value / Notes |
| --- | --- | --- |
| **Primitives** | `Bool`, `Byte`, `Rune`, `ASCII`, `AlphaNumRune`, `RuneFrom(runes, tables...)` | `false`, `0`, `'a'`; `RuneFrom` puts first valid rune in `runes` (or lowest table scalar) at rank `0` and panics on `Stride == 0` or empty set |
| **Signed Ints** | `Int`, `Int8`, `Int16`, `Int32`, `Int64`, `IntRange(lo, hi)`, `IntMin(lo)`, `IntMax(hi)` | `0` when in range, else endpoint closest to `0`; generic over `~int*` named types |
| **Unsigned Ints** | `Uint`, `Uint8`, `Uint16`, `Uint32`, `Uint64`, `Uintptr`, `UintRange(lo, hi)`, `UintMin(lo)`, `UintMax(hi)` | `lo` (or `0`); generic over `~uint*` / `~uintptr` named types |
| **Floats & Complex** | `Float32(opts...)`, `Float64(opts...)`, `FloatRange(lo, hi)`, `Complex64(opts...)`, `Complex128(opts...)`, `ComplexRange(rLo, rHi, iLo, iHi)` | `0.0`, `(0+0i)`. Clean decimal shrinking (`500`, `0.51`) + IEEE-754 subnormal/wide-range tier. Pass `gen.WithSpecialFloats()` for `-0.0`, `±Inf`, `NaN` |
| **Strings & Bytes** | `String`, `StringN`, `StringAlphaNum`, `StringUTF8`, `StringUTF8Edge`, `StringOf(runeGen, min, max)`, `StringRegex(pat)`, `Bytes(min, max)`, `BytesRegex(pat)` | `""` or `'a'` × `min`. `StringN` bounds **byte** len; `StringUTF8`/`StringUTF8Edge` bound **rune** count (`StringUTF8Edge` biases NUL, quotes, BOM, ZWJ, RTL, CJK, emoji, `U+FFFD`). `BytesRegex` uses Go `regexp` UTF-8 scalar semantics |
| **Collections** | `SliceOf`, `SortedSliceOf`, `UniqueSliceOf`, `UniqueSliceBy(elem, min, max, keyFn)`, `Permutation(xs)`, `MapOf`, `MapOfValues(valGen, min, max, keyFn)` | Empty (or `minLen`). `Permutation` preserves named slice types `~[]E` and shrinks toward input order without mutating `xs` |
| **Combinators** | `Const(v)`, `PtrOrNil(nilProb, elem)`, `OrNil(nilProb, ptrGen)`, `OneOf(vals...)`, `OneOfGen(gens...)`, `Weighted(Weight(w, g)...)`, `Recursive(maxDepth, base, extend)` | `PtrOrNil`/`OrNil` prefer `nil` (`OrNil` takes `Gen[*T]` with zero value copies); `OneOf`/`Weighted` prefer index `0`; `Recursive` unwraps nested trees via `SpanNode` and decays branching probability with depth |
| **Stdlib Domain** | `UUIDv4`, `UUIDv7`, `Time`, `TimeZone`, `TimeWithZone`, `Duration`, `SQLNull`, `BigInt`, `BigIntRange`, `BigRat`, `IPAddr`, `IPPrefix`, `AddrPort`, `NetIP`, `NetIPNet`, `MACAddr`, `URL`, `ParsedURL`, `URLValues`, `JSONValue`, `JSONRawMessage`, `JSONTextValue`, `FSPath`, `FileMode`, `HTTPMethod`, `HTTPHeader`, `HTTPCookie`, `Email`, `MailAddress` | Zero-tape minimal: `0.0.0.0`, `0.0.0.0/0`, `0.0.0.0:0`, `00:00:00:00:00:00`, `http://a.com`, `null`, `{Valid:false}`, `0`, `0/1`, `"."`, `0`, `"GET"`, `a@a.com`, `time.UTC` (`*time.Location` is immutable, no deep clone needed) |

## 2. Composing Generators (`Gen[T]` Methods & `homun.Custom`)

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

- **Avoid heavy `.Filter` rejection**: construct valid values directly via `FlatMap` or `homun.Custom` instead of filtering away >90% of inputs (which risks hitting `WithMaxDiscards`).
- **Quick sanity check & failure classes**: call `g.Example()` (outside `Check`) to preview a generator's minimal/sample output, and call `t.FailureID("domain:kind")` before `t.Fatalf` so Choice-Tape shrinking keeps distinct bug classes separated (unless `WithShrinkAnyFailure()` is enabled).
- **Recursive trees**: use `gen.Recursive(maxDepth, baseGen, extendFn)` with `maxDepth <= 8` for branching ASTs; prefer `gen.SliceOf` for deep linear chains.

## 3. Distribution Guarantees (`Classify` / `Cover`) & `t.Target`

```go
homun.Check(t, func(t *homun.T) {
	xs := t.Draw("xs", gen.SliceOf(gen.IntRange(-100, 100), 0, 32))
	t.Classify("empty", len(xs) == 0)
	t.Cover("has_negative", 30, slices.ContainsFunc(xs, func(v int) bool { return v < 0 }))

	// Targeted PBT: maximize a finite heuristic score (negate -metric to minimize).
	sum := 0
	for _, v := range xs {
		sum += v
	}
	t.Target(float64(sum)) // or t.TargetNamed("sum", float64(sum))
}, homun.WithChecks(300), homun.WithStats())
```

- `t.Cover` uses a one-sided **99.95% Wilson upper confidence bound**, avoiding flaky failures on small `HOMUN_CHECKS` runs while failing reliably on genuine shortfalls.
- Under `t.Target`, `t.Cover` is evaluated strictly on unbiased post-warmup random `ModeCheck` iterations (`Result.CoverChecks`), never polluted by hill-climbing mutations.
- Keep `t.TargetNamed` to `<= 3` labels for default check budgets; non-finite (`NaN`/`±Inf`) scores fail immediately.
- Disable targeting globally with `HOMUN_NO_TARGET=1` or `homun.WithNoTargeting()`.
- **Swarm Testing** (`homun.WithSwarm()` / `HOMUN_SWARM=1`): deterministically activates varied weighted-branch subsets, length scales, and edge biases per attempt (~25% keep all branches enabled) with zero Choice-Tape schema drift. Note: omitting weighted branches can lower multi-branch `t.Cover` hit rates unless paired with `WithCoverageGuided()`/`t.Target` (whose unbiased post-warmup `Cover` sample disables Swarm).
- **Coverage-Guided Exploration** (`homun.WithCoverageGuided()` / `HOMUN_COVERAGE_GUIDED=1`): tracks `testing.Coverage()` under `go test -cover` (any mode; never clears counters) plus always-on `t.Label`/`t.Cover`/`t.Sometimes`/`SchemaHash` novelty, evolving a bounded frontier via `MutateCoverageTape` and `SpliceTape`. Forces sequential execution (overriding `WithWorkers`); under `-cover`, `testing.Coverage()` is process-global while `v1:` replay remains 100% deterministic.
- **Antithesis-Style Property Assertions (`Always`, `AlwaysOrUnreachable`, `Sometimes`, `Unreachable`, `WithExpectReached`)**:
  - `t.Always(name, cond, msgAndArgs...)` / `t.AlwaysOrUnreachable(name, cond, msgAndArgs...)`: fail immediately on `!cond` with `FailureID("always:" + name)` (preserving any prior failure ID); record reach counts in `Result.AlwaysCounts` and `HOMUN_STATS=1`.
  - `t.Sometimes(name, cond)`: existential reachability (`hits >= 1` across all passing runs, including guided/targeted runs; rewarded by `WithCoverageGuided()` without disabling `WithSwarm()`); fails post-run if seen with `0` hits.
  - `t.Unreachable(name, msgAndArgs...)`: fails immediately with `FailureID("unreachable:" + name)`.
  - `homun.WithExpectReached(names...)`: upfront dead-branch registration — fails post-run if any registered `name` was neither reached via `Always` nor hit via `Sometimes` across passing iterations (disabled in `Replay`/`Fuzz`).
