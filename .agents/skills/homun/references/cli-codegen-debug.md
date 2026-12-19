# homun Codegen, Diff, Fuzz, SyncTest & Debugging CLI

## 1. Static Code Generation (`homun gen` + `homun/spec`)

Install CLI: `go install github.com/ironpark/homun/cmd/homun@latest` (isolated module; never enters application `go.mod`). Production files NEVER import `homun` or `homun/spec`.

Declare struct and stateful specs inside top-level blank functions (`func _` / `func _[T any]`) in `*_test.go` — zero struct tags and zero `//go:generate` lines in production `.go` files:

```go
//go:generate homun gen

func _(o *Order) {
	spec.Struct(o) // options: spec.Name("Stem"), spec.SkipUnexported()
	spec.Len(&o.ID, 4, 16)
	spec.Regex(&o.Email, `^[a-z]{3,10}@[a-z]{3,8}\.(com|io)$`)
	spec.OneOf(&o.Tier, "FREE", "PRO", "ENTERPRISE")
	spec.Custom(&o.CouponCode, genCouponCode)
	spec.Range(&o.Timeout, time.Second, 30*time.Second)
	spec.Range(spec.Elem(&o.OptQty), 1, 99)
	spec.Range(spec.NullElem(&o.NullScore), 0, 100)
	spec.ComplexRange(&o.Wave, -1, 1, -2, 2)
	spec.TimeRange(&o.CreatedAt, "2025-01-01", "2025-12-31")
	spec.Ignore(&o.Attachment)
}

func _[T any](p *Page[T]) {
	spec.Struct(p)
	spec.Len(&p.Items, 0, 5)
}

func _(s SessionStore) {
	spec.Stateful(s)
	spec.Skip(s.Close)
	spec.CustomArgs(s.Upload)
	sessions := spec.Bundle("Sessions")
	sessions.Bind(s.Get, "id")
	sessions.BindMixed(s.Revoke, "id") // mixed Bundle.GenOr
}
```

### Key `homun gen` Capabilities & Flags
- **CLI flags**: `-dir=<dir>` (default `.`), `-tags=<tags>` (build tags passed to `go/packages` and emitted as `//go:build`), `-check` (CI drift & orphan check).
- **Outputs**: Auto-discovers `homun/spec` declarations in `*_test.go` and writes fixed `gen_homun_test.go` (in-package) / `ext_gen_homun_test.go` (external `_test` package). Orphaned outputs fail loudly in both write and `-check` modes.
- **Struct specs (`spec.Struct` & `spec.PtrStruct`)**: Generates `<Stem>Gens` + `Default<Stem>Gens(...)` (supports generic structs like `Page[T]`, concrete generic instantiations like `func _(p *Page[int]) { spec.Struct(p, spec.Name("IntPage")) }`, multiple explicitly named variants via `spec.Name("...")`, guarded self-recursive structs via `gen.Recursive` + `MaxDepth`, guarded non-generic mutually recursive structs like `Expr <-> CallExpr`, `[N]T` arrays, `complex64`/`complex128`, stdlib domain types including `netip.*`, `sql.Null*`, `*big.Int`/`*big.Rat`, `url.URL`/`Values`, `http.Header`/`Cookie`, `mail.Address`, `net.IP`/`IPNet`/`HardwareAddr`, `fs.FileMode`, `*time.Location`, type aliases, and lock-bearing `copylocks` rejection).
  - `spec.PtrStruct(x, opts...)` emits `Gen() homun.Gen[*T]` allocating `new(T)` in place (eliminating whole-struct `copylocks` for protobuf `*pb.Order` + `spec.SkipUnexported()` while still checking per-field locks; recursive/sibling `*T` fields emit `gen.OrNil(0.3, ...)`).
  - Rules: `Ignore`, `Range`/`Min`/`Max` (numeric + `time.Duration`), `ComplexRange`, `TimeRange`/`TimeMin`/`TimeMax` (RFC3339/`YYYY-MM-DD` UTC), `Len`/`MinLen`/`MaxLen`, `Regex`, `OneOf` (string/int/uint/`time.Duration`), `Custom` (package-level/imported func, inferred/explicit generic helpers), `Elem` (`*T`), `NullElem` (`sql.Null[T]`).
- **Stateful specs (`spec.Stateful`)**: Generates `<Stem>Model`, `<Stem><Method>Args`, `<Stem><Method>ArgsGens`, `Default<Stem><Method>ArgsGens(...)`, and `New<Stem>Suite` (supports generic interfaces with `WithClone<T>`/`NoClone<T>`).
  - Rules: `spec.Skip(s.M)`, `spec.CustomArgs(s.M)` (adds `Prepare<M>` per-retry hook), `pool := spec.Bundle("Pool")` + `pool.Bind(s.M, "param")` / `pool.BindMixed(s.M, "param")` (rejects non-value-comparable handle types; preserves pointer `==` identity; `BindMixed` emits `With<M>MixedProb` and `With<M>UnboundArgs`; strict `Bind` methods fail `Validate()` if `With<M>Args` is also called).
