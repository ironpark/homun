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
// Regression replay test (paste token emitted on failure or via `homun replay -snippet=...`)
func TestParserRegression(t *testing.T) {
	homun.Replay(t, "v1:...", func(t *homun.T) {
		raw := t.Draw("raw", gen.Bytes(0, 64))
		_ = raw
	})
}
```

## Key Contracts
- **`homun.CheckDiff`**: Always set `DiffSpec.Clone` for slices, maps, or pointers (`Clone` runs **twice**, once per implementation) so mutations never corrupt drawn inputs or shrink comparisons. Emits distinct directional failure IDs (`diff:ref_err_only`, `diff:cand_err_only`, `diff:err_mismatch`, `diff:value_mismatch`) and classifies `diff:ok` / `diff:both_err`.
- **`homun.Replay`**: Signature is `homun.Replay(t *testing.T, encoded string, prop func(t *T), opts ...Option)`. Uses strict schema validation so generator layout drift fails explicitly instead of silently replaying wrong inputs.
- **`homun.Fuzz`**: Skips shrinking and corpus writes during active `-fuzz=...` runs (including `-fuzz=false`), and during regular `go test` shrinks failing seeds and persists strict-replay-verified `.replay` files when `HOMUN_SAVE_CORPUS=1` (outside `CI=true`). Committed `testdata/homun/*.replay` files are replayed automatically by `homun.Check` (not `homun.Fuzz`); share a matching `homun.WithPropID` across both.
- **`homun.SyncTest`**: Requires a `*testing.T` (panics inside `homun.Run`), preserves inner panic stacks/locations, caps deadlock shrinking (`homun:synctest:deadlock`) at `<= 32` evaluations, and safely drops bubble cleanups if `fn` itself deadlocks.
- **`homun.WithWorkers(n)` / `HOMUN_WORKERS`**: Runs deterministic multi-core `ModeCheck` workers (identical across parallel `n >= 2`, distinct PRNG stream from `n = 1`, bounded `<= 2*n` window). Properties must be concurrency-safe (no unsynchronized shared closure state or outer `*testing.T` calls); pin `homun.WithWorkers(1)` on tests touching shared state or global `sim.MountDisk`/`Bind*`.
