package codegen_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/ironpark/homun/cmd/homun/internal/codegen"
)

func repoRoot(t *testing.T) string {
	t.Helper()
	// This test lives at <root>/cmd/homun/internal/codegen.
	abs, err := filepath.Abs(filepath.Join("..", "..", "..", ".."))
	if err != nil {
		t.Fatalf("resolve repo root: %v", err)
	}
	return abs
}

func setupTempFixtureModule(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	root := repoRoot(t)

	gomod := fmt.Sprintf("module example.com/fixture\n\ngo 1.27\n\nrequire github.com/ironpark/homun v0.0.0\n\nreplace github.com/ironpark/homun => %s\n", filepath.ToSlash(root))
	if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(gomod), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	return dir
}

func runGo(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("go", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go %s failed: %v\n%s", strings.Join(args, " "), err, string(out))
	}
	return string(out)
}

func TestGenerateStructOrderDomainEndToEnd(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"order.go": `package order

import "uuid"

type Tier string

type Item struct {
	SKU      string
	Price    int64
	Quantity int
}

type Order struct {
	ID       uuid.UUID
	UserTier Tier
	Items    []Item
	Coupon   *int64
	internal string
}

func (o Order) Subtotal() int64 {
	var total int64
	for _, it := range o.Items {
		total += it.Price * int64(it.Quantity)
	}
	return total
}

func (o Order) FinalPrice() int64 {
	sub := o.Subtotal()
	if o.Coupon == nil {
		return sub
	}
	if *o.Coupon >= sub {
		return 0
	}
	return sub - *o.Coupon
}
`,
		"order_test.go": `package order

import (
	"regexp"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
)

func genSKU() homun.Gen[string] {
	return gen.StringRegex("^[A-Z]{3}-[0-9]{4}$")
}

func _(it *Item) {
	spec.Struct(it)
	spec.Custom(&it.SKU, genSKU)
	spec.Range(&it.Price, 100, 1_000_000)
	spec.Range(&it.Quantity, 1, 50)
}

func _(o *Order) {
	spec.Struct(o)
	spec.Len(&o.Items, 1, 10)
	spec.Range(spec.Elem(&o.Coupon), 500, 10000)
	spec.Ignore(&o.internal)
}

func TestGeneratedOrderInvariants(t *testing.T) {
	skuRe := regexp.MustCompile("^[A-Z]{3}-[0-9]{4}$")
	og := DefaultOrderGens()
	og.UserTier = gen.OneOf[Tier]("FREE", "PRO", "ENTERPRISE")

	homun.Check(t, func(t *homun.T) {
		ord := t.Draw("order", og.Gen())
		if len(ord.Items) < 1 || len(ord.Items) > 10 {
			t.Fatalf("items len out of range: %d", len(ord.Items))
		}
		if ord.Coupon != nil && (*ord.Coupon < 500 || *ord.Coupon > 10000) {
			t.Fatalf("coupon out of range: %d", *ord.Coupon)
		}
		if ord.internal != "" {
			t.Fatalf("ignored internal field was populated: %q", ord.internal)
		}
		for _, it := range ord.Items {
			if !skuRe.MatchString(it.SKU) {
				t.Fatalf("invalid SKU %q", it.SKU)
			}
			if it.Price < 100 || it.Price > 1_000_000 {
				t.Fatalf("price out of range: %d", it.Price)
			}
		}
		if fp := ord.FinalPrice(); fp < 0 || fp > ord.Subtotal() {
			t.Fatalf("discount invariant violated: final=%d subtotal=%d", fp, ord.Subtotal())
		}
	}, homun.WithChecks(50), homun.WithSeed(42), homun.WithNoCache())
}
`,
	})

	outPath, code, err := codegen.Run(codegen.Options{Dir: dir})
	if err != nil {
		t.Fatalf("codegen.Run failed: %v", err)
	}
	if !strings.HasSuffix(outPath, "_homun_test.go") {
		t.Fatalf("expected *_homun_test.go default output, got %s", outPath)
	}
	if !strings.Contains(string(code), "var _ = homun.CodegenV1") {
		t.Fatalf("missing CodegenV1 guard in generated output:\n%s", string(code))
	}

	// -check must pass when up to date.
	if _, _, err := codegen.Run(codegen.Options{Dir: dir, Check: true}); err != nil {
		t.Fatalf("-check failed on fresh file: %v", err)
	}

	// Production Zero-Leak check: non-test build deps of fixture package must NOT contain homun!
	prodDeps := runGo(t, dir, "list", "-f", `{{range .Deps}}{{.}}{{"\n"}}{{end}}`, ".")
	if strings.Contains(prodDeps, "github.com/ironpark/homun") {
		t.Fatalf("production package leaked homun dependency:\n%s", prodDeps)
	}

	// Generated code must compile and pass `go test -race`!
	runGo(t, dir, "test", "-count=1", "-race", "-v", ".")

	// Mutate generated file and confirm -check detects drift cleanly.
	if err := os.WriteFile(outPath, append(code, []byte("\n// drift\n")...), 0o644); err != nil {
		t.Fatalf("mutate file: %v", err)
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: dir, Check: true}); !errors.Is(err, codegen.ErrDrift) {
		t.Fatalf("expected ErrDrift on modified generated file, got %v", err)
	}
}

func TestGenerateStatefulKVStoreEndToEnd(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"kv.go": `package kv

import (
	"context"
	"sync"
)

type Reader interface {
	Get(ctx context.Context, key string) (int64, bool)
}

type KVStore interface {
	Reader
	Put(key string, val int64) error
	Delete(key string) (bool, error)
}

type MemKV struct {
	mu sync.Mutex
	m  map[string]int64
}

func NewMemKV() *MemKV { return &MemKV{m: make(map[string]int64)} }

func (s *MemKV) Put(key string, val int64) error {
	s.mu.Lock()
	s.m[key] = val
	s.mu.Unlock()
	return nil
}

func (s *MemKV) Get(_ context.Context, key string) (int64, bool) {
	s.mu.Lock()
	v, ok := s.m[key]
	s.mu.Unlock()
	return v, ok
}

func (s *MemKV) Delete(key string) (bool, error) {
	s.mu.Lock()
	_, ok := s.m[key]
	delete(s.m, key)
	s.mu.Unlock()
	return ok, nil
}
`,
		"kv_test.go": `package kv

import (
	"fmt"
	"maps"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _(s KVStore) {
	spec.Stateful(s)
}

type refModel map[string]int64

type kvSpec struct{}

func (kvSpec) InitSUT() KVStore    { return NewMemKV() }
func (kvSpec) InitModel() refModel { return make(refModel) }

func (kvSpec) ModelPut(m *refModel, args KVStorePutArgs, gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	(*m)[args.Key] = args.Val
	return nil
}

func (kvSpec) ModelGet(m *refModel, args KVStoreGetArgs, gotRes0 int64, gotRes1 bool) error {
	wantVal, wantOk := (*m)[args.Key]
	if gotRes1 != wantOk || gotRes0 != wantVal {
		return fmt.Errorf("Get(%q) got=(%d,%v) want=(%d,%v)", args.Key, gotRes0, gotRes1, wantVal, wantOk)
	}
	return nil
}

func (kvSpec) ModelDelete(m *refModel, args KVStoreDeleteArgs, gotRes0 bool, gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	_, existed := (*m)[args.Key]
	delete(*m, args.Key)
	if gotRes0 != existed {
		return fmt.Errorf("Delete(%q) got=%v want=%v", args.Key, gotRes0, existed)
	}
	return nil
}

func TestGeneratedStatefulSequentialAndParallel(t *testing.T) {
	keyGen := gen.OneOf("a", "b", "c")
	suite := NewKVStoreSuite[refModel](kvSpec{}).
		WithPutArgs(func(refModel) homun.Gen[KVStorePutArgs] {
			return homun.Custom(func(s *homun.Source) KVStorePutArgs {
				return KVStorePutArgs{Key: s.Draw(keyGen), Val: s.Draw(gen.IntRange[int64](-10, 10))}
			})
		}).
		WithGetArgs(func(refModel) homun.Gen[KVStoreGetArgs] {
			return keyGen.Map(func(k string) KVStoreGetArgs { return KVStoreGetArgs{Key: k} })
		}).
		WithDeleteArgs(func(refModel) homun.Gen[KVStoreDeleteArgs] {
			return keyGen.Map(func(k string) KVStoreDeleteArgs { return KVStoreDeleteArgs{Key: k} })
		}).
		WeightPut(4).
		WeightGet(3).
		WeightDelete(2).
		MaxSteps(30)

	// 1. Sequential stateful.Run
	stateful.Run(t, suite.Config(), homun.WithChecks(40), homun.WithSeed(1), homun.WithNoCache())

	// 2. Concurrent stateful.RunParallel using the exact same generated suite!
	pCfg := suite.ParallelConfig(func(m refModel) refModel { return maps.Clone(m) })
	pCfg.Workers = 3
	pCfg.MaxPrefixSteps = 3
	pCfg.MaxParallelSteps = 3
	pCfg.EqualModel = func(a, b refModel) bool { return maps.Equal(a, b) }
	stateful.RunParallel(t, pCfg, homun.WithChecks(25), homun.WithSeed(2))
}
`,
	})

	_, code, err := codegen.Run(codegen.Options{Dir: dir})
	if err != nil {
		t.Fatalf("codegen.Run stateful failed: %v", err)
	}
	if !strings.Contains(string(code), "context.Background()") {
		t.Fatalf("expected auto-injected context.Background() in generated Get:\n%s", string(code))
	}

	// Production zero-leak check.
	prodDeps := runGo(t, dir, "list", "-f", `{{range .Deps}}{{.}}{{"\n"}}{{end}}`, ".")
	if strings.Contains(prodDeps, "github.com/ironpark/homun") {
		t.Fatalf("production package leaked homun dependency:\n%s", prodDeps)
	}

	// Generated stateful suite compiles & passes BOTH sequential Run and concurrent RunParallel!
	runGo(t, dir, "test", "-count=1", "-race", "-v", ".")
}

