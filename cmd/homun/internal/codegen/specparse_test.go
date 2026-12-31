package codegen

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func homunRepoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	// cmd/homun/internal/codegen -> repo root is 4 levels up.
	root := filepath.Clean(filepath.Join(wd, "..", "..", "..", ".."))
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		t.Fatalf("cannot locate repo root from %s: %v", wd, err)
	}
	return root
}

func setupSpecTestModule(t *testing.T, files map[string]string) string {
	t.Helper()
	root := homunRepoRoot(t)
	dir := t.TempDir()
	goMod := "module example.com/spectest\n\ngo 1.27\n\nrequire github.com/ironpark/homun v0.0.0\n\nreplace github.com/ironpark/homun => " + filepath.ToSlash(root) + "\n"
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(goMod), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	for rel, content := range files {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", rel, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	return dir
}

func runGoTestInDir(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmdArgs := append([]string{"test", "-count=1"}, args...)
	cmd := exec.Command("go", cmdArgs...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go %s failed: %v\n%s", strings.Join(cmdArgs, " "), err, string(out))
	}
	return string(out)
}

func TestSpecStructBasicBootstrapAndRuntime(t *testing.T) {
	dir := setupSpecTestModule(t, map[string]string{
		"order.go": `package shop

import (
	"io"
	"net/netip"
	"time"
)

type Tier string
type BigID uint64

type LineItem struct {
	SKU      string
	Quantity int
	Price    int64
}

type Order struct {
	ID         string
	Email      string
	Tier       Tier
	Label      string
	Big        BigID
	Weight32   float32
	Ratio64    float64
	CouponCode string
	ClientIP   netip.Addr
	Items      []LineItem
	Timeout    time.Duration
	CreatedAt  time.Time
	UpdatedAt  time.Time
	Stream     io.Reader
	internalID int
}
`,
		"order_test.go": `package shop

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
)

func genCouponCode() homun.Gen[string] {
	return gen.StringRegex("^SAVE-[0-9]{2}$")
}

// Helper body references generated DefaultLineItemGens() before generation (bootstrap test).
func genCustomItems() homun.Gen[[]LineItem] {
	return gen.SliceOf(DefaultLineItemGens().Gen(), 1, 3)
}

func _(li *LineItem) {
	spec.Struct(li)
	spec.Len(&li.SKU, 3, 12)
	spec.Min(&li.Quantity, 1)
	spec.Max(&li.Quantity, 99)
	spec.Range(&li.Price, 100, 1_000_000)
}

func _(o *Order) {
	spec.Struct(o)
	spec.MinLen(&o.ID, 4)
	spec.MaxLen(&o.ID, 16)
	spec.Regex(&o.Email, ` + "`^[a-z]{3,6}@[a-z]{3,5}\\.(com|io)$`" + `)
	spec.OneOf(&o.Tier, "FREE", "PRO", "ENTERPRISE")
	spec.OneOf(&o.Label, "a|b", "c|d")
	spec.Range(&o.Big, math.MaxInt64+1, math.MaxInt64+100)
	spec.Range(&o.Weight32, 0.1, 0.5)
	spec.Range(&o.Ratio64, 1.0/3.0, 2.0/3.0)
	spec.Custom(&o.CouponCode, genCouponCode)
	spec.Custom(&o.Items, genCustomItems)
	spec.Range(&o.Timeout, time.Second, 30*time.Second)
	spec.TimeRange(&o.CreatedAt, "2025-01-01", "2025-12-31")
	spec.TimeMin(&o.UpdatedAt, "2025-06-01")
	spec.TimeMax(&o.UpdatedAt, "2025-06-30")
	spec.Ignore(&o.Stream)
	spec.Ignore(&o.internalID)
}

// Existing test references DefaultOrderGens() BEFORE gen_homun_test.go exists (bootstrap!).
func TestOrderSpecGenerated(t *testing.T) {
	gens := DefaultOrderGens()
	homun.Check(t, func(t *homun.T) {
		o := t.Draw("order", gens.Gen())
		if len(o.ID) < 4 || len(o.ID) > 16 {
			t.Fatalf("bad ID: %q", o.ID)
		}
		if !strings.Contains(o.Email, "@") {
			t.Fatalf("bad Email: %q", o.Email)
		}
		if !slices.Contains([]Tier{"FREE", "PRO", "ENTERPRISE"}, o.Tier) {
			t.Fatalf("bad Tier: %q", o.Tier)
		}
		if o.Label != "a|b" && o.Label != "c|d" {
			t.Fatalf("bad Label (pipe preservation): %q", o.Label)
		}
		if o.Big < math.MaxInt64+1 || o.Big > math.MaxInt64+100 {
			t.Fatalf("bad Big: %d", o.Big)
		}
		if o.Weight32 < 0.1 || o.Weight32 > 0.5 {
			t.Fatalf("bad Weight32: %v", o.Weight32)
		}
		if !strings.HasPrefix(o.CouponCode, "SAVE-") {
			t.Fatalf("bad CouponCode: %q", o.CouponCode)
		}
		if len(o.Items) < 1 || len(o.Items) > 3 {
			t.Fatalf("bad Items len: %d", len(o.Items))
		}
		if o.Timeout < time.Second || o.Timeout > 30*time.Second {
			t.Fatalf("bad Timeout: %v", o.Timeout)
		}
		if o.Stream != nil || o.internalID != 0 {
			t.Fatalf("ignored fields must stay zero")
		}
	}, homun.WithChecks(40))
}
`,
	})

	outPath, generated, err := Run(Options{Dir: dir})
	if err != nil {
		t.Fatalf("Run spec mode failed: %v", err)
	}
	if filepath.Base(outPath) != defaultInPkgSpecOut {
		t.Fatalf("expected output %s, got %s", defaultInPkgSpecOut, outPath)
	}
	if !strings.Contains(string(generated), generatedHeader) {
		t.Fatalf("missing generated header in output")
	}
	// Verify float32 0.1 formatted cleanly at 32-bit precision ("0.1", not "0.10000000149011612").
	if !strings.Contains(string(generated), "FloatRange[float32](0.1, 0.5)") {
		t.Fatalf("expected 32-bit exact float formatting, got:\n%s", string(generated))
	}
	// Verify literal pipe preserved in OneOf.
	if !strings.Contains(string(generated), `OneOf[string]("a|b", "c|d")`) {
		t.Fatalf("expected pipe-preserving OneOf, got:\n%s", string(generated))
	}

	// Verify -check passes with zero drift.
	if _, _, err := Run(Options{Dir: dir, Check: true}); err != nil {
		t.Fatalf("-check failed right after generation: %v", err)
	}

	// Verify generated tests actually pass under `go test`.
	runGoTestInDir(t, dir, "./...")
}

func TestSpecElemNullElemComplexRangeAndReplayDeterminism(t *testing.T) {
	specDir := setupSpecTestModule(t, map[string]string{
		"types.go": `package twin

import (
	"database/sql"
	"time"
)

type Tier string

type Item struct {
	SKU   string
	Count int
}

type Node struct {
	Val  int
	Next []*Node
}

type Expr struct {
	Name string
	Call *CallExpr
}

type CallExpr struct {
	Args []Expr
}

type Page[T any] struct {
	Items []T
	Total int
}

type Record struct {
	Tier       Tier
	Code       int
	Weight     float32
	Wave64     complex64
	Wave128    complex128
	OptQty     *int64
	OptEmail   *string
	NullScore  sql.Null[int]
	NullEmail  sql.Null[string]
	Timeout    time.Duration
	Created    time.Time
	ItemList   []Item
	Tree       Node
	AST        Expr
	Paged      Page[int]
}
`,
		"spec_test.go": `package twin

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
)

func _(it *Item) {
	spec.Struct(it)
	spec.Len(&it.SKU, 2, 6)
	spec.Range(&it.Count, 1, 10)
}

func _(n *Node) {
	spec.Struct(n)
	spec.Range(&n.Val, 0, 50)
	spec.Len(&n.Next, 0, 2)
}

func _(e *Expr) {
	spec.Struct(e)
	spec.Len(&e.Name, 1, 4)
}

func _(c *CallExpr) {
	spec.Struct(c)
	spec.Len(&c.Args, 0, 2)
}

// Alpha-renamed type param E (declaration uses T) must emit canonical PageGens[T any].
func _[E any](p *Page[E]) {
	spec.Struct(p)
	spec.Len(&p.Items, 0, 3)
	spec.Range(&p.Total, 0, 20)
}

func _(r *Record) {
	spec.Struct(r)
	spec.OneOf(&r.Tier, "FREE", "PRO", "VIP")
	spec.OneOf(&r.Code, 10, 20, 30)
	spec.Range(&r.Weight, 0.1, 1.5)
	spec.ComplexRange(&r.Wave64, -1.5, 1.5, -2.5, 2.5)
	spec.ComplexRange(&r.Wave128, -10, 10, -20, 20)
	spec.Range(spec.Elem(&r.OptQty), 500, 10000)
	spec.Custom(spec.Elem(&r.OptEmail), gen.Email)
	spec.Range(spec.NullElem(&r.NullScore), 1, 100)
	spec.Custom(spec.NullElem(&r.NullEmail), gen.Email)
	spec.Range(&r.Timeout, time.Second, 5*time.Second)
	spec.TimeRange(&r.Created, "2025-01-01", "2025-12-31")
	spec.Len(&r.ItemList, 1, 3)
}

func canonicalRecord(r Record) string {
	optQ := "nil"
	if r.OptQty != nil {
		optQ = fmt.Sprintf("%d", *r.OptQty)
	}
	optE := "nil"
	if r.OptEmail != nil {
		optE = fmt.Sprintf("%q", *r.OptEmail)
	}
	return fmt.Sprintf("Tier=%q Code=%d Weight=%g W64=%v W128=%v OptQ=%s OptE=%s NullS=%v NullE=%v Timeout=%d Created=%d Items=%v",
		r.Tier, r.Code, r.Weight, r.Wave64, r.Wave128, optQ, optE, r.NullScore, r.NullEmail,
		int64(r.Timeout), r.Created.UnixNano(), r.ItemList)
}

func TestElemNullElemComplexAndReplay(t *testing.T) {
	// Verify all constraints hold across generated values.
	homun.Check(t, func(t *homun.T) {
		r := t.Draw("rec", DefaultRecordGens().Gen())
		if real(r.Wave64) < -1.5 || real(r.Wave64) > 1.5 || imag(r.Wave64) < -2.5 || imag(r.Wave64) > 2.5 {
			t.Fatalf("Wave64 out of bounds: %v", r.Wave64)
		}
		if real(r.Wave128) < -10 || real(r.Wave128) > 10 || imag(r.Wave128) < -20 || imag(r.Wave128) > 20 {
			t.Fatalf("Wave128 out of bounds: %v", r.Wave128)
		}
		if r.OptQty != nil && (*r.OptQty < 500 || *r.OptQty > 10000) {
			t.Fatalf("OptQty out of bounds: %d", *r.OptQty)
		}
		if r.OptEmail != nil && !strings.Contains(*r.OptEmail, "@") {
			t.Fatalf("OptEmail invalid: %q", *r.OptEmail)
		}
		if r.NullScore.Valid && (r.NullScore.V < 1 || r.NullScore.V > 100) {
			t.Fatalf("NullScore out of bounds: %+v", r.NullScore)
		}
		if r.NullEmail.Valid && !strings.Contains(r.NullEmail.V, "@") {
			t.Fatalf("NullEmail invalid: %+v", r.NullEmail)
		}
	}, homun.WithChecks(60), homun.WithSeed(7), homun.WithNoCache())

	// Capture a failing v1 token and verify strict replay reproduces identical canonical values.
	var wantVal string
	res := homun.Run("rec_replay", func(t *homun.T) {
		r := t.Draw("rec", DefaultRecordGens().Gen())
		if r.Code == 20 && len(r.ItemList) >= 2 {
			wantVal = canonicalRecord(r)
			t.Fatalf("trigger")
		}
	}, homun.WithSeed(42), homun.WithChecks(500), homun.WithPropID("rec_replay"), homun.WithNoCache())
	if res.Passed || res.Replay == "" {
		t.Fatalf("expected failure with replay token")
	}
	_ = os.Getenv("UNUSED")
	homun.Replay(t, res.Replay, func(t *homun.T) {
		r := t.Draw("rec", DefaultRecordGens().Gen())
		if got := canonicalRecord(r); got != wantVal {
			t.Fatalf("replay mismatch:\ngot:  %s\nwant: %s", got, wantVal)
		}
	}, homun.WithPropID("rec_replay"))
}
`,
	})

	_, specBytes, err := Run(Options{Dir: specDir})
	if err != nil {
		t.Fatalf("spec Run failed: %v", err)
	}
	code := string(specBytes)
	for _, want := range []string{
		"gen.ComplexRange[complex64](-1.5, 1.5, -2.5, 2.5)",
		"gen.ComplexRange[complex128](-10, 10, -20, 20)",
		"gen.PtrOrNil(0.3, gen.IntRange[int64](500, 10000))",
		"gen.PtrOrNil(0.3, gen.Email())",
		"gen.SQLNull(0.3, gen.IntRange[int](1, 100))",
		"gen.SQLNull(0.3, gen.Email())",
	} {
		if !strings.Contains(code, want) {
			t.Fatalf("generated code missing %q:\n%s", want, code)
		}
	}
	runGoTestInDir(t, specDir, "./...")
}

func TestSpecExternalTestPackageAndExternalStruct(t *testing.T) {
	dir := setupSpecTestModule(t, map[string]string{
		"ext/widget.go": `package ext

type Widget struct {
	Name   string
	Count  int
	secret int
}
`,
		"app/app.go": `package app

type Order struct {
	ID string
}
`,
		"app/ext_spec_test.go": `package app_test

import (
	"testing"

	"example.com/spectest/app"
	"example.com/spectest/ext"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
)

type localPayload struct {
	Tag    string
	secret int
}

func _(o *app.Order) {
	spec.Struct(o, spec.Name("AppOrder"))
	spec.Len(&o.ID, 3, 8)
}

func _(w *ext.Widget) {
	spec.Struct(w, spec.Name("ExtWidget"), spec.SkipUnexported())
	spec.Len(&w.Name, 1, 10)
	spec.Range(&w.Count, 1, 5)
}

func _(p *localPayload) {
	spec.Struct(p)
	spec.Len(&p.Tag, 2, 5)
	spec.Range(&p.secret, 10, 20)
}

func TestExternalSpecs(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		o := t.Draw("o", DefaultAppOrderGens().Gen())
		w := t.Draw("w", DefaultExtWidgetGens().Gen())
		p := t.Draw("p", DefaultlocalPayloadGens().Gen())
		if len(o.ID) < 3 || len(w.Name) < 1 || p.secret < 10 || p.secret > 20 {
			t.Fatalf("unexpected generated values")
		}
	}, homun.WithChecks(20))
}
`,
	})

	appDir := filepath.Join(dir, "app")
	outPath, generated, err := Run(Options{Dir: appDir})
	if err != nil {
		t.Fatalf("Run external spec failed: %v", err)
	}
	if filepath.Base(outPath) != defaultExtPkgSpecOut {
		t.Fatalf("expected %s, got %s", defaultExtPkgSpecOut, outPath)
	}
	if !strings.Contains(string(generated), "Unexported fields skipped via spec.SkipUnexported(): secret.") {
		t.Fatalf("expected skipped unexported fields doc comment, got:\n%s", string(generated))
	}
	runGoTestInDir(t, dir, "./app/...")
}

func TestSpecStatefulAndBundles(t *testing.T) {
	dir := setupSpecTestModule(t, map[string]string{
		"store.go": `package store

import (
	"context"
	"io"
	"sync"
	"time"
)

type SessionID string

type SessionStore interface {
	Create(user string) (SessionID, error)
	Get(ctx context.Context, id SessionID) (string, bool, error)
	Touch(id SessionID, ttl time.Duration) error
	Revoke(id SessionID) error
	Upload(key string, body io.Reader) error
	Close() error
}

type Repo[K comparable, V any] interface {
	Put(k K, v V) error
	Get(k K) (V, bool)
}

type memStore struct {
	mu sync.Mutex
}

func (m *memStore) Create(string) (SessionID, error)               { return "s1", nil }
func (m *memStore) Get(context.Context, SessionID) (string, bool, error) { return "", false, nil }
func (m *memStore) Touch(SessionID, time.Duration) error           { return nil }
func (m *memStore) Revoke(SessionID) error                         { return nil }
func (m *memStore) Upload(string, io.Reader) error                 { return nil }
func (m *memStore) Close() error                                   { return nil }
`,
		"store_test.go": `package store

import (
	"bytes"
	"io"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _(s SessionStore) {
	spec.Stateful(s)
	spec.Skip(s.Close)
	spec.CustomArgs(s.Upload)
	sessions := spec.Bundle("Sessions")
	sessions.Bind(s.Get, "id")
	sessions.Bind(s.Touch, "id")
	sessions.BindMixed(s.Revoke, "id")
}

func _[K comparable, V any](r Repo[K, V]) {
	spec.Stateful(r)
}

type model struct {
	ids stateful.Bundle[SessionID]
}

type sessionSpec struct{}

func (sessionSpec) InitSUT() SessionStore                          { return &memStore{} }
func (sessionSpec) InitModel() model                               { return model{} }
func (sessionSpec) BundleSessions(m model) stateful.Bundle[SessionID] { return m.ids }
func (sessionSpec) ModelCreate(m *model, _ SessionStoreCreateArgs, id SessionID, _ error) error {
	m.ids.Add(id)
	return nil
}
func (sessionSpec) ModelGet(*model, SessionStoreGetArgs, string, bool, error) error { return nil }
func (sessionSpec) ModelTouch(*model, SessionStoreTouchArgs, error) error           { return nil }
func (sessionSpec) ModelRevoke(*model, SessionStoreRevokeArgs, error) error         { return nil }
func (sessionSpec) ModelUpload(*model, SessionStoreUploadArgs, error) error         { return nil }

func TestStatefulSpecRuns(t *testing.T) {
	uploadArgs := func(model) homun.Gen[SessionStoreUploadArgs] {
		return gen.StringAlphaNum(1, 4).Map(func(k string) SessionStoreUploadArgs {
			return SessionStoreUploadArgs{Key: k, Body: io.NopCloser(bytes.NewReader(nil))}
		})
	}
	suite := NewSessionStoreSuite(sessionSpec{}, uploadArgs).MaxSteps(10)
	stateful.Run(t, suite.Config(), homun.WithChecks(10))

	// Also verify generic Repo suite compiles.
	_ = NewRepoSuite[string, int, struct{}]
}
`,
	})

	if _, _, err := Run(Options{Dir: dir}); err != nil {
		t.Fatalf("Run stateful spec failed: %v", err)
	}
	if _, _, err := Run(Options{Dir: dir, Check: true}); err != nil {
		t.Fatalf("-check stateful spec failed: %v", err)
	}
	runGoTestInDir(t, dir, "./...")
}

func TestSpecValidationAndRejectionGates(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{
			name: "spec.Ignore(spec.Elem(...)) rejected",
			files: map[string]string{
				"a.go": `package a
type Item struct { Opt *int }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(x *Item) {
	spec.Struct(x)
	spec.Ignore(spec.Elem(&x.Opt))
}
`,
			},
			wantErr: "spec.Ignore applies to the field directly",
		},
		{
			name: "production file importing spec rejected",
			files: map[string]string{
				"a.go": `package a
import "github.com/ironpark/homun/spec"
type Item struct { X int }
func _(x *Item) { spec.Struct(x) }
`,
			},
			wantErr: "may only be imported in *_test.go",
		},
		{
			name: "lock-bearing struct rejected",
			files: map[string]string{
				"a.go": `package a
import "sync"
type Locked struct {
	mu sync.Mutex
	X  int
}
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(x *Locked) {
	spec.Struct(x)
	spec.Ignore(&x.mu)
}
`,
			},
			wantErr: "copylocks",
		},
		{
			name: "promoted embedded field rejected",
			files: map[string]string{
				"a.go": `package a
type Base struct { ID string }
type Outer struct { Base; N int }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(x *Outer) {
	spec.Struct(x)
	spec.Len(&x.ID, 1, 4)
}
`,
			},
			wantErr: "promoted embedded field",
		},
		{
			name: "non-constant range bound rejected",
			files: map[string]string{
				"a.go": `package a
type S struct { N int }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
var lo = 1
func _(x *S) {
	spec.Struct(x)
	spec.Range(&x.N, lo, 10)
}
`,
			},
			wantErr: "compile-time numeric constant",
		},
		{
			name: "broken custom helper signature rejected in Pass 1",
			files: map[string]string{
				"a.go": `package a
type S struct { ID string }
`,
				"a_test.go": `package a
import (
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
)
func badGen() homun.Gen[UndefinedType] { panic("x") }
func _(x *S) {
	spec.Struct(x)
	spec.Custom(&x.ID, badGen)
}
`,
			},
			wantErr: "failed type inference",
		},
		{
			name: "build-constrained spec file without matching -tags rejected",
			files: map[string]string{
				"a.go": `package a
type S struct { N int }
`,
				"a_test.go": `//go:build customonly

package a
import "github.com/ironpark/homun/spec"
func _(x *S) { spec.Struct(x) }
`,
			},
			wantErr: "does not match unconditional generation",
		},
		{
			name: "closure passed to Custom rejected",
			files: map[string]string{
				"a.go": `package a
type S struct { ID string }
`,
				"a_test.go": `package a
import (
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
)
func _(x *S) {
	spec.Struct(x)
	spec.Custom(&x.ID, func() homun.Gen[string] { return gen.StringAlphaNum(1, 2) })
}
`,
			},
			wantErr: "function identifier",
		},
		{
			name: "conflicting rules on same field rejected with both positions",
			files: map[string]string{
				"a.go": `package a
type S struct { N int }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(x *S) {
	spec.Struct(x)
	spec.Range(&x.N, 1, 10)
	spec.Min(&x.N, 2)
}
`,
			},
			wantErr: "conflicting/duplicate rule",
		},
		{
			name: "misplaced spec call inside Test function rejected",
			files: map[string]string{
				"a.go": `package a
type S struct { N int }
`,
				"a_test.go": `package a
import (
	"testing"
	"github.com/ironpark/homun/spec"
)
func TestBad(t *testing.T) {
	var s S
	spec.Struct(&s)
}
`,
			},
			wantErr: "must be declared inside a top-level",
		},
		{
			name: "external struct unexported field rejected without opt-in",
			files: map[string]string{
				"ext/e.go": `package ext
type W struct { Pub int; priv int }
`,
				"app/a.go": `package app
type Dummy struct{}
`,
				"app/a_test.go": `package app_test
import (
	"example.com/spectest/ext"
	"github.com/ironpark/homun/spec"
)
func _(w *ext.W) {
	spec.Struct(w)
}
`,
			},
			wantErr: "SkipUnexported",
		},
		{
			name: "Pass 2 catches typo in ordinary test and writes nothing",
			files: map[string]string{
				"a.go": `package a
type S struct { N int }
`,
				"a_test.go": `package a
import (
	"testing"
	"github.com/ironpark/homun/spec"
)
func _(x *S) {
	spec.Struct(x)
}
func TestBroken(t *testing.T) {
	_ = DefaultSGens()
	_ = totallyUndefinedSymbol
}
`,
			},
			wantErr: "totallyUndefinedSymbol",
		},
		{
			name: "concrete generic instantiation rejected",
			files: map[string]string{
				"a.go": `package a
type Box[T any] struct { V T }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(b *Box[int]) {
	spec.Struct(b)
}
`,
			},
			wantErr: "concrete generic instantiation",
		},
		{
			name: "stateful method expression rejected",
			files: map[string]string{
				"a.go": `package a
type I interface { Ping(x int) }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(i I) {
	spec.Stateful(i)
	spec.Skip(I.Ping)
}
`,
			},
			wantErr: "method value on spec receiver",
		},
		{
			name: "stateful unknown bundle param lists bindable params",
			files: map[string]string{
				"a.go": `package a
type I interface { Get(id string) }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(i I) {
	spec.Stateful(i)
	p := spec.Bundle("IDs")
	p.Bind(i.Get, "wrong")
}
`,
			},
			wantErr: "bindable parameters: id",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupSpecTestModule(t, tc.files)
			targetDir := dir
			if _, ok := tc.files["app/a.go"]; ok {
				targetDir = filepath.Join(dir, "app")
			}
			_, _, err := Run(Options{Dir: targetDir})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got:\n%v", tc.wantErr, err)
			}
			// Ensure nothing was written to disk on failure.
			for _, name := range []string{defaultInPkgSpecOut, defaultExtPkgSpecOut} {
				if _, statErr := os.Stat(filepath.Join(targetDir, name)); !os.IsNotExist(statErr) {
					t.Fatalf("expected no generated file %s on failure", name)
				}
			}
		})
	}
}

