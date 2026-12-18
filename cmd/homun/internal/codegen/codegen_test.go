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
	SKU      string ` + "`homun:\"custom=genSKU\"`" + `
	Price    int64  ` + "`homun:\"min=100,max=1_000_000\"`" + `
	Quantity int    ` + "`homun:\"min=1,max=50\"`" + `
}

type Order struct {
	ID       uuid.UUID
	UserTier Tier
	Items    []Item ` + "`homun:\"min_len=1,max_len=10\"`" + `
	Coupon   *int64 ` + "`homun:\"min=500,max=10000\"`" + `
	internal string ` + "`homun:\"-\"`" + `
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
)

func genSKU() homun.Gen[string] {
	return gen.StringRegex("^[A-Z]{3}-[0-9]{4}$")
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

	outPath, code, err := codegen.Run(codegen.Options{
		Dir:   dir,
		Types: []string{"Item", "Order"},
	})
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
	if _, _, err := codegen.Run(codegen.Options{Dir: dir, Types: []string{"Item", "Order"}, Check: true}); err != nil {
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
	if _, _, err := codegen.Run(codegen.Options{Dir: dir, Types: []string{"Item", "Order"}, Check: true}); !errors.Is(err, codegen.ErrDrift) {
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
	"github.com/ironpark/homun/stateful"
)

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

	_, code, err := codegen.Run(codegen.Options{
		Dir:      dir,
		Stateful: []string{"KVStore"},
	})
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

func TestCodegenTagAndUnsupportedErrors(t *testing.T) {
	t.Parallel()
	// Tag parsing errors.
	badTags := []string{
		"unknown=1",
		"min_len=5,max_len=2",
		"-,min=1",
		"min",
		"min_len=-1",
		"min=1,min=2",
		"custom=foo()",
		"custom=other.Gen",
	}
	for _, raw := range badTags {
		if _, err := codegen.ParseFieldTag(raw); err == nil {
			t.Errorf("ParseFieldTag(%q): expected error, got nil", raw)
		}
	}

	// Unsupported Go type / interface / tag / recursion constructs must fail loudly at generation time.
	dir := setupTempFixtureModule(t, map[string]string{
		"bad.go": `package bad

import "time"

type GenericBox[T any] struct{ V T }
type HugeArrayStruct struct{ Raw [2048]byte }
type BadTimeRange struct{ At time.Time ` + "`homun:\"min=2026-01-01,max=2025-01-01\"`" + ` }
type ChanStruct struct{ Ch chan int }
type VariadicIface interface{ Log(args ...string) }
type HandleIface interface{ Begin() VariadicIface }
type A struct{ B B }
type B struct{ A *A }
type Tree []Tree
type TreeWrap struct{ Root Tree }
type FieldNamedGen struct{ Gen int }
type InvertedRange struct{ X int ` + "`homun:\"min=10,max=2\"`" + ` }
type Int8Overflow struct{ X int8 ` + "`homun:\"max=128\"`" + ` }
type WrongTagOnStr struct{ S string ` + "`homun:\"min=1\"`" + ` }
type BadDur struct{ D time.Duration ` + "`homun:\"min=notadur\"`" + ` }
`,
	})
	for _, tc := range []struct {
		name string
		opts codegen.Options
	}{
		{"oversized_array", codegen.Options{Dir: dir, Types: []string{"HugeArrayStruct"}}},
		{"bad_time_range", codegen.Options{Dir: dir, Types: []string{"BadTimeRange"}}},
		{"chan_field", codegen.Options{Dir: dir, Types: []string{"ChanStruct"}}},
		{"variadic_method", codegen.Options{Dir: dir, Stateful: []string{"VariadicIface"}}},
		{"handle_return", codegen.Options{Dir: dir, Stateful: []string{"HandleIface"}}},
		{"mutual_recursion", codegen.Options{Dir: dir, Types: []string{"A", "B"}}},
		{"container_recursion", codegen.Options{Dir: dir, Types: []string{"TreeWrap"}}},
		{"field_named_Gen", codegen.Options{Dir: dir, Types: []string{"FieldNamedGen"}}},
		{"inverted_range", codegen.Options{Dir: dir, Types: []string{"InvertedRange"}}},
		{"int8_overflow", codegen.Options{Dir: dir, Types: []string{"Int8Overflow"}}},
		{"wrong_tag_on_str", codegen.Options{Dir: dir, Types: []string{"WrongTagOnStr"}}},
		{"bad_duration", codegen.Options{Dir: dir, Types: []string{"BadDur"}}},
	} {
		if _, _, err := codegen.Run(tc.opts); err == nil {
			t.Errorf("%s: expected clear error for unsupported construct, got nil", tc.name)
		}
	}

	// Refuse to overwrite hand-written file without generated header.
	handFile := filepath.Join(dir, "hand.go")
	_ = os.WriteFile(handFile, []byte("package bad\n// hand-written\n"), 0o644)
	if _, _, err := codegen.Run(codegen.Options{Dir: dir, Out: handFile, Types: []string{"InvertedRange"}}); err == nil {
		t.Errorf("expected error when overwriting hand-written file")
	}
}