func TestCodegenUnsupportedErrors(t *testing.T) {
	t.Parallel()
	const badProdSrc = `package bad

import "time"

type HugeArrayStruct struct{ Raw [2048]byte }
type BadTimeRange struct{ At time.Time }
type ChanStruct struct{ Ch chan int }
type VariadicIface interface{ Log(args ...string) }
type HandleIface interface{ Begin() VariadicIface }
type A struct{ B B }
type B struct{ A *A }
type Tree []Tree
type TreeWrap struct{ Root Tree }
type FieldNamedGen struct{ Gen int }
type InvertedRange struct{ X int }
type Int8Overflow struct{ X int8 }
type WrongConstraintOnStr struct{ S string }
type BadTimeFormat struct{ At time.Time }
type Valid struct{ X int }
`

	// Unsupported Go type / interface / constraint / recursion constructs must fail loudly at generation time.
	for _, tc := range []struct {
		name string
		spec string
	}{
		{
			name: "oversized_array",
			spec: `package bad
import "github.com/ironpark/homun/spec"
func _(x *HugeArrayStruct) { spec.Struct(x) }
`,
		},
		{
			name: "bad_time_range",
			spec: `package bad
import "github.com/ironpark/homun/spec"
func _(x *BadTimeRange) {
	spec.Struct(x)
	spec.TimeRange(&x.At, "2026-01-01", "2025-01-01")
}
`,
		},
		{
			name: "chan_field",
			spec: `package bad
import "github.com/ironpark/homun/spec"
func _(x *ChanStruct) { spec.Struct(x) }
`,
		},
		{
			name: "variadic_method",
			spec: `package bad
import "github.com/ironpark/homun/spec"
func _(s VariadicIface) { spec.Stateful(s) }
`,
		},
		{
			name: "handle_return",
			spec: `package bad
import "github.com/ironpark/homun/spec"
func _(s HandleIface) { spec.Stateful(s) }
`,
		},
		{
			name: "mutual_recursion",
			spec: `package bad
import "github.com/ironpark/homun/spec"
func _(a *A) { spec.Struct(a) }
func _(b *B) { spec.Struct(b) }
`,
		},
		{
			name: "container_recursion",
			spec: `package bad
import "github.com/ironpark/homun/spec"
func _(x *TreeWrap) { spec.Struct(x) }
`,
		},
		{
			name: "field_named_Gen",
			spec: `package bad
import "github.com/ironpark/homun/spec"
func _(x *FieldNamedGen) { spec.Struct(x) }
`,
		},
		{
			name: "inverted_range",
			spec: `package bad
import "github.com/ironpark/homun/spec"
func _(x *InvertedRange) {
	spec.Struct(x)
	spec.Range(&x.X, 10, 2)
}
`,
		},
		{
			name: "int8_overflow",
			spec: `package bad
import "github.com/ironpark/homun/spec"
func _(x *Int8Overflow) {
	spec.Struct(x)
	spec.Max(&x.X, 128)
}
`,
		},
		{
			name: "wrong_constraint_on_str",
			spec: `package bad
import "github.com/ironpark/homun/spec"
func _(x *WrongConstraintOnStr) {
	spec.Struct(x)
	spec.Min(&x.S, 1)
}
`,
		},
		{
			name: "bad_time_format",
			spec: `package bad
import "github.com/ironpark/homun/spec"
func _(x *BadTimeFormat) {
	spec.Struct(x)
	spec.TimeMin(&x.At, "notadate")
}
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := setupTempFixtureModule(t, map[string]string{
				"bad.go":      badProdSrc,
				"bad_test.go": tc.spec,
			})
			if _, _, err := codegen.Run(codegen.Options{Dir: dir}); err == nil {
				t.Errorf("%s: expected clear error for unsupported construct, got nil", tc.name)
			}
		})
	}

	// Refuse to overwrite hand-written gen_homun_test.go without generated header.
	handDir := setupTempFixtureModule(t, map[string]string{
		"bad.go": badProdSrc,
		"bad_test.go": `package bad
import "github.com/ironpark/homun/spec"
func _(x *Valid) { spec.Struct(x) }
`,
		"gen_homun_test.go": "package bad\n// hand-written\n",
	})
	if _, _, err := codegen.Run(codegen.Options{Dir: handDir}); err == nil {
		t.Errorf("expected error when overwriting hand-written gen_homun_test.go")
	}
}

// TestCodegenReviewRegressionsCompileAndRun verifies all subtle Go edge cases:
//   - Named slice/map/pointer types (Tags, Meta, json.RawMessage, net.IP)
//   - Type aliases (type When = time.Time, type Ctx = context.Context)
//   - Blank struct field `_ int`
//   - Zero-arg/zero-result interface (no unused fmt import!)
//   - Duplicate result types (error, error) and colliding param names (x, X2, X)
//   - Interface named `M` (no shadowing of Model type parameter!)
//   - Package-level var named `gen` (import aliasing!)
func TestCodegenReviewRegressionsCompileAndRun(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"edge.go": `package edge

import (
	"context"
	"encoding/json"
	"net"
	"time"
)

var gen = 42 // collides with homun/gen import name -> must auto-alias!

type Tags []string
type Meta map[string]string
type When = time.Time
type Ctx = context.Context

type Rich struct {
	Tags Tags
	Meta Meta
	Raw  json.RawMessage
	IP   net.IP
	At   When
	Dur  time.Duration
	_    int
}

type Resetter interface {
	Reset()
	Flush()
}

type Tricky interface {
	Op(ctx Ctx, x, X2, X int, buf []byte) (error, error)
}

type M interface {
	Do()
}
`,
		"edge_spec_test.go": `package edge

import (
	"time"

	"github.com/ironpark/homun/spec"
)

func _(r *Rich) {
	spec.Struct(r)
	spec.Range(&r.Dur, time.Second, 5*time.Second)
}

func _(s Resetter) { spec.Stateful(s) }
func _(s Tricky)   { spec.Stateful(s) }
func _(s M)        { spec.Stateful(s) }
`,
	})

	if _, _, err := codegen.Run(codegen.Options{Dir: dir}); err != nil {
		t.Fatalf("codegen.Run failed on edge cases: %v", err)
	}

	// Generated code must compile cleanly under `go test` and `go vet`!
	runGo(t, dir, "vet", "./...")
	runGo(t, dir, "test", "-count=1", ".")
}

// TestCodegenRegexOneOfNetipDeepSnapshotAndTypeValidation verifies:
//   - `spec.Regex` (including `{m,n}` comma quantifiers) and `spec.OneOf` (strings & ints)
//   - `net/netip.Addr` well-known stdlib type
//   - Deep snapshotting of nested mutable stateful params & results (`[][]byte`, `map[string][]byte`, `*int`, mutable struct)
//   - Pre-write collision/visibility & `go/types` validation errors
func TestCodegenRegexOneOfNetipDeepSnapshotAndTypeValidation(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"adv.go": `package adv

import (
	"net/netip"
	"sync"
)

type Tier string
type Code int16

type Record struct {
	Code   string
	Tier   Tier
	Status Code
	Client netip.Addr
}

type Packet struct {
	Payload []byte
}

type Mutator interface {
	Send(frames [][]byte, hdr map[string][]byte, p *int, pkt Packet) ([][]byte, map[string][]byte, *int, Packet)
}

type mutatingSUT struct {
	mu         sync.Mutex
	mutatePrev bool
	lastFrame  []byte
	lastMap    map[string][]byte
	lastPtr    *int
	lastPkt    Packet
}

func (s *mutatingSUT) Send(frames [][]byte, hdr map[string][]byte, p *int, pkt Packet) ([][]byte, map[string][]byte, *int, Packet) {
	s.mu.Lock()
	defer s.mu.Unlock()
	// Mutate all inputs aggressively; deep-cloned args must shield ModelSend and ParallelRetries!
	for i := range frames {
		if len(frames[i]) > 0 {
			frames[i][0] ^= 0xff
		}
	}
	for k, v := range hdr {
		if len(v) > 0 {
			v[0] ^= 0xff
		}
		hdr[k] = v
	}
	if p != nil {
		*p = *p + 999
	}
	if len(pkt.Payload) > 0 {
		pkt.Payload[0] ^= 0xff
	}

	// In sequential mode, mutate previously returned buffers on the next call to prove
	// Observation captured a deep snapshot (not a shallow alias).
	if s.mutatePrev {
		if len(s.lastFrame) > 0 {
			s.lastFrame[0] = 0xaa
		}
		if s.lastMap != nil && len(s.lastMap["k"]) > 0 {
			s.lastMap["k"][0] = 0xcc
		}
		if s.lastPtr != nil {
			*s.lastPtr = -777
		}
		if len(s.lastPkt.Payload) > 0 {
			s.lastPkt.Payload[0] = 0xbb
		}
	}

	s.lastFrame = []byte{1, 2, 3}
	s.lastMap = map[string][]byte{"k": {4, 5}}
	n := 42
	s.lastPtr = &n
	s.lastPkt = Packet{Payload: []byte{6, 7}}
	return [][]byte{s.lastFrame}, s.lastMap, s.lastPtr, s.lastPkt
}
`,
		"adv_test.go": `package adv

import (
	"bytes"
	"fmt"
	"regexp"
	"slices"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _(r *Record) {
	spec.Struct(r)
	spec.Regex(&r.Code, ` + "`^[a-z]{3,6}-[0-9]{2,4}$`" + `)
	spec.OneOf(&r.Tier, "FREE", "PRO", "ENTERPRISE")
	spec.OneOf(&r.Status, 200, 400, 404, 500)
}

func _(p *Packet) { spec.Struct(p) }
func _(m Mutator) { spec.Stateful(m) }

func TestGeneratedConstraintsAndNetip(t *testing.T) {
	re := regexp.MustCompile("^[a-z]{3,6}-[0-9]{2,4}$")
	allowedTiers := []Tier{"FREE", "PRO", "ENTERPRISE"}
	allowedCodes := []Code{200, 400, 404, 500}

	homun.Check(t, func(t *homun.T) {
		r := t.Draw("rec", DefaultRecordGens().Gen())
		if !re.MatchString(r.Code) {
			t.Fatalf("Code %q did not match regex", r.Code)
		}
		if !slices.Contains(allowedTiers, r.Tier) {
			t.Fatalf("unexpected Tier %q", r.Tier)
		}
		if !slices.Contains(allowedCodes, r.Status) {
			t.Fatalf("unexpected Status %d", r.Status)
		}
		if !r.Client.IsValid() {
			t.Fatalf("expected valid netip.Addr")
		}
	}, homun.WithChecks(50), homun.WithSeed(11), homun.WithNoCache())
}

type mutSpec struct {
	mutatePrev bool
}

func (ms mutSpec) InitSUT() Mutator { return &mutatingSUT{mutatePrev: ms.mutatePrev} }
func (mutSpec) InitModel() int      { return 0 }
func (mutSpec) ModelSend(m *int, args MutatorSendArgs, res0 [][]byte, res1 map[string][]byte, res2 *int, res3 Packet) error {
	// Verify returned snapshots were NOT corrupted by subsequent SUT mutations.
	if len(res0) != 1 || !bytes.Equal(res0[0], []byte{1, 2, 3}) {
		return fmt.Errorf("res0 corrupted: %v", res0)
	}
	if !bytes.Equal(res1["k"], []byte{4, 5}) {
		return fmt.Errorf("res1 corrupted: %v", res1)
	}
	if res2 == nil || *res2 != 42 {
		return fmt.Errorf("res2 corrupted: %v", res2)
	}
	if !bytes.Equal(res3.Payload, []byte{6, 7}) {
		return fmt.Errorf("res3 corrupted: %v", res3.Payload)
	}
	*m++
	return nil
}

func TestStatefulDeepSnapshots(t *testing.T) {
	// 1. Direct proof: Invoke -> verify original a.args untouched -> second Invoke mutates
	//    all first-call returned buffers -> first Observation.Step still sees original snapshots!
	sut := &mutatingSUT{mutatePrev: true}
	pVal := 7
	act := MutatorSendAction[int]{
		spec: mutSpec{mutatePrev: true},
		args: MutatorSendArgs{
			Frames: [][]byte{{0x10, 0x20}},
			Hdr:    map[string][]byte{"h": {0x30, 0x40}},
			P:      &pVal,
			Pkt:    Packet{Payload: []byte{0x50, 0x60}},
		},
	}
	obs1 := act.Invoke(sut)
	if !bytes.Equal(act.args.Frames[0], []byte{0x10, 0x20}) {
		t.Fatalf("input Frames mutated by SUT: %x", act.args.Frames[0])
	}
	if !bytes.Equal(act.args.Hdr["h"], []byte{0x30, 0x40}) {
		t.Fatalf("input Hdr mutated by SUT: %x", act.args.Hdr["h"])
	}
	if *act.args.P != 7 {
		t.Fatalf("input P mutated by SUT: got %d, want 7", *act.args.P)
	}
	if !bytes.Equal(act.args.Pkt.Payload, []byte{0x50, 0x60}) {
		t.Fatalf("input Pkt.Payload mutated by SUT: %x", act.args.Pkt.Payload)
	}
	// Second call aggressively mutates all buffers returned by the first call!
	_ = act.Invoke(sut)
	var model int
	if err := obs1.Step(&model); err != nil {
		t.Fatalf("first Observation was corrupted by second SUT call: %v", err)
	}
	if model != 1 {
		t.Fatalf("expected model=1, got %d", model)
	}

	// 2. Sequential & Parallel suites via generated builder.
	stateful.Run(t, NewMutatorSuite(mutSpec{mutatePrev: true}).MaxSteps(10).Config(), homun.WithChecks(20), homun.WithSeed(3), homun.WithNoCache())

	cfg := NewMutatorSuite(mutSpec{mutatePrev: false}).MaxSteps(10).ParallelConfig(func(m int) int { return m })
	cfg.Workers = 2
	cfg.MaxPrefixSteps = 2
	cfg.MaxParallelSteps = 3
	cfg.ParallelRetries = 3
	cfg.EqualModel = func(a, b int) bool { return a == b }
	stateful.RunParallel(t, cfg, homun.WithChecks(10), homun.WithSeed(5), homun.WithNoCache())
}
`,
	})

	if _, _, err := codegen.Run(codegen.Options{Dir: dir}); err != nil {
		t.Fatalf("codegen.Run failed: %v", err)
	}

	runGo(t, dir, "vet", "./...")
	runGo(t, dir, "test", "-count=1", "-race", "-v", ".")

	// Generated file must support generate -> regenerate -> `-check` without self-colliding
	// with its own declarations, and have 0644 permissions.
	regenDir := setupTempFixtureModule(t, map[string]string{
		"rec.go": `package rec

type Item struct {
	Name string
}
`,
		"rec_test.go": `package rec

import "github.com/ironpark/homun/spec"

func _(it *Item) {
	spec.Struct(it)
	spec.Len(&it.Name, 1, 8)
}
`,
	})
	genOut, _, err := codegen.Run(codegen.Options{Dir: regenDir})
	if err != nil {
		t.Fatalf("first codegen.Run failed: %v", err)
	}
	if fi, err := os.Stat(genOut); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o644) {
		t.Fatalf("expected 0644 permissions on generated file, got %v (err=%v)", fi.Mode().Perm(), err)
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: regenDir}); err != nil {
		t.Fatalf("second codegen.Run self-collided: %v", err)
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: regenDir, Check: true}); err != nil {
		t.Fatalf("-check failed: %v", err)
	}

	// Error & visibility validation cases:
	const badSrc = `package bad

import (
	"bytes"
	"sync"
	"time"
)

type secret int
type PublicAlias = secret

type Collide interface{ Do() }
type CollideModel struct{} // collides with generated CollideModel!

type LeakType struct {
	Secret secret
}

type ExportedAliasHolder struct {
	Pub PublicAlias
}

type BadRegex struct {
	S string
}

type BadOneOfInt struct {
	X int8
}

type BadOneOfFloat struct {
	F float64
}

type MinOnlyFloat struct {
	F float64
}

type MinOnlyDur struct {
	D time.Duration
}

type MinLenOnlySlice struct {
	S []int
}

type Locked struct {
	mu sync.Mutex
	V  int
}

type LockIface interface {
	Use(l *Locked)
}

type Node struct {
	Next *Node
}

type RecResultIface interface {
	Head() *Node
}

type MutKeyIface interface {
	Put(m map[*int]string)
}

type ExtMutResultIface interface {
	Buf() bytes.Buffer
}
`

	// Exported alias hiding an unexported underlying type IS legally accessible from bad_test!
	aliasExtDir := setupTempFixtureModule(t, map[string]string{
		"bad.go": badSrc,
		"bad_ext_test.go": `package bad_test

import (
	"example.com/fixture"
	"github.com/ironpark/homun/spec"
)

func _(e *bad.ExportedAliasHolder) {
	spec.Struct(e)
}
`,
	})
	if _, _, err := codegen.Run(codegen.Options{Dir: aliasExtDir}); err != nil {
		t.Errorf("expected exported alias to succeed in external pkg bad_test, got: %v", err)
	} else {
		runGo(t, aliasExtDir, "test", "-count=1", ".")
	}

	for _, tc := range []struct {
		name     string
		testFile string
		testSrc  string
		msg      string
	}{
		{
			name:     "collide_model",
			testFile: "bad_test.go",
			testSrc: `package bad
import "github.com/ironpark/homun/spec"
func _(c Collide) { spec.Stateful(c) }
`,
			msg: "expected collision error for pre-existing CollideModel",
		},
		{
			name:     "leak_unexported_ext_pkg",
			testFile: "bad_ext_test.go",
			testSrc: `package bad_test
import (
	"example.com/fixture"
	"github.com/ironpark/homun/spec"
)
func _(l *bad.LeakType) { spec.Struct(l) }
`,
			msg: "expected unexported field type error when generating into external pkg bad_test",
		},
		{
			name:     "bad_regex",
			testFile: "bad_test.go",
			testSrc: `package bad
import "github.com/ironpark/homun/spec"
func _(x *BadRegex) {
	spec.Struct(x)
	spec.Regex(&x.S, "[unclosed")
}
`,
			msg: "expected invalid regex compile error",
		},
		{
			name:     "bad_oneof_int8_overflow",
			testFile: "bad_test.go",
			testSrc: `package bad
import "github.com/ironpark/homun/spec"
func _(x *BadOneOfInt) {
	spec.Struct(x)
	spec.OneOf(&x.X, 1, 200)
}
`,
			msg: "expected int8 overflow error for oneof 200",
		},
		{
			name:     "bad_oneof_float",
			testFile: "bad_test.go",
			testSrc: `package bad
import "github.com/ironpark/homun/spec"
func _(x *BadOneOfFloat) {
	spec.Struct(x)
	spec.OneOf(&x.F, 1.5, 2.5)
}
`,
			msg: "expected error for oneof on float64",
		},
		{
			name:     "min_only_float",
			testFile: "bad_test.go",
			testSrc: `package bad
import "github.com/ironpark/homun/spec"
func _(x *MinOnlyFloat) {
	spec.Struct(x)
	spec.Min(&x.F, 5000)
}
`,
			msg: "expected error for Min(5000) without Max on float64",
		},
		{
			name:     "min_only_dur",
			testFile: "bad_test.go",
			testSrc: `package bad
import (
	"time"
	"github.com/ironpark/homun/spec"
)
func _(x *MinOnlyDur) {
	spec.Struct(x)
	spec.Min(&x.D, 48*time.Hour)
}
`,
			msg: "expected error for Min(48h) without Max on time.Duration",
		},
		{
			name:     "min_len_only_slice",
			testFile: "bad_test.go",
			testSrc: `package bad
import "github.com/ironpark/homun/spec"
func _(x *MinLenOnlySlice) {
	spec.Struct(x)
	spec.MinLen(&x.S, 20)
}
`,
			msg: "expected error for MinLen(20) without MaxLen on []int",
		},
		{
			name:     "lock_iface",
			testFile: "bad_test.go",
			testSrc: `package bad
import "github.com/ironpark/homun/spec"
func _(s LockIface) { spec.Stateful(s) }
`,
			msg: "expected error for non-copyable lock value in stateful param",
		},
		{
			name:     "rec_result_iface",
			testFile: "bad_test.go",
			testSrc: `package bad
import "github.com/ironpark/homun/spec"
func _(s RecResultIface) { spec.Stateful(s) }
`,
			msg: "expected error for recursive stateful result *Node",
		},
		{
			name:     "mut_key_iface",
			testFile: "bad_test.go",
			testSrc: `package bad
import "github.com/ironpark/homun/spec"
func _(s MutKeyIface) { spec.Stateful(s) }
`,
			msg: "expected error for mutable map key map[*int]string",
		},
		{
			name:     "ext_mut_result_iface",
			testFile: "bad_test.go",
			testSrc: `package bad
import "github.com/ironpark/homun/spec"
func _(s ExtMutResultIface) { spec.Stateful(s) }
`,
			msg: "expected error for external struct with unexported mutable field (bytes.Buffer)",
		},
		{
			name:     "duplicate_struct_spec",
			testFile: "bad_test.go",
			testSrc: `package bad
import "github.com/ironpark/homun/spec"
func _(l *LeakType) { spec.Struct(l) }
func _(l *LeakType) { spec.Struct(l) }
`,
			msg: "expected duplicate spec.Struct error",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			errDir := setupTempFixtureModule(t, map[string]string{
				"bad.go":    badSrc,
				tc.testFile: tc.testSrc,
			})
			if _, _, err := codegen.Run(codegen.Options{Dir: errDir}); err == nil {
				t.Error(tc.msg)
			}
		})
	}
}

// TestPillar2GenericsSkipMethodsAndCustomArgs verifies:
//   - Generic structs (Page[T any], Pair[K Key, V any]) and nested sibling generic instantiations (Catalog -> Page[Item], Box[Box[int]])
//   - Generic interfaces (Repo[K comparable, V any]) with immutable types (zero boilerplate) and mutable []byte (WithCloneV / NoCloneV / Validate)
//   - spec.Skip and spec.CustomArgs with Prepare<Method> rebuilding single-use io.Reader across ParallelRetries
//   - External test package generation (`ext_gen_homun_test.go`)
//   - Polymorphic recursion, unexported constraint, and stateful spec validation errors
func TestPillar2GenericsSkipMethodsAndCustomArgs(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"generic.go": `package genfx

import (
	"bytes"
	"io"
	"slices"
	"sync"
)

type Key interface {
	~string | ~int
}

type Item struct {
	ID int
}

type Box[T any] struct {
	Val T
}

type Page[T any] struct {
	Items []T
	Total int
}

type Pair[K Key, V any] struct {
	Key K
	Val V
}

type Catalog struct {
	Pages  Page[Item]
	Nested Box[Box[int]]
}

type Repo[K comparable, V any] interface {
	Put(k K, v V) error
	Get(k K) (V, bool)
	Delete(k K)
}

type MemRepo[K comparable, V any] struct {
	mu          sync.Mutex
	m           map[K]V
	mutateBytes bool
}

func NewMemRepo[K comparable, V any](mutateBytes bool) *MemRepo[K, V] {
	return &MemRepo[K, V]{m: make(map[K]V), mutateBytes: mutateBytes}
}

func (r *MemRepo[K, V]) Put(k K, v V) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if b, ok := any(v).([]byte); ok && r.mutateBytes {
		cp := slices.Clone(b)
		if len(b) > 0 {
			b[0] ^= 0xff // aggressively mutate caller slice to test WithCloneV!
		}
		r.m[k] = any(cp).(V)
		return nil
	}
	r.m[k] = v
	return nil
}

func (r *MemRepo[K, V]) Get(k K) (V, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	v, ok := r.m[k]
	return v, ok
}

func (r *MemRepo[K, V]) Delete(k K) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.m, k)
}

type BlobStore interface {
	Put(key string, r io.Reader) error
	Get(key string) ([]byte, bool)
	Close() error
}

type MemBlobStore struct {
	mu sync.Mutex
	m  map[string][]byte
}

func NewMemBlobStore() *MemBlobStore { return &MemBlobStore{m: make(map[string][]byte)} }

func (s *MemBlobStore) Put(key string, r io.Reader) error {
	data, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.m[key] = bytes.Clone(data)
	s.mu.Unlock()
	return nil
}

func (s *MemBlobStore) Get(key string) ([]byte, bool) {
	s.mu.Lock()
	v, ok := s.m[key]
	s.mu.Unlock()
	return bytes.Clone(v), ok
}

func (s *MemBlobStore) Close() error { return nil }
`,
		"generic_test.go": `package genfx

import (
	"bytes"
	"fmt"
	"io"
	"maps"
	"slices"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _(x *Item) {
	spec.Struct(x)
	spec.Range(&x.ID, 1, 100)
}

func _[T any](x *Box[T]) {
	spec.Struct(x)
}

func _[T any](x *Page[T]) {
	spec.Struct(x)
	spec.Len(&x.Items, 0, 4)
	spec.Range(&x.Total, 0, 50)
}

func _[K Key, V any](x *Pair[K, V]) {
	spec.Struct(x)
}

func _(x *Catalog) {
	spec.Struct(x)
}

func _[K comparable, V any](s Repo[K, V]) {
	spec.Stateful(s)
}

func _(s BlobStore) {
	spec.Stateful(s)
	spec.Skip(s.Close)
	spec.CustomArgs(s.Put)
}

func TestGenericStructsCompileAndDraw(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		p := t.Draw("page", DefaultPageGens(gen.IntRange(1, 10)).Gen())
		if len(p.Items) > 4 || p.Total < 0 || p.Total > 50 {
			t.Fatalf("unexpected page: %+v", p)
		}
		pr := t.Draw("pair", DefaultPairGens(gen.OneOf("a", "b"), gen.Bool()).Gen())
		if pr.Key != "a" && pr.Key != "b" {
			t.Fatalf("unexpected key: %q", pr.Key)
		}
		cat := t.Draw("cat", DefaultCatalogGens().Gen())
		for _, it := range cat.Pages.Items {
			if it.ID < 1 || it.ID > 100 {
				t.Fatalf("unexpected item ID: %d", it.ID)
			}
		}
		_ = cat.Nested.Val.Val
	}, homun.WithChecks(30), homun.WithSeed(1), homun.WithNoCache())
}