func TestSpecOrphanDetectionAndLegacyCollision(t *testing.T) {
	dir := setupSpecTestModule(t, map[string]string{
		"a.go": `package a
type S struct { N int }
`,
		"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(x *S) { spec.Struct(x) }
`,
	})
	if _, _, err := Run(Options{Dir: dir}); err != nil {
		t.Fatalf("initial Run failed: %v", err)
	}

	// Remove the spec declaration -> gen_homun_test.go is now orphaned.
	if err := os.WriteFile(filepath.Join(dir, "a_test.go"), []byte("package a\n"), 0o644); err != nil {
		t.Fatalf("rewrite a_test.go: %v", err)
	}
	_, _, err := Run(Options{Dir: dir, Check: true})
	if !errors.Is(err, ErrDrift) || !strings.Contains(err.Error(), "orphaned spec output") {
		t.Fatalf("expected ErrDrift orphaned spec output, got: %v", err)
	}

	// Existing declaration collision check: another file defining SGens collides cleanly.
	if err := os.Remove(filepath.Join(dir, defaultInPkgSpecOut)); err != nil {
		t.Fatalf("remove orphan: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "existing_test.go"), []byte("package a\ntype SGens struct{}\n"), 0o644); err != nil {
		t.Fatalf("write existing_test.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a_test.go"), []byte("package a\nimport \"github.com/ironpark/homun/spec\"\nfunc _(x *S) { spec.Struct(x) }\n"), 0o644); err != nil {
		t.Fatalf("restore a_test.go: %v", err)
	}
	_, _, err = Run(Options{Dir: dir})
	if err == nil || !strings.Contains(err.Error(), "collides with existing declaration") {
		t.Fatalf("expected collision error with existing declaration, got: %v", err)
	}
}

func TestSpecMoveBetweenFilesZeroDrift(t *testing.T) {
	dir := setupSpecTestModule(t, map[string]string{
		"a.go": `package a
type Beta struct { X int }
type Alpha struct { Y string }
`,
		"one_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(b *Beta) { spec.Struct(b) }
func _(a *Alpha) { spec.Struct(a) }
`,
	})
	_, first, err := Run(Options{Dir: dir})
	if err != nil {
		t.Fatalf("first Run failed: %v", err)
	}

	// Move Alpha to another file and swap order.
	if err := os.WriteFile(filepath.Join(dir, "one_test.go"), []byte("package a\nimport \"github.com/ironpark/homun/spec\"\nfunc _(b *Beta) { spec.Struct(b) }\n"), 0o644); err != nil {
		t.Fatalf("write one_test.go: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "two_test.go"), []byte("package a\nimport \"github.com/ironpark/homun/spec\"\nfunc _(a *Alpha) { spec.Struct(a) }\n"), 0o644); err != nil {
		t.Fatalf("write two_test.go: %v", err)
	}
	_, second, err := Run(Options{Dir: dir, Check: true})
	if err != nil {
		t.Fatalf("moving spec between files caused drift: %v", err)
	}
	if !bytes.Equal(first, second) {
		t.Fatalf("expected byte-identical output after moving spec between files")
	}
}