// TestCodegenReviewRegressionsCompileAndRun verifies all subtle Go edge cases from Phase 4 review:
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
	Dur  time.Duration ` + "`homun:\"min=1s,max=5s\"`" + `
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
	})

	if _, _, err := codegen.Run(codegen.Options{
		Dir:      dir,
		Types:    []string{"Rich"},
		Stateful: []string{"Resetter", "Tricky", "M"},
	}); err != nil {
		t.Fatalf("codegen.Run failed on edge cases: %v", err)
	}

	// Generated code must compile cleanly under `go test` and `go vet`!
	runGo(t, dir, "vet", "./...")
	runGo(t, dir, "test", "-count=1", ".")
}

// TestCodegenRegexOneOfNetipDeepSnapshotAndTypeValidation verifies Item 2 enhancements:
//   - `regex=` tag (including `{m,n}` comma quantifiers) and `oneof=` tag (strings & ints)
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
	Code    string     ` + "`homun:\"regex=^[a-z]{3,6}-[0-9]{2,4}$\"`" + `
	Tier    Tier       ` + "`homun:\"oneof=FREE|PRO|ENTERPRISE\"`" + `
	Status  Code       ` + "`homun:\"oneof=200|400|404|500\"`" + `
	Client  netip.Addr
}

type Packet struct {
	Payload []byte
}

type Mutator interface {
	Send(frames [][]byte, hdr map[string][]byte, p *int, pkt Packet) ([][]byte, map[string][]byte, *int, Packet)
}

type mutatingSUT struct {
	mu           sync.Mutex
	mutatePrev   bool
	lastFrame    []byte
	lastMap      map[string][]byte
	lastPtr      *int
	lastPkt      Packet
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
	"github.com/ironpark/homun/stateful"
)

func TestGeneratedTagsAndNetip(t *testing.T) {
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

	if _, _, err := codegen.Run(codegen.Options{
		Dir:      dir,
		Types:    []string{"Record", "Packet"},
		Stateful: []string{"Mutator"},
	}); err != nil {
		t.Fatalf("codegen.Run failed: %v", err)
	}

	runGo(t, dir, "vet", "./...")
	runGo(t, dir, "test", "-count=1", "-race", "-v", ".")

	// Non-test output file (`-out=record_gen.go`) in a fresh fixture must support
	// generate -> regenerate -> `-check` without self-colliding with its own declarations,
	// and have 0644 permissions.
	nonTestDir := setupTempFixtureModule(t, map[string]string{
		"rec.go": `package rec

type Item struct {
	Name string ` + "`homun:\"min_len=1,max_len=8\"`" + `
}
`,
	})
	genOut, _, err := codegen.Run(codegen.Options{
		Dir:   nonTestDir,
		Out:   "item_gen.go",
		Types: []string{"Item"},
	})
	if err != nil {
		t.Fatalf("first non-test codegen.Run failed: %v", err)
	}
	if fi, err := os.Stat(genOut); err != nil || (runtime.GOOS != "windows" && fi.Mode().Perm() != 0o644) {
		t.Fatalf("expected 0644 permissions on generated file, got %v (err=%v)", fi.Mode().Perm(), err)
	}
	if _, _, err := codegen.Run(codegen.Options{
		Dir:   nonTestDir,
		Out:   "item_gen.go",
		Types: []string{"Item"},
	}); err != nil {
		t.Fatalf("second non-test codegen.Run self-collided: %v", err)
	}
	if _, _, err := codegen.Run(codegen.Options{
		Dir:   nonTestDir,
		Out:   "item_gen.go",
		Types: []string{"Item"},
		Check: true,
	}); err != nil {
		t.Fatalf("non-test -check failed: %v", err)
	}

	// Error validation cases:
	errDir := setupTempFixtureModule(t, map[string]string{
		"bad.go": `package bad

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
	S string ` + "`homun:\"regex=[unclosed\"`" + `
}

type BadEscapeTag struct {
	S string ` + "`homun:\"regex=\\d{3}\"`" + `
}

type BadOneOfInt struct {
	X int8 ` + "`homun:\"oneof=1|200\"`" + `
}

type BadOneOfFloat struct {
	F float64 ` + "`homun:\"oneof=1.5|2.5\"`" + `
}

type MinOnlyFloat struct {
	F float64 ` + "`homun:\"min=5000\"`" + `
}

type MinOnlyDur struct {
	D time.Duration ` + "`homun:\"min=48h\"`" + `
}

type MinLenOnlySlice struct {
	S []int ` + "`homun:\"min_len=20\"`" + `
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
`,
	})

	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Stateful: []string{"Collide"}}); err == nil {
		t.Errorf("expected collision error for pre-existing CollideModel")
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Types: []string{"LeakType"}, Pkg: "bad_test"}); err == nil {
		t.Errorf("expected unexported field type error when generating into external pkg bad_test")
	}
	// Exported alias hiding an unexported underlying type IS legally accessible from bad_test!
	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Types: []string{"ExportedAliasHolder"}, Pkg: "bad_test"}); err != nil {
		t.Errorf("expected exported alias to succeed in external pkg bad_test, got: %v", err)
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Types: []string{"BadRegex"}}); err == nil {
		t.Errorf("expected invalid regex compile error")
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Types: []string{"BadEscapeTag"}}); err == nil {
		t.Errorf("expected malformed Go struct tag escape error for regex=\\d{3}")
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Types: []string{"BadOneOfInt"}}); err == nil {
		t.Errorf("expected int8 overflow error for oneof=200")
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Types: []string{"BadOneOfFloat"}}); err == nil {
		t.Errorf("expected error for oneof on float64")
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Types: []string{"MinOnlyFloat"}}); err == nil {
		t.Errorf("expected error for min=5000 without max on float64")
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Types: []string{"MinOnlyDur"}}); err == nil {
		t.Errorf("expected error for min=48h without max on time.Duration")
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Types: []string{"MinLenOnlySlice"}}); err == nil {
		t.Errorf("expected error for min_len=20 without max_len on []int")
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Stateful: []string{"LockIface"}}); err == nil {
		t.Errorf("expected error for non-copyable lock value in stateful param")
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Stateful: []string{"RecResultIface"}}); err == nil {
		t.Errorf("expected error for recursive stateful result *Node")
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Stateful: []string{"MutKeyIface"}}); err == nil {
		t.Errorf("expected error for mutable map key map[*int]string")
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Stateful: []string{"ExtMutResultIface"}}); err == nil {
		t.Errorf("expected error for external struct with unexported mutable field (bytes.Buffer)")
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: errDir, Types: []string{"LeakType", "LeakType"}}); err == nil {
		t.Errorf("expected duplicate -type error")
	}
}

