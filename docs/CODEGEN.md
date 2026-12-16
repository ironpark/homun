# homun — CLI & Static Code Generation (`cmd/homun`)

`cmd/homun` is an isolated nested Go module (`github.com/ironpark/homun/cmd/homun`) providing static code generation (`homun gen`), replay diagnostics (`homun replay`), corpus maintenance (`homun corpus`), and version reporting (`homun version`). Because it is a separate module, `golang.org/x/tools` never enters user application `go.mod` files.

```bash
go install github.com/ironpark/homun/cmd/homun@v0.4.0
```

(Release automation tags both `v0.4.0` and `cmd/homun/v0.4.0` on the same commit.)

---

## 1. `homun gen` — Production Zero-Leak Codegen

Generates `*_homun_test.go` files directly from production Go structs and interfaces via `go/packages` and `go/types`, with zero `homun` imports in production source files.

### 1.1 Flags

| Flag | Description |
| --- | --- |
| `-type=A,B` | Generate `<Type>Gens`, `Default<Type>Gens(...)`, and `.Gen()` for structs (including Go generics and sibling type alias chains) |
| `-stateful=IfaceA,IfaceB` | Generate `<Iface>Model`, `<Iface><Method>Args/Action`, and `New<Iface>Suite(...)` builder (including generic interfaces) |
| `-skip-methods=M1,I.M2` | Exclude specific interface methods from generated stateful suites |
| `-custom-args=M1,I.M2` | Allow non-primitive/single-use parameters (e.g., `io.Reader`, `func(...)`) by requiring a user-supplied arg generator and exposing optional `Prepare<Method>` per-retry hooks |
| `-out=<file>` | Output path (default: `<first_type>_homun_test.go`) |
| `-pkg=<name>` | Output package name (validated Go identifier; supports `_test` external test packages) |
| `-dir=<dir>` | Target package directory (default: `.`) |
| `-tags=<tags>` | Build tags passed via `BuildFlags` during both load and type-check, and emitted as `//go:build` header (validated via `go/build/constraint`) |
| `-check` | CI drift check: exits 1 if the existing generated file is missing or differs |

### 1.2 Supported Types & Struct Tags

- **Built-in stdlib mappings**: `time.Time`, `time.Duration`, `uuid.UUID`, `net/netip.Addr` (`gen.IPAddr()`), `net/netip.Prefix` (`gen.IPPrefix()`), `net/netip.AddrPort` (`gen.AddrPort()`), fixed-length arrays (`[N]T` up to `1024`), named slices/maps/primitives, pointers, slices, maps, generic structs (`Page[T]`, `Pair[K, V]`), generic type aliases (`BoxAlias[T] = Box[T]`), concrete aliases to instantiated generics (`ConcretePair = Pair[int, string]`), and multi-hop sibling alias chains (`Chain = ItemAlias = Item`).
- **Cycle detection**: Active DFS across structs, containers, and sibling aliases rejects direct and mutual recursive cycles (`A -> *B -> *A`) with actionable errors pointing to `homun:"custom=<fn>"` or `homun:"-"`.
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
- `homun version`: Reports ldflags-injected release version, falling back to `debug.ReadBuildInfo().Main.Version` (for `go install ...@vX.Y.Z`) and finally `"dev"`.