- **Common `homun/spec` pitfalls to avoid**:
  - Always take a pointer parameter for structs (`func _(o *Order)` — value receiver `Order` is rejected) and value interface parameter for stateful (`func _(s Store)`).
  - Always assign `pool := spec.Bundle("Name")` to a local variable before calling `pool.Bind(...)` / `pool.BindMixed(...)` (direct chaining `spec.Bundle("Name").Bind(...)` is rejected).
  - Never reference generated `Default<Type>Gens()` inside a `func _` spec body (breaks Pass 1 bootstrap); put composition inside a named helper function and reference it via `spec.Custom(&o.F, myHelper)`.
  - Zero-argument stdlib string domain generators (`gen.Email`, `gen.HTTPMethod`, `gen.URL`) can be passed directly to `spec.Custom(&o.Email, gen.Email)` (or `spec.Custom(spec.Elem(&o.OptEmail), gen.Email)`).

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
homun ui [-corpus=testdata/homun] [trace.json]                # Launch GPU interactive DST / Linearize / Corpus / Disk / Concurrency inspector
homun ui -demo -lang=ko                                       # -lang=auto matches system preferences to en, ko, or ja with English fallback.
homun ui -source-root=. trace.json                            # K plays/pauses the trace. Show Go source at recorded locations.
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
| `HOMUN_TRACE_JSON=1\|<dir>\|<file.json>` | Export `homun.trace.v1` on final shrunk failure. Enable before constructing Network, Disk or History to record optional `location` fields (`TraceEvent.Location`, `DiskTraceEvent.Location`, History Call/Record sites) for `homun ui -source-root=.`. |
| `HOMUN_NO_CACHE=1` / `WithNoCache()` | Bypass local failure cache (`os.UserCacheDir()/homun/`) |
| `HOMUN_NO_TARGET=1` / `WithNoTargeting()` | Disable targeted hill-climbing while keeping score validation |
| `HOMUN_SWARM=1` / `WithSwarm()` | Deterministic per-attempt Swarm Testing (varied weighted branch subsets, sequence lengths, edge bias; zero schema drift; may lower multi-branch `t.Cover` rates unless paired with guided mode) |
| `HOMUN_COVERAGE_GUIDED=1` / `WithCoverageGuided()` | Coverage-guided Choice-Tape exploration (`testing.Coverage()` under `go test -cover` + structural/label novelty + `SpliceTape`; forces sequential execution overriding `WithWorkers`) |
| `HOMUN_MAX_SHRINKS=<n>` / `WithMaxShrinks(n)` | Max shrink evaluations (default `1000`) |
| `HOMUN_MAX_DRAWS=<n>` / `WithMaxDraws(n)` | Max choices per iteration (default `100000`) |
| `HOMUN_MAX_FAILURES=<n>` / `WithMaxFailures(n)` | Collect & independently shrink up to `n` distinct failure signatures per run (default `1`) |
| `HOMUN_SHRINK=any` / `WithShrinkAnyFailure()` | Allow shrinking across different failure signatures |

## 4. Continuous Simulation & Exploration (`homun explore`)

Compile-once, multi-round continuous exploration runner for CI nightlies and soak runs:

```bash
homun explore -duration=15m -mode=mixed -out=artifacts -summary=github ./...
homun explore -rounds=20 -inject=sched -inject-granularity=atomic -fail-fast ./pkg/...
homun explore -rounds=10 -save-corpus -fail-on=new ./...
```

- **Flags**:
  - Budget & strategy: `-duration=<dur>`, `-rounds=<n>` (default `10` when `-duration=0`), `-checks=<n>`, `-workers=<n>`, `-max-failures=<n>` (default `5`), `-max-findings=<n>` (default `100`), `-mode=mixed|default|swarm|coverage`, `-seed=<u64>`, `-round-timeout=<dur>` (default `2m`; never clamped to `-duration`), `-fail-fast`, `-fail-on=any|new`.
  - Filtering & build: `-run=<regex>`, `-skip=<regex>`, `-tags=<tags>`, `-race`, `-cover` (auto-enabled for `mixed`/`coverage` unless `-inject` is set; explicit `-cover=true` or `-coverpkg` with `-inject` is rejected because Go's cover tool bypasses `-overlay`), `-coverpkg=<patterns>`, `-inject=<targets>`, `-inject-pkg=<patterns>`, `-inject-deps`, `-inject-granularity=sync|atomic`, `-v`.
  - Artifacts & CI: `-out=<dir>` (writes `report.json`, `report.md`, `findings/<slug>.replay`, `findings/<slug>.trace.json`), `-summary=github|<path>` (appends Markdown to `$GITHUB_STEP_SUMMARY` or writes file), `-save-corpus` (promotes only final verified primary non-flaky `v1:` tokens into `testdata/homun/`).
- **Guarantees & exit codes**: Forces `HOMUN_NO_CACHE=1` and `HOMUN_SAVE_CORPUS=0` every round; deduplicates by `(package, prop_id, failure_sig)` keeping the shortlex-minimal verified token + trace; captures non-homun `t.Fatalf`, `DATA RACE`, panics, and genuine `-round-timeout` hangs; exits `0` (clean), `1` (findings matching `-fail-on`), `2` (usage/build/no-matching-tests error), or `130`/`143` (SIGINT/SIGTERM with flushed partial reports).
