# homun — CLI & Static Code Generation (`cmd/homun`)

`cmd/homun` is an isolated nested Go module (`github.com/ironpark/homun/cmd/homun`) providing static code generation (`homun gen`), replay diagnostics (`homun replay`), corpus maintenance (`homun corpus`), an interactive GPU trace inspector (`homun ui`), and version reporting (`homun version`). Because it is a separate module, neither `golang.org/x/tools` nor `github.com/ironpark/ggui` ever enters user application `go.mod` files.

```bash
go install github.com/ironpark/homun/cmd/homun@latest
```

(Release automation tags both `vX.Y.Z` and `cmd/homun/vX.Y.Z` on the same commit.)

---

## 1. `homun gen` — Production Zero-Leak Codegen

Generates `*_homun_test.go` files directly from production Go structs and interfaces via `go/packages` and `go/types`, with zero `homun` imports in production source files.

### 1.1 Flags

| Flag | Description |
| --- | --- |
| `-type=A,B` | Generate `<Type>Gens`, `Default<Type>Gens(...)`, and `.Gen()` for structs (including Go generics and sibling type alias chains) |
| `-stateful=IfaceA,IfaceB` | Generate `<Iface>Model`, `<Iface><Method>Args/ArgsGens/Action`, and `New<Iface>Suite(...)` builder (including generic interfaces) |
| `-bundle=Pool:Method.param[?],...` | Bind stateful method parameters to a `stateful.Bundle[T]` resource pool on `<Iface>Model` (repeatable or `;`-separated; append `?` for mixed live+synthetic `Bundle.GenOr`) |
| `-skip-methods=M1,I.M2` | Exclude specific interface methods from generated stateful suites |
| `-custom-args=M1,I.M2` | Allow non-primitive/single-use parameters (e.g., `io.Reader`, `func(...)`) by requiring a user-supplied arg generator and exposing optional `Prepare<Method>` per-retry hooks |
| `-out=<file>` | Output path (default: `<first_type>_homun_test.go`) |
| `-pkg=<name>` | Output package name (validated Go identifier; supports `_test` external test packages) |
| `-dir=<dir>` | Target package directory (default: `.`) |
| `-tags=<tags>` | Build tags passed via `BuildFlags` during both load and type-check, and emitted as `//go:build` header (validated via `go/build/constraint`) |
| `-check` | CI drift check: exits 1 if the existing generated file is missing or differs |

### 1.2 Supported Types & Struct Tags

- **Built-in stdlib mappings**: `time.Time`, `time.Duration`, `uuid.UUID`, `net/netip.Addr` (`gen.IPAddr()`), `net/netip.Prefix` (`gen.IPPrefix()`), `net/netip.AddrPort` (`gen.AddrPort()`), fixed-length arrays (`[N]T` up to `1024`), named slices/maps/primitives, pointers, slices, maps, generic structs (`Page[T]`, `Pair[K, V]`), generic type aliases (`BoxAlias[T] = Box[T]`), concrete aliases to instantiated generics (`ConcretePair = Pair[int, string]`), and multi-hop sibling alias chains (`Chain = ItemAlias = Item`).
- **Cycle detection, self-recursive & mutually recursive structs**:
  - **Direct self-recursive structs** whose self-references are guarded by terminable containers (`*Node`, `[]Node` / `map[K]*Node` with `min_len=0`, `[N]*Node`, uniform generic `Tree[T]`, and concrete instantiated aliases such as `type IntTree = Tree[int]`) are generated automatically using `gen.Recursive(g.MaxDepth, base, extend)` (default `MaxDepth: 4`, falling back to `RecursiveMaxDepth` if a `MaxDepth` field already exists, and exposing each recursive field as `func(homun.Gen[S]) homun.Gen[FieldType]` for customization).
  - **Guarded mutually recursive structs** (`Expr <-> CallExpr`, 3-way cycles `A -> B -> C -> A`) among non-generic sibling `-type` targets are detected via Tarjan's SCC analysis and generated using shared depth-bounded helpers with `s.Node(...)` spans, configurable `MaxDepth` (default `4`), eager `nil` hook checks, and guaranteed all-zero tape termination. Note: field overrides on a root `<A>Gens` propagate across direct `A -> A` links, while cross-type hops (`A -> B`) instantiate `Default<B>Gens()` unless customized via the peer field hook on `<A>Gens`. Structs with multiple recursive slice/map fields should set explicit `homun:"max_len=2"` or `3` tags to avoid wide branching fan-out.
  - Non-terminable `min_len > 0` recursive containers, unguarded value cycles (`A{B B}; B{A *A}`), non-uniform generic recursion (`Weird[T]` referencing `*Weird[int]`), and generic mutual cycles are rejected with actionable errors pointing to `homun:"custom=<fn>"` or `homun:"-"`.
