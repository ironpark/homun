package codegen_test

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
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

	gomod := fmt.Sprintf("module example.com/fixture\n\ngo 1.27\n\nrequire github.com/ironpark/homun v0.0.0\n\nreplace github.com/ironpark/homun => %s\n", root)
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
type ChanStruct struct{ Ch chan int }
type VariadicIface interface{ Log(args ...string) }
type HandleIface interface{ Begin() VariadicIface }
type A struct{ B *B }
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
		{"generic_struct", codegen.Options{Dir: dir, Types: []string{"GenericBox"}}},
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
	if fi, err := os.Stat(genOut); err != nil || fi.Mode().Perm() != 0o644 {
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