type repoIntModel map[string]int
type repoIntSpec struct{}

func (repoIntSpec) InitSUT() Repo[string, int] { return NewMemRepo[string, int](false) }
func (repoIntSpec) InitModel() repoIntModel    { return make(repoIntModel) }
func (repoIntSpec) ModelPut(m *repoIntModel, args RepoPutArgs[string, int], gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	(*m)[args.K] = args.V
	return nil
}
func (repoIntSpec) ModelGet(m *repoIntModel, args RepoGetArgs[string, int], gotRes0 int, gotRes1 bool) error {
	want, ok := (*m)[args.K]
	if gotRes1 != ok || gotRes0 != want {
		return fmt.Errorf("Get(%q) got=(%d,%v) want=(%d,%v)", args.K, gotRes0, gotRes1, want, ok)
	}
	return nil
}
func (repoIntSpec) ModelDelete(m *repoIntModel, args RepoDeleteArgs[string, int]) error {
	delete(*m, args.K)
	return nil
}

type repoBytesModel map[string][]byte
type repoBytesSpec struct{}

func (repoBytesSpec) InitSUT() Repo[string, []byte] { return NewMemRepo[string, []byte](true) }
func (repoBytesSpec) InitModel() repoBytesModel     { return make(repoBytesModel) }
func (repoBytesSpec) ModelPut(m *repoBytesModel, args RepoPutArgs[string, []byte], gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	(*m)[args.K] = slices.Clone(args.V)
	return nil
}
func (repoBytesSpec) ModelGet(m *repoBytesModel, args RepoGetArgs[string, []byte], gotRes0 []byte, gotRes1 bool) error {
	want, ok := (*m)[args.K]
	if gotRes1 != ok || !bytes.Equal(gotRes0, want) {
		return fmt.Errorf("Get(%q) got=(%x,%v) want=(%x,%v)", args.K, gotRes0, gotRes1, want, ok)
	}
	return nil
}
func (repoBytesSpec) ModelDelete(m *repoBytesModel, args RepoDeleteArgs[string, []byte]) error {
	delete(*m, args.K)
	return nil
}

