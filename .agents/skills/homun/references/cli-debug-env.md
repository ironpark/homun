# homun CLI (`replay`, `corpus`, `ui`, `svg`, `explore`) & Environment Variables

## 1. Replay, Corpus, Visual Trace & SVG CLI

```bash
homun replay [-limit=16] <token-or-file>                                  # Inspect metadata & decoded choices
homun replay -snippet=TestSortRegression <token-or-file>                  # Emit copy-pasteable homun.Replay test
homun replay -run='^TestMyProp$' [-pkg=./...] <token-or-file>             # Run isolated strict replay via go test
homun replay -emit-go=TestRepro -run='^TestMyProp$' [-pkg=./...] [-out=repro_test.go] <token-or-file> # Export zero-homun standalone Go test
homun corpus list [-dir=testdata/homun]                       # Inspect committed .replay entries
homun corpus prune [-dir=testdata/homun] [-dry-run]           # Remove corrupt v1 / duplicate entries
homun corpus prune -stale [-pkg=./...] [-dry-run]             # Prune schema-stale entries across subtests
homun ui [-corpus=testdata/homun] [trace.json]                # GPU inspector (Ctrl+1..6 tabs, Ctrl+E Export SVG)
homun ui -explore=artifacts/report.json [-source-root=.]      # Open homun explore report.json (baseline diff, one-click Open Trace & Go export preview)
homun ui -demo -lang=ko                                       # -lang=auto matches system preferences to en, ko, or ja (en fallback)
homun ui -source-root=. trace.json                            # K plays/pauses the trace; load Go source snippets at recorded locations
homun ui -demo -render-png=/tmp/shots                         # Render all 6 tabs offscreen to PNG files and exit (CI/visual verification)
homun svg [-o out.svg] [-theme=auto|dark|light] [-section=all|dst|linearize|disk|sched] [-width=1120] [-max-events=60] [-title=...] [-demo] [trace.json] # Self-contained GitHub-safe SVG diagram
```

## 2. Continuous Simulation & Exploration (`homun explore`)

Compile-once, multi-round continuous exploration runner for CI nightlies and soak runs:

```bash
homun explore -duration=15m -mode=adaptive -out=artifacts -summary=github ./...
homun explore -rounds=20 -inject=sched -inject-granularity=atomic -fail-fast ./pkg/...
homun explore -rounds=10 -save-corpus -fail-on=new ./...
```

