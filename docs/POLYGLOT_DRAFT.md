# Multi-Language Expansion Architecture (Draft RFC)

> **Status: Draft** — Exploratory architectural proposal for extending `homun` beyond Go. No public wire protocol or multi-language SDK is finalized or committed yet.

## 1. Motivation & Design Principles

`homun` unifies five verification pillars around a single deterministic foundation — the **Choice-Tape** (see [DESIGN.md](DESIGN.md)):

1. **Property-Based & Coverage-Guided Testing** (integrated Choice-Tape shrinking, structural/splice mutation, edge coverage & comparison-operand guidance).
2. **Differential Testing** (in-process and external-process oracles via `homun/oracle`).
3. **Stateful & Concurrent Consistency Verification** (deterministic shrinking of command sequences and histories via [STATEFUL.md](STATEFUL.md)).
4. **Deterministic Simulation Testing (DST)** (virtual disk, clock, PRNG, fault-injecting network via [DST.md](DST.md), and controlled concurrency via [SCHED.md](SCHED.md)).
5. **Reproducibility & Diagnostics** (self-contained `v1:` replay tokens, standalone reproducer emission, SVG timelines, and `homun ui` interactive trace inspection).

In polyglot systems — e.g., a Go control plane interacting with Rust storage engines, TypeScript/Python clients, or C++/Java services — teams frequently want:

- **Shared artifacts**: `v1:` Choice-Tape replay tokens, history verification results, and `HOMUN_TRACE_JSON` diagnostic timelines inspectable in a single `homun ui` tool.
- **Identical search & shrinking quality**: without re-implementing complex Choice-Tape shrink passes, swarm presets, coverage frontier management, and linearizability/consistency checkers in every language.
- **Zero compromise to Go `homun`**: the Go root module (`github.com/ironpark/homun`) MUST remain 100% Go standard library only, with idiomatic Go generics and zero-leak codegen ([CODEGEN.md](CODEGEN.md)).

---

## 2. Layer-by-Layer Portability Matrix

Not every layer of `homun` has the same coupling to Go's compiler and runtime.

| `homun` Layer | Go Coupling | Portability | Multi-Language Strategy |
| :--- | :--- | :--- | :--- |
| **Choice-Tape Core** (draw bounds, `v1:` replay encoding, integrated shrinking, structural/CmpLog mutation) | None (pure algorithms + `[]Choice`) | **Very High** | Share via wire spec (`v1:` codec) or delegate to a Go engine daemon/library. |
| **Consistency Checker & Trace/UI** (`linearize`, SVG timelines, `HOMUN_TRACE_JSON`, `homun ui`) | None (pure JSON/data input) | **Immediate** | Any language can emit `HOMUN_TRACE_JSON` / history JSON and invoke `homun` CLI & `homun ui` directly. |
| **External Differential Oracles** (`homun/oracle`) | None (process stdio/RPC boundary) | **Immediate** | Already language-agnostic today: Go `homun` drives Rust/Python/Node/C++ binaries over JSON-lines. |
| **Generators & Stateful DSL** (`gen`, `stateful.Machine`) | Idiomatic type system & generics | **High (Native Ergonomics)** | Thin idiomatic SDK per language producing Choice-Tape draws (`Draw(max)` + `Span` markers). |
| **Deterministic Simulation (`sim`)** (virtual network, disk, clock, faults) | Go interfaces & `inject/*` shims | **Medium** | Language-native adapters, or shared WASI host DST runtime for Wasm-targeted services. |
| **Compiler Overlay (`-inject`) & `sched`** (`go test -overlay`, AST rewriting, Go goroutine/channel scheduling) | Deep (`go/ast`, `go/types`, Go runtime) | **Low (Language-Specific)** | Cannot be ported directly; requires per-ecosystem equivalents (e.g., Rust `shuttle`/`loom`, LLVM SanitizerCoverage, Node/Python hooks). |

---

## 3. Architectural Options Comparison

### Option A (Recommended): Go Core Protocol Engine (`homun engine`) + Thin Language SDKs

Keep the hard algorithmic core (Choice-Tape search loop, swarm presets, coverage frontier, CmpLog Redqueen mutator, integrated shrinker, consistency checker, trace exporter) in a single Go binary (`homun engine`), and build lightweight idiomatic SDKs in target languages (Rust, TypeScript, Python, etc.).