// TestPillar2GenericsSkipMethodsAndCustomArgs verifies v0.2.0 Pillar 2:
//   - Generic structs (Page[T any], Pair[K Key, V any]) and nested sibling generic instantiations (Catalog -> Page[Item], Box[Box[int]])
//   - Generic interfaces (Repo[K comparable, V any]) with immutable types (zero boilerplate) and mutable []byte (WithCloneV / NoCloneV / Validate)
//   - -skip-methods and -custom-args with Prepare<Method> rebuilding single-use io.Reader across ParallelRetries
//   - Polymorphic recursion, unexported constraint, and flag validation errors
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
	ID int ` + "`homun:\"min=1,max=100\"`" + `
}

type Box[T any] struct {
	Val T
}

type Page[T any] struct {
	Items []T ` + "`homun:\"min_len=0,max_len=4\"`" + `
	Total int ` + "`homun:\"min=0,max=50\"`" + `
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
	"github.com/ironpark/homun/stateful"
)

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

	_, code, err := codegen.Run(codegen.Options{
		Dir:         dir,
		Types:       []string{"Item", "Box", "Page", "Pair", "Catalog"},
		Stateful:    []string{"Repo", "BlobStore"},
		SkipMethods: []string{"BlobStore.Close"},
		CustomArgs:  []string{"BlobStore.Put"},
	})
	if err != nil {
		t.Fatalf("codegen.Run Pillar 2 failed: %v", err)
	}
	if !strings.Contains(string(code), "// Options: -skip-methods=BlobStore.Close -custom-args=BlobStore.Put") {
		t.Fatalf("missing audit header line in generated output:\n%s", string(code)[:300])
	}
	if _, _, err := codegen.Run(codegen.Options{
		Dir:         dir,
		Types:       []string{"Item", "Box", "Page", "Pair", "Catalog"},
		Stateful:    []string{"Repo", "BlobStore"},
		SkipMethods: []string{"BlobStore.Close"},
		CustomArgs:  []string{"BlobStore.Put"},
		Check:       true,
	}); err != nil {
		t.Fatalf("-check failed on Pillar 2 generated file: %v", err)
	}

	runGo(t, dir, "vet", "./...")
	runGo(t, dir, "test", "-count=1", "-race", "-v", ".")

	// Also verify external test package (-pkg=genfx_test) works for exported generic structs & interfaces!
	extOut := filepath.Join(dir, "ext_homun_test.go")
	if _, _, err := codegen.Run(codegen.Options{
		Dir:         dir,
		Out:         extOut,
		Pkg:         "genfx_test",
		Types:       []string{"Item", "Box", "Page", "Pair", "Catalog"},
		Stateful:    []string{"Repo", "BlobStore"},
		SkipMethods: []string{"BlobStore.Close"},
		CustomArgs:  []string{"BlobStore.Put"},
	}); err != nil {
		t.Fatalf("external pkg Pillar 2 codegen failed: %v", err)
	}
	runGo(t, dir, "test", "-count=1", ".")

	// Pillar 2 review regressions:
	//   - Fable M2: -custom-args with func(V) param passes `go vet` & `go test` cleanly
	//   - Astra M4 + Fable S4: Prepare<M> still preserves WithClone<T> on other params
	//   - Astra M4b: >8 nested mutable slice rejected at codegen time
	//   - Astra M5: 34-deep mutual recursion cycle caught (no depth>32 silent drop)
	//   - Astra Should-fix: separate gen calls for 2 generic interfaces don't collide + lowercase type param `a` compiles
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

type Deep9Iface interface {
	Send(x [][][][][][][][][][]byte)
}

type DeepNest[T any] struct {
	X [][][][][][][][][][][][][][][][][][][][][][][][][][][][][][][][][][]DeepB[T]
}

type DeepB[T any] struct {
	Y *DeepNest[T]
}
`,
		"rev_test.go": `package revfx

import (
	"bytes"
	"slices"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/stateful"
)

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
	// Generate Watcher and Lower into TWO separate files in the same package -> must NOT collide on reflect helper!
	if _, _, err := codegen.Run(codegen.Options{
		Dir:        revDir,
		Out:        "watcher_homun_test.go",
		Stateful:   []string{"Watcher"},
		CustomArgs: []string{"Watch"},
	}); err != nil {
		t.Fatalf("codegen Watcher failed: %v", err)
	}
	if _, _, err := codegen.Run(codegen.Options{
		Dir:      revDir,
		Out:      "lower_homun_test.go",
		Stateful: []string{"Lower"},
	}); err != nil {
		t.Fatalf("codegen Lower (second generic iface + lowercase tp `a`) failed: %v", err)
	}
	runGo(t, revDir, "vet", "./...")
	runGo(t, revDir, "test", "-count=1", "-race", "-v", ".")

	if _, _, err := codegen.Run(codegen.Options{Dir: revDir, Stateful: []string{"Deep9Iface"}}); err == nil {
		t.Errorf("expected error for >8 nested mutable slice in Deep9Iface")
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: revDir, Types: []string{"DeepNest", "DeepB"}}); err == nil {
		t.Errorf("expected cycle error for 34-deep mutual recursion DeepNest <-> DeepB")
	}

	// Pillar 2 error cases:
	errDir := setupTempFixtureModule(t, map[string]string{
		"err.go": `package errfx