func TestGenericInterfaceImmutableAndMutableClone(t *testing.T) {
	// 1. Immutable V=int requires zero WithClone boilerplate.
	intSuite := NewRepoSuite[string, int, repoIntModel](repoIntSpec{}, gen.OneOf("a", "b"), gen.IntRange(0, 10)).MaxSteps(15)
	if err := intSuite.Validate(); err != nil {
		t.Fatalf("immutable generic suite Validate failed: %v", err)
	}
	stateful.Run(t, intSuite.Config(), homun.WithChecks(20), homun.WithSeed(1), homun.WithNoCache())

	// 2. Mutable V=[]byte MUST fail Validate() / panic Config() when neither WithCloneV nor NoCloneV is set.
	bytesSuite := NewRepoSuite[string, []byte, repoBytesModel](repoBytesSpec{}, gen.OneOf("k1", "k2"), gen.Bytes(1, 4)).MaxSteps(15)
	if err := bytesSuite.Validate(); err == nil {
		t.Fatalf("expected Validate() error for mutable V=[]byte without WithCloneV/NoCloneV")
	}
	didPanic := false
	func() {
		defer func() {
			if recover() != nil {
				didPanic = true
			}
		}()
		_ = bytesSuite.Config()
	}()
	if !didPanic {
		t.Fatalf("expected Config() panic for mutable V=[]byte without WithCloneV/NoCloneV")
	}

	// 3. WithCloneV(slices.Clone) protects inputs against mutating SUT in both sequential & parallel modes!
	bytesSuite.WithCloneV(slices.Clone)
	stateful.Run(t, bytesSuite.Config(), homun.WithChecks(20), homun.WithSeed(2), homun.WithNoCache())

	pCfg := bytesSuite.ParallelConfig(func(m repoBytesModel) repoBytesModel {
		cp := make(repoBytesModel, len(m))
		for k, v := range m {
			cp[k] = slices.Clone(v)
		}
		return cp
	})
	pCfg.Workers = 2
	pCfg.MaxPrefixSteps = 2
	pCfg.MaxParallelSteps = 3
	pCfg.ParallelRetries = 3
	pCfg.EqualModel = func(a, b repoBytesModel) bool {
		if len(a) != len(b) {
			return false
		}
		for k, v := range a {
			bv, ok := b[k]
			if !ok || !bytes.Equal(v, bv) {
				return false
			}
		}
		return true
	}
	stateful.RunParallel(t, pCfg, homun.WithChecks(15), homun.WithSeed(3), homun.WithNoCache())

	// 4. NoCloneV() explicitly opts out of Validate() error.
	optOut := NewRepoSuite[string, []byte, repoBytesModel](repoBytesSpec{}, gen.OneOf("k1"), gen.Bytes(0, 2)).NoCloneV()
	if err := optOut.Validate(); err != nil {
		t.Fatalf("NoCloneV() should satisfy Validate(): %v", err)
	}
}

type blobModel map[string][]byte
type blobSpec struct{}

func (blobSpec) InitSUT() BlobStore  { return NewMemBlobStore() }
func (blobSpec) InitModel() blobModel { return make(blobModel) }
func (blobSpec) ModelPut(m *blobModel, args BlobStorePutArgs, gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	// args.R holds a rewindable *bytes.Reader whose original slice wasn't consumed because PreparePut rebuilt it!
	br, ok := args.R.(*bytes.Reader)
	if !ok {
		return fmt.Errorf("expected *bytes.Reader")
	}
	if _, err := br.Seek(0, io.SeekStart); err != nil {
		return err
	}
	data, err := io.ReadAll(br)
	if err != nil {
		return err
	}
	(*m)[args.Key] = data
	return nil
}
func (blobSpec) ModelGet(m *blobModel, args BlobStoreGetArgs, gotRes0 []byte, gotRes1 bool) error {
	want, ok := (*m)[args.Key]
	if gotRes1 != ok || !bytes.Equal(gotRes0, want) {
		return fmt.Errorf("Get(%q) got=(%x,%v) want=(%x,%v)", args.Key, gotRes0, gotRes1, want, ok)
	}
	return nil
}

func TestCustomArgsAndPrepareAcrossParallelRetries(t *testing.T) {
	// Passing nil custom arg generator must fail Validate().
	nilSuite := NewBlobStoreSuite[blobModel](blobSpec{}, nil)
	if err := nilSuite.Validate(); err == nil {
		t.Fatalf("expected Validate() error for nil custom arg generator")
	}

	genPut := func(blobModel) homun.Gen[BlobStorePutArgs] {
		return homun.Custom(func(s *homun.Source) BlobStorePutArgs {
			key := s.Draw(gen.OneOf("x", "y"))
			payload := s.Draw(gen.Bytes(1, 6))
			return BlobStorePutArgs{Key: key, R: bytes.NewReader(payload)}
		})
	}
	suite := NewBlobStoreSuite[blobModel](blobSpec{}, genPut).
		PreparePut(func(args BlobStorePutArgs) BlobStorePutArgs {
			// Rebuild a fresh reader from the original payload on every retry!
			br := args.R.(*bytes.Reader)
			raw := make([]byte, br.Size())
			_, _ = br.ReadAt(raw, 0)
			args.R = bytes.NewReader(raw)
			return args
		}).
		WithGetArgs(func(blobModel) homun.Gen[BlobStoreGetArgs] {
			return gen.OneOf("x", "y").Map(func(k string) BlobStoreGetArgs { return BlobStoreGetArgs{Key: k} })
		}).
		MaxSteps(15)

	stateful.Run(t, suite.Config(), homun.WithChecks(20), homun.WithSeed(4), homun.WithNoCache())

	pCfg := suite.ParallelConfig(func(m blobModel) blobModel {
		cp := make(blobModel, len(m))
		for k, v := range m {
			cp[k] = bytes.Clone(v)
		}
		return cp
	})
	pCfg.Workers = 2
	pCfg.MaxPrefixSteps = 2
	pCfg.MaxParallelSteps = 3
	pCfg.ParallelRetries = 4
	pCfg.EqualModel = func(a, b blobModel) bool {
		return maps.EqualFunc(a, b, bytes.Equal)
	}
	stateful.RunParallel(t, pCfg, homun.WithChecks(15), homun.WithSeed(5), homun.WithNoCache())
}
`,
	})

	_, code, err := codegen.Run(codegen.Options{Dir: dir})
	if err != nil {
		t.Fatalf("codegen.Run Pillar 2 failed: %v", err)
	}
	if strings.Contains(string(code), "BlobStoreCloseArgs") {
		t.Fatalf("skipped method Close should not be generated:\n%s", string(code))
	}
	if !strings.Contains(string(code), "PreparePut(") {
		t.Fatalf("expected PreparePut hook for spec.CustomArgs(s.Put):\n%s", string(code))
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: dir, Check: true}); err != nil {
		t.Fatalf("-check failed on Pillar 2 generated file: %v", err)
	}

	runGo(t, dir, "vet", "./...")
	runGo(t, dir, "test", "-count=1", "-race", "-v", ".")

	// Also verify external test package (`package genfx_test`) works for exported generic structs & interfaces!
	extSpec := `package genfx_test

import (
	"example.com/fixture"
	"github.com/ironpark/homun/spec"
)

func _(x *genfx.Item) {
	spec.Struct(x)
	spec.Range(&x.ID, 1, 100)
}

func _[T any](x *genfx.Box[T]) {
	spec.Struct(x)
}

func _[T any](x *genfx.Page[T]) {
	spec.Struct(x)
	spec.Len(&x.Items, 0, 4)
	spec.Range(&x.Total, 0, 50)
}

func _[K genfx.Key, V any](x *genfx.Pair[K, V]) {
	spec.Struct(x)
}

func _(x *genfx.Catalog) {
	spec.Struct(x)
}

func _[K comparable, V any](s genfx.Repo[K, V]) {
	spec.Stateful(s)
}

func _(s genfx.BlobStore) {
	spec.Stateful(s)
	spec.Skip(s.Close)
	spec.CustomArgs(s.Put)
}
`
	if err := os.WriteFile(filepath.Join(dir, "ext_spec_test.go"), []byte(extSpec), 0o644); err != nil {
		t.Fatalf("write ext_spec_test.go: %v", err)
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: dir}); err != nil {
		t.Fatalf("external pkg Pillar 2 codegen failed: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ext_gen_homun_test.go")); err != nil {
		t.Fatalf("expected ext_gen_homun_test.go to be emitted: %v", err)
	}
	runGo(t, dir, "test", "-count=1", ".")

	// Review regressions:
	//   - spec.CustomArgs with func(V) param passes `go vet` & `go test` cleanly
	//   - Prepare<M> still preserves WithClone<T> on other params
	//   - >8 nested mutable slice rejected at codegen time
	//   - 34-deep mutual recursion cycle caught (no depth>32 silent drop)
	//   - multiple generic interfaces (including lowercase type param `a`) compile cleanly
	revDir := setupTempFixtureModule(t, map[string]string{
		"rev.go": `package revfx

import (
	"io"
	"slices"
)

type Watcher[V any] interface {
	Watch(r io.Reader, payload V, cb func(V)) error
}

type Lower[a any] interface {
	Put(x a)
}

type mutWatcher struct {
	seen []byte
}