- **Execution model**: The SDK connects to `homun engine` over stdio, Unix domain socket, or named pipe (with an optional C-ABI shared library transport for ultra-low-latency in-process workloads).
- **Batched Tape Transfer**: Rather than one RPC round-trip per `Draw()` call, `homun engine` sends a **batch of candidate tapes** (e.g., 64–256 raw `[]uint64` choice buffers). The target SDK executes each tape locally in-memory at native speed, records actual `(Value, Max)` choices + `Span` tree + coverage/CmpLog telemetry, and sends the batch summary back in a single message.
- **Pros**:
  - Single implementation of the shrinker, coverage frontier, CmpLog mutator, and consistency verifier.
  - Guaranteed byte-for-byte `v1:` replay token parity across languages.
  - Thin SDKs (~800–1,500 LOC per language) stay easy to maintain.
- **Cons**:
  - Requires installing or bundling the `homun` binary (already distributed as standalone cross-platform release archives).
  - Shrinking is inherently sequential (candidate-by-candidate), though shrinking only runs on failing properties where ~200–1,000 local IPC round-trips take <50 ms total.

### Option B: Shared Wire Specifications + Native Language Ports (Reusing Go CLI)

Standardize the `v1:` Choice-Tape format, `HOMUN_TRACE_JSON` schema, and history verification JSON schema, while re-implementing the generator + shrinker + search loop natively in each target language.

- **Pros**:
  - Zero IPC/FFI overhead, zero external binary dependency for pure property tests.
  - Deep native integration with each language's test runner (`cargo test`, `vitest`, `pytest`).
- **Cons**:
  - High ongoing maintenance cost: every shrinker heuristic, CmpLog rule, and coverage improvement must be ported N times.
  - Subtle floating-point/PRNG/shrink-order drift makes cross-language parity harder to sustain.

### Option C: WASI Host Deterministic Simulation Runtime

Compile polyglot target services (Rust, C++, Zig, TinyGo, AssemblyScript) to Wasm/WASI and run them inside a deterministic WASI host implemented in Go (`sim.Disk`, `sim.Network`, `sim.Clock`, `sim.Rand`).

- **Pros**:
  - True deterministic fault injection (fsync crash, split-brain network partitions, clock skew) without per-language AST overlays.
  - Single-process multi-node heterogeneous clusters (e.g., Go node + Rust Wasm node on the same `sim.Network`).
- **Cons**:
  - Limited to targets that compile cleanly to WASI (excludes most CPython/JVM/Node production codebases).
  - Wasm execution overhead and WASI preview compatibility constraints.

### Comparison Matrix

| Criterion | Option A (`homun engine` + Thin SDK) | Option B (Native Ports + Shared Specs) | Option C (WASI Host DST) |
| :--- | :---: | :---: | :---: |
| **Algorithmic Parity (Shrink/Cov/CmpLog)** | Excellent (single source of truth) | Moderate (N implementations) | Excellent (shared host) |
| **Per-Iteration Runtime Overhead** | Low (batched tapes, <1 µs amortized) | Minimal (in-process native) | Moderate (Wasm VM) |
| **SDK Maintenance Effort** | Low (~1k LOC / language) | High (~10k+ LOC / language) | Medium (WASI host bindings) |
| **DST Depth (Disk/Net/Clock/Sched)** | App-level adapters | App-level adapters | Deep (full WASI syscall virtualization) |
| **Ecosystem Coverage** | Broad (Rust, TS, Python, JVM, C++) | Broad | Wasm-capable languages only |

**Recommendation**: Adopt **Option A** as the primary multi-language architecture, paired with **Option B's shared artifact schemas** (`v1:` tokens, `HOMUN_TRACE_JSON`, history JSON) so standalone CLI verification works immediately, and keep **Option C** as an optional future DST backend for Wasm-targeted services.

---

## 4. Draft `homun engine` Wire Protocol (Option A)

### 4.1 Transport & Framing