func TestSpecWrongArityAndBadTypesNeverPanic(t *testing.T) {
	tests := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{
			name: "spec.Name with zero args",
			files: map[string]string{
				"a.go": `package a
type S struct { N int }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(x *S) { spec.Struct(x, spec.Name()) }
`,
			},
			wantErr: "expects 1 argument",
		},
		{
			name: "spec.Range with missing max arg",
			files: map[string]string{
				"a.go": `package a
type S struct { N int }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(x *S) {
	spec.Struct(x)
	spec.Range(&x.N, 1)
}
`,
			},
			wantErr: "expects 3 argument",
		},
		{
			name: "spec.OneOf string field with int constants",
			files: map[string]string{
				"a.go": `package a
type S struct { Name string }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(x *S) {
	spec.Struct(x)
	spec.OneOf(&x.Name, 1, 2)
}
`,
			},
			wantErr: "does not match field type",
		},
		{
			name: "chained spec.Bundle.Bind gives clear assignment error",
			files: map[string]string{
				"a.go": `package a
type I interface { Get(id string) }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(i I) {
	spec.Stateful(i)
	spec.Bundle("IDs").Bind(i.Get, "id")
}
`,
			},
			wantErr: "assign `pool := spec.Bundle(...)`",
		},
		{
			name: "first-class spec function reference rejected",
			files: map[string]string{
				"a.go": `package a
type S struct { N int }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
var marker = spec.Struct[S]
func _(x *S) { spec.Struct(x) }
`,
			},
			wantErr: "cannot be referenced as a value",
		},
		{
			name: "ellipsis slice expansion rejected",
			files: map[string]string{
				"a.go": `package a
type S struct { Name string }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
var opts = []string{"a", "b"}
func _(x *S) {
	spec.Struct(x)
	spec.OneOf(&x.Name, opts...)
}
`,
			},
			wantErr: "variadic slice expansion",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			dir := setupSpecTestModule(t, tc.files)
			_, _, err := Run(Options{Dir: dir})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got:\n%v", tc.wantErr, err)
			}
		})
	}
}