func (w *mutWatcher) Watch(r io.Reader, payload []byte, cb func([]byte)) error {
	_, _ = io.ReadAll(r)
	w.seen = slices.Clone(payload)
	if len(payload) > 0 {
		payload[0] ^= 0xff // mutate payload to verify WithCloneV still runs even with PrepareWatch!
	}
	if cb != nil {
		cb(w.seen)
	}
	return nil
}
`,
		"rev_test.go": `package revfx

import (
	"bytes"
	"slices"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _[V any](s Watcher[V]) {
	spec.Stateful(s)
	spec.CustomArgs(s.Watch)
}

func _[a any](s Lower[a]) {
	spec.Stateful(s)
}

type watchSpec struct{}
func (watchSpec) InitSUT() Watcher[[]byte] { return &mutWatcher{} }
func (watchSpec) InitModel() int           { return 0 }
func (watchSpec) ModelWatch(m *int, args WatcherWatchArgs[[]byte], gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	// Verify original payload byte 0x42 was NOT mutated by SUT despite PrepareWatch being set!
	if len(args.Payload) > 0 && args.Payload[0] != 0x42 {
		return &badMutErr{}
	}
	*m++
	return nil
}

type badMutErr struct{}
func (*badMutErr) Error() string { return "payload was mutated through PrepareWatch" }

func TestPreparePreservesWithCloneAndFuncParamPassesVet(t *testing.T) {
	genWatch := func(int) homun.Gen[WatcherWatchArgs[[]byte]] {
		return gen.Const(WatcherWatchArgs[[]byte]{
			R:       bytes.NewReader([]byte("hi")),
			Payload: []byte{0x42, 0x43},
			Cb:      func([]byte) {},
		})
	}
	suite := NewWatcherSuite[[]byte, int](watchSpec{}, gen.Bytes(1, 2), genWatch).
		WithCloneV(slices.Clone).
		PrepareWatch(func(args WatcherWatchArgs[[]byte]) WatcherWatchArgs[[]byte] {
			args.R = bytes.NewReader([]byte("hi"))
			return args
		}).
		MaxSteps(5)
	stateful.Run(t, suite.Config(), homun.WithChecks(10), homun.WithSeed(1), homun.WithNoCache())
}
`,
	})
	if _, _, err := codegen.Run(codegen.Options{Dir: revDir}); err != nil {
		t.Fatalf("codegen Watcher + Lower failed: %v", err)
	}
	runGo(t, revDir, "vet", "./...")
	runGo(t, revDir, "test", "-count=1", "-race", "-v", ".")

	deep9Dir := setupTempFixtureModule(t, map[string]string{
		"deep9.go": `package deep9
type Deep9Iface interface {
	Send(x [][][][][][][][][][]byte)
}
`,
		"deep9_test.go": `package deep9
import "github.com/ironpark/homun/spec"
func _(s Deep9Iface) { spec.Stateful(s) }
`,
	})
	if _, _, err := codegen.Run(codegen.Options{Dir: deep9Dir}); err == nil {
		t.Errorf("expected error for >8 nested mutable slice in Deep9Iface")
	}

	deepNestDir := setupTempFixtureModule(t, map[string]string{
		"deepnest.go": `package deepnest
type DeepNest[T any] struct {
	X [][][][][][][][][][][][][][][][][][][][][][][][][][][][][][][][][][]DeepB[T]
}
type DeepB[T any] struct {
	Y *DeepNest[T]
}
`,
		"deepnest_test.go": `package deepnest
import "github.com/ironpark/homun/spec"
func _[T any](x *DeepNest[T]) { spec.Struct(x) }
func _[T any](x *DeepB[T])    { spec.Struct(x) }
`,
	})
	if _, _, err := codegen.Run(codegen.Options{Dir: deepNestDir}); err == nil {
		t.Errorf("expected cycle error for 34-deep mutual recursion DeepNest <-> DeepB")
	}

	// Pillar 2 error cases:
	const errProdSrc = `package errfx

type hiddenConstraint interface{ ~int }

type UnexportedConstraintBox[T hiddenConstraint] struct{ V T }
type PolyRec[T any] struct{ Next *PolyRec[[]T] }
type TaggedTP[T any] struct{ V T }

type I1 interface{ A(); B() }
`
	for _, tc := range []struct {
		name     string
		testFile string
		testSrc  string
	}{
		{
			name:     "poly_recursion",
			testFile: "err_test.go",
			testSrc: `package errfx
import "github.com/ironpark/homun/spec"
func _[T any](x *PolyRec[T]) { spec.Struct(x) }
`,
		},
		{
			name:     "unexported_constraint_ext_pkg",
			testFile: "err_ext_test.go",
			testSrc: `package errfx_test
import (
	"example.com/fixture"
	"github.com/ironpark/homun/spec"
)
func _[T interface{ ~int }](x *errfx.UnexportedConstraintBox[T]) { spec.Struct(x) }
`,
		},
		{
			name:     "constraint_on_type_param",
			testFile: "err_test.go",
			testSrc: `package errfx
import "github.com/ironpark/homun/spec"
func _[T any](x *TaggedTP[T]) {
	spec.Struct(x)
	spec.Len(&x.V, 1, 2)
}
`,
		},
		{
			name:     "duplicate_skip",
			testFile: "err_test.go",
			testSrc: `package errfx
import "github.com/ironpark/homun/spec"
func _(s I1) {
	spec.Stateful(s)
	spec.Skip(s.A)
	spec.Skip(s.A)
}
`,
		},
		{
			name:     "overlap_skip_custom",
			testFile: "err_test.go",
			testSrc: `package errfx
import "github.com/ironpark/homun/spec"
func _(s I1) {
	spec.Stateful(s)
	spec.Skip(s.A)
	spec.CustomArgs(s.A)
}
`,
		},
		{
			name:     "skip_all_methods",
			testFile: "err_test.go",
			testSrc: `package errfx
import "github.com/ironpark/homun/spec"
func _(s I1) {
	spec.Stateful(s)
	spec.Skip(s.A)
	spec.Skip(s.B)
}
`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			errDir := setupTempFixtureModule(t, map[string]string{
				"err.go":    errProdSrc,
				tc.testFile: tc.testSrc,
			})
			if _, _, err := codegen.Run(codegen.Options{Dir: errDir}); err == nil {
				t.Errorf("%s: expected error, got nil", tc.name)
			}
		})
	}
}

// TestItem3ArraysTimeBoundsAndGenericAliases verifies fixed-length array fields/params ([N]T, [0]T, named arrays),
// time.Time RFC3339/date bounds via spec.TimeRange, and Go 1.24+ generic struct & interface type aliases.
func TestItem3ArraysTimeBoundsAndGenericAliases(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"item3.go": `package item3

import "time"

type Digest [16]byte

type Tag struct {
	ID int
}

type Event struct {
	Coords    [3]int
	Empty     [0]int
	Hash      Digest
	Tags      [2]Tag
	CreatedAt time.Time
	ExactAt   time.Time
}

type Box[T any] struct {
	Val T
}

type BoxAlias[T any] = Box[T]

type Store[K comparable, V any] interface {
	Put(k K, v V, sig Digest)
	Get(k K) (V, bool)
}

type StoreAlias[K comparable, V any] = Store[K, V]

type memStore[K comparable, V any] struct {
	m map[K]V
}

func (s *memStore[K, V]) Put(k K, v V, _ Digest) { s.m[k] = v }
func (s *memStore[K, V]) Get(k K) (V, bool)      { v, ok := s.m[k]; return v, ok }
`,
		"item3_test.go": `package item3

import (
	"testing"
	"time"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _(x *Tag) {
	spec.Struct(x)
	spec.Range(&x.ID, 1, 10)
}

func _(e *Event) {
	spec.Struct(e)
	spec.TimeRange(&e.CreatedAt, "2025-01-01", "2025-12-31")
	spec.TimeRange(&e.ExactAt, "2025-06-01T12:00:00Z", "2025-06-02T12:00:00Z")
}

func _[T any](b *BoxAlias[T]) {
	spec.Struct(b)
}

func _[K comparable, V any](s StoreAlias[K, V]) {
	spec.Stateful(s)
}

func TestArraysTimeBoundsAndGenericAliases(t *testing.T) {
	loDate := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	hiDate := time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC)
	loExact := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)
	hiExact := time.Date(2025, 6, 2, 12, 0, 0, 0, time.UTC)

	homun.Check(t, func(t *homun.T) {
		ev := t.Draw("ev", DefaultEventGens().Gen())
		if ev.CreatedAt.Before(loDate) || ev.CreatedAt.After(hiDate) {
			t.Fatalf("CreatedAt %v out of [%v, %v]", ev.CreatedAt, loDate, hiDate)
		}
		if ev.ExactAt.Before(loExact) || ev.ExactAt.After(hiExact) {
			t.Fatalf("ExactAt %v out of [%v, %v]", ev.ExactAt, loExact, hiExact)
		}
		for _, tg := range ev.Tags {
			if tg.ID < 1 || tg.ID > 10 {
				t.Fatalf("tag ID %d out of [1, 10]", tg.ID)
			}
		}
		ba := t.Draw("ba", DefaultBoxAliasGens(gen.IntRange(5, 15)).Gen())
		if ba.Val < 5 || ba.Val > 15 {
			t.Fatalf("BoxAlias.Val %d out of [5, 15]", ba.Val)
		}
	}, homun.WithChecks(40), homun.WithSeed(1), homun.WithNoCache())
}

type stSpec struct{}
func (stSpec) InitSUT() StoreAlias[string, int] { return &memStore[string, int]{m: map[string]int{}} }
func (stSpec) InitModel() map[string]int        { return map[string]int{} }
func (stSpec) ModelPut(m *map[string]int, args StoreAliasPutArgs[string, int]) error {
	(*m)[args.K] = args.V
	return nil
}
func (stSpec) ModelGet(m *map[string]int, args StoreAliasGetArgs[string, int], got int, ok bool) error {
	w, wok := (*m)[args.K]
	if ok != wok || got != w {
		return &mismatchErr{}
	}
	return nil
}
type mismatchErr struct{}
func (*mismatchErr) Error() string { return "mismatch" }

func TestGenericInterfaceAliasWithArrayParam(t *testing.T) {
	suite := NewStoreAliasSuite[string, int, map[string]int](stSpec{}, gen.OneOf("a", "b"), gen.IntRange(0, 10)).MaxSteps(15)
	stateful.Run(t, suite.Config(), homun.WithChecks(20), homun.WithSeed(2), homun.WithNoCache())
}
`,
	})

	if _, _, err := codegen.Run(codegen.Options{Dir: dir}); err != nil {
		t.Fatalf("codegen Item 3 failed: %v", err)
	}
	runGo(t, dir, "vet", "./...")
	runGo(t, dir, "test", "-count=1", "-race", "-v", ".")
}

func TestOverwriteGuardRejectsUnreadableAndSymlink(t *testing.T) {
	t.Parallel()
	// Regression: existing unreadable manual file (chmod 000) or symlink at gen_homun_test.go
	// must NEVER be overwritten with generated output.
	const sampleProd = `package guardfx

type Sample struct {
	X int
}
`
	const sampleSpec = `package guardfx

import "github.com/ironpark/homun/spec"

