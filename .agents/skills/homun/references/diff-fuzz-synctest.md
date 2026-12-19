# homun Differential Testing, Fuzzing, `SyncTest` & Multi-Core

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

// Standalone virtual-time property with bubble-scoped t.Context(), t.TempDir(), t.TB() & homun.Advance
homun.Check(t, func(t *homun.T) {
	secs := t.Draw("secs", gen.IntRange(1, 3600))
	dir := t.TempDir() // iteration-scoped temp dir cleaned up via t.Cleanup
	homun.SyncTest(t, func(t *homun.T) {
		ctx := t.Context() // derived from synctest st.Context(), canceled before bubble cleanups
		assertHelper(t.TB(), dir) // reuse existing func(testing.TB) helpers without duplicating helperNoT()
		fmt.Fprintln(t.Output(), "virtual sleep", secs, dir)
		homun.Advance(time.Duration(secs) * time.Second) // settles via synctest.Sleep; no extra synctest.Wait() needed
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
- **`homun.CheckDiff`**: Always set `DiffSpec.Clone` for slices, maps, or pointers (`Clone` runs **twice**, once per implementation) so mutations never corrupt drawn inputs or shrink comparisons. Emits distinct directional failure IDs (`diff:ref_err_only`, `diff:cand_err_only`, `diff:err_mismatch`, `diff:value_mismatch`) and classifies `diff:ok` / `diff:both_err`.
- **`homun.Replay`**: Signature is `homun.Replay(t *testing.T, encoded string, prop func(t *T), opts ...Option)`. Uses strict schema validation so generator layout drift fails explicitly instead of silently replaying wrong inputs.
- **`homun.Fuzz`**: Skips shrinking and corpus writes during active `-fuzz=...` runs (including `-fuzz=false`), and during regular `go test` shrinks failing seeds and persists strict-replay-verified `.replay` files when `HOMUN_SAVE_CORPUS=1` (outside `CI=true`). Committed `testdata/homun/*.replay` files are replayed automatically by `homun.Check` (not `homun.Fuzz`); share a matching `homun.WithPropID` across both.
- **`homun.SyncTest` & `homun.Advance`**:
  - Requires a `*testing.T` (panics inside `homun.Run`), preserves inner panic stacks/locations, caps deadlock shrinking (`homun:synctest:deadlock`) at `<= 32` evaluations, and safely drops bubble cleanups if `fn` itself deadlocks.
  - Inside `homun.SyncTest`, the callback receives the same `*homun.T` (with bubble-scoped `t.Context()` and `t.Cleanup`), so `t.Draw`, `t.Sometimes`, `t.Cover`, and `t.Always` all work directly: call `t.Draw` sequentially from the bubble root goroutine; `t.Always` failures preserve Choice-Tape shrinking and `FailureID`s; `t.Sometimes` and `t.Cover` record into the iteration's coverage/stats normally.
  - `homun.Advance(d)` already settles the bubble via `synctest.Wait()` + `synctest.Sleep(d)` (`Advance(0)` settles without advancing virtual time), so calling an extra `synctest.Wait()` immediately after `Advance(d)` is unnecessary.
- **`homun.WithWorkers(n)` / `HOMUN_WORKERS`**: Runs deterministic multi-core `ModeCheck` workers (identical across parallel `n >= 2`, distinct PRNG stream from `n = 1`, bounded `<= 2*n` window). Pin `homun.WithWorkers(1)` **only** when needed:
  - **Needed**: shared mutable closure state, package-level globals/locks, global `sim.MountDisk`/`Bind*`.
  - **NOT needed**: pure properties, per-iteration `t.TempDir()`, isolated `homun.SyncTest`, read-only `sync.Once` fixtures.
