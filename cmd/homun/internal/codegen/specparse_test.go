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
	if !strings.Contains(string(generated), specGeneratedHeader) {
		t.Fatalf("missing spec header in generated output")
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

func TestSpecDifferentialByteIdentityAndBidirectionalReplay(t *testing.T) {
	// Legacy tag fixture vs spec twin must produce byte-identical bodies (after header)
	// and replay the exact same v1: Choice-Tape tokens in both directions with identical values.
	tagDir := setupSpecTestModule(t, map[string]string{
		"types.go": `package twin

import "time"

type Tier string

type Item struct {
	SKU   string ` + "`homun:\"min_len=2,max_len=6\"`" + `
	Count int    ` + "`homun:\"min=1,max=10\"`" + `
}

type Node struct {
	Val  int     ` + "`homun:\"min=0,max=50\"`" + `
	Next []*Node ` + "`homun:\"min_len=0,max_len=2\"`" + `
}

type Expr struct {
	Name string    ` + "`homun:\"min_len=1,max_len=4\"`" + `
	Call *CallExpr
}

type CallExpr struct {
	Args []Expr ` + "`homun:\"min_len=0,max_len=2\"`" + `
}

type Page[T any] struct {
	Items []T ` + "`homun:\"min_len=0,max_len=3\"`" + `
	Total int ` + "`homun:\"min=0,max=20\"`" + `
}

type Record struct {
	Tier     Tier          ` + "`homun:\"oneof=FREE|PRO|VIP\"`" + `
	Code     int           ` + "`homun:\"oneof=10|20|30\"`" + `
	Weight   float32       ` + "`homun:\"min=0.1,max=1.5\"`" + `
	Timeout  time.Duration ` + "`homun:\"min=1s,max=5s\"`" + `
	Created  time.Time     ` + "`homun:\"min=2025-01-01,max=2025-12-31\"`" + `
	ItemList []Item        ` + "`homun:\"min_len=1,max_len=3\"`" + `
	Tree     Node
	AST      Expr
	Paged    Page[int]
}
`,
	})
	specDir := setupSpecTestModule(t, map[string]string{
		"types.go": `package twin

import "time"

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
	Tier     Tier
	Code     int
	Weight   float32
	Timeout  time.Duration
	Created  time.Time
	ItemList []Item
	Tree     Node
	AST      Expr
	Paged    Page[int]
}
`,
		"spec_test.go": `package twin

import (
	"time"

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

// Alpha-renamed type param E (declaration uses T) must still emit identical PageGens[T any].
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
	spec.Range(&r.Timeout, time.Second, 5*time.Second)
	spec.TimeRange(&r.Created, "2025-01-01", "2025-12-31")
	spec.Len(&r.ItemList, 1, 3)
}
`,
	})

	// Order in -type matches stem-sorted order: CallExpr, Expr, Item, Node, Page, Record.
	_, tagBytes, err := Run(Options{
		Dir:   tagDir,
		Types: []string{"CallExpr", "Expr", "Item", "Node", "Page", "Record"},
		Out:   "gen_homun_test.go",
	})
	if err != nil {
		t.Fatalf("legacy tag Run failed: %v", err)
	}
	_, specBytes, err := Run(Options{Dir: specDir})
	if err != nil {
		t.Fatalf("spec Run failed: %v", err)
	}

	normTag := strings.Replace(string(tagBytes), generatedHeader, specGeneratedHeader, 1)
	normTag = strings.ReplaceAll(normTag, "types and homun tags.", "types and homun specs.")
	if normTag != string(specBytes) {
		t.Fatalf("tag vs spec generated output diverged!\n--- TAG ---\n%s\n--- SPEC ---\n%s", normTag, string(specBytes))
	}

	// Bidirectional replay + decoded value check: generate a v1 token in tagDir, replay in specDir.
	// Uses canonical structural encoding (no heap pointer addresses) and also checks all-zero tape.
	captureTest := `package twin

import (
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/ironpark/homun"
)

func canonicalRecord(r Record) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Tier=%q Code=%d Weight=%g Timeout=%d Created=%d Items=%v Tree=%s AST=%s Paged=%v/%d",
		r.Tier, r.Code, r.Weight, int64(r.Timeout), r.Created.UnixNano(), r.ItemList,
		canonicalNode(r.Tree), canonicalExpr(r.AST), r.Paged.Items, r.Paged.Total)
	return b.String()
}

func canonicalNode(n Node) string {
	parts := make([]string, len(n.Next))
	for i, c := range n.Next {
		if c == nil {
			parts[i] = "nil"
		} else {
			parts[i] = canonicalNode(*c)
		}
	}
	return fmt.Sprintf("N(%d,[%s])", n.Val, strings.Join(parts, ","))
}

func canonicalExpr(e Expr) string {
	if e.Call == nil {
		return fmt.Sprintf("E(%q,nil)", e.Name)
	}
	parts := make([]string, len(e.Call.Args))
	for i, a := range e.Call.Args {
		parts[i] = canonicalExpr(a)
	}
	return fmt.Sprintf("E(%q,C([%s]))", e.Name, strings.Join(parts, ","))
}

func TestReplayRoundTrip(t *testing.T) {
	tokenFile := os.Getenv("TWIN_TOKEN_FILE")
	valFile := os.Getenv("TWIN_VAL_FILE")
	mode := os.Getenv("TWIN_MODE")

	prop := func(t *homun.T) {
		r := t.Draw("rec", DefaultRecordGens().Gen())
		got := canonicalRecord(r)
		if mode == "capture" && r.Code == 20 && len(r.ItemList) >= 2 {
			_ = os.WriteFile(valFile, []byte(got), 0o644)
			t.Fatalf("trigger")
		}
		if mode == "replay" {
			want, err := os.ReadFile(valFile)
			if err != nil {
				t.Fatalf("read val: %v", err)
			}
			if got != string(want) {
				t.Fatalf("decoded value mismatch:\ngot:  %s\nwant: %s", got, string(want))
			}
		}
	}

	switch mode {
	case "capture":
		res := homun.Run("twin_rec", prop, homun.WithSeed(42), homun.WithChecks(500), homun.WithPropID("twin_rec"), homun.WithNoCache())
		if res.Passed || res.Replay == "" {
			t.Fatalf("expected failure with replay token, got %+v", res)
		}
		if err := os.WriteFile(tokenFile, []byte(res.Replay), 0o644); err != nil {
			t.Fatalf("write token: %v", err)
		}
	case "replay":
		tok, err := os.ReadFile(tokenFile)
		if err != nil {
			t.Fatalf("read token: %v", err)
		}
		homun.Replay(t, strings.TrimSpace(string(tok)), prop, homun.WithPropID("twin_rec"))
	case "zero_capture":
		// First check of seed with an immediate fail shrinks down to the all-zero tape.
		zeroProp := func(t *homun.T) {
			r := t.Draw("rec", DefaultRecordGens().Gen())
			_ = os.WriteFile(valFile, []byte(canonicalRecord(r)), 0o644)
			t.Fatalf("always")
		}
		res := homun.Run("twin_zero", zeroProp, homun.WithSeed(1), homun.WithChecks(1), homun.WithPropID("twin_zero"), homun.WithNoCache())
		if res.Passed || res.Replay == "" {
			t.Fatalf("expected failure with zero replay token")
		}
		if err := os.WriteFile(tokenFile, []byte(res.Replay), 0o644); err != nil {
			t.Fatalf("write token: %v", err)
		}
	case "zero_replay":
		tok, err := os.ReadFile(tokenFile)
		if err != nil {
			t.Fatalf("read token: %v", err)
		}
		homun.Replay(t, strings.TrimSpace(string(tok)), func(t *homun.T) {
			r := t.Draw("rec", DefaultRecordGens().Gen())
			want, err := os.ReadFile(valFile)
			if err != nil {
				t.Fatalf("read val: %v", err)
			}
			if got := canonicalRecord(r); got != string(want) {
				t.Fatalf("zero-tape decoded mismatch:\ngot:  %s\nwant: %s", got, string(want))
			}
		}, homun.WithPropID("twin_zero"))
	}
}
`
	for _, d := range []string{tagDir, specDir} {
		if err := os.WriteFile(filepath.Join(d, "replay_check_test.go"), []byte(captureTest), 0o644); err != nil {
			t.Fatalf("write replay test: %v", err)
		}
	}

	tmp := t.TempDir()
	tokPath := filepath.Join(tmp, "tok.txt")
	valPath := filepath.Join(tmp, "val.txt")

	runEnv := func(dir, mode string) {
		t.Helper()
		cmd := exec.Command("go", "test", "-count=1", "-run", "^TestReplayRoundTrip$", ".")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "TWIN_MODE="+mode, "TWIN_TOKEN_FILE="+tokPath, "TWIN_VAL_FILE="+valPath)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("mode=%s in %s failed: %v\n%s", mode, dir, err, string(out))
		}
	}
	// Direction 1: Tag -> Spec (nontrivial + all-zero)
	runEnv(tagDir, "capture")
	runEnv(specDir, "replay")
	runEnv(tagDir, "zero_capture")
	runEnv(specDir, "zero_replay")
	// Direction 2: Spec -> Tag (nontrivial + all-zero)
	runEnv(specDir, "capture")
	runEnv(tagDir, "replay")
	runEnv(specDir, "zero_capture")
	runEnv(tagDir, "zero_replay")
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
			name: "tag mix fails with migration hint",
			files: map[string]string{
				"a.go": `package a
type Item struct {
	SKU string ` + "`homun:\"min_len=2,max_len=8\"`" + `
}
`,
				"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(x *Item) {
	spec.Struct(x)
}
`,
			},
			wantErr: "mixes `homun:\"\"` struct tags with spec.Struct",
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

	// Legacy collision check: create a legacy generated file defining SGens alongside spec.
	if err := os.Remove(filepath.Join(dir, defaultInPkgSpecOut)); err != nil {
		t.Fatalf("remove orphan: %v", err)
	}
	if _, _, err := Run(Options{Dir: dir, Types: []string{"S"}, Out: "s_homun_test.go"}); err != nil {
		t.Fatalf("legacy Run failed: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a_test.go"), []byte("package a\nimport \"github.com/ironpark/homun/spec\"\nfunc _(x *S) { spec.Struct(x) }\n"), 0o644); err != nil {
		t.Fatalf("restore a_test.go: %v", err)
	}
	_, _, err = Run(Options{Dir: dir})
	if err == nil || !strings.Contains(err.Error(), "collides with existing declaration") {
		t.Fatalf("expected collision error with legacy generated file, got: %v", err)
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

	// 4. Legacy flag mode with ignored sync.Mutex must preserve backward compatibility!
	dirLegacy := setupSpecTestModule(t, map[string]string{
		"a.go": `package a
import "sync"
type Counter struct {
	N  int
	mu sync.Mutex ` + "`homun:\"-\"`" + `
}
`,
	})
	if _, _, err := Run(Options{Dir: dirLegacy, Types: []string{"Counter"}, Out: "counter_homun_test.go"}); err != nil {
		t.Fatalf("legacy flag mode regression on ignored sync.Mutex: %v", err)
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
		defaultInPkgSpecOut: specGeneratedHeader + "\n\npackage old\n",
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
	handWritten := specGeneratedHeader + " (hand-written note)\n\npackage a\n\nconst HandKeep = 1\n"
	dirHeader := setupSpecTestModule(t, map[string]string{
		"a.go":              "package a\ntype S struct{ N int }\n",
		"a_test.go":         "package a\nimport \"github.com/ironpark/homun/spec\"\nfunc _(x *S) { spec.Struct(x) }\n",
		defaultInPkgSpecOut: handWritten,
	})
	if _, _, err := Run(Options{Dir: dirHeader}); err == nil || !strings.Contains(err.Error(), "refusing to overwrite") {
		t.Fatalf("expected overwrite refusal on near-match header, got: %v", err)
	}
	if _, _, err := Run(Options{Dir: dirHeader, Check: true}); err == nil || !strings.Contains(err.Error(), "not spec-owned") {
		t.Fatalf("expected not spec-owned error in -check mode, got: %v", err)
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

	// 4. Migration hints use actual param name and valid Go duration expressions.
	dirHint := setupSpecTestModule(t, map[string]string{
		"a.go": `package a
import "time"
type S struct {
	Wait time.Duration ` + "`homun:\"min=1s,max=30s\"`" + `
	Opt  *int          ` + "`homun:\"min=1,max=5\"`" + `
}
`,
		"a_test.go": `package a
import "github.com/ironpark/homun/spec"
func _(myOrder *S) { spec.Struct(myOrder) }
`,
	})
	_, _, err = Run(Options{Dir: dirHint})
	if err == nil {
		t.Fatalf("expected tag mix error")
	}
	if !strings.Contains(err.Error(), "spec.Range(&myOrder.Wait, time.Second, 30*time.Second)") {
		t.Fatalf("expected valid Go duration hint with actual param name, got:\n%v", err)
	}
	if !strings.Contains(err.Error(), "spec.Custom(&myOrder.Opt") {
		t.Fatalf("expected pointer-field Custom hint, got:\n%v", err)
	}
}