func _(s *Sample) {
	spec.Struct(s)
}
`

	dir := setupTempFixtureModule(t, map[string]string{
		"sample.go":      sampleProd,
		"sample_test.go": sampleSpec,
	})

	manualPath := filepath.Join(dir, "gen_homun_test.go")
	if err := os.WriteFile(manualPath, []byte("package guardfx\n// hand-written\n"), 0o644); err != nil {
		t.Fatalf("write gen_homun_test.go: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(manualPath, 0o000); err != nil {
			t.Skipf("chmod 000 unsupported: %v", err)
		}
		defer func() { _ = os.Chmod(manualPath, 0o644) }()

		if _, _, err := codegen.Run(codegen.Options{Dir: dir}); err == nil {
			t.Fatal("expected codegen.Run to refuse overwriting unreadable manual file (chmod 000)")
		}

		// Verify file contents were untouched.
		_ = os.Chmod(manualPath, 0o644)
		got, err := os.ReadFile(manualPath)
		if err != nil {
			t.Fatalf("read back gen_homun_test.go: %v", err)
		}
		if !strings.Contains(string(got), "// hand-written") {
			t.Fatalf("unreadable manual file was modified: %q", string(got))
		}
	}

	// Symlink target at gen_homun_test.go must also be refused.
	linkDir := setupTempFixtureModule(t, map[string]string{
		"sample.go":      sampleProd,
		"sample_test.go": sampleSpec,
	})
	targetDir := t.TempDir()
	targetPath := filepath.Join(targetDir, "real_target.go")
	if err := os.WriteFile(targetPath, []byte("// Code generated by homun gen; DO NOT EDIT.\npackage guardfx\n"), 0o644); err != nil {
		t.Fatalf("write targetPath: %v", err)
	}
	linkPath := filepath.Join(linkDir, "gen_homun_test.go")
	if err := os.Symlink(targetPath, linkPath); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: linkDir}); err == nil {
		t.Fatal("expected codegen.Run to refuse overwriting symlink gen_homun_test.go")
	}
}

func TestCodegenConcreteGenericAliasAndArrayOnlyGeneric(t *testing.T) {
	t.Parallel()
	// Regressions:
	//  - Non-generic alias to an instantiated generic type (`ConcretePair = Pair[int, string]`,
	//    `StringIntRepo = Repo[string, int]`) must generate non-generic wrappers.
	//  - Generic struct containing only `[N]T` (`ArrBox[T any]`) must NOT emit unused `homun/gen` import.
	const typesSrc = `package aliasfx

type Pair[A, B any] struct {
	First  A
	Second B
}

type ConcretePair = Pair[int, string]

type ArrBox[T any] struct {
	Data [2]T
}

type Repo[K comparable, V any] interface {
	Put(k K, v V)
	Get(k K) (V, bool)
}

type StringIntRepo = Repo[string, int]
`

	// Test ArrBox standalone so no other type pulls in homun/gen!
	arrDir := setupTempFixtureModule(t, map[string]string{
		"types.go": typesSrc,
		"arr_test.go": `package aliasfx

import "github.com/ironpark/homun/spec"

func _[T any](a *ArrBox[T]) {
	spec.Struct(a)
}
`,
	})
	if _, _, err := codegen.Run(codegen.Options{Dir: arrDir}); err != nil {
		t.Fatalf("codegen ArrBox failed: %v", err)
	}
	runGo(t, arrDir, "vet", "./...")
	runGo(t, arrDir, "test", "-count=1", ".")

	// Test ConcretePair and StringIntRepo!
	concreteDir := setupTempFixtureModule(t, map[string]string{
		"types.go": typesSrc,
		"concrete_test.go": `package aliasfx

import "github.com/ironpark/homun/spec"

func _(p *ConcretePair)  { spec.Struct(p) }
func _(r StringIntRepo)  { spec.Stateful(r) }
`,
	})
	if _, _, err := codegen.Run(codegen.Options{Dir: concreteDir}); err != nil {
		t.Fatalf("codegen ConcretePair/StringIntRepo failed: %v", err)
	}
	runGo(t, concreteDir, "vet", "./...")
	runGo(t, concreteDir, "test", "-count=1", ".")
}

func TestCodegenV04BuildTagsAfterStepAliasNetip(t *testing.T) {
	t.Parallel()
	// Verifies:
	//  1. -tags=customtag loads build-tagged files, emits //go:build customtag, passes -check & overwrite guard.
	//  2. Generated <Iface>SuiteBuilder.AfterStep(...) compiles and runs after every step.
	//  3. Sibling type alias (ItemAlias + Container) delegates to DefaultItemAliasGens().Gen().
	//  4. netip.Prefix & netip.AddrPort emit gen.IPPrefix() / gen.AddrPort().
	//  5. Invalid -tags rejected explicitly.
	dir := setupTempFixtureModule(t, map[string]string{
		"tagged.go": `//go:build customtag

package v04fx

import "net/netip"

type Item struct {
	Code string
	CIDR netip.Prefix
	Ep   netip.AddrPort
}

type ItemAlias = Item
type ChainAlias = ItemAlias

type Container struct {
	Primary ItemAlias
	Chained ChainAlias
}

type Counter interface {
	Inc(n int) int
}

type memCounter struct{ v int }

func (c *memCounter) Inc(n int) int {
	c.v += n
	return c.v
}
`,
		"tagged_test.go": `//go:build customtag

package v04fx

