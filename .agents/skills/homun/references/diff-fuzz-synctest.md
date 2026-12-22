# homun Differential Testing, Fixtures, `Exhaust`, Fuzzing, `SyncTest` & Multi-Core

```go
// Differential testing (double-clone isolation + Cloner[In] auto-detection + path-level diff)
homun.CheckDiff(t, homun.DiffSpec[[]byte, Parsed]{
	Gen:       gen.Bytes(0, 64),
	Clone:     slices.Clone[[]byte], // Optional if In implements homun.Cloner[In] (Clone() In)
	Reference: parseSlow,
	Candidate: parseFast,
	Equal:     func(ref, cand Parsed) bool { return ref == cand },
	// Optional EqualErr: nil defaults to error-presence parity (infra errors like oracle:crash/timeout always fail)
	// Optional FormatDiff: custom domain-specific diff replacing valfmt.Diff when non-empty
})

// Fixture-backed differential testing + persistent stdlib external process oracle (github.com/ironpark/homun/oracle)
homun.CheckDiffWithFixture(t,
	oracle.Fixture[Req, Resp](oracle.ProcessConfig{
		Command:     "python3",
		Args:        []string{"spec_oracle.py"},
		CallTimeout: 5 * time.Second,
	}),
	homun.DiffFixtureSpec[*oracle.Process[Req, Resp], Req, Resp]{
		Gen:       reqGen,
		Reference: func(p *oracle.Process[Req, Resp], in Req) (Resp, error) { return p.Call(in) },
		Candidate: func(_ *oracle.Process[Req, Resp], in Req) (Resp, error) { return runCandidate(in) },
		Equal:     func(ref, cand Resp) bool { return ref == cand },
	},
	homun.WithWorkers(4),
)

// Expensive per-worker fixture (scales across WithWorkers(n) without pinning WithWorkers(1))
homun.CheckWithFixture(t,
	func(tb testing.TB) (*DB, func()) {
		db := openTempDB(tb.TempDir()) // avoid tb.Fatal/FailNow here under WithWorkers(n > 1)
		return db, func() { _ = db.Close() }
	},
	func(t *homun.T, db *DB) {
		k := t.Draw("k", gen.StringAlphaNum(1, 8))
		_ = db.Ping(k)
	},
)

// Exhaustive lexicographic enumeration for tiny finite domains (or 0-draw properties)
homun.Exhaust(t, func(t *homun.T) {
	a := t.Draw("a", gen.Bool())
	b := t.Draw("b", gen.IntRange(0, 2))
	_ = a && b >= 0
})

// Native Go fuzzing + regression corpus sharing via matching WithPropID
func FuzzParser(f *testing.F) {
	homun.Fuzz(f, func(t *homun.T) {
		raw := t.Draw("raw", gen.Bytes(0, 64))
		// ...
	}, homun.WithPropID("parser_roundtrip"))
}

// Standalone virtual-time property with bubble-scoped t.Context(), t.TempDir(), t.TB() & Settle/Advance/AdvanceUntil
homun.Check(t, func(t *homun.T) {
	secs := t.Draw("secs", gen.IntRange(1, 3600))
	dir := t.TempDir() // iteration-scoped temp dir cleaned up via t.Cleanup
	homun.SyncTest(t, func(t *homun.T) {
		ctx := t.Context() // derived from synctest st.Context(), canceled before bubble cleanups
		assertHelper(t.TB(), dir) // reuse existing func(testing.TB) helpers without duplicating helperNoT()
		fmt.Fprintln(t.Output(), "virtual sleep", secs, dir)
		homun.Settle() // alias for Advance(0): wait for bubble quiescence without advancing time
		homun.Advance(time.Duration(secs) * time.Second) // settles via synctest.Sleep
		homun.AdvanceUntil(time.Now().Add(time.Minute))  // settles and sleeps until target if in future
		_ = ctx
	})
})
// Regression replay test (paste token emitted on failure or via `homun replay -snippet=...`)
func TestParserRegression(t *testing.T) {
	homun.Replay(t, "v1:...", func(t *homun.T) {
		raw := t.Draw("raw", gen.Bytes(0, 64))
		_ = raw
	})
}
```