func TestSpecCustomGenericInferredAlphaRenamedAndImported(t *testing.T) {
	dir := setupSpecTestModule(t, map[string]string{
		"helpers/helpers.go": `package helpers

import (
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func GenTag() homun.Gen[string] {
	return gen.OneOf("alpha", "beta")
}
`,
		"app/app.go": `package app

type E = int // decoy package-level E must NOT be captured when spec alpha-renames T -> E!

type Page[T any] struct {
	Items []T
}

type Bundle struct {
	Nums []int
	Tag  string
}
`,
		"app/app_test.go": `package app

import (
	"testing"

	"example.com/spectest/helpers"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
)

func genEmptySlice[U any]() homun.Gen[[]U] {
	return gen.Const([]U(nil))
}

func _[E any](p *Page[E]) {
	spec.Struct(p)
	spec.Custom(&p.Items, genEmptySlice[E])
}

func _(b *Bundle) {
	spec.Struct(b)
	// Go-inferred generic instantiation (no explicit [int]).
	spec.Custom(&b.Nums, genEmptySlice)
	// Imported helper from another package.
	spec.Custom(&b.Tag, helpers.GenTag)
}

func TestCustomGenericAndImported(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		p := t.Draw("p", DefaultPageGens(gen.StringAlphaNum(1, 3)).Gen())
		if len(p.Items) != 0 {
			t.Fatalf("expected empty slice, got %v", p.Items)
		}
		b := t.Draw("b", DefaultBundleGens().Gen())
		if b.Tag != "alpha" && b.Tag != "beta" {
			t.Fatalf("unexpected tag %q", b.Tag)
		}
	}, homun.WithChecks(10))
}
`,
	})

	appDir := filepath.Join(dir, "app")
	_, generated, err := Run(Options{Dir: appDir})
	if err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if !strings.Contains(string(generated), "genEmptySlice[T]()") {
		t.Fatalf("expected alpha-renamed E -> T substitution, got:\n%s", string(generated))
	}
	if !strings.Contains(string(generated), "genEmptySlice[int]()") {
		t.Fatalf("expected inferred [int] type argument, got:\n%s", string(generated))
	}
	if !strings.Contains(string(generated), "helpers.GenTag()") {
		t.Fatalf("expected imported helpers.GenTag(), got:\n%s", string(generated))
	}
	runGoTestInDir(t, dir, "./app/...")
}

func TestSpecNoCopyLockAccuracyAndLegacyCompat(t *testing.T) {
	// 1. Generic container Box[int] visited BEFORE Box[sync.Mutex] must STILL catch copylocks!
	dirBadGeneric := setupSpecTestModule(t, map[string]string{
		"a.go": `package a
import "sync"
type Box[T any] struct { V T }
type Outer struct {
	A Box[int]
	B Box[sync.Mutex]
	X int
}
`,
		"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(o *Outer) {
	spec.Struct(o)
	spec.Ignore(&o.A)
	spec.Ignore(&o.B)
}
`,
	})
	if _, _, err := Run(Options{Dir: dirBadGeneric}); err == nil || !strings.Contains(err.Error(), "copylocks") {
		t.Fatalf("expected copylocks rejection for Box[sync.Mutex] after Box[int], got: %v", err)
	}

	// 2. sync.Once and atomic.Int64 must be rejected in spec mode.
	for _, tc := range []struct {
		name  string
		field string
		imp   string
	}{
		{"sync.Once", "o sync.Once", `"sync"`},
		{"atomic.Int64", "c atomic.Int64", `"sync/atomic"`},
	} {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			d := setupSpecTestModule(t, map[string]string{
				"a.go": "package a\nimport " + tc.imp + "\ntype S struct { " + tc.field + "; N int }\n",
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(s *S) { spec.Struct(s) }
`,
			})
			if _, _, err := Run(Options{Dir: d}); err == nil || !strings.Contains(err.Error(), "copylocks") {
				t.Fatalf("expected copylocks error for %s, got: %v", tc.name, err)
			}
		})
	}

	// 3. Copy-safe types (sync.Locker interface, value-receiver Lock/Unlock) MUST be allowed in spec mode!
	dirSafe := setupSpecTestModule(t, map[string]string{
		"a.go": `package a
import "sync"
type ValLock struct{ N int }
func (ValLock) Lock()   {}
func (ValLock) Unlock() {}
type Safe struct {
	L  sync.Locker
	VL ValLock
	X  int
}
`,
		"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(s *Safe) {
	spec.Struct(s)
	spec.Ignore(&s.L)
	spec.Ignore(&s.VL)
}
`,
	})
	if _, _, err := Run(Options{Dir: dirSafe}); err != nil {
		t.Fatalf("copy-safe sync.Locker / value-receiver Lock should succeed, got: %v", err)
	}
}

func TestSpecAliasesAndDurationOneOf(t *testing.T) {
	dir := setupSpecTestModule(t, map[string]string{
		"a.go": `package a
import "time"
type Page[T any] struct { Items []T }
type IntPage = Page[int]
type StringPage = Page[string]
type Config struct {
	Wait time.Duration
}
`,
		"a_test.go": `package a
import (
	"testing"
	"time"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
)

type cfgPtr = *Config

func _(p *IntPage) {
	spec.Struct(p)
	spec.Len(&p.Items, 0, 3)
}

func _(p *StringPage) {
	spec.Struct(p)
	spec.Len(&p.Items, 0, 2)
}

func _(c cfgPtr) {
	spec.Struct(c)
	spec.OneOf(&c.Wait, time.Second, 5*time.Second)
}

func TestAliasesAndDurationOneOf(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		_ = t.Draw("ip", DefaultIntPageGens().Gen())
		_ = t.Draw("sp", DefaultStringPageGens().Gen())
		c := t.Draw("c", DefaultConfigGens().Gen())
		if c.Wait != time.Second && c.Wait != 5*time.Second {
			t.Fatalf("unexpected Wait: %v", c.Wait)
		}
	}, homun.WithChecks(20))
}
`,
	})

	if _, _, err := Run(Options{Dir: dir}); err != nil {
		t.Fatalf("Run aliases + duration OneOf failed: %v", err)
	}
	runGoTestInDir(t, dir, "./...")
}

func TestSpecPlatformSuffixBuildTagsDotImportAndStaleRename(t *testing.T) {
	// 1. Platform-suffixed spec files rejected on EVERY host OS.
	for _, fname := range []string{"extra_darwin_test.go", "extra_linux_test.go", "extra_arm64_test.go"} {
		t.Run(fname, func(t *testing.T) {
			d := setupSpecTestModule(t, map[string]string{
				"a.go": "package a\ntype S struct{ N int }\n",
				fname:  "package a\nimport \"github.com/ironpark/homun/spec\"\nfunc _(x *S) { spec.Struct(x) }\n",
			})
			if _, _, err := Run(Options{Dir: d}); err == nil || !strings.Contains(err.Error(), "platform-specific filename suffix") {
				t.Fatalf("expected platform suffix rejection for %s, got: %v", fname, err)
			}
		})
	}

	// 2. Normalized -tags=b,a matches //go:build a && b cleanly.
	dirTags := setupSpecTestModule(t, map[string]string{
		"a.go": "package a\ntype S struct{ N int }\n",
		"a_test.go": `//go:build a && b

package a
import "github.com/ironpark/homun/spec"
func _(x *S) { spec.Struct(x) }
`,
	})
	if _, _, err := Run(Options{Dir: dirTags, Tags: "b,a"}); err != nil {
		t.Fatalf("normalized -tags=b,a should match //go:build a && b, got: %v", err)
	}

	// 3. Dot-import with shadowing local Len func in Test must succeed.
	dirDot := setupSpecTestModule(t, map[string]string{
		"a.go": "package a\ntype S struct{ ID string }\n",
		"a_test.go": `package a