import (
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _(x *ItemAlias) {
	spec.Struct(x)
	spec.OneOf(&x.Code, "a(", "b")
}

func _(c *Container) {
	spec.Struct(c)
}

func _(c Counter) {
	spec.Stateful(c)
}

type counterSpec struct{}

func (counterSpec) InitSUT() Counter { return &memCounter{} }
func (counterSpec) InitModel() int   { return 0 }
func (counterSpec) ModelInc(m *int, args CounterIncArgs, got int) error {
	*m += args.N
	if got != *m {
		return &badCountErr{}
	}
	return nil
}

type badCountErr struct{}

func (*badCountErr) Error() string { return "count mismatch" }

func TestV04CodegenFeatures(t *testing.T) {
	// 1. Container uses DefaultItemAliasGens().Gen(), netip.Prefix/AddrPort, and spec.OneOf("a(", "b").
	homun.Check(t, func(t *homun.T) {
		c := t.Draw("c", DefaultContainerGens().Gen())
		if c.Primary.Code != "a(" && c.Primary.Code != "b" {
			t.Fatalf("unexpected Code %q", c.Primary.Code)
		}
		if !c.Primary.CIDR.IsValid() || !c.Primary.Ep.IsValid() {
			t.Fatalf("invalid netip fields: %+v", c.Primary)
		}
	}, homun.WithChecks(40), homun.WithSeed(1), homun.WithNoCache())

	// 2. SuiteBuilder.AfterStep runs after init and every step.
	afterCalls := 0
	suite := NewCounterSuite(counterSpec{}).
		WithIncArgs(func(int) homun.Gen[CounterIncArgs] {
			return gen.IntRange(1, 5).Map(func(n int) CounterIncArgs { return CounterIncArgs{N: n} })
		}).
		AfterStep(func(t *homun.T, _ Counter, m int) {
			afterCalls++
			t.Target(float64(m))
		}).
		MaxSteps(6)

	stateful.Run(t, suite.Config(), homun.WithChecks(15), homun.WithSeed(2), homun.WithNoCache())
	if afterCalls == 0 {
		t.Fatal("expected SuiteBuilder.AfterStep to be invoked")
	}
}
`,
	})

	// Generate with -tags=customtag
	_, code, err := codegen.Run(codegen.Options{
		Dir:  dir,
		Tags: "customtag",
	})
	if err != nil {
		t.Fatalf("codegen.Run with -tags=customtag failed: %v", err)
	}
	src := string(code)
	if !strings.HasPrefix(src, "//go:build customtag\n") {
		t.Fatalf("expected //go:build customtag header, got:\n%s", src[:min(len(src), 200)])
	}
	if strings.Count(src, "DefaultItemAliasGens().Gen()") < 2 {
		t.Fatalf("expected Container.Primary and Container.Chained to both delegate to DefaultItemAliasGens().Gen():\n%s", src)
	}
	if !strings.Contains(src, "gen.IPPrefix()") || !strings.Contains(src, "gen.AddrPort()") {
		t.Fatalf("expected gen.IPPrefix() and gen.AddrPort() in output:\n%s", src)
	}
	if !strings.Contains(src, `gen.OneOf[string]("a(", "b")`) {
		t.Fatalf("expected spec.OneOf(\"a(\", \"b\") to emit gen.OneOf[string](\"a(\", \"b\"):\n%s", src)
	}
	if !strings.Contains(src, "func (b *CounterSuiteBuilder[M]) AfterStep(") {
		t.Fatalf("expected CounterSuiteBuilder.AfterStep method:\n%s", src)
	}

	// Re-run with -check (must succeed with //go:build header) and re-generate (must pass overwrite guard).
	if _, _, err := codegen.Run(codegen.Options{
		Dir:   dir,
		Tags:  "customtag",
		Check: true,
	}); err != nil {
		t.Fatalf("-check with -tags=customtag failed: %v", err)
	}
	if _, _, err := codegen.Run(codegen.Options{
		Dir:  dir,
		Tags: "customtag",
	}); err != nil {
		t.Fatalf("re-generating file with //go:build header failed overwrite guard: %v", err)
	}

	// Compile & run tests under -tags=customtag!
	runGo(t, dir, "vet", "-tags=customtag", "./...")
	runGo(t, dir, "test", "-tags=customtag", "-count=1", "-race", "-v", ".")

	// Invalid -tags must fail explicitly.
	for _, badTag := range []string{",", "foo,,bar", "   ", "foo;bar", "a||b", "!customtag"} {
		_, _, err := codegen.Run(codegen.Options{
			Dir:  dir,
			Tags: badTag,
		})
		if err == nil || (!strings.Contains(err.Error(), "build tag") && !strings.Contains(err.Error(), "-tags")) {
			t.Fatalf("expected explicit -tags validation error for %q, got %v", badTag, err)
		}
	}
}

func TestSelfRecursiveStructCodegen(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"tree.go": `package treefx

type Node struct {
	Val      int
	Next     *Node
	Children []Node
	Links    map[string]*Node
	Pair     [2]*Node
}

type Outer struct {
	Name string
	Root *Node
}

type Tree[T comparable] struct {
	Value    T
	Left     *Tree[T]
	Branches map[T]*Tree[T]
}

// DepthCollision verifies that an existing field named MaxDepth does not collide with the
// generated recursive depth knob (which falls back to RecursiveMaxDepth).
type DepthCollision struct {
	MaxDepth int
	Next     *DepthCollision
}
`,
		"tree_test.go": `package treefx

import (
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
)

func _(n *Node) {
	spec.Struct(n)
	spec.Range(&n.Val, 0, 50)
	spec.MaxLen(&n.Children, 3)
	spec.MaxLen(&n.Links, 2)
}

func _(o *Outer) {
	spec.Struct(o)
	spec.Len(&o.Name, 1, 8)
}

func _[T comparable](tr *Tree[T]) {
	spec.Struct(tr)
	spec.MaxLen(&tr.Branches, 2)
}

func _(dc *DepthCollision) {
	spec.Struct(dc)
	spec.Range(&dc.MaxDepth, 0, 10)
}

func nodeDepth(n *Node) int {
	if n == nil {
		return 0
	}
	best := nodeDepth(n.Next)
	for i := range n.Children {
		if d := nodeDepth(&n.Children[i]); d > best {
			best = d
		}
	}
	for _, c := range n.Links {
		if d := nodeDepth(c); d > best {
			best = d
		}
	}
	for _, c := range n.Pair {
		if d := nodeDepth(c); d > best {
			best = d
		}
	}
	return 1 + best
}

func TestGeneratedRecursiveStructsRunAndShrink(t *testing.T) {
	// 1. Concrete recursive struct generates non-trivial depth and passes all-zero replay.
	maxSeen := 0
	homun.Check(t, func(ht *homun.T) {
		n := ht.Draw("n", DefaultNodeGens().Gen())
		if n.Val < 0 || n.Val > 50 {
			ht.Fatalf("Val out of bounds: %d", n.Val)
		}
		if d := nodeDepth(&n); d > maxSeen {
			maxSeen = d
		}
	}, homun.WithChecks(80), homun.WithSeed(7), homun.WithNoCache())
	if maxSeen < 2 {
		t.Fatalf("expected recursive Node to reach depth >= 2, maxSeen=%d", maxSeen)
	}

	// 2. MaxDepth=0 forces strictly leaves.
	leafGens := DefaultNodeGens()
	leafGens.MaxDepth = 0
	homun.Check(t, func(ht *homun.T) {
		n := ht.Draw("leaf", leafGens.Gen())
		if n.Next != nil || len(n.Children) != 0 || len(n.Links) != 0 || n.Pair[0] != nil || n.Pair[1] != nil {
			ht.Fatalf("expected leaf with MaxDepth=0, got %+v", n)
		}
	}, homun.WithChecks(20), homun.WithSeed(1), homun.WithNoCache())

	// 3. Sibling struct referencing recursive struct works cleanly.
	homun.Check(t, func(ht *homun.T) {
		o := ht.Draw("o", DefaultOuterGens().Gen())
		if len(o.Name) < 1 || len(o.Name) > 8 {
			ht.Fatalf("unexpected Outer.Name: %q", o.Name)
		}
	}, homun.WithChecks(30), homun.WithSeed(2), homun.WithNoCache())

	// 4. Generic recursive Tree[T] captures type-param generator inside recursive map field.
	homun.Check(t, func(ht *homun.T) {
		tr := ht.Draw("tr", DefaultTreeGens(gen.OneOf("a", "b")).Gen())
		if tr.Value != "a" && tr.Value != "b" {
			ht.Fatalf("unexpected Tree.Value: %q", tr.Value)
		}
		for k := range tr.Branches {
			if k != "a" && k != "b" {
				ht.Fatalf("unexpected branch key: %q", k)
			}
		}
	}, homun.WithChecks(40), homun.WithSeed(3), homun.WithNoCache())

	// 5. DepthCollision uses RecursiveMaxDepth without colliding with MaxDepth field.
	dcGens := DefaultDepthCollisionGens()
	dcGens.RecursiveMaxDepth = 0
	homun.Check(t, func(ht *homun.T) {
		dc := ht.Draw("dc", dcGens.Gen())
		if dc.Next != nil || dc.MaxDepth < 0 || dc.MaxDepth > 10 {
			ht.Fatalf("unexpected DepthCollision: %+v", dc)
		}
	}, homun.WithChecks(20), homun.WithSeed(4), homun.WithNoCache())

	// 6. Shrinking minimizes a failing recursive tree cleanly.
	res := homun.Run("shrink_node", func(ht *homun.T) {
		n := ht.Draw("n", DefaultNodeGens().Gen())
		if n.Next != nil && n.Next.Val >= 10 {
			ht.Fatalf("found Next.Val=%d", n.Next.Val)
		}
	}, homun.WithChecks(300), homun.WithSeed(11))
	if res.Passed {
		t.Fatalf("expected shrink_node to fail")
	}
	if res.MinChoices > res.OrigChoices {
		t.Fatalf("expected shrinking to reduce choices: %d -> %d", res.OrigChoices, res.MinChoices)
	}
}
`,
	})

	_, src, err := codegen.Run(codegen.Options{Dir: dir})
	if err != nil {
		t.Fatalf("codegen.Run recursive structs failed: %v\n%s", err, string(src))
	}
	code := string(src)
	for _, want := range []string{
		"gen.Recursive(g.MaxDepth,",
		"func(homun.Gen[Node]) homun.Gen[*Node]",
		"MaxDepth int",
		"RecursiveMaxDepth int",
		"gen.Recursive(g.RecursiveMaxDepth,",
		"func(homun.Gen[Tree[T]]) homun.Gen[map[T]*Tree[T]]",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("generated recursive code missing %q\n--- code ---\n%s", want, code)
		}
	}

	runGo(t, dir, "test", "-count=1", "-race", "./...")

	// Verify invalid recursive shapes are rejected cleanly.
	rejectCases := []struct {
		name string
		src  string
		spec string
		want string
	}{
		{
			name: "slice_min_len_gt_zero",
			src: `package badrec
type Bad struct {
	Kids []Bad
}
`,
			spec: `package badrec
import "github.com/ironpark/homun/spec"
func _(b *Bad) {
	spec.Struct(b)
	spec.Len(&b.Kids, 1, 3)
}
`,
			want: "spec.MinLen=1 > 0",
		},
		{
			name: "slice_of_ptr_min_len_gt_zero",
			src: `package badrec
type Bad struct {
	Kids []*Bad
}
`,
			spec: `package badrec
import "github.com/ironpark/homun/spec"
func _(b *Bad) {
	spec.Struct(b)
	spec.Len(&b.Kids, 1, 3)
}
`,
			want: "spec.MinLen=1 > 0",
		},
		{
			name: "map_min_len_gt_zero",
			src: `package badrec
type Bad struct {
	Kids map[string]*Bad
}
`,
			spec: `package badrec
import "github.com/ironpark/homun/spec"
func _(b *Bad) {
	spec.Struct(b)
	spec.Len(&b.Kids, 1, 3)
}
`,
			want: "spec.MinLen=1 > 0",
		},
		{
			name: "non_uniform_generic_recursion",
			src: `package badrec
type Weird[T any] struct {
	Next *Weird[int]
}
`,
			spec: `package badrec
import "github.com/ironpark/homun/spec"
func _[T any](w *Weird[T]) { spec.Struct(w) }
`,
			want: "non-uniform recursive type",
		},
		{
			name: "unguarded_mutual_cycle_rejected",
			src: `package badrec
type A struct { B B }
type B struct { A *A }
`,
			spec: `package badrec
import "github.com/ironpark/homun/spec"
func _(a *A) { spec.Struct(a) }
func _(b *B) { spec.Struct(b) }
`,
			want: "unguarded recursive type",
		},
		{
			name: "min_len_mutual_cycle_rejected",
			src: `package badrec
type A struct { Bs []B }
type B struct { A *A }
`,
			spec: `package badrec
import "github.com/ironpark/homun/spec"
func _(a *A) {
	spec.Struct(a)
	spec.MinLen(&a.Bs, 1)
}
func _(b *B) { spec.Struct(b) }
`,
			want: "spec.MinLen=1 > 0",
		},
		{
			name: "generic_mutual_cycle_rejected",
			src: `package badrec
type GA[T any] struct { B *GB[T] }
type GB[T any] struct { A *GA[T] }
`,
			spec: `package badrec
import "github.com/ironpark/homun/spec"
func _[T any](a *GA[T]) { spec.Struct(a) }
func _[T any](b *GB[T]) { spec.Struct(b) }
`,
			want: "generic mutually recursive struct cycle detected",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			badDir := setupTempFixtureModule(t, map[string]string{
				"bad.go":      tc.src,
				"bad_test.go": tc.spec,
			})
			_, _, err := codegen.Run(codegen.Options{Dir: badDir})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}

	// Verify review edge cases:
	//  - concrete instantiated generic alias `type IntTree = Tree[int]`
	//  - recursive struct with mixed `*MixNode` / `*NodeAlias` fields (both via MixNode and via NodeAlias)
	//  - recursive struct names matching generated local vars (`base`, `sub`, `recNext`)
	//  - nil recursive field hook panics eagerly in Gen() with clear message
	edgeDir := setupTempFixtureModule(t, map[string]string{
		"edge.go": `package edgefx

type Tree[T any] struct {
	Val  T
	Left *Tree[T]
}

type IntTree = Tree[int]

type NodeAlias = MixNode

type MixNode struct {
	V int
	A *MixNode
	B *NodeAlias
}

type base struct {
	V    int
	Next *base
}

type sub struct {
	V    int
	Next *sub
}

type recNext struct {
	V    int
	Next *recNext
}
`,
		"edge_test.go": `package edgefx

import (
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
)

func _(x *IntTree) { spec.Struct(x) }
func _(x *MixNode) { spec.Struct(x) }
func _(x *base)    { spec.Struct(x) }
func _(x *sub)     { spec.Struct(x) }
func _(x *recNext) { spec.Struct(x) }

func TestRecursiveEdgeCasesRuntime(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("it", DefaultIntTreeGens().Gen())
		_ = ht.Draw("mn", DefaultMixNodeGens().Gen())
		_ = ht.Draw("b", DefaultbaseGens().Gen())
		_ = ht.Draw("s", DefaultsubGens().Gen())
		_ = ht.Draw("r", DefaultrecNextGens().Gen())
	}, homun.WithChecks(20), homun.WithSeed(1), homun.WithNoCache())

	// Nil recursive hook must panic eagerly in Gen() with a clear message.
	defer func() {
		r := recover()
		if r == nil {
			t.Fatal("expected panic on nil recursive field hook")
		}
		if msg, ok := r.(string); !ok || !strings.Contains(msg, "IntTreeGens.Left must not be nil") {
			t.Fatalf("unexpected panic value: %#v", r)
		}
	}()
	bad := DefaultIntTreeGens()
	bad.Left = nil
	_ = bad.Gen()
}
`,
	})
	if _, src, err := codegen.Run(codegen.Options{Dir: edgeDir}); err != nil {
		t.Fatalf("codegen.Run recursive edge cases failed: %v\n%s", err, string(src))
	}
	runGo(t, edgeDir, "test", "-count=1", "-race", "./...")

	// Also verify targeting recursive struct directly through its type alias (`NodeAlias = MixNode`).
	aliasEdgeDir := setupTempFixtureModule(t, map[string]string{
		"alias.go": `package aliasnode

type NodeAlias = MixNode

type MixNode struct {
	V int
	A *MixNode
	B *NodeAlias
}
`,
		"alias_test.go": `package aliasnode

import (
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
)

func _(x *NodeAlias) { spec.Struct(x) }

func TestRecursiveViaAliasRuntime(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("na", DefaultNodeAliasGens().Gen())
	}, homun.WithChecks(20), homun.WithSeed(1), homun.WithNoCache())
}
`,
	})
	if _, src, err := codegen.Run(codegen.Options{Dir: aliasEdgeDir}); err != nil {
		t.Fatalf("codegen.Run recursive NodeAlias failed: %v\n%s", err, string(src))
	}
	runGo(t, aliasEdgeDir, "test", "-count=1", "-race", "./...")

	// Regression: package named `base` generated into external `base_test` with a sibling type `Sub`
	// must NOT shadow package qualifiers or sibling types with generated local vars.
	extDir := setupTempFixtureModule(t, map[string]string{
		"node.go": `package base

type Sub struct {
	K string
}

type Node struct {
	V    int
	Next *Node
	Kids map[Sub]*Node
}
`,
		"node_test.go": `package base_test

import (
	"testing"

	"example.com/fixture"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
)

func _(s *base.Sub) { spec.Struct(s) }
func _(n *base.Node) {
	spec.Struct(n)
	spec.MaxLen(&n.Kids, 2)
}

func TestExternalBasePkgRecursiveCompiles(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("n", DefaultNodeGens().Gen())
	}, homun.WithChecks(15), homun.WithSeed(1), homun.WithNoCache())
}
`,
	})
	if _, src, err := codegen.Run(codegen.Options{Dir: extDir}); err != nil {
		t.Fatalf("codegen.Run external base_test recursive failed: %v\n%s", err, string(src))
	}
	runGo(t, extDir, "test", "-count=1", "-race", "./...")
}

func TestMutualRecursionStructCodegen(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"ast.go": `package astfx

type Program struct {
	Name string
	Root Expr
}

type Expr struct {
	Val  int
	Left *Expr
	Call *CallExpr
}

type CallExpr struct {
	Func string
	Args []Expr
}
`,
		"ast_test.go": `package astfx

import (
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
)

func _(p *Program) {
	spec.Struct(p)
	spec.Len(&p.Name, 1, 8)
}

func _(e *Expr) {
	spec.Struct(e)
	spec.Range(&e.Val, 0, 20)
}

func _(c *CallExpr) {
	spec.Struct(c)
	spec.Len(&c.Func, 1, 6)
	spec.MaxLen(&c.Args, 3)
}

func FuzzMutualZeroTape(f *testing.F) {
	f.Add(make([]byte, 128))
	homun.Fuzz(f, func(ht *homun.T) {
		zeroExpr := ht.Draw("e", DefaultExprGens().Gen())
		if zeroExpr.Left != nil || zeroExpr.Call != nil || zeroExpr.Val != 0 {
			ht.Fatalf("unexpected zero-tape Expr: %+v", zeroExpr)
		}
		zeroCall := ht.Draw("c", DefaultCallExprGens().Gen())
		if len(zeroCall.Args) != 0 || len(zeroCall.Func) < 1 {
			ht.Fatalf("unexpected zero-tape CallExpr: %+v", zeroCall)
		}
	})
}