type hiddenConstraint interface{ ~int }

type UnexportedConstraintBox[T hiddenConstraint] struct{ V T }
type PolyRec[T any] struct{ Next *PolyRec[[]T] }
type TaggedTP[T any] struct{ V T ` + "`homun:\"min=1\"`" + ` }

type I1 interface{ A(); B() }
type I2 interface{ C() }
`,
	})
	for _, tc := range []struct {
		name string
		opts codegen.Options
	}{
		{"poly_recursion", codegen.Options{Dir: errDir, Types: []string{"PolyRec"}}},
		{"unexported_constraint_ext_pkg", codegen.Options{Dir: errDir, Types: []string{"UnexportedConstraintBox"}, Pkg: "errfx_test"}},
		{"tag_on_type_param", codegen.Options{Dir: errDir, Types: []string{"TaggedTP"}}},
		{"skip_without_stateful", codegen.Options{Dir: errDir, Types: []string{"TaggedTP"}, SkipMethods: []string{"A"}}},
		{"unqualified_multi_iface", codegen.Options{Dir: errDir, Stateful: []string{"I1", "I2"}, SkipMethods: []string{"A"}}},
		{"unknown_skip_method", codegen.Options{Dir: errDir, Stateful: []string{"I1"}, SkipMethods: []string{"Nope"}}},
		{"unknown_custom_method", codegen.Options{Dir: errDir, Stateful: []string{"I1"}, CustomArgs: []string{"Nope"}}},
		{"duplicate_skip", codegen.Options{Dir: errDir, Stateful: []string{"I1"}, SkipMethods: []string{"A", "A"}}},
		{"overlap_skip_custom", codegen.Options{Dir: errDir, Stateful: []string{"I1"}, SkipMethods: []string{"A"}, CustomArgs: []string{"A"}}},
		{"skip_all_methods", codegen.Options{Dir: errDir, Stateful: []string{"I1"}, SkipMethods: []string{"A", "B"}}},
	} {
		if _, _, err := codegen.Run(tc.opts); err == nil {
			t.Errorf("%s: expected error, got nil", tc.name)
		}
	}
}