- **Control/Batch Channel**: Length-prefixed binary frames (for high-throughput tape batches) or newline-delimited JSON (NDJSON) for debuggability and rapid SDK prototyping, over `stdin`/`stdout` or local Unix domain socket / Windows named pipe.
- **Version Negotiation**: Every session starts with `protocol_version: 1` and explicit capability flags (`coverage_edges`, `cmplog`, `stateful_history`, `shrink_replay`).

### 4.2 Core Message Flows

```mermaid
sequenceDiagram
    participant SDK as Language SDK (Target Process)
    participant ENG as homun engine (Go Core)

    SDK->>ENG: InitSession { prop_id, seed, checks, mode, capabilities }
    ENG-->>SDK: SessionReady { session_id, batch_size }

    loop Exploration Loop
        ENG-->>SDK: NextBatch { batch_id, candidates: [ { id, raw_tape: []u64 } ] }
        Note over SDK: Execute candidates natively in-process.<br/>Record choices, spans, labels, cov edges, cmplog.
        SDK->>ENG: ReportBatch { batch_id, outcomes: [ ... ] }
    end

    Note over SDK,ENG: On first failure outcome
    SDK->>ENG: ShrinkStart { failing_outcome }
    loop Deterministic Shrink Loop
        ENG-->>SDK: ShrinkCandidate { candidate_id, raw_tape: []u64 }
        SDK->>ENG: ShrinkResult { candidate_id, status, actual_choices, spans }
    end
    ENG-->>SDK: ShrinkDone { replay_token: "v1:...", minimal_choices, trace_json }
```

### 4.3 Draft Request / Response Schemas

| Message | Direction | Key Fields |
| :--- | :---: | :--- |
| `InitSession` | SDK → Engine | `protocol_version`, `prop_id`, `seed`, `checks`, `max_draws`, `coverage_guided`, `swarm`, `frontier_tokens[]`, `capabilities[]` |
| `NextBatch` | Engine → SDK | `batch_id`, `candidates[{ id, seed_tape: []uint64, strategy }]` |
| `ReportBatch` | SDK → Engine | `batch_id`, `outcomes[{ id, status ("pass"\|"fail"\|"discard"), failure_msg, choices: [{v, max}], spans: [{start, end, label, flags}], labels[], novelty[], cov_edges: [{id, count}], cmplog: [{site, kind, op, a, b, sa, sb}] }]` |
| `ShrinkStart` | SDK → Engine | `failing_id`, `choices`, `spans`, `repeats`, `max_shrink_steps` |
| `ShrinkCandidate` | Engine → SDK | `candidate_id`, `seed_tape: []uint64` |
| `ShrinkResult` | SDK → Engine | `candidate_id`, `status`, `choices`, `spans`, `repeats`, `failure_msg` |
| `ShrinkDone` | Engine → SDK | `replay_token` (`v1:...`), `shrink_steps`, `minimal_choices`, `trace_json` |
| `VerifyHistory` | SDK → Engine | `consistency` (`"linearizable"\|"sequential"\|"causal"`), `ops[{ id, worker, call, ret, deps[], desc, state_transition }]` |
| `ExportTrace` | SDK → Engine | `format` (`"json"\|"svg"`), `history` / `dst_events` |

### 4.4 Latency & Throughput Analysis

- **Random / Coverage Exploration**: With `batch_size = 64..256`, a single IPC round-trip (~30–80 µs over stdio/Unix socket) amortizes to **~0.2–1.2 µs per test case** — negligible compared to typical stateful, parser, or distributed property execution times (10 µs–10 ms).
- **Choice Recording Overhead**: The SDK only needs to serialize full `choices`/`spans` on **interesting** outcomes (coverage/novelty breakthroughs, CmpLog progress, or failures). Non-interesting passing cases can return a compact `{ id, status: "pass" }` payload, keeping wire bandwidth minimal.
- **Shrinking**: Shrinking runs only when a bug is found (typically 50–1,000 candidates). At ~50 µs/RPC, 500 shrink steps add ~25 ms total wall-clock overhead.
- **In-Process Escape Hatch**: For micro-benchmarks requiring <1 µs per shrink step, the exact same protocol state machine can later be exposed via a C-ABI shared library (`libhomun_engine`) with zero protocol redesign.

---

## 5. Target Language Integration Notes