import (
	"testing"
	. "github.com/ironpark/homun/spec"
)
func _(x *S) {
	Struct(x)
	Len(&x.ID, 1, 4)
}
func TestShadowLen(t *testing.T) {
	Len := func(a, b int) int { return a + b }
	if Len(1, 2) != 3 {
		t.Fatal("bad")
	}
	_ = DefaultSGens()
}
`,
	})
	if _, _, err := Run(Options{Dir: dirDot}); err != nil {
		t.Fatalf("dot-import shadowing local Len failed: %v", err)
	}
	runGoTestInDir(t, dirDot, "./...")

	// 4. Stale owned file after package rename old -> demo regenerates cleanly.
	dirRename := setupSpecTestModule(t, map[string]string{
		"a.go":              "package demo\ntype S struct{ N int }\n",
		"a_test.go":         "package demo\nimport \"github.com/ironpark/homun/spec\"\nfunc _(x *S) { spec.Struct(x) }\n",
		defaultInPkgSpecOut: generatedHeader + "\n\npackage old\n",
	})
	if _, generated, err := Run(Options{Dir: dirRename}); err != nil {
		t.Fatalf("stale package rename failed: %v", err)
	} else if !strings.Contains(string(generated), "package demo") {
		t.Fatalf("expected package demo in regenerated file, got:\n%s", string(generated))
	}
}

func TestSpecPass2ExternalErrorHeaderExactnessSymlinkAndHints(t *testing.T) {
	// 1. Broken external test file causes Pass 2 failure and keeps existing gen_homun_test.go untouched.
	dirExtBroken := setupSpecTestModule(t, map[string]string{
		"a.go": "package a\ntype S struct{ N int }\n",
		"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(x *S) { spec.Struct(x) }
`,
	})
	if _, _, err := Run(Options{Dir: dirExtBroken}); err != nil {
		t.Fatalf("initial Run failed: %v", err)
	}
	origBytes, err := os.ReadFile(filepath.Join(dirExtBroken, defaultInPkgSpecOut))
	if err != nil {
		t.Fatalf("read orig: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dirExtBroken, "ext_broken_test.go"), []byte(`package a_test
import "testing"
func TestBrokenExt(t *testing.T) { _ = removedSymbolInExt }
`), 0o644); err != nil {
		t.Fatalf("write broken ext test: %v", err)
	}
	if _, _, err := Run(Options{Dir: dirExtBroken}); err == nil || !strings.Contains(err.Error(), "removedSymbolInExt") {
		t.Fatalf("expected Pass 2 to catch broken external test, got: %v", err)
	}
	afterBytes, _ := os.ReadFile(filepath.Join(dirExtBroken, defaultInPkgSpecOut))
	if !bytes.Equal(origBytes, afterBytes) {
		t.Fatalf("existing gen_homun_test.go was modified despite Pass 2 failure")
	}

	// 2. Near-match hand-written header must NOT be stubbed or overwritten in write or -check mode.
	handWritten := generatedHeader + " (hand-written note)\n\npackage a\n\nconst HandKeep = 1\n"
	dirHeader := setupSpecTestModule(t, map[string]string{
		"a.go":              "package a\ntype S struct{ N int }\n",
		"a_test.go":         "package a\nimport \"github.com/ironpark/homun/spec\"\nfunc _(x *S) { spec.Struct(x) }\n",
		defaultInPkgSpecOut: handWritten,
	})
	if _, _, err := Run(Options{Dir: dirHeader}); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("expected overwrite refusal on near-match header, got: %v", err)
	}
	if _, _, err := Run(Options{Dir: dirHeader, Check: true}); err == nil || !strings.Contains(err.Error(), "not generated by homun gen") {
		t.Fatalf("expected not generated error in -check mode, got: %v", err)
	}
	gotHand, _ := os.ReadFile(filepath.Join(dirHeader, defaultInPkgSpecOut))
	if string(gotHand) != handWritten {
		t.Fatalf("hand-written near-match file was altered!")
	}

	// 3. Symlink output refused in both write and -check modes.
	dirSym := setupSpecTestModule(t, map[string]string{
		"a.go":      "package a\ntype S struct{ N int }\n",
		"a_test.go": "package a\nimport \"github.com/ironpark/homun/spec\"\nfunc _(x *S) { spec.Struct(x) }\n",
		"real.go":   "package a\n",
	})
	if err := os.Symlink(filepath.Join(dirSym, "real.go"), filepath.Join(dirSym, defaultInPkgSpecOut)); err != nil {
		t.Skipf("symlink unavailable: %v", err)
	}
	if _, _, err := Run(Options{Dir: dirSym}); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Fatalf("expected symlink refusal, got: %v", err)
	}
	if _, _, err := Run(Options{Dir: dirSym, Check: true}); err == nil || !errors.Is(err, ErrDrift) {
		t.Fatalf("expected ErrDrift on symlink in -check, got: %v", err)
	}
}

func runGoVetInDir(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmdArgs := append([]string{"vet"}, args...)
	cmd := exec.Command("go", cmdArgs...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go %s failed: %v\n%s", strings.Join(cmdArgs, " "), err, string(out))
	}
	return string(out)
}

func TestSpecPtrStructProtoLocksRecursionAndMutualSCC(t *testing.T) {
	// 1. External protobuf-like struct with unexported lock state (SkipUnexported) +
	//    in-package lock-bearing struct (Ignore(&x.mu)) + pointer-receiver Lock/Unlock +
	//    recursive *Node (gen.OrNil, no **) + mixed PtrStruct <-> Struct mutual SCC.
	dir := setupSpecTestModule(t, map[string]string{
		"proto.go": `package protofx

import "sync"

type noCopy struct{}
func (*noCopy) Lock()   {}
func (*noCopy) Unlock() {}

type fakeMessageState struct {
	noCopy
}

type FakeProtoOrder struct {
	state         fakeMessageState
	sizeCache     int32
	unknownFields []byte
	ID            string
	Qty           int32
	Child         *FakeProtoOrder
}

type LockableRecord struct {
	mu    sync.Mutex
	Label string
	Next  *LockableRecord
}

func (*LockableRecord) Lock()   {}
func (*LockableRecord) Unlock() {}

type LockedExpr struct {
	mu   sync.Mutex
	Name string
	Call *CallNode
	Self *LockedExpr
}

type CallNode struct {
	Fn   string
	Args []*LockedExpr
}
`,
		"proto_test.go": `package protofx

import (
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
)

func _(r *LockableRecord) {
	spec.PtrStruct(r)
	spec.Ignore(&r.mu)
	spec.Len(&r.Label, 1, 8)
}

func _(e *LockedExpr) {
	spec.PtrStruct(e)
	spec.Ignore(&e.mu)
	spec.Len(&e.Name, 1, 6)
}

func _(c *CallNode) {
	spec.Struct(c)
	spec.Len(&c.Fn, 1, 6)
}

func TestInPkgPtrStructAndMutualSCCRuntime(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		r := ht.Draw("r", DefaultLockableRecordGens().Gen())
		if r == nil || len(r.Label) < 1 || len(r.Label) > 8 {
			ht.Fatalf("invalid LockableRecord: %+v", r)
		}
		r.mu.Lock()
		r.mu.Unlock()

		e := ht.Draw("e", DefaultLockedExprGens().Gen())
		if e == nil || len(e.Name) < 1 || len(e.Name) > 6 {
			ht.Fatalf("invalid LockedExpr: %+v", e)
		}
		e.mu.Lock()
		e.mu.Unlock()

		c := ht.Draw("c", DefaultCallNodeGens().Gen())
		if len(c.Fn) < 1 || len(c.Fn) > 6 {
			ht.Fatalf("invalid CallNode: %+v", c)
		}
	}, homun.WithChecks(40), homun.WithSeed(101))
}
`,
		"proto_ext_test.go": `package protofx_test

import (
	"testing"

	"example.com/spectest"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
)

func _(o *protofx.FakeProtoOrder) {
	spec.PtrStruct(o, spec.SkipUnexported())
	spec.Len(&o.ID, 2, 10)
	spec.Range(&o.Qty, 1, 50)
}

func TestExternalProtoPtrStructRuntime(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		o := ht.Draw("o", DefaultFakeProtoOrderGens().Gen())
		if o == nil || len(o.ID) < 2 || len(o.ID) > 10 || o.Qty < 1 || o.Qty > 50 {
			ht.Fatalf("invalid FakeProtoOrder: %+v", o)
		}
		if o.Child != nil && (o.Child.Qty < 1 || o.Child.Qty > 50) {
			ht.Fatalf("invalid child FakeProtoOrder: %+v", o.Child)
		}
	}, homun.WithChecks(40), homun.WithSeed(202))
}
`,
	})
	if _, _, err := Run(Options{Dir: dir}); err != nil {
		t.Fatalf("codegen.Run PtrStruct failed: %v", err)
	}
	inGen, err := os.ReadFile(filepath.Join(dir, defaultInPkgSpecOut))
	if err != nil {
		t.Fatalf("read in-pkg gen: %v", err)
	}
	extGen, err := os.ReadFile(filepath.Join(dir, defaultExtPkgSpecOut))
	if err != nil {
		t.Fatalf("read ext-pkg gen: %v", err)
	}
	inSrc := string(inGen)
	extSrc := string(extGen)
	if !strings.Contains(inSrc, "gen.OrNil(0.3,") || strings.Contains(inSrc, "**LockableRecord") || strings.Contains(inSrc, "**LockedExpr") {
		t.Fatalf("expected gen.OrNil and zero double pointers in in-pkg output:\n%s", inSrc)
	}
	if !strings.Contains(extSrc, "gen.OrNil(0.3,") || !strings.Contains(extSrc, "new(protofx.FakeProtoOrder)") || strings.Contains(extSrc, "**protofx.FakeProtoOrder") {
		t.Fatalf("expected gen.OrNil and new(protofx.FakeProtoOrder) in ext output:\n%s", extSrc)
	}
	runGoVetInDir(t, dir, "./...")
	runGoTestInDir(t, dir, "./...")

	// 2. Rejections: populated lock field on PtrStruct, non-pointer value field referencing PtrStruct sibling,
	//    and non-pointer self-recursive slice referencing PtrStruct.
	rejectCases := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{
			name: "populated in-pkg lock field on PtrStruct rejected",
			files: map[string]string{
				"a.go": `package a
