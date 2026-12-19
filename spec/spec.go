// Package spec provides compile-time-checked, zero-runtime-overhead declarations
// for `homun gen` in `*_test.go` files.
//
// Declarations live inside top-level blank functions (`func _` or `func _[T any]`),
// which are type-checked by the Go compiler and IDEs (enabling autocomplete and
// rename refactoring) but are never executed at runtime or included in coverage.
//
// Example:
//
//	//go:generate homun gen
//
//	func _(o *Order) {
//		spec.Struct(o)
//		spec.Len(&o.ID, 4, 16)
//		spec.Regex(&o.Email, `^[a-z]{3,10}@[a-z]{3,8}\.(com|io)$`)
//		spec.OneOf(&o.Tier, "FREE", "PRO", "ENTERPRISE")
//		spec.Custom(&o.CouponCode, genCouponCode)
//		spec.Range(&o.Timeout, time.Second, 30*time.Second)
//		spec.Range(spec.Elem(&o.Discount), 100, 10000)
//		spec.Ignore(&o.internalID)
//	}
package spec

import (
	"database/sql"
	"time"

	"github.com/ironpark/homun"
)

// Numeric constrains field types accepted by Range, Min, and Max.
// It includes all Go signed integer, unsigned integer, and floating-point
// underlying types (including time.Duration).
type Numeric interface {
	~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr |
		~float32 | ~float64
}

// Complex constrains field types accepted by ComplexRange.
type Complex interface {
	~complex64 | ~complex128
}

// OneOfValue constrains scalar field types accepted by OneOf.
type OneOfValue interface {
	~string |
		~int | ~int8 | ~int16 | ~int32 | ~int64 |
		~uint | ~uint8 | ~uint16 | ~uint32 | ~uint64 | ~uintptr
}

// StructOption configures a Struct or PtrStruct declaration.
type StructOption interface{ structOption() }

// StatefulOption configures a Stateful declaration.
type StatefulOption interface{ statefulOption() }

// Option configures either a Struct or Stateful declaration.
type Option interface {
	StructOption
	StatefulOption
}

// BundleSpec binds stateful interface method parameters to a named stateful.Bundle pool.
type BundleSpec struct{}

// Struct marks a top-level blank function `func _(x *T)` or `func _[P any](x *T[P])`
// as a struct generator specification for `homun gen`. It must be the first statement
// in the function body.
func Struct[T any](target *T, opts ...StructOption) {}

// PtrStruct marks a top-level blank function `func _(x *T)` or `func _[P any](x *T[P])`
// as a pointer-typed struct generator specification (`Gen() homun.Gen[*T]`) for `homun gen`.
// Unlike Struct, PtrStruct allocates via `new(T)` and assigns fields in place without
// copying T by value, allowing structs that embed no-copy locks or protobuf MessageState
// (provided lock fields are ignored or skipped via SkipUnexported). It must be the first
// statement in the function body.
func PtrStruct[T any](target *T, opts ...StructOption) {}

// Stateful marks a top-level blank function `func _(x I)` or `func _[P any](x I[P])`
// as a stateful suite specification for `homun gen`. It must be the first statement
// in the function body.
func Stateful[T any](target T, opts ...StatefulOption) {}

// Name overrides the generated identifier stem (e.g. `<Stem>Gens`, `Default<Stem>Gens`,
// `<Stem>Model`, `New<Stem>Suite`) to disambiguate colliding type names across packages.
func Name(stem string) Option { return nil }

// SkipUnexported opts in to zeroing inaccessible unexported fields when targeting
// an external lock-free plain-data struct from another package.
func SkipUnexported() StructOption { return nil }

// Elem unwraps a pointer field reference `&x.PtrField` so field constraints
// (Range, Min, Max, ComplexRange, TimeRange, Len, Regex, OneOf, Custom) apply to
// the pointee generated inside `gen.PtrOrNil(0.3, ...)`.
func Elem[T any](ptr **T) *T { return nil }

// NullElem unwraps a `sql.Null[T]` field reference `&x.NullField` so field constraints
// apply to the inner value generated inside `gen.SQLNull(0.3, ...)`.
func NullElem[T any](n *sql.Null[T]) *T { return nil }

// Ignore excludes a struct field from generation (leaving its zero value).
func Ignore[T any](field *T) {}

// Range sets closed [lo, hi] bounds on a numeric or time.Duration field.
// Both bounds must be compile-time Go constants.
func Range[T Numeric](field *T, lo, hi T) {}

// Min sets the closed lower bound on a numeric or time.Duration field.
func Min[T Numeric](field *T, lo T) {}

// Max sets the closed upper bound on a numeric or time.Duration field.
func Max[T Numeric](field *T, hi T) {}

// ComplexRange sets closed [minReal, maxReal] and [minImag, maxImag] bounds on a
// complex64 or complex128 field. All bounds must be finite compile-time constants.
func ComplexRange[T Complex](field *T, minReal, maxReal, minImag, maxImag float64) {}

// TimeRange sets closed [lo, hi] UTC bounds on a time.Time field using
// compile-time RFC3339 or YYYY-MM-DD string constants.
func TimeRange(field *time.Time, lo, hi string) {}

// TimeMin sets the closed UTC lower bound on a time.Time field (RFC3339 or YYYY-MM-DD).
func TimeMin(field *time.Time, lo string) {}

// TimeMax sets the closed UTC upper bound on a time.Time field (RFC3339 or YYYY-MM-DD).
func TimeMax(field *time.Time, hi string) {}

// Len sets closed [lo, hi] length bounds on a string, slice, or map field.
func Len[T any](field *T, lo, hi int) {}

// MinLen sets the minimum length bound on a string, slice, or map field.
func MinLen[T any](field *T, lo int) {}

// MaxLen sets the maximum length bound on a string, slice, or map field.
func MaxLen[T any](field *T, hi int) {}

// Regex constrains a string (or named string) field to strings matching pattern.
func Regex[S ~string](field *S, pattern string) {}

// OneOf constrains a string or integer field to a nonempty ordered set of constants.
func OneOf[T OneOfValue](field *T, values ...T) {}

// Custom binds a struct field to a zero-argument generator function `func() homun.Gen[T]`.
// The argument must be a package-level or imported function identifier (or explicit generic instantiation).
func Custom[T any](field *T, fn func() homun.Gen[T]) {}

// Skip excludes a stateful interface method from generation.
// The argument must be a method value on the spec receiver (e.g. `s.Close`).
func Skip(method any) {}

// CustomArgs marks a stateful interface method as requiring a custom argument generator
// (with an optional Prepare<Method> per-retry hook).
// The argument must be a method value on the spec receiver (e.g. `s.Put`).
func CustomArgs(method any) {}

// Bundle declares a stateful.Bundle resource pool inside a Stateful spec.
func Bundle(poolName string) BundleSpec { return BundleSpec{} }

// Bind strictly binds a method parameter (by parameter name, or positional `arg0`, `arg1`, ...
// after leading context.Context) to the receiver bundle pool.
func (BundleSpec) Bind(method any, param string) {}

// BindMixed binds a method parameter to the receiver bundle pool in mixed live+synthetic
// mode (`Bundle.GenOr`), equivalent to mixed handle generation with synthetic fallback.
func (BundleSpec) BindMixed(method any, param string) {}
