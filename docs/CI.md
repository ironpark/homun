# CI Adoption & Continuous Exploration Guide

`homun` is designed for both fast **PR regression gating** and long-running **nightly continuous simulation/exploration**, closing the loop from CI discovery to local visual triage and standalone Go regression tests:

```mermaid
flowchart LR
    A["PR Gate<br/>HOMUN_CORPUS_STRICT=1<br/>homun gen -check"] --> B["Nightly Soak<br/>homun explore -mode=adaptive<br/>frontier cache + SARIF"]
    B --> C["Triage<br/>homun ui -explore=report.json<br/>Open Trace + Baseline Diff"]
    C --> D["Reproduce & Commit<br/>homun replay -emit-go<br/>testdata/homun/*.replay"]
    D --> A
```

---

## 1. PR Gate Workflow (Fast, Strict, Deterministic)

Run on every push and pull request to enforce race cleanliness, strict corpus validity (`HOMUN_CORPUS_STRICT=1`), and zero codegen drift (`homun gen -check`):

```yaml
name: Go Tests (homun)

on:
  push:
    branches: [main]
  pull_request:

permissions:
  contents: read

jobs:
  test:
    runs-on: ubuntu-latest
    env:
      CI: "true"
      HOMUN_CORPUS_STRICT: "1"
    steps:
      - uses: actions/checkout@v5
      - uses: actions/setup-go@v6
        with:
          go-version-file: go.mod
          cache: true

      - name: Run unit, PBT, stateful, and DST tests
        run: go test -count=1 -race ./...

      # Optional: if your repository uses `homun gen` (`github.com/ironpark/homun/spec`)
      - name: Verify generated homun files have zero drift
        run: go run github.com/ironpark/homun/cmd/homun@latest gen -dir=./internal/mymod -check
```

> **Note**: In `CI=true`, `homun` automatically disables automatic corpus writes (`HOMUN_SAVE_CORPUS`) and auto-pruning (`HOMUN_CORPUS_PRUNE`), while `HOMUN_CORPUS_STRICT=1` fails the build immediately if a committed `testdata/homun/*.replay` file becomes stale or corrupt.

---

## 2. Nightly Continuous Exploration (Official Composite Action)

Use the reusable GitHub Composite Action (`ironpark/homun/.github/actions/explore`) to install the verified `homun` CLI binary (with SHA-256 `checksums.txt` validation), cache the coverage-guided frontier corpus across runs, run `homun explore`, append a Markdown report to `$GITHUB_STEP_SUMMARY`, upload `homun-explore-artifacts`, and optionally publish SARIF 2.1.0 alerts to GitHub Code Scanning:

```yaml
name: Nightly Explore

on:
  schedule:
    - cron: "0 3 * * *"
  workflow_dispatch:

permissions:
  contents: read
  security-events: write # required only when upload-sarif: "true"

jobs:
  explore:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@v5
      - uses: actions/setup-go@v6
        with:
          go-version-file: go.mod
          cache: true

      - name: Run continuous homun exploration
        id: explore
        uses: ironpark/homun/.github/actions/explore@v0.18.0
        with:
          version: v0.18.0
          packages: ./...
          mode: adaptive
          duration: 15m
          parallel: "2"
          frontier-dir: .homun-frontier
          cache-frontier: "true"
          out-dir: homun-explore-artifacts
          sarif: homun-explore-artifacts/report.sarif
          upload-sarif: "true"
          upload-artifacts: "true"
          summary: github
```

### Concurrency & Overlay Soak (`-inject=sched` + CmpLog/Edge Coverage)

Combine `-inject=sched` (or `-inject=all`) with `-mode=adaptive` to automatically enable overlay-level directed-edge coverage and Redqueen `CmpLog` comparison-operand mutation without touching production files:

```yaml
      - name: Concurrency & overlay DST exploration
        uses: ironpark/homun/.github/actions/explore@v0.18.0
        with:
          version: v0.18.0
          packages: ./internal/cluster ./internal/wal
          mode: adaptive
          rounds: "20"
          inject: sched,os,time
          inject-granularity: atomic
          frontier-dir: .homun-frontier-sched
          out-dir: homun-explore-sched
          summary: github
```

### PR Regression Gating Against a Baseline Report

To fail pull requests **only on newly introduced findings** while tracking known/existing and resolved findings against `main`'s latest nightly `report.json`:

```yaml
      - name: PR exploration diff against baseline
        uses: ironpark/homun/.github/actions/explore@v0.18.0
        with:
          version: v0.18.0
          packages: ./...
          mode: adaptive
          rounds: "6"
          baseline: baseline/report.json
          fail-on: new
          fail-fast: "true"
          cache-frontier: "false"
          out-dir: homun-explore-pr
          summary: github
```