import "sync"
type S struct { mu sync.Mutex; X int }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(s *S) { spec.PtrStruct(s) }
`,
			},
			wantErr: "spec.Ignore(&x.mu)",
		},
		{
			name: "populated exported lock field on external PtrStruct rejected even with SkipUnexported",
			files: map[string]string{
				"a.go": `package a
import "sync"
type S struct { hidden int; Mu sync.Mutex; X int }
`,
				"a_ext_test.go": `package a_test
import (
	"example.com/spectest"
	"github.com/ironpark/homun/spec"
)
func _(s *a.S) { spec.PtrStruct(s, spec.SkipUnexported()) }
`,
			},
			wantErr: "spec.Ignore(&x.Mu)",
		},
		{
			name: "non-pointer value field referencing PtrStruct sibling rejected",
			files: map[string]string{
				"a.go": `package a
import "sync"
type Child struct { mu sync.Mutex; X int }
type Parent struct { C Child }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(c *Child) { spec.PtrStruct(c); spec.Ignore(&c.mu) }
func _(p *Parent) { spec.PtrStruct(p) }
`,
			},
			wantErr: "spec.Ignore(&x.C)",
		},
		{
			name: "non-pointer value field referencing lock-free PtrStruct sibling rejected",
			files: map[string]string{
				"a.go": `package a
type Child struct { X int }
type Parent struct { C Child }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(c *Child) { spec.PtrStruct(c) }
func _(p *Parent) { spec.Struct(p) }
`,
			},
			wantErr: "cannot reference spec.PtrStruct Child",
		},
		{
			name: "non-pointer self-recursive slice on PtrStruct rejected",
			files: map[string]string{
				"a.go": `package a
type Node struct { X int; Kids []Node }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(n *Node) { spec.PtrStruct(n) }
`,
			},
			wantErr: "cannot reference spec.PtrStruct Node",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			d := setupSpecTestModule(t, tc.files)
			_, _, err := Run(Options{Dir: d})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}

func TestSpecNamedVariantsAndSiblingPriority(t *testing.T) {
	// 1. Default + named variants (Struct + PtrStruct) + sibling resolution to default +
	//    named variants on a mutual SCC member without corrupting the SCC.
	dir := setupSpecTestModule(t, map[string]string{
		"shop.go": `package shop

type Order struct {
	Qty int
}

type Batch struct {
	Orders []Order
}

type Expr struct {
	Tag  string
	Call *CallExpr
}

type CallExpr struct {
	Fn   string
	Args []*Expr
}
`,
		"shop_test.go": `package shop

import (
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
)

func _(o *Order) {
	spec.Struct(o)
	spec.Range(&o.Qty, 1, 10)
}

func _(o *Order) {
	spec.Struct(o, spec.Name("InvalidOrder"))
	spec.Range(&o.Qty, -10, 0)
}

func _(o *Order) {
	spec.PtrStruct(o, spec.Name("OrderPtr"))
	spec.Range(&o.Qty, 100, 200)
}

func _(b *Batch) {
	spec.Struct(b)
	spec.Len(&b.Orders, 1, 3)
}

func _(e *Expr) {
	spec.Struct(e)
	spec.Len(&e.Tag, 1, 4)
}

func _(e *Expr) {
	spec.Struct(e, spec.Name("LeafExpr"))
	spec.Len(&e.Tag, 1, 4)
	spec.Ignore(&e.Call)
}

func _(e *Expr) {
	spec.Struct(e, spec.Name("AltExpr"))
	spec.Len(&e.Tag, 2, 5)
}

func _(c *CallExpr) {
	spec.Struct(c)
	spec.Len(&c.Fn, 1, 4)
}

func TestNamedVariantsRuntime(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		okOrder := ht.Draw("ok", DefaultOrderGens().Gen())
		if okOrder.Qty < 1 || okOrder.Qty > 10 {
			ht.Fatalf("default Order out of range: %d", okOrder.Qty)
		}
		badOrder := ht.Draw("bad", DefaultInvalidOrderGens().Gen())
		if badOrder.Qty < -10 || badOrder.Qty > 0 {
			ht.Fatalf("InvalidOrder out of range: %d", badOrder.Qty)
		}
		ptrOrder := ht.Draw("ptr", DefaultOrderPtrGens().Gen())
		if ptrOrder == nil || ptrOrder.Qty < 100 || ptrOrder.Qty > 200 {
			ht.Fatalf("OrderPtr out of range: %v", ptrOrder)
		}
		batch := ht.Draw("batch", DefaultBatchGens().Gen())
		for _, o := range batch.Orders {
			if o.Qty < 1 || o.Qty > 10 {
				ht.Fatalf("Batch.Orders did not use default Order spec: %d", o.Qty)
			}
		}
		leaf := ht.Draw("leaf", DefaultLeafExprGens().Gen())
		if leaf.Call != nil {
			ht.Fatalf("LeafExpr.Call should be ignored (nil), got %+v", leaf.Call)
		}
		alt := ht.Draw("alt", DefaultAltExprGens().Gen())
		if len(alt.Tag) < 2 || len(alt.Tag) > 5 {
			ht.Fatalf("AltExpr.Tag out of range: %q", alt.Tag)
		}
		_ = ht.Draw("expr", DefaultExprGens().Gen())
		_ = ht.Draw("call", DefaultCallExprGens().Gen())
	}, homun.WithChecks(40), homun.WithSeed(303))
}
`,
	})
	_, generated, err := Run(Options{Dir: dir})
	if err != nil {
		t.Fatalf("codegen.Run named variants failed: %v", err)
	}
	src := string(generated)
	if strings.Contains(src, "_homunGenDepthLeafExpr") || strings.Contains(src, "_homunGenDepthAltExpr") {
		t.Fatalf("non-sibling named variants must be excluded from mutual SCC:\n%s", src)
	}
	if !strings.Contains(src, "_homunGenDepthExpr") || !strings.Contains(src, "_homunGenDepthCallExpr") {
		t.Fatalf("expected Expr <-> CallExpr mutual SCC helpers:\n%s", src)
	}
	if !strings.Contains(src, `s.Node("Expr",`) {
		t.Fatalf("expected canonical nodeLabel \"Expr\" preserved for tape stability:\n%s", src)
	}
	runGoVetInDir(t, dir, "./...")
	runGoTestInDir(t, dir, "./...")

	// 2. Single renamed spec (no unnamed default) registers as sibling (backward compatible).
	dirSingleNamed := setupSpecTestModule(t, map[string]string{
		"a.go": `package a
type Item struct { N int }
type Box struct { Items []Item }
`,
		"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(i *Item) { spec.Struct(i, spec.Name("CustomItem")); spec.Range(&i.N, 5, 9) }
func _(b *Box)  { spec.Struct(b) }
`,
	})
	_, genSingle, err := Run(Options{Dir: dirSingleNamed})
	if err != nil {
		t.Fatalf("single renamed sibling failed: %v", err)
	}
	if !strings.Contains(string(genSingle), "DefaultCustomItemGens().Gen()") {
		t.Fatalf("expected Box to delegate to single renamed sibling CustomItem:\n%s", string(genSingle))
	}

	// 3. Rejections: duplicate unnamed default (Struct + PtrStruct), duplicate stem,
	//    and ambiguous 2+ named specs referenced as sibling (plus resolution via spec.Custom).
	rejectCases := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{
			name: "duplicate unnamed default across Struct and PtrStruct",
			files: map[string]string{
				"a.go": "package a\ntype S struct{ X int }\n",
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(s *S) { spec.Struct(s) }
func _(s *S) { spec.PtrStruct(s) }
`,
			},
			wantErr: "duplicate default spec",
		},
		{
			name: "duplicate generated stem via explicit spec.Name",
			files: map[string]string{
				"a.go": "package a\ntype S struct{ X int }\n",
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(s *S) { spec.Struct(s) }
func _(s *S) { spec.Struct(s, spec.Name("S")) }
`,
			},
			wantErr: "duplicate generated stem",
		},
		{
			name: "ambiguous 2+ named specs referenced as sibling field",
			files: map[string]string{
				"a.go": `package a
type Item struct { N int }
type Box struct { Items []Item }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(i *Item) { spec.Struct(i, spec.Name("ItemA")) }
func _(i *Item) { spec.Struct(i, spec.Name("ItemB")) }
func _(b *Box)  { spec.Struct(b) }
`,
			},
			wantErr: "ambiguous sibling specs for Item",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			d := setupSpecTestModule(t, tc.files)
			_, _, err := Run(Options{Dir: d})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}

	// Verify spec.Custom resolves ambiguity cleanly.
	dirCustomResolve := setupSpecTestModule(t, map[string]string{
		"a.go": `package a
type Item struct { N int }
type Box struct { Items []Item }
`,
		"a_test.go": `package a
import (
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
)
func genItemsA() homun.Gen[[]Item] { return gen.SliceOf(DefaultItemAGens().Gen(), 0, 3) }
func _(i *Item) { spec.Struct(i, spec.Name("ItemA")) }
func _(i *Item) { spec.Struct(i, spec.Name("ItemB")) }
func _(b *Box) {
	spec.Struct(b)
	spec.Custom(&b.Items, genItemsA)
}
`,
	})
	if _, _, err := Run(Options{Dir: dirCustomResolve}); err != nil {
		t.Fatalf("expected spec.Custom to resolve ambiguous siblings, got: %v", err)
	}
	runGoTestInDir(t, dirCustomResolve, "./...")
}

