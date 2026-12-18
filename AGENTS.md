# AGENTS.md — Repository Guide for `homun`

Go 1.27+ zero-reflection property-based, differential, stateful, and concurrent linearizability testing framework.

## 1. Essential Commands

```bash
make fmt              # gofmt -w .
make ci               # Full CI: fmt-check, vet (3 modules), zero-dep-check, codegen-check, skill-check, -race tests
make zero-dep-check   # Verify root module is 100% Go stdlib only
make codegen-check    # Verify checked-in examples/codegen/*_homun_test.go have zero drift
make skill-check      # Verify .agents/skills/homun/ line budget, links, env vars, and CLI flags
make bench-shrinking  # Re-run jlink + Hypothesis shrinking benchmarks vs rapid (bench/shrinking)
```

For targeted test runs:
```bash
go test -count=1 -race . ./gen/... ./stateful/... ./sim/... ./internal/... ./examples/...
(cd cmd/homun && go test -count=1 -race ./...)
(cd internal/difftest && go test -count=1 -race ./...)
(cd bench/shrinking && go test -count=1 -race ./...)
```

## 2. Module Graph & Hard Dependency Boundary

- **Root module (`github.com/ironpark/homun`)**: MUST remain **100% Go 1.27 standard library only**. Never add third-party `require` entries to root `go.mod` or import nested modules from root packages (`homun`, `gen`, `stateful`, `sim`, `internal/tape`, `internal/linearize`, `internal/regexgen`, `internal/valfmt`, `examples/*`).
- **Isolated nested modules** (each has its own `go.mod`):
  - `cmd/homun/` — `homun` CLI (`gen`, `replay`, `corpus`, `version`; uses `golang.org/x/tools`).
  - `internal/difftest/` — differential oracle tests against Porcupine.
  - `bench/shrinking/` — shrinking quality benchmark harness vs `rapid`.

## 3. Core Engineering Invariants

- **Go 1.27 API convention**: transformations (`Map`, `FlatMap`, `Filter`, `IsZero`, `Example`) are methods on `homun.Gen[T]`; constructors/combinators live as free functions in `homun/gen`.
- **Choice-Tape schema stability**: `v1:` replay tokens hash every `(Choice.Max)` and `Span`. Avoid unintentional Choice-Tape layout changes in existing generators or generated code; if a change is intentional, document it explicitly under `### Schema Evolution Note` in `CHANGELOG.md`.
- **Zero-tape termination**: Every generator in `homun/gen` must decode an all-zero tape (`[0, 0, ...]`) to a valid minimal value without discarding or panicking.
- **Production zero-leak in codegen**: Production files in `examples/codegen/` (`order.go`, `repo.go`, `session.go`) must NEVER import `homun`; generated code goes strictly into `*_homun_test.go` and must pass `make codegen-check`.
- **Formatter safety (`internal/valfmt`)**: Keep formatting cycle-safe (`<cycle>`), budget-bounded, panic-recovering (`<panic: Type>`), and free of raw `0x...` heap pointer addresses.
- **Evergreen documentation**: Keep `README.md`, `README.ko.md`, `CHANGELOG.md`, and `docs/*` strictly technical and evergreen (never reference internal review agent names or transient discussions). Verify all relative Markdown links remain valid.

## 4. Release Convention

- Releases tag **both** `vX.Y.Z` and `cmd/homun/vX.Y.Z` as annotated tags on the exact same commit on `main`.
- Pushing `vX.Y.Z` triggers `.github/workflows/release.yml` (runs `make ci`, cross-compiles 6 OS/arch CLI archives + `checksums.txt`, and publishes to GitHub Releases).
- Do not push to `origin` or create release tags unless explicitly asked.

## 5. Agent Skill (`homun`)

- The cross-agent user skill for writing and debugging `homun` tests lives at [`.agents/skills/homun/SKILL.md`](.agents/skills/homun/SKILL.md) (with on-demand guides under `.agents/skills/homun/references/`).
- When changing public `homun` APIs, `homun gen` flags, or `HOMUN_*` environment variables, keep `.agents/skills/homun/` in sync.
