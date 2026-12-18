# homun Codegen, Diff, Fuzz, SyncTest & Debugging CLI

## 1. Static Code Generation (`homun gen`)

Install CLI: `go install github.com/ironpark/homun/cmd/homun@latest` (isolated module; never enters application `go.mod`). Production files NEVER import `homun`.

```go
//go:generate homun gen -type=Order,LineItem -out=order_homun_test.go
//go:generate homun gen -stateful=SessionStore -bundle=Sessions:Get.id,Touch.id,Revoke.id -out=session_homun_test.go
```

### Struct Tags (`homun:"..."`)
- `-` skip field (zero value)
- `min=<v>,max=<v>` closed bounds for int/uint/float, `time.Duration` (`1s`), `time.Time` (`2025-01-01` or RFC3339)
- `min_len=<n>,max_len=<n>` length bounds for strings, slices, maps
- `regex=<pat>` regex string (`\\d` inside raw backtick tags)
- `oneof=A|B|C` discrete values for strings/ints/named types
- `custom=<fn>` local zero-arg `fn() homun.Gen[FieldType]`

### Key `homun gen` Flags
- `-type=A,B` — generates `<Type>Gens` + `Default<Type>Gens(...)` (supports generic structs like `Page[T]`, guarded self-recursive structs like `*Node`/`[]Node`/`Tree[T]` via `gen.Recursive` + `MaxDepth`, guarded non-generic mutually recursive structs like `Expr <-> CallExpr` via shared depth-bounded helpers, `[N]T` arrays, `netip.Addr`/`Prefix`/`AddrPort`, type aliases).
- `-stateful=Iface` — generates `<Iface>Model`, `<Iface><Method>Args`, `<Iface><Method>ArgsGens`, `Default<Iface><Method>ArgsGens(...)`, and `New<Iface>Suite` (supports generic interfaces with `WithClone<T>`/`NoClone<T>`).
- `-bundle=Pool:Method.param[?],...` — binds params to compile-time `Bundle<Pool>(m M) stateful.Bundle[T]` on `<Iface>Model` (repeatable or `;`-separated for multiple pools). Rejects non-value-comparable handle types (interfaces, floats, complex, chans, slices, maps, funcs, and nested generics like `Box[Box[float64]]`). Preserves pointer handle `==` identity without deep-cloning.
  - **Mixed handles (`?`)**: Appending `?` (`-bundle=Sessions:Get.id?`) draws via `Bundle.GenOr(prob, fallback)` without empty-bundle or `Contains` `Pre` gating, and emits `With<Method>MixedProb(p float64)` (default `0.75`, validated in `[0, 1]`) plus `With<Method>UnboundArgs` for customizing the synthetic fallback generator.
  - **Conflict rule**: `-bundle`-bound methods fail `Validate()` if `With<Method>Args` is also called. Use `With<Method>UnboundArgs(func(m M, gens *...ArgsGens) { ... })` (escaped to `With<Method>UnboundArgs2` on builder-name collision; edits to strict bound fields are ignored).
- `-skip-methods=M1,I.M2`, `-custom-args=M1,I.M2` (adds `Prepare<M>` per-retry hook), `-tags=<tags>`, `-pkg=<name>`, `-dir=<dir>`, `-out=<file>`, `-check` (CI drift check).

## 2. Differential Testing, Fuzzing, `SyncTest` & `T` Helpers

```go
// Differential testing (double-clone isolation + path-level structural diff + directional FailureID)
homun.CheckDiff(t, homun.DiffSpec[[]byte, Parsed]{
	Gen:       gen.Bytes(0, 64),
	Clone:     slices.Clone[[]byte],
	Reference: parseSlow,
	Candidate: parseFast,
	Equal:     func(ref, cand Parsed) bool { return ref == cand },
	// Optional EqualErr: nil defaults to error-presence parity
})

// Native Go fuzzing + regression corpus sharing via matching WithPropID
func FuzzParser(f *testing.F) {
	homun.Fuzz(f, func(t *homun.T) {
		raw := t.Draw("raw", gen.Bytes(0, 64))
		// ...
	}, homun.WithPropID("parser_roundtrip"))
}

// Standalone virtual-time property with bubble-scoped t.Context(), t.TempDir() & homun.Advance
homun.Check(t, func(t *homun.T) {
	secs := t.Draw("secs", gen.IntRange(1, 3600))
	dir := t.TempDir() // iteration-scoped temp dir cleaned up via t.Cleanup
	homun.SyncTest(t, func(t *homun.T) {
		ctx := t.Context() // derived from synctest st.Context(), canceled before bubble cleanups
		fmt.Fprintln(t.Output(), "virtual sleep", secs, dir)
		homun.Advance(time.Duration(secs) * time.Second) // wraps synctest.Sleep; settles at d==0
		_ = ctx
	})
})
```