// TestItem3ArraysTimeTagsAndGenericAliases verifies fixed-length array fields/params ([N]T, [0]T, named arrays),
// time.Time min/max RFC3339/date tags, and Go 1.24+ generic struct & interface type aliases.
func TestItem3ArraysTimeTagsAndGenericAliases(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"item3.go": `package item3

import "time"

type Digest [16]byte

type Tag struct {
	ID int ` + "`homun:\"min=1,max=10\"`" + `
}

type Event struct {
	Coords    [3]int
	Empty     [0]int
	Hash      Digest
	Tags      [2]Tag
	CreatedAt time.Time ` + "`homun:\"min=2025-01-01,max=2025-12-31\"`" + `
	ExactAt   time.Time ` + "`homun:\"min=2025-06-01T12:00:00Z,max=2025-06-02T12:00:00Z\"`" + `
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
	"github.com/ironpark/homun/stateful"
)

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

	if _, _, err := codegen.Run(codegen.Options{
		Dir:      dir,
		Types:    []string{"Tag", "Event", "BoxAlias"},
		Stateful: []string{"StoreAlias"},
	}); err != nil {
		t.Fatalf("codegen Item 3 failed: %v", err)
	}
	runGo(t, dir, "vet", "./...")
	runGo(t, dir, "test", "-count=1", "-race", "-v", ".")
}

func TestOverwriteGuardRejectsUnreadableAndSymlink(t *testing.T) {
	t.Parallel()
	// Regression (Astra M3): existing unreadable manual file (chmod 000) or symlink at -out
	// must NEVER be overwritten with generated output.
	dir := setupTempFixtureModule(t, map[string]string{
		"sample.go": `package guardfx

type Sample struct {
	X int
}
`,
	})

	outDir := t.TempDir()
	manualPath := filepath.Join(outDir, "manual_out.go")
	if err := os.WriteFile(manualPath, []byte("package guardfx\n// hand-written\n"), 0o644); err != nil {
		t.Fatalf("write manual_out.go: %v", err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(manualPath, 0o000); err != nil {
			t.Skipf("chmod 000 unsupported: %v", err)
		}
		defer func() { _ = os.Chmod(manualPath, 0o644) }()

		if _, _, err := codegen.Run(codegen.Options{
			Dir:   dir,
			Types: []string{"Sample"},
			Out:   manualPath,
		}); err == nil {
			t.Fatal("expected codegen.Run to refuse overwriting unreadable manual file (chmod 000)")
		}

		// Verify file contents were untouched.
		_ = os.Chmod(manualPath, 0o644)
		got, err := os.ReadFile(manualPath)
		if err != nil {
			t.Fatalf("read back manual_out.go: %v", err)
		}
		if !strings.Contains(string(got), "// hand-written") {
			t.Fatalf("unreadable manual file was modified: %q", string(got))
		}
	}

	// Symlink target must also be refused.
	targetPath := filepath.Join(outDir, "real_target.go")
	if err := os.WriteFile(targetPath, []byte("// Code generated by homun gen; DO NOT EDIT.\npackage guardfx\n"), 0o644); err != nil {
		t.Fatalf("write targetPath: %v", err)
	}
	linkPath := filepath.Join(outDir, "link_out.go")
	if err := os.Symlink(targetPath, linkPath); err != nil {
		t.Skipf("symlink unsupported: %v", err)
	}
	if _, _, err := codegen.Run(codegen.Options{
		Dir:   dir,
		Types: []string{"Sample"},
		Out:   linkPath,
	}); err == nil {
		t.Fatal("expected codegen.Run to refuse overwriting symlink -out path")
	}
}

func TestCodegenConcreteGenericAliasAndArrayOnlyGeneric(t *testing.T) {
	t.Parallel()
	// Regressions (Astra M2 + Subagent M1/M2):
	//  - Non-generic alias to an instantiated generic type (`ConcretePair = Pair[int, string]`,
	//    `StringIntRepo = Repo[string, int]`) must generate non-generic wrappers.
	//  - Generic struct containing only `[N]T` (`ArrBox[T any]`) must NOT emit unused `homun/gen` import.
	dir := setupTempFixtureModule(t, map[string]string{
		"types.go": `package aliasfx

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
`,
	})

	// Test ArrBox standalone so no other type pulls in homun/gen!
	if _, _, err := codegen.Run(codegen.Options{
		Dir:   dir,
		Types: []string{"ArrBox"},
		Out:   "arrbox_homun_test.go",
	}); err != nil {
		t.Fatalf("codegen ArrBox failed: %v", err)
	}

	// Test ConcretePair and StringIntRepo!
	if _, _, err := codegen.Run(codegen.Options{
		Dir:      dir,
		Types:    []string{"ConcretePair"},
		Stateful: []string{"StringIntRepo"},
		Out:      "concrete_homun_test.go",
	}); err != nil {
		t.Fatalf("codegen ConcretePair/StringIntRepo failed: %v", err)
	}

	runGo(t, dir, "vet", "./...")
	runGo(t, dir, "test", "-count=1", ".")
}

func TestCodegenV04BuildTagsAfterStepAliasNetipAndTagParser(t *testing.T) {
	t.Parallel()
	// Verifies all v0.4.0 Pillar 3 codegen features end-to-end:
	//  1. -tags=customtag loads build-tagged files, emits //go:build customtag, passes -check & overwrite guard.
	//  2. Generated <Iface>SuiteBuilder.AfterStep(...) compiles and runs after every step.
	//  3. Sibling type alias (-type=ItemAlias,Container) delegates to DefaultItemAliasGens().Gen().
	//  4. netip.Prefix & netip.AddrPort emit gen.IPPrefix() / gen.AddrPort().
	//  5. Tag parser fixes: myhomun:"bad" ignored; oneof=a[|b splits into ["a[", "b"].
	//  6. Invalid -pkg and invalid -tags rejected explicitly.
	dir := setupTempFixtureModule(t, map[string]string{
		"tagged.go": `//go:build customtag

package v04fx

import "net/netip"

type Item struct {
	Code string ` + "`homun:\"oneof=a(|b\" myhomun:\"\\bad\"`" + `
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
	"github.com/ironpark/homun/stateful"
)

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
	// 1. Container uses DefaultItemAliasGens().Gen(), netip.Prefix/AddrPort, and oneof=a[|b.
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
	outPath, code, err := codegen.Run(codegen.Options{
		Dir:      dir,
		Types:    []string{"ItemAlias", "Container"},
		Stateful: []string{"Counter"},
		Tags:     "customtag",
		Out:      "v04_homun_test.go",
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
		t.Fatalf("expected oneof=a(|b to emit gen.OneOf[string](\"a(\", \"b\"):\n%s", src)
	}
	if !strings.Contains(src, "func (b *CounterSuiteBuilder[M]) AfterStep(") {
		t.Fatalf("expected CounterSuiteBuilder.AfterStep method:\n%s", src)
	}

	// Re-run with -check (must succeed with //go:build header) and re-generate (must pass overwrite guard).
	if _, _, err := codegen.Run(codegen.Options{
		Dir:      dir,
		Types:    []string{"ItemAlias", "Container"},
		Stateful: []string{"Counter"},
		Tags:     "customtag",
		Out:      outPath,
		Check:    true,
	}); err != nil {
		t.Fatalf("-check with -tags=customtag failed: %v", err)
	}
	if _, _, err := codegen.Run(codegen.Options{
		Dir:      dir,
		Types:    []string{"ItemAlias", "Container"},
		Stateful: []string{"Counter"},
		Tags:     "customtag",
		Out:      outPath,
	}); err != nil {
		t.Fatalf("re-generating file with //go:build header failed overwrite guard: %v", err)
	}

	// Compile & run tests under -tags=customtag!
	runGo(t, dir, "vet", "-tags=customtag", "./...")
	runGo(t, dir, "test", "-tags=customtag", "-count=1", "-race", "-v", ".")

	// Invalid -pkg and invalid -tags must fail explicitly.
	for _, badPkg := range []string{"123bad", "_", "foo-bar", "func"} {
		if _, _, err := codegen.Run(codegen.Options{
			Dir:   dir,
			Types: []string{"ItemAlias"},
			Tags:  "customtag",
			Pkg:   badPkg,
		}); err == nil {
			t.Fatalf("expected invalid -pkg=%q to fail", badPkg)
		}
	}
	for _, badTag := range []string{",", "foo,,bar", "   ", "foo;bar", "a||b", "!customtag"} {
		_, _, err := codegen.Run(codegen.Options{
			Dir:   dir,
			Types: []string{"ItemAlias"},
			Tags:  badTag,
		})
		if err == nil || (!strings.Contains(err.Error(), "build tag") && !strings.Contains(err.Error(), "-tags")) {
			t.Fatalf("expected explicit -tags validation error for %q, got %v", badTag, err)
		}
	}

	// Direct tag parser edge cases (Astra S4 + Opus S8):
	//   - unrelated `myhomun:"\bad"` ignored
	//   - `json:"ends homun:"` quoted value containing `homun:` ignored
	//   - `json:"a"homun:"\bad"` without space still diagnosed as malformed
	//   - `oneof=a[|b` and `regex =a{1,2}` both parse cleanly
	for _, benign := range []string{`myhomun:"\d+" json:"x"`, `json:"ends homun:"`} {
		raw, err := codegen.LookupHomunStructTag(benign)
		if err != nil || raw != "" {
			t.Fatalf("expected %q to be ignored, got raw=%q err=%v", benign, raw, err)
		}
	}
	for _, bad := range []string{`json:"a"homun:"\d+"`, `broken homun:"min=6,max=7"`} {
		if _, err := codegen.LookupHomunStructTag(bad); err == nil {
			t.Fatalf("expected malformed tag %q to return an error", bad)
		}
	}
	parsed, err := codegen.ParseFieldTag("oneof=a[|b")
	if err != nil {
		t.Fatalf("ParseFieldTag(oneof=a[|b) failed: %v", err)
	}
	if !parsed.HasOneOf || len(parsed.OneOf) != 2 || parsed.OneOf[0] != "a[" || parsed.OneOf[1] != "b" {
		t.Fatalf("unexpected parsed tag: %+v", parsed)
	}
	reParsed, err := codegen.ParseFieldTag("regex =a{1,2}")
	if err != nil {
		t.Fatalf("ParseFieldTag(regex =a{1,2}) failed: %v", err)
	}
	if !reParsed.HasRegex || reParsed.Regex != "a{1,2}" {
		t.Fatalf("unexpected regex parsed tag: %+v", reParsed)
	}
}

func TestSelfRecursiveStructCodegen(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"tree.go": `package treefx

type Node struct {
	Val      int ` + "`homun:\"min=0,max=50\"`" + `
	Next     *Node
	Children []Node ` + "`homun:\"max_len=3\"`" + `
	Links    map[string]*Node ` + "`homun:\"max_len=2\"`" + `
	Pair     [2]*Node
}

type Outer struct {
	Name string ` + "`homun:\"min_len=1,max_len=8\"`" + `
	Root *Node
}

type Tree[T comparable] struct {
	Value    T
	Left     *Tree[T]
	Branches map[T]*Tree[T] ` + "`homun:\"max_len=2\"`" + `
}

// DepthCollision verifies that an existing field named MaxDepth does not collide with the
// generated recursive depth knob (which falls back to RecursiveMaxDepth).
type DepthCollision struct {
	MaxDepth int ` + "`homun:\"min=0,max=10\"`" + `
	Next     *DepthCollision
}
`,
		"tree_test.go": `package treefx

import (
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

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

	_, src, err := codegen.Run(codegen.Options{
		Dir:   dir,
		Types: []string{"Node", "Outer", "Tree", "DepthCollision"},
		Out:   "tree_homun_test.go",
	})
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
		name  string
		src   string
		types []string
		want  string
	}{
		{
			name: "slice_min_len_gt_zero",
			src: `package badrec
type Bad struct {
	Kids []Bad ` + "`homun:\"min_len=1,max_len=3\"`" + `
}
`,
			types: []string{"Bad"},
			want:  "min_len=1 > 0",
		},
		{
			name: "slice_of_ptr_min_len_gt_zero",
			src: `package badrec
type Bad struct {
	Kids []*Bad ` + "`homun:\"min_len=1,max_len=3\"`" + `
}
`,
			types: []string{"Bad"},
			want:  "min_len=1 > 0",
		},
		{
			name: "map_min_len_gt_zero",
			src: `package badrec
type Bad struct {
	Kids map[string]*Bad ` + "`homun:\"min_len=1,max_len=3\"`" + `
}
`,
			types: []string{"Bad"},
			want:  "min_len=1 > 0",
		},
		{
			name: "non_uniform_generic_recursion",
			src: `package badrec
type Weird[T any] struct {
	Next *Weird[int]
}
`,
			types: []string{"Weird"},
			want:  "non-uniform recursive type",
		},
		{
			name: "unguarded_mutual_cycle_rejected",
			src: `package badrec
type A struct { B B }
type B struct { A *A }
`,
			types: []string{"A", "B"},
			want:  "unguarded recursive type",
		},
		{
			name: "min_len_mutual_cycle_rejected",
			src: `package badrec
type A struct { Bs []B ` + "`homun:\"min_len=1\"`" + ` }
type B struct { A *A }
`,
			types: []string{"A", "B"},
			want:  "min_len=1 > 0",
		},
		{
			name: "generic_mutual_cycle_rejected",
			src: `package badrec
type GA[T any] struct { B *GB[T] }
type GB[T any] struct { A *GA[T] }
`,
			types: []string{"GA", "GB"},
			want:  "generic mutually recursive struct cycle detected",
		},
	}

	for _, tc := range rejectCases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			badDir := setupTempFixtureModule(t, map[string]string{"bad.go": tc.src})
			_, _, err := codegen.Run(codegen.Options{
				Dir:   badDir,
				Types: tc.types,
				Out:   "bad_homun_test.go",
			})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("expected error containing %q, got %v", tc.want, err)
			}
		})
	}

	// Verify review edge cases:
	//  - concrete instantiated generic alias `type IntTree = Tree[int]`
	//  - alias pair `-type=Node,NodeAlias` with mixed `*Node` / `*NodeAlias` fields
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
)