| Target Ecosystem | Idiomatic SDK Surface | Coverage & CmpLog Hook Source | Concurrency / DST Notes |
| :--- | :--- | :--- | :--- |
| **Rust** | `homun::check(\|t\| { let x = t.draw("x", gen::int_range(0, 100)); })` | LLVM `-C passes=sancov-module` (`__sanitizer_cov_trace_pc_guard` + `trace_cmp*`) | Strong synergy with `shuttle`/`madsim` and optional WASI DST (Option C). |
| **TypeScript / Node / Deno** | `homun.check((t) => { const x = t.draw("x", gen.intRange(0, 100)); })` | V8 Inspector precise coverage or Babel/SWC transform for edges + CmpLog | Async fake timers & virtual network adapters; `vitest`/`node:test` integration. |
| **Python** | `@homun.check(...) def prop(t): x = t.draw("x", gen.int_range(0, 100))` | Python 3.12+ `sys.monitoring` branch/line events + AST comparison hooks | `pytest` plugin; immediate external differential testing with `homun/oracle`. |
| **JVM (Java / Kotlin)** | `Homun.check { t -> val x = t.draw("x", Gen.intRange(0, 100)) }` | Bytecode instrumentation (ASM / JaCoCo-style edge + compare probes) | JUnit 5 extension; shares `HOMUN_TRACE_JSON` directly with `homun ui`. |

---

## 6. Phased Rollout Roadmap

### Phase 1: Polyglot-Ready Artifacts & Standalone CLI Verification (Lowest Risk)
- Document stable JSON schemas for `HOMUN_TRACE_JSON` and concurrent history verification.
- Add standalone CLI subcommands (e.g., `homun verify-history` / `homun render-svg`) so non-Go test suites can already use `homun`'s linearizability/sequential/causal checker and `homun ui` trace viewer without any SDK.
- Publish cross-language `homun/oracle` reference templates (Python, Node, Rust) demonstrating differential testing against Go implementations.

### Phase 2: `homun engine` Protocol & Reference Thin SDK
- Implement `homun engine` inside `cmd/homun` (keeping root `github.com/ironpark/homun` 100% stdlib-only and unaffected).
- Ship one reference thin SDK (Rust or TypeScript) covering core generators (`IntRange`, `Bool`, `String`, `Slice`, `OneOf`, `FlatMap`), stateful command execution, batched coverage/CmpLog reporting, and `v1:` replay token verification.
- Add cross-language replay conformance tests verifying that a `v1:` token produced in Go decodes and replays identically in the reference SDK (and vice versa).

### Phase 3: Coverage/CmpLog Bridges & Optional WASI DST
- Add native compiler/runtime coverage + CmpLog bridges (LLVM SanitizerCoverage for Rust, SWC/V8 for TypeScript) feeding directly into `homun engine`'s Redqueen mutator and edge frontier.
- Prototype WASI host adapters backed by `sim.Disk`, `sim.Network`, `sim.Clock`, and `sim.Rand` for heterogeneous multi-language deterministic simulations.

---

## 7. Open Questions & Non-Goals

### Non-Goals
- **Breaking Go root module purity**: Root `github.com/ironpark/homun` will never add third-party dependencies, cgo requirements, or non-Go runtime hooks.
- **Porting Go `-inject` AST overlays**: Go's `go test -overlay` mechanism is specific to the Go toolchain; other languages will use their native instrumentation mechanisms.
- **Breaking Choice-Tape `v1:` compatibility**: Multi-language protocol additions must preserve `v1:` Choice-Tape schema stability for all existing Go generators.

### Open Questions
1. **Wire Encoding**: Should Phase 2 start with NDJSON for debuggability and add a binary framed mode later, or standardize on a single length-prefixed binary framing from day one?
2. **Stateful Model Verification**: For `VerifyHistory`, should state-machine step transitions remain inside the SDK (sending opaque transition edges / model verdicts) or support a pluggable callback RPC during search?
3. **Distribution**: How should target SDK package managers (`crates.io`, `npm`, `PyPI`) resolve or bundle matching `homun` CLI/engine binaries across OS/arch targets?
4. **First Reference SDK**: Which target language (Rust vs TypeScript vs Python) provides the highest immediate value for cross-language differential and distributed testing?