- **Struct tags (`homun:"..."`)**:
  - `-` — ignore field (leaves zero value)
  - `min=<v>`, `max=<v>` — closed numeric, `time.Duration`, or `time.Time` (RFC3339 / `YYYY-MM-DD` UTC) bounds
  - `min_len=<n>`, `max_len=<n>` — string, slice, or map length bounds
  - `regex=<pattern>` — `gen.StringRegex` (inside backtick tags use `\\d`; regex nesting `{m,n}`, `[...]`, `(...)` applies only inside `regex=` segments so `oneof=a[|b` parses cleanly)
  - `oneof=A|B|C` — `gen.OneOf` over strings or integers (including named types)
  - `custom=<fn>` — calls local `fn() homun.Gen[FieldType]`
  - **Strict tag diagnostics**: `LookupHomunStructTag` scans Go struct tag grammar so unrelated keys (`myhomun:"\d+"`) and quoted text (`json:"ends homun:"`) are ignored while malformed `homun:"..."` tags (including `json:"a"homun:"\d+"` and `broken homun:"min=6,max=7"`) fail loudly instead of silently falling back to defaults.

### 1.3 Generated Stateful Suites (`-stateful`)

Each `<Iface>SuiteBuilder` provides:
- `MaxSteps(n)`, `CloseSUT(fn)`, `CheckInvariant(fn)`, `AfterStep(fn func(*homun.T, <Iface>, M))`
- Per-method `With<M>Args`, `Pre<M>`, `Weight<M>`, and (for `-custom-args`) `Prepare<M>`
- Deep argument cloning for mutable slice/map/pointer/struct parameters (bounded recursion depth `<= 8`, rejecting deeper mutable nesting explicitly), plus `WithClone<T>` / `NoClone<T>` guards and runtime `reflect.TypeFor[T]()` immutability verification for generic type parameters (`time.Time`, `netip.Addr`, `netip.Prefix`, `netip.AddrPort` recognized as immutable; `sync`/`sync/atomic` and `Lock`/`Unlock` no-copy structs rejected).
- `Config()` for `stateful.Run` and `ParallelConfig(clone)` for `stateful.RunParallel`.

#### Per-Method `ArgsGens` Customization (Zero Schema Drift)

For every generated stateful method with at least one non-`context.Context` parameter (excluding `-skip-methods` and `-custom-args`), `homun gen` unconditionally emits:
- `type <Iface><Method>ArgsGens struct { ... }` with one `homun.Gen[<ParamType>]` field per parameter (if a parameter is named `gen`, `<Iface><Method>Args.Gen` is preserved while the `ArgsGens` field escapes to `Gen2` so it never collides with the `.Gen()` method)
- `Default<Iface><Method>ArgsGens(...) <Iface><Method>ArgsGens` (for generic interfaces, accepting the same `gen<TP> homun.Gen[<TP>]` parameters in declaration order as `New<Iface>Suite`)
- `(<Iface><Method>ArgsGens).Gen() homun.Gen[<Iface><Method>Args]` drawing fields in exact parameter declaration order

`New<Iface>Suite` uses `Default<Iface><Method>ArgsGens(...).Gen()` for default method argument generation, preserving identical choice order, bounds, and spans (zero schema drift). Inside `With<Method>Args` (for methods not bound via `-bundle`), you can override a single parameter — or mix live `Bundle.GenOr(...)` handles with synthetic IDs — while keeping defaults for every other parameter:

```go
// When Touch is NOT listed in -bundle (e.g. to mix live and synthetic IDs):
suite.WithTouchArgs(func(m sessionModel) homun.Gen[SessionStoreTouchArgs] {
	g := DefaultSessionStoreTouchArgsGens()
	g.Id = m.Sessions.GenOr(0.8, gen.StringAlphaNum(4, 12).Map(func(s string) SessionID { return SessionID(s) }))
	return g.Gen()
})
```