func TestSpecConcreteGenericInstantiations(t *testing.T) {
	// 1. Concrete generic Struct + PtrStruct + self-recursive concrete generic +
	//    coexistence with open generic Page[T] + sibling dispatch (Page[int] -> IntPage,
	//    *Page[string] -> gen.OrNil(0.3, StrPagePtr), Page[bool] -> open Page[T]).
	dir := setupSpecTestModule(t, map[string]string{
		"page.go": `package pagefx

import "sync"

type Page[T any] struct {
	mu    sync.Mutex
	Items []T
	Total int
}

type PlainPage[T any] struct {
	Items []T
	Total int
}

type List[T any] struct {
	mu   sync.Mutex
	Val  T
	Next *List[T]
}

type Dashboard struct {
	Ints   PlainPage[int]
	StrPtr *Page[string]
	Bools  PlainPage[bool]
}
`,
		"page_test.go": `package pagefx

import (
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
)

func _[T any](p *PlainPage[T]) {
	spec.Struct(p)
	spec.Range(&p.Total, 0, 50)
}

func _(p *PlainPage[int]) {
	spec.Struct(p, spec.Name("IntPage"))
	spec.Len(&p.Items, 1, 3)
	spec.Range(&p.Total, 100, 200)
}

func _(p *Page[string]) {
	spec.PtrStruct(p, spec.Name("StrPagePtr"))
	spec.Ignore(&p.mu)
	spec.Len(&p.Items, 1, 2)
	spec.Range(&p.Total, 300, 400)
}

func _(l *List[int]) {
	spec.PtrStruct(l, spec.Name("IntListPtr"))
	spec.Ignore(&l.mu)
	spec.Range(&l.Val, 1, 9)
}

func _(d *Dashboard) {
	spec.Struct(d)
}

func TestConcreteGenericRuntime(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		ip := ht.Draw("ip", DefaultIntPageGens().Gen())
		if len(ip.Items) < 1 || len(ip.Items) > 3 || ip.Total < 100 || ip.Total > 200 {
			ht.Fatalf("IntPage out of range: %+v", ip)
		}
		sp := ht.Draw("sp", DefaultStrPagePtrGens().Gen())
		if sp == nil || len(sp.Items) < 1 || len(sp.Items) > 2 || sp.Total < 300 || sp.Total > 400 {
			ht.Fatalf("StrPagePtr out of range: %+v", sp)
		}
		sp.mu.Lock()
		sp.mu.Unlock()

		openP := ht.Draw("open", DefaultPlainPageGens[bool](gen.Bool()).Gen())
		if openP.Total < 0 || openP.Total > 50 {
			ht.Fatalf("open PlainPage[bool] out of range: %+v", openP)
		}

		lst := ht.Draw("lst", DefaultIntListPtrGens().Gen())
		if lst == nil || lst.Val < 1 || lst.Val > 9 {
			ht.Fatalf("IntListPtr out of range: %+v", lst)
		}

		dash := ht.Draw("dash", DefaultDashboardGens().Gen())
		if dash.Ints.Total < 100 || dash.Ints.Total > 200 {
			ht.Fatalf("Dashboard.Ints did not use IntPage: %+v", dash.Ints)
		}
		if dash.StrPtr != nil && (dash.StrPtr.Total < 300 || dash.StrPtr.Total > 400) {
			ht.Fatalf("Dashboard.StrPtr did not use StrPagePtr: %+v", dash.StrPtr)
		}
		if dash.Bools.Total < 0 || dash.Bools.Total > 50 {
			ht.Fatalf("Dashboard.Bools did not fall back to open PlainPage[T]: %+v", dash.Bools)
		}
	}, homun.WithChecks(40), homun.WithSeed(404))
}
`,
		"page_ext_test.go": `package pagefx_test

import (
	"testing"

	"example.com/spectest"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
)

func _(p *pagefx.Page[int]) {
	spec.PtrStruct(p, spec.Name("ExtIntPagePtr"), spec.SkipUnexported())
	spec.Range(&p.Total, 10, 20)
}

func TestExtConcreteGenericRuntime(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		p := ht.Draw("p", DefaultExtIntPagePtrGens().Gen())
		if p == nil || p.Total < 10 || p.Total > 20 {
			ht.Fatalf("ExtIntPagePtr out of range: %+v", p)
		}
	}, homun.WithChecks(30), homun.WithSeed(505))
}
`,
	})
	_, generated, err := Run(Options{Dir: dir})
	if err != nil {
		t.Fatalf("codegen.Run concrete generic failed: %v", err)
	}
	src := string(generated)
	if !strings.Contains(src, "DefaultIntPageGens().Gen()") {
		t.Fatalf("expected Dashboard.Ints to call DefaultIntPageGens().Gen() without type args:\n%s", src)
	}
	if !strings.Contains(src, "gen.OrNil(0.3, DefaultStrPagePtrGens().Gen())") {
		t.Fatalf("expected Dashboard.StrPtr to call gen.OrNil(0.3, DefaultStrPagePtrGens().Gen()):\n%s", src)
	}
	if !strings.Contains(src, "DefaultPlainPageGens[bool](gen.Bool()).Gen()") {
		t.Fatalf("expected Dashboard.Bools to fall back to open generic DefaultPlainPageGens[bool]:\n%s", src)
	}
	runGoVetInDir(t, dir, "./...")
	runGoTestInDir(t, dir, "./...")

	// 2. Rejections: missing spec.Name on PtrStruct concrete generic, Page[int] must NOT collide
	//    with Page[string], and unexported type argument from external test package rejected.
	rejectCases := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{
			name: "concrete generic PtrStruct missing spec.Name rejected",
			files: map[string]string{
				"a.go": `package a
type Box[T any] struct { V T }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(b *Box[int]) { spec.PtrStruct(b) }
`,
			},
			wantErr: "requires an explicit spec.Name",
		},
		{
			name: "concrete Page[int] does not match sibling field Page[string]",
			files: map[string]string{
				"a.go": `package a
type Page[T any] struct { Items []T }
type Holder struct { S Page[string] }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(p *Page[int]) { spec.Struct(p, spec.Name("IntPage")) }
func _(h *Holder)    { spec.Struct(h) }
`,
			},
			wantErr: "unsupported type Page[string]",
		},
		{
			name: "unexported type arg via external package rejected",
			files: map[string]string{
				"a.go": `package a
type secret struct { X int }
type Page[T any] struct { Items []T }
type SecretPage = Page[secret]
`,
				"a_ext_test.go": `package a_test
import (
	"example.com/spectest"
	"github.com/ironpark/homun/spec"
)
func _(p *a.SecretPage) { spec.Struct(p, spec.Name("BadPage")) }
`,
			},
			wantErr: "unexported type secret is not accessible from package a_test",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			d := setupSpecTestModule(t, tc.files)
			_, _, err := Run(Options{Dir: d})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}

func TestSpecPtrStructGenericsStatefulAliasesMaxDepthAndZeroTape(t *testing.T) {
	// 1. Open generic PtrStruct (Box[T], recursive Node[T]), stateful interface with *PtrStruct param,
	//    defined pointer type wrapping PtrStruct, type alias chain to PtrStruct, MaxDepth field
	//    collision (RecursiveMaxDepth) + MaxDepth=0 + nil func guard, AND explicit zero-tape termination
	//    on generated recursive PtrStruct & mutual SCC generators!
	dir := setupSpecTestModule(t, map[string]string{
		"deep.go": `package deepfx

import "sync"

type Item struct {
	mu  sync.Mutex
	Val int
}

type ItemPtr *Item
type ItemAlias1 = Item
type ItemAlias2 = ItemAlias1

type Box[T any] struct {
	mu  sync.Mutex
	Val T
}

type GenNode[T any] struct {
	mu   sync.Mutex
	Val  T
	Next *GenNode[T]
}

type PtrHolder struct {
	DefPtr ItemPtr
	ViaAl  *ItemAlias2
}

type DepthCollisionNode struct {
	mu       sync.Mutex
	MaxDepth int
	Next     *DepthCollisionNode
}

type MutualA struct {
	mu   sync.Mutex
	Tag  string
	Peer *MutualB
}

type MutualB struct {
	Code int
	Back []*MutualA
}

type Rec struct {
	Val int
}

type ItemStore interface {
	Put(x *Rec) error
	Get() *Rec
}

type MemItemStore struct {
	last *Rec
}

func (s *MemItemStore) Put(x *Rec) error { s.last = x; return nil }
func (s *MemItemStore) Get() *Rec        { return s.last }
`,
		"deep_test.go": `package deepfx

import (
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _(it *Item) {
	spec.PtrStruct(it)
	spec.Ignore(&it.mu)
	spec.Range(&it.Val, 1, 50)
}

func _[T any](b *Box[T]) {
	spec.PtrStruct(b)
	spec.Ignore(&b.mu)
}

func _[T any](n *GenNode[T]) {
	spec.PtrStruct(n)
	spec.Ignore(&n.mu)
}

func _(h *PtrHolder) {
	spec.Struct(h)
}

func _(n *DepthCollisionNode) {
	spec.PtrStruct(n)
	spec.Ignore(&n.mu)
	spec.Range(&n.MaxDepth, 10, 20)
}

func _(a *MutualA) {
	spec.PtrStruct(a)
	spec.Ignore(&a.mu)
	spec.Len(&a.Tag, 1, 5)
}

func _(b *MutualB) {
	spec.Struct(b)
	spec.Range(&b.Code, 0, 9)
}

func _(r *Rec) {
	spec.PtrStruct(r)
	spec.Range(&r.Val, 1, 50)
}

func _(s ItemStore) {
	spec.Stateful(s)
}

type storeModel struct{}

func (storeModel) InitSUT() ItemStore  { return &MemItemStore{} }
func (storeModel) InitModel() int      { return 0 }
func (storeModel) ModelPut(m *int, args ItemStorePutArgs, gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	if args.X != nil && (args.X.Val < 1 || args.X.Val > 50) {
		panic("Rec out of range")
	}
	*m++
	return nil
}
func (storeModel) ModelGet(m *int, _ *Rec) error { return nil }

func TestPtrStructDeepRuntime(t *testing.T) {
	// Open generic Box[int] & recursive GenNode[int].
	homun.Check(t, func(ht *homun.T) {
		box := ht.Draw("box", DefaultBoxGens[int](gen.IntRange(5, 9)).Gen())
		if box == nil || box.Val < 5 || box.Val > 9 {
			ht.Fatalf("invalid Box[int]: %+v", box)
		}
		box.mu.Lock()
		box.mu.Unlock()

		node := ht.Draw("node", DefaultGenNodeGens[int](gen.IntRange(1, 7)).Gen())
		if node == nil || node.Val < 1 || node.Val > 7 {
			ht.Fatalf("invalid GenNode[int]: %+v", node)
		}

		// Defined pointer type & alias chain to PtrStruct.
		h := ht.Draw("h", DefaultPtrHolderGens().Gen())
		if h.DefPtr != nil && ((*Item)(h.DefPtr).Val < 1 || (*Item)(h.DefPtr).Val > 50) {
			ht.Fatalf("invalid DefPtr: %+v", h.DefPtr)
		}
		if h.ViaAl != nil && (h.ViaAl.Val < 1 || h.ViaAl.Val > 50) {
			ht.Fatalf("invalid ViaAl: %+v", h.ViaAl)
		}

		// MaxDepth field collision -> RecursiveMaxDepth == 0 produces leaf node with Next == nil.
		leafGens := DefaultDepthCollisionNodeGens()
		leafGens.RecursiveMaxDepth = 0
		leaf := ht.Draw("leaf", leafGens.Gen())
		if leaf == nil || leaf.Next != nil || leaf.MaxDepth < 10 || leaf.MaxDepth > 20 {
			ht.Fatalf("expected leaf DepthCollisionNode (Next==nil), got %+v", leaf)
		}

		// Mutual SCC PtrStruct <-> Struct with MaxDepth == 0 produces leaf MutualA with Peer == nil.
		maGens := DefaultMutualAGens()
		maGens.MaxDepth = 0
		maLeaf := ht.Draw("maLeaf", maGens.Gen())
		if maLeaf == nil || maLeaf.Peer != nil || len(maLeaf.Tag) < 1 {
			ht.Fatalf("expected leaf MutualA (Peer==nil), got %+v", maLeaf)
		}
	}, homun.WithChecks(30), homun.WithSeed(77), homun.WithNoCache())

	// Nil recursive func guard on recursive PtrStruct and mutual SCC must panic clearly.
	for _, tc := range []struct {
		name string
		fn   func()
	}{
		{"recursive_ptrstruct_nil_func", func() {
			g := DefaultDepthCollisionNodeGens()
			g.Next = nil
			_ = g.Gen()
		}},
		{"mutual_scc_nil_func", func() {
			g := DefaultMutualAGens()
			g.Peer = nil
			_ = g.Gen()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil || !strings.Contains(r.(string), "must not be nil") {
					t.Fatalf("expected nil-func panic, got %v", r)
				}
			}()
			tc.fn()
		})
	}

	// Stateful interface referencing *Item (PtrStruct) executes cleanly.
	stateful.Run(t, NewItemStoreSuite(storeModel{}).MaxSteps(10).Config(), homun.WithChecks(15), homun.WithSeed(99), homun.WithNoCache())
}

// Explicit zero-tape termination check on recursive PtrStruct & mutual SCC generators!
func FuzzPtrStructAndMutualZeroTape(f *testing.F) {
	f.Add(make([]byte, 128))
	f.Add([]byte{})
	homun.Fuzz(f, func(ht *homun.T) {
		gn := ht.Draw("gn", DefaultGenNodeGens[int](gen.IntRange(1, 7)).Gen())
		if gn == nil || gn.Val != 1 || gn.Next != nil {
			ht.Fatalf("unexpected zero-tape GenNode[int]: %+v", gn)
		}
		dc := ht.Draw("dc", DefaultDepthCollisionNodeGens().Gen())
		if dc == nil || dc.MaxDepth != 10 || dc.Next != nil {
			ht.Fatalf("unexpected zero-tape DepthCollisionNode: %+v", dc)
		}
		ma := ht.Draw("ma", DefaultMutualAGens().Gen())
		if ma == nil || ma.Peer != nil || len(ma.Tag) != 1 {
			ht.Fatalf("unexpected zero-tape MutualA: %+v", ma)
		}
		mb := ht.Draw("mb", DefaultMutualBGens().Gen())
		if mb.Code != 0 || len(mb.Back) != 0 {
			ht.Fatalf("unexpected zero-tape MutualB: %+v", mb)
		}
	})
}
`,
	})
	_, generated, err := Run(Options{Dir: dir})
	if err != nil {
		t.Fatalf("codegen.Run deep PtrStruct suite failed: %v", err)
	}
	src := string(generated)
	if !strings.Contains(src, "RecursiveMaxDepth int") {
		t.Fatalf("expected RecursiveMaxDepth collision-avoidance field:\n%s", src)
	}
	if !strings.Contains(src, "ItemPtr(v)") {
		t.Fatalf("expected defined pointer conversion ItemPtr(v):\n%s", src)
	}
	runGoVetInDir(t, dir, "./...")
	runGoTestInDir(t, dir, "./...")
}

func TestSpecPtrStructGenericMutualAndCopylocksRejections(t *testing.T) {
	rejectCases := []struct {
		name    string
		files   map[string]string
		wantErr string
	}{
		{
			name: "stateful_value_param_referencing_PtrStruct_rejected",
			files: map[string]string{
				"a.go": `package a
type Item struct { X int }
type Store interface { Put(x Item) }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(i *Item) { spec.PtrStruct(i) }
func _(s Store) { spec.Stateful(s) }
`,
			},
			wantErr: "cannot reference spec.PtrStruct Item",
		},
		{
			name: "alias_chain_value_field_referencing_PtrStruct_rejected",
			files: map[string]string{
				"a.go": `package a
type Item struct { X int }
type A1 = Item
type A2 = A1
type Bad struct { V A2 }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(i *Item) { spec.PtrStruct(i) }
func _(b *Bad)  { spec.Struct(b) }
`,
			},
			wantErr: "cannot reference spec.PtrStruct Item",
		},
		{
			name: "non_uniform_generic_recursion_on_PtrStruct_rejected",
			files: map[string]string{
				"a.go": `package a
type Pair[A, B any] struct { First A; Second B; Next *Pair[B, A] }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _[A, B any](p *Pair[A, B]) { spec.PtrStruct(p) }
`,
			},
			wantErr: "non-uniform recursive type",
		},
		{
			name: "min_len_gt_zero_on_recursive_PtrStruct_slice_rejected",
			files: map[string]string{
				"a.go": `package a
type Tree struct { Val int; Kids []*Tree }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(tr *Tree) {
	spec.PtrStruct(tr)
	spec.Len(&tr.Kids, 1, 3)
}
`,
			},
			wantErr: "spec.MinLen=1 > 0",
		},
		{
			name: "ambiguous_two_named_PtrStruct_siblings_rejected",
			files: map[string]string{
				"a.go": `package a
type Item struct { X int }
type Holder struct { P *Item }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(i *Item)   { spec.PtrStruct(i, spec.Name("ItemA")) }
func _(i *Item)   { spec.PtrStruct(i, spec.Name("ItemB")) }
func _(h *Holder) { spec.Struct(h) }
`,
			},
			wantErr: "ambiguous sibling specs for Item",
		},
		{
			name: "ambiguous_two_named_concrete_generic_variants_rejected",
			files: map[string]string{
				"a.go": `package a
type Page[T any] struct { Items []T }
type Holder struct { P Page[int] }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(p *Page[int]) { spec.Struct(p, spec.Name("IntPageA")) }
func _(p *Page[int]) { spec.Struct(p, spec.Name("IntPageB")) }
func _(h *Holder)    { spec.Struct(h) }
`,
			},
			wantErr: "ambiguous sibling specs",
		},
		{
			name: "generic_mutual_recursion_rejected",
			files: map[string]string{
				"a.go": `package a
type Alpha[T any] struct { V T; B *Beta[T] }
type Beta[T any]  struct { V T; A *Alpha[T] }
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _[T any](x *Alpha[T]) { spec.Struct(x) }
func _[T any](x *Beta[T])  { spec.Struct(x) }
`,
			},
			wantErr: "generic mutually recursive struct cycle detected",
		},
	}

	// Copylocks rejection on spec.Struct for [2]sync.Mutex and sync.{RWMutex,WaitGroup,Cond,Map,Pool}.
	copylockTypes := []struct {
		name string
		typ  string
	}{
		{"array_of_mutex", "[2]sync.Mutex"},
		{"rwmutex", "sync.RWMutex"},
		{"waitgroup", "sync.WaitGroup"},
		{"cond", "sync.Cond"},
		{"map", "sync.Map"},
		{"pool", "sync.Pool"},
	}
	for _, ct := range copylockTypes {
		rejectCases = append(rejectCases, struct {
			name    string
			files   map[string]string
			wantErr string
		}{
			name: "copylocks_" + ct.name,
			files: map[string]string{
				"a.go": "package a\nimport \"sync\"\ntype S struct { lock " + ct.typ + "; X int }\n",
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(s *S) { spec.Struct(s) }
`,
			},
			wantErr: "copylocks",
		})
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			d := setupSpecTestModule(t, tc.files)
			_, _, err := Run(Options{Dir: d})
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("expected error containing %q, got: %v", tc.wantErr, err)
			}
		})
	}
}