func TestRecursiveEdgeCasesRuntime(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("it", DefaultIntTreeGens().Gen())
		_ = ht.Draw("mn", DefaultMixNodeGens().Gen())
		_ = ht.Draw("na", DefaultNodeAliasGens().Gen())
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
	if _, src, err := codegen.Run(codegen.Options{
		Dir:   edgeDir,
		Types: []string{"IntTree", "MixNode", "NodeAlias", "base", "sub", "recNext"},
		Out:   "edge_homun_test.go",
	}); err != nil {
		t.Fatalf("codegen.Run recursive edge cases failed: %v\n%s", err, string(src))
	}
	runGo(t, edgeDir, "test", "-count=1", "-race", "./...")

	// Regression: package named `base` generated into external `base_test` with a sibling type `sub`
	// must NOT shadow package qualifiers or sibling types with generated local vars.
	extDir := setupTempFixtureModule(t, map[string]string{
		"node.go": `package base

type Sub struct {
	K string
}

type Node struct {
	V    int
	Next *Node
	Kids map[Sub]*Node ` + "`homun:\"max_len=2\"`" + `
}
`,
		"node_test.go": `package base_test

import (
	"testing"

	"github.com/ironpark/homun"
)

func TestExternalBasePkgRecursiveCompiles(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("n", DefaultNodeGens().Gen())
	}, homun.WithChecks(15), homun.WithSeed(1), homun.WithNoCache())
}
`,
	})
	if _, src, err := codegen.Run(codegen.Options{
		Dir:   extDir,
		Types: []string{"Sub", "Node"},
		Pkg:   "base_test",
		Out:   "node_homun_test.go",
	}); err != nil {
		t.Fatalf("codegen.Run external base_test recursive failed: %v\n%s", err, string(src))
	}
	runGo(t, extDir, "test", "-count=1", "-race", "./...")
}