## Key Contracts
- **`t.TB()` adapter**: Pass `t.TB()` to existing `func(testing.TB)` test helpers inside `homun.Check`, `homun.Fuzz`, `homun.Replay`, or `homun.SyncTest` instead of writing duplicated `helper(testing.TB)` / `helperNoT()` variants. `Error*`/`Fatal*`/`Fail*`/`Log*`/`Skip*`/`Cleanup`/`Helper`/`Context`/`TempDir` all route to `*homun.T` (preserving shrinking and bubble scoping); process-wide mutators (`Setenv`, `Chdir`, `ArtifactDir`) panic cleanly.
- **`homun.CheckDiff`, `CheckDiffWithFixture`, `RunDiffWithFixture` & `homun/oracle`**: Always isolate mutable inputs (`[]T`, `map`, pointers) so mutations never corrupt drawn inputs or shrink comparisons. When `DiffSpec.Clone == nil`, `DiffProperty` automatically detects types implementing `homun.Cloner[In]` (`Clone() In`, safely skipping nil pointers/interfaces) and clones **twice** (once for `Reference`, once for `Candidate`); pass explicit `Clone` for other mutable types. Use `DiffSpec.FormatDiff` for domain-aware mismatch diffs (panic-safe, falls back to `valfmt.Diff`). Emits distinct directional failure IDs (`diff:ref_err_only`, `diff:cand_err_only`, `diff:err_mismatch`, `diff:value_mismatch`) and classifies `diff:ok` / `diff:both_err`. Pair `CheckDiffWithFixture` / `RunDiffWithFixture` with `github.com/ironpark/homun/oracle` (`oracle.Start`, `oracle.Fixture`, `oracle.RunFixture`, `Process[Req, Resp]`) to drive persistent per-worker JSONL external subprocesses (Python/Rust/C++ reference specs) with per-call timeouts, bounded stderr capture, lazy auto-restart, and distinct `oracle:timeout`/`oracle:crash`/`oracle:decode`/`oracle:encode`/`oracle:closed` infrastructure failure IDs that are never masked as `diff:both_err`.
- **`homun.CheckWithFixture` & `homun.RunWithFixture`**: Manages a per-worker fixture lifecycle across the full `Check`/`Run` pipeline (replay, corpus, shrinking, `WithWorkers`, `WithSwarm`, `WithCoverageGuided`, `WithStrictCoverage`, `WithPropID`). Under sequential execution (`WithWorkers(1)`, replay, targeting handoff), `setup` runs lazily at most once and its cleanup runs on exit; under `WithWorkers(n > 1)`, each worker invokes `setup(tb)` once, reuses its private fixture `F` across attempts, and defers cleanup on worker exit (parallel shrinking likewise allocates a shared pool of `n` isolated worker fixtures reused across collected failures). **Important**: because `setup` runs on worker goroutines under `WithWorkers(n > 1)`, **never call `tb.Fatal` / `tb.FailNow`** inside `setup` (Go's `testing` package forbids `FailNow` on non-test goroutines) — panic on setup failure and use goroutine-safe helpers (`tb.TempDir()`, `tb.Helper()`).
- **`homun.Exhaust` & `homun.RunExhaust`**: Deterministically enumerates the entire finite Choice-Tape decision tree in lexicographic order (0-draw properties run exactly `1×` without dummy `gen.Const(struct{}{})`). Discarded paths (`t.Assume` / `.Filter`) prune unevaluated subtrees immediately.
  - **Budget & failure modes**: Caps evaluated cases (`Cases + Discards`) at **1024** by default (or `n` via `homun.WithChecks(n)` / `HOMUN_CHECKS`). Exceeding the cap or hitting `WithMaxDraws` fails loudly (`Truncated == true`, `Exhausted == false`, `FailureSig == "truncated"`); if every finite path is discarded (`Cases == 0 && Discards > 0`), fails with `all_discarded`. Evaluates `Cover`, `Always`, `Sometimes`, `WithExpectReached`, and `WithStrictCoverage()` over the completed domain; honors `HOMUN_REPLAY` and emits `v1:` replay tokens on failure.
  - **Avoid rejection-based generators**: Do not pair `Exhaust` with unbounded rejection generators such as `gen.DistinctPair` (prefer `gen.DistinctIndexPair(n)`, `gen.Sample`, `gen.Excluding`, or `FlatMap`).
- **Default `WithPropID` behavior**: Single-`Check` (or single-`Exhaust`) top-level tests automatically default to `t.Name()` and do **not** need manual `WithPropID`. Only set `homun.WithPropID("stable_id")` when a single test invokes `Check` multiple times (otherwise homun logs a one-time note and uses ordinal IDs) or when sharing `testdata/homun/*.replay` corpora with `homun.Fuzz`.
- **`homun.Replay`**: Signature is `homun.Replay(t *testing.T, encoded string, prop func(t *T), opts ...Option)`. Uses strict schema validation so generator layout drift fails explicitly instead of silently replaying wrong inputs.
- **`homun.Fuzz`**: Skips shrinking and corpus writes during active `-fuzz=...` runs (including `-fuzz=false`), and during regular `go test` shrinks failing seeds and persists strict-replay-verified `.replay` files when `HOMUN_SAVE_CORPUS=1` (outside `CI=true`). Committed `testdata/homun/*.replay` files are replayed automatically by `homun.Check` (not `homun.Fuzz`); share a matching `homun.WithPropID` across both.
- **`homun.SyncTest`, `homun.Advance`, `homun.Settle` & `homun.AdvanceUntil`**:
  - Requires a `*testing.T` (panics inside `homun.Run`), preserves inner panic stacks/locations, caps deadlock shrinking (`homun:synctest:deadlock`) at `<= 32` evaluations, and safely drops bubble cleanups if `fn` itself deadlocks.
  - Inside `homun.SyncTest`, the callback receives the same `*homun.T` (with bubble-scoped `t.Context()` and `t.Cleanup`), so `t.Draw`, `t.Sometimes`, `t.Cover`, and `t.Always` all work directly: call `t.Draw` sequentially from the bubble root goroutine; `t.Always` failures preserve Choice-Tape shrinking and `FailureID`s; `t.Sometimes` and `t.Cover` record into the iteration's coverage/stats normally.
  - `homun.Advance(d)` settles via `synctest.Wait()` + `synctest.Sleep(d)`, `homun.Settle()` waits for quiescence without advancing time (self-documenting alias for `Advance(0)`), and `homun.AdvanceUntil(target)` settles and sleeps `target.Sub(time.Now())` if `target` is in the future. All three share the same **single-goroutine bubble contract** (`synctest.Wait` panics if called concurrently or outside a bubble).
- **`homun.WithWorkers(n)` / `HOMUN_WORKERS`**: Runs deterministic multi-core `ModeCheck` workers (identical across parallel `n >= 2`, distinct PRNG stream from `n = 1`, bounded `<= 2*n` window). Pin `homun.WithWorkers(1)` **only** when needed:
  - **Needed**: shared mutable closure state, package-level globals/locks, global `sim.MountDisk`/`Bind*`.
  - **NOT needed**: pure properties, per-iteration `t.TempDir()`, isolated `homun.SyncTest`, read-only `sync.Once` fixtures, or expensive per-worker fixtures (use `homun.CheckWithFixture`).