- **Budget & strategy flags**: `-duration=<dur>`, `-rounds=<n>` (default `10` when `-duration=0`), `-checks=<n>`, `-workers=<n>`, `-p=<n>` (default `1`; concurrent packages per round with deterministic reconciliation order), `-max-failures=<n>` (default `5`), `-max-findings=<n>` (default `100`), `-mode=mixed|adaptive|default|swarm|coverage` (`adaptive` runs a deterministic scale-normalized UCB1 bandit over `default`/`swarm`/`coverage` driven by new findings, coverage/edge/bucket/novelty/CmpLog progress, and frontier growth), `-seed=<u64>`, `-round-timeout=<dur>` (default `2m`; never clamped to `-duration`), `-fail-fast`, `-fail-on=any|new`.
- **Filtering & build flags**: `-run=<regex>`, `-skip=<regex>`, `-tags=<tags>`, `-race`, `-cover` (auto-enabled for `mixed`/`adaptive`/`coverage`; uses Go `-cover` normally or overlay-level `inject/cov` edge + CmpLog when `-inject` is set; `-coverpkg` or `GOFLAGS=-cover` with `-inject` remain rejected because Go's cover tool bypasses `-overlay`), `-coverpkg=<patterns>`, `-inject=<targets>`, `-inject-pkg=<patterns>`, `-inject-deps`, `-inject-granularity=sync|atomic`, `-v`.
- **Artifacts & CI flags**: `-baseline=<report.json>` (diff against a prior `homun.explore.v1` report into `new`/`existing`/`resolved`; scopes `-fail-on=new` when set), `-out=<dir>` (writes `report.json` [including `coverage` telemetry & adaptive `strategy_stats`], `report.md`, `findings/<slug>.replay`, `findings/<slug>.trace.json`), `-sarif=<path>` (writes SARIF 2.1.0 JSON for GitHub Code Scanning, with or without `-out`), `-frontier-dir=<dir>` (persists bounded `os.Root`-confined `v1:` coverage frontier seeds via `HOMUN_FRONTIER_DIR` without touching `testdata/homun`), `-summary=github|<path>` (appends Markdown to `$GITHUB_STEP_SUMMARY` or writes file), `-save-corpus` (promotes only final verified primary non-flaky `v1:` tokens into `testdata/homun/`).
- **GitHub Actions**: Use the official reusable composite action `.github/actions/explore` (`ironpark/homun/.github/actions/explore@vX.Y.Z`) to install SHA-256-verified `homun` binaries, cache `-frontier-dir` via `actions/cache@v4`, run `homun explore`, upload artifacts & SARIF, and write `$GITHUB_STEP_SUMMARY` (see `docs/CI.md`).
- **Guarantees & exit codes**: Forces `HOMUN_NO_CACHE=1` and `HOMUN_SAVE_CORPUS=0` every round; deduplicates by `(package, prop_id, failure_sig)` keeping the shortlex-minimal verified token + per-failure trace JSON (compatible with `WithMaxFailures`); captures non-homun `t.Fatalf`, `DATA RACE`, panics, `TestMain` non-zero exits, and genuine `-round-timeout` hangs; exits `0` (clean), `1` (findings matching `-fail-on`), `2` (usage/build/no-matching-tests error), or `130`/`143` (SIGINT/SIGTERM with flushed partial reports).

## 3. Environment Variables & `homun.Option` Reference

| Env Var / Option | Effect |
| --- | --- |
| `HOMUN_CHECKS=<n>` / `WithChecks(n)` | Passing checks per property (default `100`) |
| `HOMUN_WORKERS=<n>` / `WithWorkers(n)` | Deterministic multi-core `ModeCheck` and speculative batch-parallel shrinking (identical across parallel `n >= 2`; pin `WithWorkers(1)` for shared state) |
| `HOMUN_SEED=<u64>` / `WithSeed(s)` | Pin PRNG seed |
| `HOMUN_REPLAY=<token>` | Strictly replay one `v1:` token |
| `HOMUN_SAVE_CORPUS=1` / `WithSaveCorpus(true)` | Save shrunk tapes under `testdata/homun/` (ignored in `CI=true`) |
| `HOMUN_CORPUS_STRICT=1` / `WithStrictCorpus()` | Fail on corrupt, mismatched, or stale corpus entries (CI recommended) |
| `HOMUN_CORPUS_PRUNE=1\|dry-run` | Prune or preview confirmed stale entries (ignored in `CI=true`) |
| `HOMUN_STATS=1` / `WithStats()` | Log `Label`/`Classify`/`Cover`/`Target` table plus stateful blind-spot diagnostics (never-executed actions & active transition pair coverage) |
| `HOMUN_HTML_TIMELINE=1\|<dir>` | Export HTML timeline once on final shrunk parallel or DST (`sim.Network.AttachTrace`) failure |
| `HOMUN_TRACE_JSON=1\|<dir>\|<file.json>` | Export `homun.trace.v1` on final shrunk failure; enable before constructing Network, Disk, or History to record `location` fields for `homun ui -source-root=.` |
| `HOMUN_NO_CACHE=1` / `WithNoCache()` | Bypass local failure cache (`os.UserCacheDir()/homun/`) |
| `HOMUN_NO_TARGET=1` / `WithNoTargeting()` | Disable targeted hill-climbing while keeping score validation |
| `HOMUN_SWARM=1` / `WithSwarm()` | Deterministic per-attempt Swarm Testing (varied branch subsets, sequence lengths, edge bias; zero schema drift) |
| `HOMUN_COVERAGE_GUIDED=1` / `WithCoverageGuided()` | Coverage-guided Choice-Tape exploration (`testing.Coverage()`, `runtime/coverage.WriteCounters`, or `inject/cov` overlay block/edge counters + `CmpLog` Redqueen operand mutation + structural/label novelty + `SpliceTape`; forces sequential execution overriding `WithWorkers`) |
| `HOMUN_FRONTIER_DIR=<dir>` / `WithFrontierDir(dir)` | Persist and reload bounded `os.Root`-confined `v1:` coverage frontier seeds across runs (separate from `testdata/homun`) |
| `HOMUN_MAX_SHRINKS=<n>` / `WithMaxShrinks(n)` | Max shrink evaluations (default `1000`) |
| `HOMUN_SHRINK_TIMEOUT=<dur>` / `WithShrinkTimeout(d)` | Wall-clock cap for shrinking (Go duration e.g. `30s`, `0` disables timeout; default `10s`) |
| `HOMUN_MAX_DRAWS=<n>` / `WithMaxDraws(n)` | Max choices per iteration (default `100000`) |
| `HOMUN_MAX_FAILURES=<n>` / `WithMaxFailures(n)` | Collect & independently shrink up to `n` distinct failure signatures per run (default `1`) |
| `HOMUN_SHRINK=any` / `WithShrinkAnyFailure()` | Allow shrinking across different failure signatures |