func TestMutualRecursionStructCodegen(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"ast.go": `package astfx

type Program struct {
	Name string ` + "`homun:\"min_len=1,max_len=8\"`" + `
	Root Expr
}

type Expr struct {
	Val  int ` + "`homun:\"min=0,max=20\"`" + `
	Left *Expr
	Call *CallExpr
}

type CallExpr struct {
	Func string ` + "`homun:\"min_len=1,max_len=6\"`" + `
	Args []Expr ` + "`homun:\"max_len=3\"`" + `
}
`,
		"ast_test.go": `package astfx

import (
	"strings"
	"testing"

	"github.com/ironpark/homun"
)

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

	// 3. MaxDepth = 0 produces strictly leaf nodes without recursive children.
	leafGens := DefaultExprGens()
	leafGens.MaxDepth = 0
	homun.Check(t, func(ht *homun.T) {
		e := ht.Draw("e", leafGens.Gen())
		if e.Left != nil || e.Call != nil {
			ht.Fatalf("expected leaf Expr at MaxDepth=0, got %+v", e)
		}
	}, homun.WithChecks(30), homun.WithSeed(3), homun.WithNoCache())

	// 4. Eager panic when a recursive hook is nil.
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

	// 5. Shrinking minimizes a failing Expr -> CallExpr -> Expr counterexample cleanly.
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

	_, src, err := codegen.Run(codegen.Options{
		Dir:   dir,
		Types: []string{"Program", "Expr", "CallExpr"},
		Out:   "ast_homun_test.go",
	})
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

	// Also verify external test package (-pkg=astfx_test) compiles and runs cleanly.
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

	"github.com/ironpark/homun"
)

func TestExternalMutual(t *testing.T) {
	homun.Check(t, func(ht *homun.T) {
		_ = ht.Draw("a", DefaultAGens().Gen())
		_ = ht.Draw("b", DefaultBGens().Gen())
	}, homun.WithChecks(30), homun.WithSeed(1), homun.WithNoCache())
}
`,
	})
	if _, extSrc, err := codegen.Run(codegen.Options{
		Dir:   extDir,
		Types: []string{"A", "B"},
		Pkg:   "astfx_test",
		Out:   "ast_homun_test.go",
	}); err != nil {
		t.Fatalf("codegen.Run external mutual recursion failed: %v\n%s", err, string(extSrc))
	}
	runGo(t, extDir, "test", "-count=1", "-race", "./...")
}

