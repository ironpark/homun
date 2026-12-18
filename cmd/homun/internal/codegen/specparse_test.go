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
