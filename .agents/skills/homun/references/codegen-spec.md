# homun Static Code Generation (`homun gen` + `homun/spec`)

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

func _(m *pbMsg) {
	spec.PtrStruct(m, spec.SkipUnexported()) // emits Gen() homun.Gen[*pbMsg] via new(pbMsg)
}

func _(s SessionStore) {
	spec.Stateful(s)
	spec.Skip(s.Close)
	spec.CustomArgs(s.Upload) // emits PrepareUpload per-retry hook
	sessions := spec.Bundle("Sessions")
	sessions.Bind(s.Get, "id")         // strict: omits WithGetArgs at compile time
	sessions.BindMixed(s.Revoke, "id") // mixed Bundle.GenOr (WithRevokeMixedProb, WithRevokeUnboundArgs)
}
```

## CLI Flags & Outputs
- **CLI flags**: `-dir=<dir>` (default `.`), `-tags=<tags>` (build tags passed to `go/packages` and emitted as `//go:build`), `-check` (CI drift & orphan check).
- **Outputs**: Auto-discovers `homun/spec` declarations in `*_test.go` and writes fixed `gen_homun_test.go` (in-package) / `ext_gen_homun_test.go` (external `_test` package). Orphaned outputs fail loudly in both write and `-check` modes. Platform-suffixed spec files (e.g., `*_darwin_test.go`) are rejected on every host so generated code never drifts by OS/arch.

## Struct Specs (`spec.Struct` & `spec.PtrStruct`)
- Generates `<Stem>Gens` + `Default<Stem>Gens(...)` (supports generic structs like `Page[T]`, concrete generic instantiations like `func _(p *Page[int]) { spec.Struct(p, spec.Name("IntPage")) }`, multiple explicitly named variants via `spec.Name("...")`, guarded self-recursive structs via `gen.Recursive` + `MaxDepth`, guarded non-generic mutually recursive structs like `Expr <-> CallExpr`, `[N]T` arrays, `complex64`/`complex128`, stdlib domain types including `netip.*`, `sql.Null*`, `*big.Int`/`*big.Rat`, `url.URL`/`Values`, `http.Header`/`Cookie`, `mail.Address`, `net.IP`/`IPNet`/`HardwareAddr`, `fs.FileMode`, `*time.Location`, type aliases, and lock-bearing `copylocks` rejection).
- `spec.PtrStruct(x, opts...)` emits `Gen() homun.Gen[*T]` allocating `new(T)` in place (eliminating whole-struct `copylocks` for protobuf `*pb.Order` + `spec.SkipUnexported()` while still checking per-field locks; recursive/sibling `*T` fields emit `gen.OrNil(0.3, ...)`).
- Rules: `Ignore`, `Range`/`Min`/`Max` (numeric + `time.Duration`), `ComplexRange`, `TimeRange`/`TimeMin`/`TimeMax` (RFC3339/`YYYY-MM-DD` UTC), `Len`/`MinLen`/`MaxLen`, `Regex`, `OneOf` (string/int/uint/`time.Duration`), `Custom` (package-level/imported func, inferred/explicit generic helpers), `Elem` (`*T`), `NullElem` (`sql.Null[T]`).

## Stateful Specs (`spec.Stateful`)
- Generates `<Stem>Model`, `<Stem><Method>Args`, `<Stem><Method>ArgsGens`, `Default<Stem><Method>ArgsGens(...)`, and `New<Stem>Suite` (supports generic interfaces with `WithClone<T>`/`NoClone<T>`).
- Rules: `spec.Skip(s.M)`, `spec.CustomArgs(s.M)` (adds `Prepare<M>` per-retry hook), `pool := spec.Bundle("Pool")` + `pool.Bind(s.M, "param")` / `pool.BindMixed(s.M, "param")` (rejects non-value-comparable handle types; preserves pointer `==` identity; `BindMixed` emits `With<M>MixedProb` and `With<M>UnboundArgs`; bundle-bound methods omit `With<M>Args` at compile time so conflicting overrides cannot compile).

## Common Pitfalls
- Always take a pointer parameter for structs (`func _(o *Order)` — value receiver `Order` is rejected) and value interface parameter for stateful (`func _(s Store)`).
- Always assign `pool := spec.Bundle("Name")` to a local variable before calling `pool.Bind(...)` / `pool.BindMixed(...)` (direct chaining `spec.Bundle("Name").Bind(...)` is rejected).
- Never reference generated `Default<Type>Gens()` inside a `func _` spec body (breaks Pass 1 bootstrap); put composition inside a named helper function and reference it via `spec.Custom(&o.F, myHelper)`.
- Zero-argument stdlib string domain generators (`gen.Email`, `gen.HTTPMethod`, `gen.URL`) can be passed directly to `spec.Custom(&o.Email, gen.Email)` (or `spec.Custom(spec.Elem(&o.OptEmail), gen.Email)`).