func TestCodegenCustomArgsNonCloneableImportHygieneAndTags(t *testing.T) {
	// Regression: speculative validateCloneableType on a -custom-args struct containing a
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
	})
	_, src, err := codegen.Run(codegen.Options{
		Dir:        dir,
		Stateful:   []string{"Uploader"},
		CustomArgs: []string{"Uploader.Upload"},
		Out:        "upload_homun_test.go",
	})
	if err != nil {
		t.Fatalf("codegen.Run failed on -custom-args struct with io.Reader (likely unused import leak): %v\n%s", err, string(src))
	}
	if strings.Contains(string(src), "\t\"io\"") {
		t.Fatalf("generated code leaked unused io import:\n%s", string(src))
	}

	// Regression: splitTagSegments must handle leading ']' / '[^]' containing commas inside bracket classes.
	ft, err := codegen.ParseFieldTag(`regex=[]a,b]`)
	if err != nil {
		t.Fatalf("ParseFieldTag leading ] failed: %v", err)
	}
	if !ft.HasRegex || ft.Regex != `[]a,b]` {
		t.Fatalf("unexpected parsed tag: %+v", ft)
	}
	ft2, err := codegen.ParseFieldTag(`regex=[^]a,b]`)
	if err != nil {
		t.Fatalf("ParseFieldTag negated leading ] failed: %v", err)
	}
	if !ft2.HasRegex || ft2.Regex != `[^]a,b]` {
		t.Fatalf("unexpected parsed negated leading ] tag: %+v", ft2)
	}
	ft3, err := codegen.ParseFieldTag(`regex=[[:alpha:],]+`)
	if err != nil {
		t.Fatalf("ParseFieldTag POSIX class failed: %v", err)
	}
	if !ft3.HasRegex || ft3.Regex != `[[:alpha:],]+` {
		t.Fatalf("unexpected parsed POSIX tag: %+v", ft3)
	}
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
	OptTag    sql.Null[string] ` + "`homun:\"min_len=1,max_len=8\"`" + `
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
	"github.com/ironpark/homun/stateful"
)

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
		if env.OptTag.Valid && len(env.OptTag.V) == 0 {
			ht.Fatalf("OptTag min_len=1 violated: %+v", env.OptTag)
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
		_ = env.Z64
		_ = env.Z128
		_ = env.ZNamed
	}, homun.WithChecks(32), homun.WithSeed(7), homun.WithNoCache())

	// Also verify stateful harness with *big.Int/*big.Rat/*url.URL/*time.Location/sql.Null/net.IP/http.Header/complex128!
	stateful.Run(t, NewDomainStoreSuite[struct{}](domainModel{}).MaxSteps(4).Config(), homun.WithChecks(8), homun.WithSeed(13), homun.WithNoCache())
}
`,
	})

	if _, src, err := codegen.Run(codegen.Options{
		Dir:      dir,
		Pkg:      "domain_test",
		Types:    []string{"Envelope"},
		Stateful: []string{"DomainStore"},
		Out:      "domain_homun_test.go",
	}); err != nil {
		t.Fatalf("codegen.Run failed: %v\n%s", err, string(src))
	}

	runGo(t, dir, "vet", "./...")
	runGo(t, dir, "test", "-count=1", "-race", ".")
}