- `homun.Fuzz` skips shrinking and corpus writes during active `-fuzz=...` runs (including `-fuzz=false`), and during regular `go test` shrinks failing seeds and persists strict-replay-verified `.replay` files when `HOMUN_SAVE_CORPUS=1` (outside `CI=true`).
- Committed `testdata/homun/*.replay` files are replayed automatically by `homun.Check` (not `homun.Fuzz`); share a matching `homun.WithPropID` across both.
- `homun.SyncTest` requires a `*testing.T` (panics inside `homun.Run`), preserves inner panic stacks/locations, caps deadlock shrinking (`homun:synctest:deadlock`) at `<= 32` evaluations, and safely drops bubble cleanups if `fn` itself deadlocks.

## 3. Replay, Corpus CLI & Environment Variables

```bash
homun replay <token-or-file>                                  # Inspect metadata & decoded choices
homun replay -snippet=TestSortRegression <token-or-file>      # Emit copy-pasteable homun.Replay test
homun replay -run='^TestMyProp$' [-pkg=./...] <token-or-file> # Run isolated strict replay via go test
homun corpus list [-dir=testdata/homun]                       # Inspect committed .replay entries
homun corpus prune [-dir=testdata/homun] [-dry-run]           # Remove corrupt v1 / duplicate entries
homun corpus prune -stale [-pkg=./...] [-dry-run]             # Prune schema-stale entries across subtests
homun ui [-corpus=testdata/homun] [trace.json]                # Launch GPU interactive DST / Linearize / Corpus / Disk inspector
```

| Env Var / Option | Effect |
| --- | --- |
| `HOMUN_CHECKS=<n>` / `WithChecks(n)` | Passing checks per property (default `100`) |
| `HOMUN_WORKERS=<n>` / `WithWorkers(n)` | Deterministic multi-core `ModeCheck` workers (identical across parallel `n >= 2`, bounded `<= 2*n` window; properties must be concurrency-safe, or pin `WithWorkers(1)`) |
| `HOMUN_SEED=<u64>` / `WithSeed(s)` | Pin PRNG seed |
| `HOMUN_REPLAY=<token>` | Strictly replay one `v1:` token |
| `HOMUN_SAVE_CORPUS=1` / `WithSaveCorpus(true)` | Save shrunk tapes under `testdata/homun/` (ignored in `CI=true`) |
| `HOMUN_CORPUS_STRICT=1` / `WithStrictCorpus()` | Fail on corrupt, mismatched, or stale corpus entries (CI recommended) |
| `HOMUN_CORPUS_PRUNE=1\|dry-run` | Prune or preview confirmed stale entries (ignored in `CI=true`) |
| `HOMUN_STATS=1` / `WithStats()` | Log `Label`/`Classify`/`Cover`/`Target` table (incl. `action:<name>`) |
| `HOMUN_HTML_TIMELINE=1\|<dir>` | Export HTML timeline once on final shrunk parallel or DST (`sim.Network.AttachTrace`) failure |
| `HOMUN_TRACE_JSON=1\|<dir>\|<file.json>` | Export `homun.trace.v1` JSON trace once on final shrunk parallel or DST failure (open in `homun ui`) |
| `HOMUN_NO_CACHE=1` / `WithNoCache()` | Bypass local failure cache (`os.UserCacheDir()/homun/`) |
| `HOMUN_NO_TARGET=1` / `WithNoTargeting()` | Disable targeted hill-climbing while keeping score validation |
| `HOMUN_SWARM=1` / `WithSwarm()` | Deterministic per-attempt Swarm Testing (varied weighted branch subsets, sequence lengths, edge bias; zero schema drift; may lower multi-branch `t.Cover` rates unless paired with guided mode) |
| `HOMUN_COVERAGE_GUIDED=1` / `WithCoverageGuided()` | Coverage-guided Choice-Tape exploration (`testing.Coverage()` under `go test -cover` + structural/label novelty + `SpliceTape`; forces sequential execution overriding `WithWorkers`) |
| `HOMUN_MAX_SHRINKS=<n>` / `WithMaxShrinks(n)` | Max shrink evaluations (default `1000`) |
| `HOMUN_MAX_DRAWS=<n>` / `WithMaxDraws(n)` | Max choices per iteration (default `100000`) |
| `HOMUN_MAX_FAILURES=<n>` / `WithMaxFailures(n)` | Collect & independently shrink up to `n` distinct failure signatures per run (default `1`) |
| `HOMUN_SHRINK=any` / `WithShrinkAnyFailure()` | Allow shrinking across different failure signatures |