func TestMutualRecursionRuntimeAndShrinking(t *testing.T) {
	// 1. Normal generation produces real nested Expr -> CallExpr -> Expr trees.
	sawNested := false
	homun.Check(t, func(ht *homun.T) {
		p := ht.Draw("prog", DefaultProgramGens().Gen())
		if len(p.Name) < 1 || len(p.Name) > 8 {
			ht.Fatalf("invalid program name: %q", p.Name)
		}
		if p.Root.Call != nil && len(p.Root.Call.Args) > 0 {
			sawNested = true
		}
	}, homun.WithChecks(120), homun.WithSeed(7), homun.WithNoCache())
	if !sawNested {
		t.Fatal("expected mutual recursion to produce nested Expr -> CallExpr -> Expr trees")
	}

	// 2. MaxDepth = 0 produces strictly leaf nodes without recursive children.
	leafGens := DefaultExprGens()
	leafGens.MaxDepth = 0
	homun.Check(t, func(ht *homun.T) {
		e := ht.Draw("e", leafGens.Gen())
		if e.Left != nil || e.Call != nil {
			ht.Fatalf("expected leaf Expr at MaxDepth=0, got %+v", e)
		}
	}, homun.WithChecks(30), homun.WithSeed(3), homun.WithNoCache())

	// 3. Eager panic when a recursive hook is nil.
	func() {
		defer func() {
			r := recover()
			if r == nil || !strings.Contains(r.(string), "ExprGens.Call must not be nil") {
				t.Fatalf("expected eager nil-hook panic, got %v", r)
			}
		}()
		bad := DefaultExprGens()
		bad.Call = nil
		_ = bad.Gen()
	}()

	// 4. Shrinking minimizes a failing Expr -> CallExpr -> Expr counterexample cleanly.
	res := homun.Run("shrink_mutual", func(ht *homun.T) {
		e := ht.Draw("e", DefaultExprGens().Gen())
		if e.Call != nil && len(e.Call.Args) > 0 && e.Call.Args[0].Val >= 5 {
			ht.Fatalf("nested call arg >= 5: %d", e.Call.Args[0].Val)
		}
	}, homun.WithChecks(400), homun.WithSeed(19))
	if res.Passed {
		t.Fatal("expected shrink_mutual property to fail")
	}
	if !strings.Contains(res.FailureReport, "nested call arg >= 5: 5") {
		t.Fatalf("expected shrunk counterexample to minimize Val to 5, report:\n%s", res.FailureReport)
	}
}
`,
	})

	_, src, err := codegen.Run(codegen.Options{Dir: dir})
	if err != nil {
		t.Fatalf("codegen.Run mutual recursion failed: %v\n%s", err, string(src))
	}
	code := string(src)
	for _, want := range []string{
		"func(homun.Gen[Expr]) homun.Gen[*Expr]",
		"func(homun.Gen[CallExpr]) homun.Gen[*CallExpr]",
		"func(homun.Gen[Expr]) homun.Gen[[]Expr]",
		"_homunGenDepthExpr(",
		"_homunGenDepthCallExpr(",
		"s.Node(\"Expr\", func() {",
		"s.Node(\"CallExpr\", func() {",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("generated mutual recursion code missing %q\n--- code ---\n%s", want, code)
		}
	}

	runGo(t, dir, "test", "-count=1", "-race", "./...")

	// Also verify external test package (`package astfx_test`) compiles and runs cleanly.
	extDir := setupTempFixtureModule(t, map[string]string{
		"ast.go": `package astfx

type A struct {
	X int
	B *B
}

type B struct {
	Y string
	A *A
}
`,
		"ast_ext_test.go": `package astfx_test

import (
	"testing"

	"example.com/fixture"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
)

func _(a *astfx.A) { spec.Struct(a) }
func _(b *astfx.B) { spec.Struct(b) }

func TestExternalMutual(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("a", DefaultAGens().Gen())
		_ = ht.Draw("b", DefaultBGens().Gen())
	}, homun.WithChecks(30), homun.WithSeed(1), homun.WithNoCache())
}
`,
	})
	if _, extSrc, err := codegen.Run(codegen.Options{Dir: extDir}); err != nil {
		t.Fatalf("codegen.Run external mutual recursion failed: %v\n%s", err, string(extSrc))
	}
	runGo(t, extDir, "test", "-count=1", "-race", "./...")
}

func TestCodegenCustomArgsNonCloneableImportHygiene(t *testing.T) {
	t.Parallel()
	// Regression: speculative validateCloneableType on a spec.CustomArgs struct containing a
	// non-cloneable external interface (io.Reader) must NOT pollute g.imports with an unused "io" import.
	dir := setupTempFixtureModule(t, map[string]string{
		"upload.go": `package uploadfx

import "io"

type UploadReq struct {
	Data []byte
	Body io.Reader
}

type Uploader interface {
	Upload(req UploadReq) error
	Count() int
}
`,
		"upload_test.go": `package uploadfx

import "github.com/ironpark/homun/spec"

func _(u Uploader) {
	spec.Stateful(u)
	spec.CustomArgs(u.Upload)
}
`,
	})
	_, src, err := codegen.Run(codegen.Options{Dir: dir})
	if err != nil {
		t.Fatalf("codegen.Run failed on spec.CustomArgs struct with io.Reader (likely unused import leak): %v\n%s", err, string(src))
	}
	if strings.Contains(string(src), "\t\"io\"") {
		t.Fatalf("generated code leaked unused io import:\n%s", string(src))
	}
	runGo(t, dir, "vet", "./...")
	runGo(t, dir, "test", "-count=1", ".")
}

func TestCodegenStdlibDomainTypesAndComplex(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"domain.go": `package domain

import (
	"database/sql"
	"encoding/json"
	"encoding/json/jsontext"
	"io/fs"
	"math/big"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"time"
)

type MyComplex complex128

type Envelope struct {
	OptInt    sql.Null[int]
	OptTag    sql.Null[string]
	NullStr   sql.NullString
	NullI64   sql.NullInt64
	NullI32   sql.NullInt32
	NullI16   sql.NullInt16
	NullByte  sql.NullByte
	NullF64   sql.NullFloat64
	NullBool  sql.NullBool
	NullTime  sql.NullTime
	Amount    *big.Int
	Ratio     *big.Rat
	Link      *url.URL
	LinkVal   url.URL
	Query     url.Values
	RawJSON   json.RawMessage
	TextJSON  jsontext.Value
	IP        net.IP
	CIDR      *net.IPNet
	CIDRVal   net.IPNet
	MAC       net.HardwareAddr
	Mode      fs.FileMode
	Headers   http.Header
	Cookie    *http.Cookie
	CookieVal http.Cookie
	From      *mail.Address
	FromVal   mail.Address
	TZ        *time.Location
	Z64       complex64
	Z128      complex128
	ZNamed    MyComplex
}

type DomainStore interface {
	Record(amt *big.Int, ratio *big.Rat, u *url.URL, tz *time.Location, opt sql.Null[string], ip net.IP, hdr http.Header, z complex128) (*big.Int, error)
}
`,
		"domain_verify_test.go": `package domain_test

import (
	"database/sql"
	"encoding/json/v2"
	"math/big"
	"net"
	"net/http"
	"net/mail"
	"net/url"
	"testing"
	"time"

	"example.com/fixture"
	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _(e *domain.Envelope) {
	spec.Struct(e)
	spec.Len(spec.NullElem(&e.OptTag), 1, 8)
	spec.ComplexRange(&e.ZNamed, -5, 5, -5, 5)
}

func _(s domain.DomainStore) {
	spec.Stateful(s)
}

type memDomainStore struct{}

func (memDomainStore) Record(amt *big.Int, _ *big.Rat, _ *url.URL, _ *time.Location, _ sql.Null[string], _ net.IP, _ http.Header, _ complex128) (*big.Int, error) {
	if amt == nil {
		return big.NewInt(0), nil
	}
	// Mutate caller's *big.Int in-place to verify stateful deep-cloning isolated args snapshot!
	out := new(big.Int).Add(amt, big.NewInt(1))
	amt.SetInt64(-999999)
	return out, nil
}

type domainModel struct{}

func (domainModel) InitSUT() domain.DomainStore { return memDomainStore{} }
func (domainModel) InitModel() struct{}         { return struct{}{} }
func (domainModel) ModelRecord(_ *struct{}, args DomainStoreRecordArgs, got0 *big.Int, _ error) error {
	want := new(big.Int).Add(args.Amt, big.NewInt(1))
	if got0.Cmp(want) != 0 {
		return &net.AddrError{Err: "big.Int deep-clone failed: args.Amt was mutated by SUT"}
	}
	return nil
}

func TestGeneratedEnvelopeAndStatefulDomainStore(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		env := ht.Draw("env", DefaultEnvelopeGens().Gen())
		if !env.NullStr.Valid && env.NullStr.String != "" {
			ht.Fatalf("non-zero null string: %+v", env.NullStr)
		}
		if env.OptTag.Valid && (len(env.OptTag.V) < 1 || len(env.OptTag.V) > 8) {
			ht.Fatalf("OptTag len [1, 8] violated: %+v", env.OptTag)
		}
		if env.Amount == nil || env.Ratio == nil || env.Ratio.Denom().Sign() <= 0 {
			ht.Fatalf("invalid big numbers: %v %v", env.Amount, env.Ratio)
		}
		if env.Link == nil || env.Link.Host == "" || env.LinkVal.Host == "" {
			ht.Fatalf("invalid URL: %v %v", env.Link, env.LinkVal)
		}
		var parsed any
		if err := json.Unmarshal(env.RawJSON, &parsed); err != nil {
			ht.Fatalf("RawJSON not valid JSON %q: %v", string(env.RawJSON), err)
		}
		if !env.TextJSON.IsValid() {
			ht.Fatalf("TextJSON not valid: %q", string(env.TextJSON))
		}
		if len(env.IP) != net.IPv4len && len(env.IP) != net.IPv6len {
			ht.Fatalf("invalid net.IP len %d", len(env.IP))
		}
		if env.CIDR == nil || !env.CIDR.Contains(env.CIDR.IP) {
			ht.Fatalf("invalid CIDR: %v", env.CIDR)
		}
		if len(env.MAC) != 6 && len(env.MAC) != 8 {
			ht.Fatalf("invalid MAC len %d", len(env.MAC))
		}
		if env.Cookie == nil || env.Cookie.Valid() != nil || env.CookieVal.Valid() != nil {
			ht.Fatalf("invalid cookie: %+v", env.Cookie)
		}
		if env.From == nil {
			ht.Fatalf("nil mail.Address")
		}
		if _, err := mail.ParseAddress(env.From.String()); err != nil {
			ht.Fatalf("invalid mail.Address %q: %v", env.From.String(), err)
		}
		if env.TZ == nil {
			ht.Fatalf("nil time.Location")
		}
		if real(env.ZNamed) < -5 || real(env.ZNamed) > 5 || imag(env.ZNamed) < -5 || imag(env.ZNamed) > 5 {
			ht.Fatalf("ZNamed out of [-5, 5]x[-5, 5]: %v", env.ZNamed)
		}
		_ = env.Z64
		_ = env.Z128
	}, homun.WithChecks(32), homun.WithSeed(7), homun.WithNoCache())

	// Also verify stateful harness with *big.Int/*big.Rat/*url.URL/*time.Location/sql.Null/net.IP/http.Header/complex128!
	stateful.Run(t, NewDomainStoreSuite[struct{}](domainModel{}).MaxSteps(4).Config(), homun.WithChecks(8), homun.WithSeed(13), homun.WithNoCache())
}
`,
	})

	if _, src, err := codegen.Run(codegen.Options{Dir: dir}); err != nil {
		t.Fatalf("codegen.Run failed: %v\n%s", err, string(src))
	}

	runGo(t, dir, "vet", "./...")
	runGo(t, dir, "test", "-count=1", "-race", ".")
}