---

## 3. Action Inputs & Outputs Reference

| Input | Default | Description |
| --- | --- | --- |
| `version` | `latest` | CLI version: `latest`, release tag (`vX.Y.Z`), `source` (`go install`), or `local` (build `./cmd/homun`). |
| `working-directory` | `.` | Directory where `homun explore` executes. |
| `packages` | `./...` | Space-separated Go package patterns to explore. |
| `mode` | `adaptive` | Strategy schedule: `adaptive` (UCB1 bandit), `mixed`, `coverage`, `swarm`, or `default`. |
| `duration` / `rounds` | `""` / `10` | Wall-clock budget (`10m`, `1h`) or round count. |
| `checks` / `workers` / `parallel` | `""` / `""` / `1` | Per-property check count, worker count, and concurrent packages per round (`-p`). |
| `inject` / `inject-pkg` / `inject-deps` / `inject-granularity` | `""` | Overlay injection targets (`os,time,sched,net,rand,all`) and preemption granularity (`sync`, `atomic`). |
| `baseline` / `fail-on` / `fail-fast` | `""` / `any` / `false` | Baseline `homun.explore.v1` JSON path, exit-1 policy (`any` \| `new`), and fail-fast toggle. |
| `frontier-dir` / `cache-frontier` | `.homun-frontier` / `true` | Persistent `v1:` coverage frontier directory and automatic `actions/cache@v4` integration. |
| `out-dir` / `upload-artifacts` / `artifact-name` | `homun-explore-artifacts` / `true` | Output directory for `report.json`, `report.md`, `findings/*`, and artifact upload toggle. |
| `sarif` / `upload-sarif` / `sarif-category` | `homun-explore-artifacts/report.sarif` / `false` | SARIF 2.1.0 path and optional GitHub Code Scanning upload (`security-events: write`). |
| `summary` | `github` | Markdown summary sink (`github` appends to `$GITHUB_STEP_SUMMARY`, or a file path). |

| Output | Description |
| --- | --- |
| `exit-code` | Raw `homun explore` exit code (`0` clean, `1` findings, `2` usage/build error). |
| `report-json` / `report-md` / `sarif-file` | Paths to generated machine-readable and human-readable reports. |
| `unique-findings` / `new-findings` / `known-findings` / `resolved-findings` | Deduplicated finding counts extracted from `report.json`. |
| `rounds-completed` / `total-checks` | Total completed rounds and property evaluations. |

---

## 4. Triage Loop: `explore → homun ui → replay -emit-go`

When a nightly run uploads `homun-explore-artifacts`:

1. **Open the explore report in `homun ui`**:
   ```bash
   homun ui -explore=homun-explore-artifacts/report.json -source-root=.
   ```
   - Opens directly on the **Explore** tab (`Ctrl+6`) with mode/coverage/adaptive UCB1 telemetry and baseline diff filters (`All`, `New`, `Existing`, `Known`, `Verified`, `Resolved`).
   - Click **Open Trace** on any finding to load its `findings/<id>.trace.json` straight into the DST Sequence, Linearize Timeline, Disk Trace, or Concurrency tab (with Go source snippets from `-source-root=.`).
2. **Export a standalone zero-`homun` Go regression test** (or copy the command straight from the Finding inspector):
   ```bash
   homun replay -emit-go=TestRepro_LeaderLease -run='^TestLeaderLease$' -pkg=./internal/cluster 'v1:...'
   ```
3. **Commit the minimal `v1:` replay token** into `testdata/homun/` (or re-run locally with `HOMUN_SAVE_CORPUS=1`) so future PR gates (`HOMUN_CORPUS_STRICT=1`) replay it on every commit.

---

## 5. Non-GitHub CI (GitLab CI, Buildkite, Generic Linux)

Download the release archive and verify `checksums.txt` before running `homun explore`:

```bash
TAG="v0.18.0"
VER="${TAG#v}"
ARCHIVE="homun_${VER}_linux_amd64.tar.gz"
BASE="https://github.com/ironpark/homun/releases/download/${TAG}"

curl -fsSLO "${BASE}/${ARCHIVE}"
curl -fsSLO "${BASE}/checksums.txt"
grep "  ${ARCHIVE}\$" checksums.txt | sha256sum -c -
tar -xzf "${ARCHIVE}" homun

./homun explore \
  -mode=adaptive \
  -duration=10m \
  -p=2 \
  -frontier-dir=.homun-frontier \
  -out=homun-explore-artifacts \
  -sarif=homun-explore-artifacts/report.sarif \
  ./...
```