#### Explicit Strict Resource Bundles (`-bundle`)

Pass `-bundle=<Pool>:<sel1>,<sel2>,...` alongside `-stateful` to wire dynamic `stateful.Bundle[T]` resource pools directly into generated suites (see [`examples/codegen/`](../examples/codegen/) for the `SessionStore` example):

```bash
homun gen -stateful=SessionStore \
  -bundle=Sessions:Get.id,Touch.id,Revoke.id \
  -out=session_homun_test.go
```

- **Multiple pools**: Repeat `-bundle` (`-bundle=A:M1.x -bundle=B:M2.y`) or separate pools with `;` (`-bundle='A:M1.x;B:M2.y'`). Commas `,` separate `Method.param` selectors inside a single pool.
- **Selector syntax**: With one `-stateful` target, `<Method>.<param>` and `<Iface>.<Method>.<param>` are both accepted; with multiple `-stateful` targets, `<Iface>.<Method>.<param>` is required. All selectors in a pool must target the same interface. Unnamed parameters use `arg0`, `arg1`, ... (`_` is rejected explicitly; if an unnamed parameter's fallback `argN` collides with an explicit parameter named `argN` on the same method, `-bundle` rejects the ambiguous selector).
- **Compile-time model wiring**: Emits `Bundle<ExportedPool>(m M) stateful.Bundle[T]` on `<Iface>Model`, turning missing pool wiring into a compile error.
- **All-or-nothing empty-pool sentinel**: For methods with one or more bound parameters (including multi-parameter methods such as `Transfer(from, to, amount)`), if *any* bound pool is `.Empty()`, the generated generator consumes a single `DrawUint64(0)` sentinel, skips drawing all remaining parameters, formats as `"<empty bundle>"`, and returns `Pre(m) == false`. When non-empty, parameters are drawn in declaration order (with replacement when two parameters share a pool) and `Pre(m)` verifies `Bundle<Pool>(m).Contains(...)` for every bound parameter before running any custom `Pre<Method>`.
- **Handle identity preservation**: Bound pointer/opaque handles (and matching-type non-error producer return values on the same interface) are passed without deep-cloning so pointer `==` identity is preserved between `Bundle.Add`, `Pre`, and `Invoke`.
- **Safe value-comparable ID constraint**: All parameters bound to a pool must have identical types after resolving type aliases (`types.Unalias`). Because Go's `comparable` allows interfaces (`any`, `struct{ V any }`), channels, and floats (`float64` / `NaN`) that are unsuitable or can panic on runtime `==` in `Bundle.Add`/`Contains`, `homun gen` rejects interfaces, floats, complex numbers, channels, slices, maps, funcs, and structs/arrays (including nested generic instantiations such as `Box[Box[float64]]`) recursively containing them — statically at generation time for concrete types, and both statically (`types.Comparable`) and at `SuiteBuilder.Validate()` runtime (`reflect.TypeFor[P]()`) for generic type parameters.
- **Mixed live+synthetic handles (`?` suffix)**: Append `?` to any parameter selector (e.g., `-bundle=Sessions:Get.id?,Copy.from,Copy.to?`) to draw that parameter via `Bundle.GenOr(prob, fallback)` instead of strict `Bundle.Gen()`. Mixed (`?`) parameters do not block on an empty bundle and do not enforce `Bundle.Contains` in `Pre`, letting `Get`/`Delete` exercise both live handles and synthetic 404/miss paths automatically. `homun gen` emits `With<Method>MixedProb(p float64)` (default `0.75`, validated in `[0, 1]` by `Validate()`) and `With<Method>UnboundArgs(fn func(M, *<Iface><Method>ArgsGens))` so you can customize the synthetic fallback generator (while edits to strict bound fields remain ignored).
- **Strict conflict checks & `With<Method>UnboundArgs`**: Rejects `-bundle` without `-stateful`, invalid pool identifiers, duplicate pool names or `<Iface>Model` method collisions, variadic methods, leading `context.Context` params, duplicate `(Iface, Method, param)` bindings (regardless of `?`), and methods already listed in `-skip-methods` or `-custom-args`. Calling `With<Method>Args` on a `-bundle`-bound method fails `Validate()`. For `-bundle`-bound methods that also have unbound or `?` mixed parameters (e.g., `Touch(ctx, id, ttl)` or `Get(id?)`), use the generated `With<Method>UnboundArgs(fn func(M, *<Iface><Method>ArgsGens))` hook (automatically escaped to `With<Method>UnboundArgs2` if another interface method already claims that name).

### 1.4 Pre-Write Safety & Overwrite Guards

- **In-memory type-check**: Before writing to disk, `validateGeneratedWithTypes` loads the target package with an in-memory overlay containing the freshly formatted output and verifies zero type errors (excluding existing generated output from the initial load so regenerating non-test `.go` files never self-collides).
- **Overwrite guard**: Uses `os.Lstat` before reading any existing `-out` file (refusing symlinks, FIFOs, directories, and unreadable files) and refuses to overwrite any existing file that does not begin with the `homun gen` header (allowing leading `//go:build` lines). Writes atomically via temp file + rename.

---

## 2. `homun replay` — Failure Diagnostics & Execution

```bash
homun replay <token-or-file>                                  # Inspect metadata & decoded choice values
homun replay -snippet=TestSortRegression <token-or-file>      # Emit copy-pasteable Go regression test
homun replay -run='^TestMyProp$' [-pkg=./...] <token-or-file> # Execute isolated strict replay via go test
```

- **Safe file input (`open_unix.go` / `open_other.go`)**: Uses `os.Lstat` + `O_NOFOLLOW | O_NONBLOCK` (Unix) + `f.Stat()` / `os.SameFile` verification + `4 MiB` bounded `io.LimitReader`, preventing symlink traversal, TOCTOU swaps, and FIFO blocking.
- **Arbitrary token inspection**: Inspects valid `v1:` tokens up to `4 MiB` (not artificially capped at default `100,000` draws), rejecting truncated/overflowing uvarints and trailing bytes.
- **Isolated `-run` execution**:
  - Strips inherited `HOMUN_*` environment variables (preserving `HOMUN_MAX_DRAWS`) so `HOMUN_CORPUS_PRUNE`, `HOMUN_CHECKS`, `HOMUN_SEED`, or `HOMUN_SAVE_CORPUS` cannot hijack replay.
  - Passes a private temporary `HOMUN_REPLAY_EVENTS` file and verifies that a property executed strict replay via `HOMUN_REPLAY` with the exact SHA-256 digest of the requested token. Multi-package `-pkg=./...` runs containing `[no test files]` sibling packages succeed when the target replays, while non-matching `-run` patterns, mismatched `PropHash`, or hardcoded `homun.Replay` tests with a different payload fail loudly.

---

## 3. `homun corpus` & `homun version`

- `homun corpus list [-dir=testdata/homun]`: Lists committed `.replay` entries, distinguishing valid `v1`, corrupt `v1`, unsupported versions (`v2+`), foreign files, and symlinks.
- `homun corpus prune [-dir=testdata/homun] [-dry-run]`: Safely removes only confirmed corrupt `v1` files and duplicate tokens inside `os.Root` confinement (preserving `v2+`, foreign files, symlinks, and pre-existing empty directories).
- `homun corpus prune -stale [-pkg=./...] [-dry-run]`: Runs `go test` with `HOMUN_CORPUS_PRUNE`, aggregates cross-subtest structured events after the test run completes, and deletes only entries confirmed stale by every executed property that touched them.
- `homun ui [trace.json]` (`-dir=testdata/homun`, `-theme=dark|light`): Launches the GPU-accelerated interactive visual trace inspector (`ggui`, `CGO_ENABLED=0`) with three tabs — **DST Sequence** (causal message arcs + live cluster topology), **Linearize Timeline** (`BestPrefix` playback + `Blocked` quick-jumps), and **Corpus Explorer** (`v1:` token anatomy & replay copy). Export traces from any failing parallel or DST test with `HOMUN_TRACE_JSON=1` (or `HOMUN_TRACE_JSON=/path/to/trace.json`).
- `homun version`: Reports ldflags-injected release version, falling back to `debug.ReadBuildInfo().Main.Version` (for `go install ...@vX.Y.Z`) and finally `"dev"`.
