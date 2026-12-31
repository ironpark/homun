package codegen_test

import (
	"strings"
	"testing"

	"github.com/ironpark/homun/cmd/homun/internal/codegen"
)

func TestStatefulArgsGensNonGenericAndGeneric(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"store.go": `package store

import (
	"context"
	"io"
)

type Store interface {
	Reset()
	Ping(ctx context.Context) error
	Set(ctx context.Context, key string, val int) error
	Upload(key string, body io.Reader) error
}

// Box uses a generic type parameter named "g" to verify ArgsGens.Gen() receiver escaping.
type Box[g comparable, v any] interface {
	Put(k g, val v) error
	Get(k g) (v, bool)
	Clear()
}
`,
		"store_test.go": `package store

import (
	"bytes"
	"context"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
)

func _(s Store) {
	spec.Stateful(s)
	spec.CustomArgs(s.Upload)
}

func _[g comparable, v any](b Box[g, v]) {
	spec.Stateful(b)
}

func TestArgsGensOverrideAndReceiverSafety(t *testing.T) {
	setGens := DefaultStoreSetArgsGens()
	setGens.Key = gen.OneOf("alpha", "beta")
	setGens.Val = gen.IntRange(10, 20)

	homun.Check(t, func(t *homun.T) {
		a := t.Draw("set", setGens.Gen())
		if a.Key != "alpha" && a.Key != "beta" {
			t.Fatalf("unexpected key %q", a.Key)
		}
		if a.Val < 10 || a.Val > 20 {
			t.Fatalf("unexpected val %d", a.Val)
		}
	}, homun.WithChecks(20), homun.WithNoCache())

	// Verify generic ArgsGens with type parameter named "g".
	putGens := DefaultBoxPutArgsGens(gen.OneOf("k1", "k2"), gen.IntRange(1, 5))
	putGens.Val = gen.Const(42)
	homun.Check(t, func(t *homun.T) {
		p := t.Draw("put", putGens.Gen())
		if p.K != "k1" && p.K != "k2" {
			t.Fatalf("unexpected K %q", p.K)
		}
		if p.Val != 42 {
			t.Fatalf("unexpected Val %d", p.Val)
		}
		g := t.Draw("get", DefaultBoxGetArgsGens(gen.OneOf("k1", "k2"), gen.IntRange(1, 5)).Gen())
		if g.K != "k1" && g.K != "k2" {
			t.Fatalf("unexpected Get K %q", g.K)
		}
	}, homun.WithChecks(20), homun.WithNoCache())

	_ = context.Background()
	_ = bytes.NewReader(nil)
}
`,
	})

	_, src, err := codegen.Run(codegen.Options{
		Dir: dir,
	})
	if err != nil {
		t.Fatalf("codegen.Run failed: %v\n%s", err, string(src))
	}
	code := string(src)
	for _, want := range []string{
		"type StoreSetArgsGens struct",
		"func DefaultStoreSetArgsGens() StoreSetArgsGens",
		"func (g StoreSetArgsGens) Gen() homun.Gen[StoreSetArgs]",
		"return DefaultStoreSetArgsGens().Gen()",
		"type BoxPutArgsGens[g comparable, v any] struct",
		"func DefaultBoxPutArgsGens[g comparable, v any](geng homun.Gen[g], genv homun.Gen[v]) BoxPutArgsGens[g, v]",
		"func (gens BoxPutArgsGens[g, v]) Gen() homun.Gen[BoxPutArgs[g, v]]",
		"type BoxGetArgsGens[g comparable, v any] struct",
		"return DefaultBoxPutArgsGens(geng, genv).Gen()",
	} {
		if !strings.Contains(code, want) {
			t.Errorf("generated code missing %q\n--- code ---\n%s", want, code)
		}
	}
	for _, unwanted := range []string{
		"StoreResetArgsGens",
		"StorePingArgsGens",
		"StoreUploadArgsGens",
		"BoxClearArgsGens",
	} {
		if strings.Contains(code, unwanted) {
			t.Errorf("generated code should NOT contain %q", unwanted)
		}
	}

	runGo(t, dir, "test", "-count=1", "-race", "./...")
}

func TestStatefulBundleMultiParamEmptySentinelConflictAndParallelRebind(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"bank.go": `package bank

import (
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
)

type AccountID string
type UserID string

var (
	ErrNotFound     = errors.New("not found")
	ErrInsufficient = errors.New("insufficient funds")
)

type Bank interface {
	Open(owner string) (AccountID, error)
	AddUser(name string) (UserID, error)
	Transfer(from AccountID, to AccountID, amount int) error
	Assign(user UserID, acct AccountID) error
	Close(id AccountID) error
}

type MemBank struct {
	mu       sync.Mutex
	balances map[AccountID]int
	users    map[UserID]string
	assigned map[AccountID]UserID
}

var nextAcct atomic.Uint64
var nextUser atomic.Uint64

func NewMemBank() *MemBank {
	return &MemBank{
		balances: make(map[AccountID]int),
		users:    make(map[UserID]string),
		assigned: make(map[AccountID]UserID),
	}
}

func (b *MemBank) Open(owner string) (AccountID, error) {
	id := AccountID(fmt.Sprintf("acct-%d", nextAcct.Add(1)))
	b.mu.Lock()
	b.balances[id] = 100
	b.mu.Unlock()
	return id, nil
}

func (b *MemBank) AddUser(name string) (UserID, error) {
	id := UserID(fmt.Sprintf("usr-%d", nextUser.Add(1)))
	b.mu.Lock()
	b.users[id] = name
	b.mu.Unlock()
	return id, nil
}

func (b *MemBank) Transfer(from AccountID, to AccountID, amount int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	fromBal, ok1 := b.balances[from]
	_, ok2 := b.balances[to]
	if !ok1 || !ok2 {
		return ErrNotFound
	}
	if amount < 0 {
		amount = 0
	}
	if fromBal < amount {
		return ErrInsufficient
	}
	b.balances[from] -= amount
	b.balances[to] += amount
	return nil
}

func (b *MemBank) Assign(user UserID, acct AccountID) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.users[user]; !ok {
		return ErrNotFound
	}
	if _, ok := b.balances[acct]; !ok {
		return ErrNotFound
	}
	b.assigned[acct] = user
	return nil
}

func (b *MemBank) Close(id AccountID) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.balances[id]; !ok {
		return ErrNotFound
	}
	delete(b.balances, id)
	delete(b.assigned, id)
	return nil
}
`,
		"bank_test.go": `package bank

import (
	"errors"
	"fmt"
	"maps"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _(b Bank) {
	spec.Stateful(b)
	accounts := spec.Bundle("Accounts")
	accounts.Bind(b.Transfer, "from")
	accounts.Bind(b.Transfer, "to")
	accounts.Bind(b.Close, "id")
	accounts.Bind(b.Assign, "acct")

	users := spec.Bundle("Users")
	users.Bind(b.Assign, "user")
}

type bankModel struct {
	Balances map[AccountID]int
	Users    map[UserID]string
	Assigned map[AccountID]UserID
	Accts    stateful.Bundle[AccountID]
	UserPool stateful.Bundle[UserID]
}

func (m bankModel) Clone() bankModel {
	return bankModel{
		Balances: maps.Clone(m.Balances),
		Users:    maps.Clone(m.Users),
		Assigned: maps.Clone(m.Assigned),
		Accts:    m.Accts.Clone(),
		UserPool: m.UserPool.Clone(),
	}
}

type bankSpec struct{}

func (bankSpec) InitSUT() Bank { return NewMemBank() }
func (bankSpec) InitModel() bankModel {
	return bankModel{
		Balances: make(map[AccountID]int),
		Users:    make(map[UserID]string),
		Assigned: make(map[AccountID]UserID),
	}
}
func (bankSpec) BundleAccounts(m bankModel) stateful.Bundle[AccountID] { return m.Accts }
func (bankSpec) BundleUsers(m bankModel) stateful.Bundle[UserID]       { return m.UserPool }

func (bankSpec) ModelOpen(m *bankModel, args BankOpenArgs, gotID AccountID, gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	m.Balances[gotID] = 100
	m.Accts.Add(gotID)
	return nil
}

func (bankSpec) ModelAddUser(m *bankModel, args BankAddUserArgs, gotID UserID, gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	m.Users[gotID] = args.Name
	m.UserPool.Add(gotID)
	return nil
}

func (bankSpec) ModelTransfer(m *bankModel, args BankTransferArgs, gotErr error) error {
	fromBal, ok1 := m.Balances[args.From]
	_, ok2 := m.Balances[args.To]
	if !ok1 || !ok2 {
		if !errors.Is(gotErr, ErrNotFound) {
			return fmt.Errorf("Transfer missing acct: got %v want ErrNotFound", gotErr)
		}
		return nil
	}
	amt := args.Amount
	if amt < 0 {
		amt = 0
	}
	if fromBal < amt {
		if !errors.Is(gotErr, ErrInsufficient) {
			return fmt.Errorf("Transfer insufficient: got %v want ErrInsufficient", gotErr)
		}
		return nil
	}
	if gotErr != nil {
		return gotErr
	}
	m.Balances[args.From] -= amt
	m.Balances[args.To] += amt
	return nil
}

func (bankSpec) ModelAssign(m *bankModel, args BankAssignArgs, gotErr error) error {
	_, okU := m.Users[args.User]
	_, okA := m.Balances[args.Acct]
	if !okU || !okA {
		if !errors.Is(gotErr, ErrNotFound) {
			return fmt.Errorf("Assign missing: got %v want ErrNotFound", gotErr)
		}
		return nil
	}
	if gotErr != nil {
		return gotErr
	}
	m.Assigned[args.Acct] = args.User
	return nil
}

func (bankSpec) ModelClose(m *bankModel, args BankCloseArgs, gotErr error) error {
	if _, ok := m.Balances[args.Id]; !ok {
		if !errors.Is(gotErr, ErrNotFound) {
			return fmt.Errorf("Close missing: got %v want ErrNotFound", gotErr)
		}
		return nil
	}
	if gotErr != nil {
		return gotErr
	}
	delete(m.Balances, args.Id)
	delete(m.Assigned, args.Id)
	m.Accts.Remove(args.Id)
	return nil
}

func findSpec(cfg stateful.Config[Bank, bankModel], name string) stateful.ActionSpec[Bank, bankModel] {
	for _, a := range cfg.Actions {
		if a.Name == name {
			return a
		}
	}
	panic("spec not found: " + name)
}

func TestEmptySentinelAndMultiParamWithReplacement(t *testing.T) {
	suite := NewBankSuite(bankSpec{})
	if err := suite.Validate(); err != nil {
		t.Fatalf("unexpected Validate error: %v", err)
	}
	cfg := suite.Config()
	emptyM := bankSpec{}.InitModel()

	// 1. Empty pool sentinel on Transfer and Assign.
	transferSpec := findSpec(cfg, "Transfer")
	assignSpec := findSpec(cfg, "Assign")

	homun.Check(t, func(t *homun.T) {
		act := t.Draw("transfer", transferSpec.Gen(emptyM))
		if act.String() != "<empty bundle>" {
			t.Fatalf("expected <empty bundle>, got %q", act.String())
		}
		if act.Pre(emptyM) {
			t.Fatalf("expected Pre=false on empty bundle")
		}
	}, homun.WithChecks(5), homun.WithNoCache())

	// 2. All-or-nothing emptiness check on Assign (Users non-empty, Accounts empty).
	onlyUserM := bankSpec{}.InitModel()
	onlyUserM.UserPool.Add("usr-1")
	homun.Check(t, func(t *homun.T) {
		act := t.Draw("assign", assignSpec.Gen(onlyUserM))
		if act.String() != "<empty bundle>" {
			t.Fatalf("expected <empty bundle> when one of two pools is empty, got %q", act.String())
		}
		if act.Pre(onlyUserM) {
			t.Fatalf("expected Pre=false when one of two pools is empty")
		}
	}, homun.WithChecks(5), homun.WithNoCache())

	// 3. Multi-param with replacement: single account allows from == to.
	oneAcctM := bankSpec{}.InitModel()
	oneAcctM.Accts.Add("acct-solo")
	sawSelfTransfer := false
	homun.Check(t, func(t *homun.T) {
		act := t.Draw("transfer", transferSpec.Gen(oneAcctM))
		if !act.Pre(oneAcctM) {
			t.Fatalf("expected Pre=true on populated bundle, act=%s", act.String())
		}
		ta := act.(BankTransferAction[bankModel])
		if ta.args.From == "acct-solo" && ta.args.To == "acct-solo" {
			sawSelfTransfer = true
		}
		// Removing account makes Pre return false.
		if act.Pre(emptyM) {
			t.Fatalf("expected Pre=false when handle is not in bundle")
		}
	}, homun.WithChecks(5), homun.WithNoCache())
	if !sawSelfTransfer {
		t.Fatal("expected Transfer(from, to) to allow from == to with replacement")
	}
}

func TestWithArgsConflictValidateAndPanic(t *testing.T) {
	// Unbound method WithOpenArgs is allowed.
	okSuite := NewBankSuite(bankSpec{}).WithOpenArgs(func(bankModel) homun.Gen[BankOpenArgs] {
		g := DefaultBankOpenArgsGens()
		g.Owner = gen.OneOf("alice", "bob")
		return g.Gen()
	})
	if err := okSuite.Validate(); err != nil {
		t.Fatalf("WithOpenArgs should be allowed on unbound method: %v", err)
	}

	// Bundled method WithTransferArgs MUST fail Validate() and panic in Config().
	badSuite := NewBankSuite(bankSpec{}).WithTransferArgs(func(bankModel) homun.Gen[BankTransferArgs] {
		return DefaultBankTransferArgsGens().Gen()
	})
	err := badSuite.Validate()
	if err == nil {
		t.Fatal("expected Validate error when combining WithTransferArgs with spec.Bundle")
	}
	wantSub := "WithTransferArgs cannot be combined with spec.Bundle on Bank.Transfer; remove it from spec.Bundle and use DefaultBankTransferArgsGens() inside WithTransferArgs instead"
	if !strings.Contains(err.Error(), wantSub) {
		t.Fatalf("unexpected Validate error:\ngot:  %v\nwant: %s", err, wantSub)
	}

	panicked := false
	func() {
		defer func() {
			if r := recover(); r != nil {
				panicked = true
			}
		}()
		_ = badSuite.Config()
	}()
	if !panicked {
		t.Fatal("expected Config() to panic when Validate() fails")
	}
}

func TestBankSequentialAndParallelHandleRebinding(t *testing.T) {
	suite := NewBankSuite(bankSpec{}).
		MaxSteps(20).
		WeightOpen(3).
		WeightAddUser(2).
		WeightTransfer(2).
		WeightAssign(2).
		WeightClose(1).
		WithOpenArgs(func(bankModel) homun.Gen[BankOpenArgs] {
			g := DefaultBankOpenArgsGens()
			g.Owner = gen.OneOf("a", "b")
			return g.Gen()
		}).
		WithAddUserArgs(func(bankModel) homun.Gen[BankAddUserArgs] {
			g := DefaultBankAddUserArgsGens()
			g.Name = gen.OneOf("u1", "u2")
			return g.Gen()
		})

	stateful.Run(t, suite.Config(), homun.WithChecks(30), homun.WithNoCache())

	pCfg := suite.ParallelConfig(func(m bankModel) bankModel { return m.Clone() })
	pCfg.Workers = 2
	pCfg.MaxPrefixSteps = 3
	pCfg.MaxParallelSteps = 3
	pCfg.ParallelRetries = 5
	pCfg.EqualModel = func(a, b bankModel) bool {
		return maps.Equal(a.Balances, b.Balances) &&
			maps.Equal(a.Users, b.Users) &&
			maps.Equal(a.Assigned, b.Assigned) &&
			a.Accts.Equal(b.Accts) &&
			a.UserPool.Equal(b.UserPool)
	}
	stateful.RunParallel(t, pCfg, homun.WithChecks(15), homun.WithNoCache())
}
`,
	})

	_, src, err := codegen.Run(codegen.Options{
		Dir: dir,
	})
	if err != nil {
		t.Fatalf("codegen.Run failed: %v\n%s", err, string(src))
	}
	code := string(src)
	// Verify pool declaration order on BankModel interface.
	idxAccounts := strings.Index(code, "BundleAccounts(m M) stateful.Bundle[AccountID]")
	idxUsers := strings.Index(code, "BundleUsers(m M) stateful.Bundle[UserID]")
	if idxAccounts < 0 || idxUsers < 0 || idxAccounts >= idxUsers {
		t.Fatalf("expected BundleAccounts before BundleUsers on BankModel; idxAccounts=%d idxUsers=%d", idxAccounts, idxUsers)
	}

	runGo(t, dir, "test", "-count=1", "-race", "./...")
}

func TestStatefulBundleGenericRuntimeValidation(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"kv.go": `package kv

import "sync"

type Wrap[K comparable] struct {
	Key K
}

type KV[K comparable, V any] interface {
	Create(k K, v V) error
	Get(k K) (V, bool)
	Update(k K, v V) error
}

type WrappedKV[K comparable] interface {
	Put(w Wrap[K]) error
	Get(w Wrap[K]) bool
}

type MemKV[K comparable, V any] struct {
	mu sync.Mutex
	m  map[K]V
}

func NewMemKV[K comparable, V any]() *MemKV[K, V] {
	return &MemKV[K, V]{m: make(map[K]V)}
}

func (s *MemKV[K, V]) Create(k K, v V) error {
	s.mu.Lock()
	s.m[k] = v
	s.mu.Unlock()
	return nil
}

func (s *MemKV[K, V]) Get(k K) (V, bool) {
	s.mu.Lock()
	v, ok := s.m[k]
	s.mu.Unlock()
	return v, ok
}

func (s *MemKV[K, V]) Update(k K, v V) error {
	s.mu.Lock()
	s.m[k] = v
	s.mu.Unlock()
	return nil
}
`,
		"kv_test.go": `package kv

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _[K comparable](w *Wrap[K]) {
	spec.Struct(w)
}

func _[K comparable, V any](s KV[K, V]) {
	spec.Stateful(s)
	keys := spec.Bundle("Keys")
	keys.Bind(s.Get, "k")
	keys.Bind(s.Update, "k")
}

func _[K comparable](s WrappedKV[K]) {
	spec.Stateful(s)
	wraps := spec.Bundle("Wraps")
	wraps.Bind(s.Get, "w")
}

type kvModel[K comparable, V any] struct {
	data map[K]V
	keys stateful.Bundle[K]
}

type kvSpec[K comparable, V any] struct{}

func (kvSpec[K, V]) InitSUT() KV[K, V] { return NewMemKV[K, V]() }
func (kvSpec[K, V]) InitModel() kvModel[K, V] {
	return kvModel[K, V]{data: make(map[K]V)}
}
func (kvSpec[K, V]) BundleKeys(m kvModel[K, V]) stateful.Bundle[K] { return m.keys }
func (kvSpec[K, V]) ModelCreate(m *kvModel[K, V], args KVCreateArgs[K, V], gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	m.data[args.K] = args.V
	m.keys.Add(args.K)
	return nil
}
func (kvSpec[K, V]) ModelGet(m *kvModel[K, V], args KVGetArgs[K, V], gotV V, gotOK bool) error {
	wantV, wantOK := m.data[args.K]
	if gotOK != wantOK || fmt.Sprint(gotV) != fmt.Sprint(wantV) {
		return fmt.Errorf("Get(%v) got=(%v,%v) want=(%v,%v)", args.K, gotV, gotOK, wantV, wantOK)
	}
	return nil
}
func (kvSpec[K, V]) ModelUpdate(m *kvModel[K, V], args KVUpdateArgs[K, V], gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	m.data[args.K] = args.V
	return nil
}

type wrappedSpec[K comparable] struct{}

func (wrappedSpec[K]) InitSUT() WrappedKV[K]                                         { return nil }
func (wrappedSpec[K]) InitModel() stateful.Bundle[Wrap[K]]                           { return stateful.Bundle[Wrap[K]]{} }
func (wrappedSpec[K]) BundleWraps(m stateful.Bundle[Wrap[K]]) stateful.Bundle[Wrap[K]] { return m }
func (wrappedSpec[K]) ModelPut(*stateful.Bundle[Wrap[K]], WrappedKVPutArgs[K], error) error {
	return nil
}
func (wrappedSpec[K]) ModelGet(*stateful.Bundle[Wrap[K]], WrappedKVGetArgs[K], bool) error {
	return nil
}

type boxWithAny struct{ V any }

func TestGenericBundleValidateAcceptsSafeAndRejectsUnsafe(t *testing.T) {
	// Safe concrete instantiation succeeds and runs stateful tests.
	okSuite := NewKVSuite[string, int, kvModel[string, int]](
		kvSpec[string, int]{},
		gen.OneOf("k1", "k2", "k3"),
		gen.IntRange(0, 50),
	).MaxSteps(20)
	if err := okSuite.Validate(); err != nil {
		t.Fatalf("expected safe string key to validate, got: %v", err)
	}
	stateful.Run(t, okSuite.Config(), homun.WithChecks(20), homun.WithNoCache())

	// Unsafe instantiations MUST be rejected by Validate() with a spec.Bundle error (even without NoCloneK).
	if err := NewKVSuite[any, int, kvModel[any, int]](kvSpec[any, int]{}, gen.Const[any]("x"), gen.IntRange(0, 5)).Validate(); err == nil || !strings.Contains(err.Error(), "spec.Bundle pool Keys") {
		t.Fatalf("expected spec.Bundle error for K=any, got: %v", err)
	}
	if err := NewKVSuite[boxWithAny, int, kvModel[boxWithAny, int]](kvSpec[boxWithAny, int]{}, gen.Const(boxWithAny{}), gen.IntRange(0, 5)).Validate(); err == nil || !strings.Contains(err.Error(), "spec.Bundle pool Keys") {
		t.Fatalf("expected spec.Bundle error for K=struct{V any}, got: %v", err)
	}
	if err := NewKVSuite[float64, int, kvModel[float64, int]](kvSpec[float64, int]{}, gen.Float64(), gen.IntRange(0, 5)).Validate(); err == nil || !strings.Contains(err.Error(), "spec.Bundle pool Keys") {
		t.Fatalf("expected spec.Bundle error for K=float64, got: %v", err)
	}
	if err := NewKVSuite[complex128, int, kvModel[complex128, int]](kvSpec[complex128, int]{}, gen.Const(complex(1, 2)), gen.IntRange(0, 5)).Validate(); err == nil || !strings.Contains(err.Error(), "spec.Bundle pool Keys") {
		t.Fatalf("expected spec.Bundle error for K=complex128, got: %v", err)
	}
	if err := NewKVSuite[[2]float32, int, kvModel[[2]float32, int]](kvSpec[[2]float32, int]{}, gen.Const([2]float32{}), gen.IntRange(0, 5)).Validate(); err == nil || !strings.Contains(err.Error(), "spec.Bundle pool Keys") {
		t.Fatalf("expected spec.Bundle error for K=[2]float32, got: %v", err)
	}

	// Composite generic bundle handle Wrap[K] rejects K=any and K=float64, accepts K=int.
	if err := NewWrappedKVSuite[int, stateful.Bundle[Wrap[int]]](wrappedSpec[int]{}, gen.IntRange(0, 10)).Validate(); err != nil {
		t.Fatalf("expected Wrap[int] to validate, got: %v", err)
	}
	if err := NewWrappedKVSuite[any, stateful.Bundle[Wrap[any]]](wrappedSpec[any]{}, gen.Const[any](1)).Validate(); err == nil || !strings.Contains(err.Error(), "spec.Bundle pool Wraps") {
		t.Fatalf("expected spec.Bundle error for Wrap[any], got: %v", err)
	}
	if err := NewWrappedKVSuite[float64, stateful.Bundle[Wrap[float64]]](wrappedSpec[float64]{}, gen.Float64()).Validate(); err == nil || !strings.Contains(err.Error(), "spec.Bundle pool Wraps") {
		t.Fatalf("expected spec.Bundle error for Wrap[float64], got: %v", err)
	}
}
`,
	})

	_, src, err := codegen.Run(codegen.Options{
		Dir: dir,
	})
	if err != nil {
		t.Fatalf("codegen.Run failed: %v\n%s", err, string(src))
	}
	runGo(t, dir, "test", "-count=1", "-race", "./...")
}

func TestStatefulBundleValidationErrorsAndEdgeCases(t *testing.T) {
	t.Parallel()
	const badGo = `package bad

import (
	"context"
	"fmt"
)

type NamedID string
type AliasID = string
type Score float64

type BoxAny struct {
	V any
}

type UnexportedAny struct {
	v any
}

type FloatStruct struct {
	X float64
}

type Service interface {
	Ping(ctx context.Context) error
	Get(ctx context.Context, id string) (string, error)
	Put(id string, val int) error
	AliasPut(id AliasID, val int) error
	NamedPut(id NamedID, val int) error
	IntPut(id int) error
	Unnamed(string, string, int) error
	NoArgs() error
	Close() error
}

type OtherService interface {
	Get(id string) error
}

type VariadicIface interface {
	Log(ids ...string) error
}

type AnyIface interface {
	Get(id any) error
}

type NamedIfaceParam interface {
	Get(id fmt.Stringer) error
}

type StructAnyIface interface {
	Get(id BoxAny) error
}

type UnexportedAnyIface interface {
	Get(id UnexportedAny) error
}

type ArrayAnyIface interface {
	Get(id [2]any) error
}

type FloatIface interface {
	Get(id float64) error
	Get32(id float32) error
	GetScore(id Score) error
	GetStruct(id FloatStruct) error
	GetArr(id [2]float64) error
}

type ComplexIface interface {
	Get(id complex128) error
}

type SliceIface interface {
	Get(id []byte) error
}

type MapIface interface {
	Get(id map[string]int) error
}

type FuncIface interface {
	Get(id func()) error
}

type UncompGeneric[K any] interface {
	Get(k K) error
}
`

	wrapSpec := func(body string) string {
		return "package bad\n\nimport \"github.com/ironpark/homun/spec\"\n\n" + body
	}

	cases := []struct {
		name    string
		specSrc string
		wantErr string
	}{
		{
			name: "empty pool name",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	ids := spec.Bundle("")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "invalid spec.Bundle pool name",
		},
		{
			name: "invalid pool identifier",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	ids := spec.Bundle("123bad")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "invalid spec.Bundle pool name",
		},
		{
			name: "underscore pool identifier",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	ids := spec.Bundle("_")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "invalid spec.Bundle pool name",
		},
		{
			name: "empty bundle pool",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
}
`),
			wantErr: "has no Bind/BindMixed selectors",
		},
		{
			name: "duplicate pool name after exportIdent normalization",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	a := spec.Bundle("sessions")
	a.Bind(s.Get, "id")
	b := spec.Bundle("Sessions")
	b.Bind(s.Put, "id")
}
`),
			wantErr: "duplicate spec.Bundle pool",
		},
		{
			name: "unknown param",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "nope")
}
`),
			wantErr: `Service.Get has no parameter "nope"`,
		},
		{
			name: "no-args method",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.NoArgs, "id")
}
`),
			wantErr: "has no bindable parameters",
		},
		{
			name: "skip conflict",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	spec.Skip(s.Get)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "cannot bind skipped method",
		},
		{
			name: "custom-args conflict",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	spec.CustomArgs(s.Get)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "cannot be combined with spec.CustomArgs",
		},
		{
			name: "variadic method",
			specSrc: wrapSpec(`func _(s VariadicIface) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Log, "ids")
}
`),
			wantErr: "variadic methods are not supported",
		},
		{
			name: "underscore param literal hints arg0",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Unnamed, "_")
}
`),
			wantErr: "arg0, arg1",
		},
		{
			name: "leading context.Context param",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	ctx := spec.Bundle("Ctx")
	ctx.Bind(s.Get, "ctx")
}
`),
			wantErr: "cannot bind leading context.Context parameter",
		},
		{
			name: "leading context.Context only method",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	ctx := spec.Bundle("Ctx")
	ctx.Bind(s.Ping, "ctx")
}
`),
			wantErr: "cannot bind leading context.Context parameter",
		},
		{
			name: "duplicate binding same pool",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "duplicate bundle binding",
		},
		{
			name: "duplicate binding across pools",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	a := spec.Bundle("A")
	a.Bind(s.Get, "id")
	b := spec.Bundle("B")
	b.Bind(s.Get, "id")
}
`),
			wantErr: "duplicate bundle binding",
		},
		{
			name: "mismatched types string vs int",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
	ids.Bind(s.IntPut, "id")
}
`),
			wantErr: "mismatched parameter types",
		},
		{
			name: "mismatched types string vs NamedID",
			specSrc: wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
	ids.Bind(s.NamedPut, "id")
}
`),
			wantErr: "mismatched parameter types",
		},
		{
			name: "reject any",
			specSrc: wrapSpec(`func _(s AnyIface) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "interface type",
		},
		{
			name: "reject named interface",
			specSrc: wrapSpec(`func _(s NamedIfaceParam) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "interface type",
		},
		{
			name: "reject struct containing any",
			specSrc: wrapSpec(`func _(s StructAnyIface) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "interface type",
		},
		{
			name: "reject struct containing unexported any",
			specSrc: wrapSpec(`func _(s UnexportedAnyIface) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "interface type",
		},
		{
			name: "reject array containing any",
			specSrc: wrapSpec(`func _(s ArrayAnyIface) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "interface type",
		},
		{
			name: "reject float64",
			specSrc: wrapSpec(`func _(s FloatIface) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "float type",
		},
		{
			name: "reject float32",
			specSrc: wrapSpec(`func _(s FloatIface) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get32, "id")
}
`),
			wantErr: "float type",
		},
		{
			name: "reject named float",
			specSrc: wrapSpec(`func _(s FloatIface) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.GetScore, "id")
}
`),
			wantErr: "float type",
		},
		{
			name: "reject struct with float",
			specSrc: wrapSpec(`func _(s FloatIface) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.GetStruct, "id")
}
`),
			wantErr: "float type",
		},
		{
			name: "reject array with float",
			specSrc: wrapSpec(`func _(s FloatIface) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.GetArr, "id")
}
`),
			wantErr: "float type",
		},
		{
			name: "reject complex128",
			specSrc: wrapSpec(`func _(s ComplexIface) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "complex type",
		},
		{
			name: "reject slice",
			specSrc: wrapSpec(`func _(s SliceIface) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "slice type",
		},
		{
			name: "reject map",
			specSrc: wrapSpec(`func _(s MapIface) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "map type",
		},
		{
			name: "reject func",
			specSrc: wrapSpec(`func _(s FuncIface) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
}
`),
			wantErr: "function type",
		},
		{
			name: "reject non-comparable generic type param",
			specSrc: wrapSpec(`func _[K any](s UncompGeneric[K]) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "k")
}
`),
			wantErr: "not comparable",
		},
	}

	t.Run("reject_cases", func(t *testing.T) {
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				t.Parallel()
				dir := setupTempFixtureModule(t, map[string]string{
					"bad.go":      badGo,
					"bad_test.go": tc.specSrc,
				})
				_, _, err := codegen.Run(codegen.Options{Dir: dir})
				if err == nil {
					t.Fatalf("expected error containing %q, got nil", tc.wantErr)
				}
				if !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("error %q does not contain %q", err.Error(), tc.wantErr)
				}
			})
		}
	})

	// Positive edge cases:
	// Unnamed params bound via arg0, arg1 + alias identical type + same pool name across distinct interfaces.
	okDir := setupTempFixtureModule(t, map[string]string{
		"bad.go": badGo,
		"ok_test.go": wrapSpec(`func _(s Service) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
	ids.Bind(s.AliasPut, "id")
	ids.Bind(s.Unnamed, "arg0")
	ids.Bind(s.Unnamed, "arg1")
}

func _(s OtherService) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
}
`),
	})
	_, src, err := codegen.Run(codegen.Options{Dir: okDir})
	if err != nil {
		t.Fatalf("expected valid multi-iface + alias + unnamed arg0/arg1 bundle to succeed, got: %v\n%s", err, string(src))
	}
	code := string(src)
	if !strings.Contains(code, "BundleIDs(m M) stateful.Bundle[string]") {
		t.Fatalf("expected BundleIDs in generated code:\n%s", code)
	}
}

func TestStatefulReviewRegressions(t *testing.T) {
	t.Parallel()
	t.Run("pointer_bundle_handle_preserves_identity", func(t *testing.T) {
		t.Parallel()
		dir := setupTempFixtureModule(t, map[string]string{
			"ptrstore.go": `package ptrstore

import "sync"

type PtrStore interface {
	Create(v int) (*int, error)
	Live(id *int) (bool, error)
}

type MemPtrStore struct {
	mu   sync.Mutex
	live map[*int]int
}

func NewMemPtrStore() *MemPtrStore {
	return &MemPtrStore{live: make(map[*int]int)}
}

func (s *MemPtrStore) Create(v int) (*int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := new(int)
	*p = v
	s.live[p] = v
	return p, nil
}

func (s *MemPtrStore) Live(id *int) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.live[id]
	return ok, nil
}
`,
			"ptrstore_test.go": `package ptrstore

import (
	"fmt"
	"maps"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _(s PtrStore) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Live, "id")
}

type ptrModel struct {
	ids  stateful.Bundle[*int]
	live map[*int]bool
}

type ptrSpec struct{}

func (ptrSpec) InitSUT() PtrStore { return NewMemPtrStore() }
func (ptrSpec) InitModel() ptrModel {
	return ptrModel{live: make(map[*int]bool)}
}
func (ptrSpec) BundleIDs(m ptrModel) stateful.Bundle[*int] { return m.ids }

func (ptrSpec) ModelCreate(m *ptrModel, args PtrStoreCreateArgs, gotRes0 *int, gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	m.ids.Add(gotRes0)
	m.live[gotRes0] = true
	return nil
}

func (ptrSpec) ModelLive(m *ptrModel, args PtrStoreLiveArgs, gotRes0 bool, gotErr error) error {
	if gotErr != nil {
		return gotErr
	}
	want := m.live[args.Id]
	if gotRes0 != want {
		return fmt.Errorf("Live(%p) = %v, want %v (live handle was rejected)", args.Id, gotRes0, want)
	}
	return nil
}

func TestPtrBundleIdentitySequentialAndParallel(t *testing.T) {
	suite := NewPtrStoreSuite(ptrSpec{}).MaxSteps(20).WeightCreate(2).WeightLive(3)
	stateful.Run(t, suite.Config(), homun.WithChecks(30), homun.WithSeed(1), homun.WithNoCache())

	pCfg := suite.ParallelConfig(func(m ptrModel) ptrModel {
		return ptrModel{ids: m.ids.Clone(), live: maps.Clone(m.live)}
	})
	pCfg.Workers = 2
	pCfg.MaxPrefixSteps = 2
	pCfg.MaxParallelSteps = 3
	pCfg.ParallelRetries = 4
	pCfg.EqualModel = func(a, b ptrModel) bool {
		return a.ids.Equal(b.ids) && maps.Equal(a.live, b.live)
	}
	stateful.RunParallel(t, pCfg, homun.WithChecks(15), homun.WithSeed(2), homun.WithNoCache())
}
`,
		})

		_, src, err := codegen.Run(codegen.Options{Dir: dir})
		if err != nil {
			t.Fatalf("codegen.Run failed: %v\n%s", err, string(src))
		}
		runGo(t, dir, "test", "-count=1", "-race", "./...")
	})

	t.Run("nested_generic_instantiation_rejects_float_and_any", func(t *testing.T) {
		t.Parallel()
		const nestedGo = `package nested

type Box[T comparable] struct {
	V T
}

type FloatNested interface {
	Use(id Box[Box[float64]]) error
}

type AnyNested interface {
	Use(id Box[Box[any]]) error
}
`
		floatDir := setupTempFixtureModule(t, map[string]string{
			"nested.go": nestedGo,
			"nested_test.go": `package nested

import "github.com/ironpark/homun/spec"

func _[T comparable](b *Box[T]) {
	spec.Struct(b)
}

func _(s FloatNested) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Use, "id")
}
`,
		})
		_, _, err := codegen.Run(codegen.Options{Dir: floatDir})
		if err == nil || !strings.Contains(err.Error(), "float type") {
			t.Fatalf("expected Box[Box[float64]] rejection mentioning float type, got %v", err)
		}

		anyDir := setupTempFixtureModule(t, map[string]string{
			"nested.go": nestedGo,
			"nested_test.go": `package nested

import "github.com/ironpark/homun/spec"

func _[T comparable](b *Box[T]) {
	spec.Struct(b)
}

func _(s AnyNested) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Use, "id")
}
`,
		})
		_, _, err = codegen.Run(codegen.Options{Dir: anyDir})
		if err == nil || !strings.Contains(err.Error(), "interface type") {
			t.Fatalf("expected Box[Box[any]] rejection mentioning interface type, got %v", err)
		}
	})

	t.Run("generic_bundle_runtime_rejects_chan", func(t *testing.T) {
		t.Parallel()
		dir := setupTempFixtureModule(t, map[string]string{
			"chanrepo.go": `package chanrepo

type Repo[K comparable] interface {
	Put(k K) error
	Get(k K) bool
}
`,
			"chanrepo_test.go": `package chanrepo

import (
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _[K comparable](r Repo[K]) {
	spec.Stateful(r)
	keys := spec.Bundle("Keys")
	keys.Bind(r.Get, "k")
}

type chanSpec[K comparable] struct{}

func (chanSpec[K]) InitSUT() Repo[K]                                     { return nil }
func (chanSpec[K]) InitModel() stateful.Bundle[K]                        { return stateful.Bundle[K]{} }
func (chanSpec[K]) BundleKeys(m stateful.Bundle[K]) stateful.Bundle[K]   { return m }
func (chanSpec[K]) ModelPut(*stateful.Bundle[K], RepoPutArgs[K], error) error { return nil }
func (chanSpec[K]) ModelGet(*stateful.Bundle[K], RepoGetArgs[K], bool) error  { return nil }

func TestGenericBundleRejectsChan(t *testing.T) {
	chGen := homun.Custom(func(*homun.Source) chan int { return make(chan int) })
	s := NewRepoSuite[chan int](chanSpec[chan int]{}, chGen).NoCloneK()
	err := s.Validate()
	if err == nil || !strings.Contains(err.Error(), "not safe for value equality") {
		t.Fatalf("expected chan int bundle rejection in Validate(), got %v", err)
	}
}
`,
		})
		_, src, err := codegen.Run(codegen.Options{Dir: dir})
		if err != nil {
			t.Fatalf("codegen.Run failed: %v\n%s", err, string(src))
		}
		runGo(t, dir, "test", "-count=1", "./...")
	})

	t.Run("ambiguous_unnamed_and_explicit_arg0_rejected", func(t *testing.T) {
		t.Parallel()
		dir := setupTempFixtureModule(t, map[string]string{
			"ambig.go": `package ambig

type Svc interface {
	Set(_ string, arg0 int) error
}
`,
			"ambig_test.go": `package ambig

import "github.com/ironpark/homun/spec"

func _(s Svc) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Set, "arg0")
}
`,
		})
		_, _, err := codegen.Run(codegen.Options{Dir: dir})
		if err == nil || !strings.Contains(err.Error(), "ambiguous") {
			t.Fatalf("expected ambiguity error for Set(_ string, arg0 int) Bind(s.Set, \"arg0\"), got %v", err)
		}
	})

	t.Run("param_named_gen_preserves_args_compat_and_escapes_argsgens", func(t *testing.T) {
		t.Parallel()
		dir := setupTempFixtureModule(t, map[string]string{
			"genparam.go": `package genparam

type GenStore interface {
	Set(gen int) error
}

type memGenStore struct{ last int }

func (s *memGenStore) Set(g int) error { s.last = g; return nil }
`,
			"genparam_test.go": `package genparam

import (
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _(s GenStore) {
	spec.Stateful(s)
}

type genSpec struct{}

func (genSpec) InitSUT() GenStore { return &memGenStore{} }
func (genSpec) InitModel() int    { return 0 }
func (genSpec) ModelSet(m *int, args GenStoreSetArgs, gotErr error) error {
	*m = args.Gen
	return gotErr
}

func TestParamNamedGenCompilesAndRuns(t *testing.T) {
	suite := NewGenStoreSuite(genSpec{}).WithSetArgs(func(int) homun.Gen[GenStoreSetArgs] {
		g := DefaultGenStoreSetArgsGens()
		g.Gen2 = gen.IntRange(1, 5)
		return g.Gen()
	})
	stateful.Run(t, suite.Config(), homun.WithChecks(10), homun.WithNoCache())
}
`,
		})
		_, src, err := codegen.Run(codegen.Options{Dir: dir})
		if err != nil {
			t.Fatalf("expected Set(gen int) to generate cleanly, got: %v\n%s", err, string(src))
		}
		runGo(t, dir, "test", "-count=1", "./...")
	})
}

func TestBundleWithUnboundArgsCustomization(t *testing.T) {
	t.Parallel()
	dir := setupTempFixtureModule(t, map[string]string{
		"svc.go": `package svcfx

import (
	"fmt"
	"sync"
)

type Cache[V any] interface {
	Create(val V) string
	Get(id string) (V, bool)
	Update(id string, tag string, val V) error
}

type memCache[V any] struct {
	mu   sync.Mutex
	next int
	data map[string]V
}

func newMemCache[V any]() *memCache[V] { return &memCache[V]{data: make(map[string]V)} }

func (c *memCache[V]) Create(val V) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.next++
	id := fmt.Sprintf("id-%d", c.next)
	c.data[id] = val
	return id
}

func (c *memCache[V]) Get(id string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	v, ok := c.data[id]
	return v, ok
}

func (c *memCache[V]) Update(id string, tag string, val V) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.data[id]; !ok {
		return fmt.Errorf("missing %s", id)
	}
	c.data[id] = val
	return nil
}
`,
		"svc_test.go": `package svcfx

import (
	"fmt"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _[V any](c Cache[V]) {
	spec.Stateful(c)
	ids := spec.Bundle("IDs")
	ids.Bind(c.Get, "id")
	ids.Bind(c.Update, "id")
}

type cacheModel struct {
	IDs    stateful.Bundle[string]
	Data   map[string]int
	SawTag map[string]int
}

type cacheSpec struct{}

func (cacheSpec) InitSUT() Cache[int] { return newMemCache[int]() }
func (cacheSpec) InitModel() cacheModel {
	return cacheModel{Data: make(map[string]int), SawTag: make(map[string]int)}
}
func (cacheSpec) BundleIDs(m cacheModel) stateful.Bundle[string] { return m.IDs }

func (cacheSpec) ModelCreate(m *cacheModel, args CacheCreateArgs[int], got string) error {
	m.IDs.Add(got)
	m.Data[got] = args.Val
	return nil
}

func (cacheSpec) ModelGet(m *cacheModel, args CacheGetArgs[int], got int, ok bool) error {
	want, wantOK := m.Data[args.Id]
	if ok != wantOK || (wantOK && got != want) {
		return fmt.Errorf("Get(%q) = (%d, %v), want (%d, %v)", args.Id, got, ok, want, wantOK)
	}
	return nil
}

func (cacheSpec) ModelUpdate(m *cacheModel, args CacheUpdateArgs[int], gotErr error) error {
	if gotErr != nil {
		return fmt.Errorf("unexpected Update error: %w", gotErr)
	}
	if !strings.HasPrefix(args.Id, "id-") {
		return fmt.Errorf("bound Id escaped bundle: %q", args.Id)
	}
	if args.Tag != "custom-tag" {
		return fmt.Errorf("expected customized unbound Tag=custom-tag, got %q", args.Tag)
	}
	if args.Val < 100 || args.Val > 110 {
		return fmt.Errorf("expected customized unbound Val in [100,110], got %d", args.Val)
	}
	m.Data[args.Id] = args.Val
	return nil
}

func TestWithUnboundArgsKeepsBundleStrict(t *testing.T) {
	suite := NewCacheSuite(cacheSpec{}, gen.IntRange(1, 5)).
		MaxSteps(20).
		WeightCreate(2).
		WeightUpdate(3).
		WithUpdateUnboundArgs(func(m cacheModel, gens *CacheUpdateArgsGens[int]) {
			gens.Tag = gen.Const("custom-tag")
			gens.Val = gen.IntRange(100, 110)
		})
	if err := suite.Validate(); err != nil {
		t.Fatalf("Validate() failed: %v", err)
	}
	stateful.Run(t, suite.Config(), homun.WithChecks(30), homun.WithSeed(5), homun.WithNoCache())

	// WithUpdateArgs still fails Validate() and mentions WithUpdateUnboundArgs.
	bad := NewCacheSuite(cacheSpec{}, gen.IntRange(1, 5)).
		WithUpdateArgs(func(cacheModel) homun.Gen[CacheUpdateArgs[int]] {
			return DefaultCacheUpdateArgsGens(gen.IntRange(1, 5)).Gen()
		})
	err := bad.Validate()
	if err == nil || !strings.Contains(err.Error(), "WithUpdateUnboundArgs") {
		t.Fatalf("expected Validate error mentioning WithUpdateUnboundArgs, got %v", err)
	}
}
`,
	})

	_, src, err := codegen.Run(codegen.Options{Dir: dir})
	if err != nil {
		t.Fatalf("codegen.Run failed: %v\n%s", err, string(src))
	}
	code := string(src)
	if !strings.Contains(code, "WithUpdateUnboundArgs(fn func(M, *CacheUpdateArgsGens[V]))") {
		t.Fatalf("expected WithUpdateUnboundArgs on CacheSuiteBuilder:\n%s", code)
	}
	if strings.Contains(code, "WithGetUnboundArgs") {
		t.Fatalf("Get has no unbound params and must not emit WithGetUnboundArgs")
	}

	runGo(t, dir, "test", "-count=1", "-race", "./...")

	// Regression: Touch(id, ttl) + TouchUnbound(x) must NOT collide on WithTouchUnboundArgs.
	colDir := setupTempFixtureModule(t, map[string]string{
		"col.go": `package colfx

type Store interface {
	Create() string
	Touch(id string, ttl int) error
	TouchUnbound(x int) error
}
`,
		"col_test.go": `package colfx

import "github.com/ironpark/homun/spec"

func _(s Store) {
	spec.Stateful(s)
	sessions := spec.Bundle("Sessions")
	sessions.Bind(s.Touch, "id")
}
`,
	})
	_, colSrc, err := codegen.Run(codegen.Options{Dir: colDir})
	if err != nil {
		t.Fatalf("Touch + TouchUnbound collision regression failed: %v\n%s", err, string(colSrc))
	}
	colCode := string(colSrc)
	if !strings.Contains(colCode, "WithTouchUnboundArgs(fn func(M) homun.Gen[StoreTouchUnboundArgs])") {
		t.Fatalf("expected TouchUnbound to keep WithTouchUnboundArgs:\n%s", colCode)
	}
	if !strings.Contains(colCode, "WithTouchUnboundArgs2(fn func(M, *StoreTouchArgsGens))") {
		t.Fatalf("expected Touch's unbound hook to escape to WithTouchUnboundArgs2:\n%s", colCode)
	}
}

func TestStatefulBundleMixedGenOr(t *testing.T) {
	t.Parallel()
	const storeGo = `package mixedfx

import (
	"fmt"
	"sync"
)

type Store interface {
	Create(val int) string
	Get(id string) (int, bool)
	Copy(from string, to string) bool
}

type memStore struct {
	mu   sync.Mutex
	next int
	data map[string]int
}

func newMemStore() *memStore {
	return &memStore{data: make(map[string]int)}
}

func (s *memStore) Create(val int) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.next++
	id := fmt.Sprintf("live-%d", s.next)
	s.data[id] = val
	return id
}

func (s *memStore) Get(id string) (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[id]
	return v, ok
}

func (s *memStore) Copy(from string, to string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[from]
	if !ok {
		return false
	}
	s.data[to] = v
	return true
}
`
	// Negative check: combining strict Bind and BindMixed on the same parameter is rejected.
	dupDir := setupTempFixtureModule(t, map[string]string{
		"store.go": storeGo,
		"bad_test.go": `package mixedfx

import "github.com/ironpark/homun/spec"

func _(s Store) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.Bind(s.Get, "id")
	ids.BindMixed(s.Get, "id")
}
`,
	})
	if _, _, err := codegen.Run(codegen.Options{Dir: dupDir}); err == nil || !strings.Contains(err.Error(), "duplicate bundle binding") {
		t.Fatalf("expected duplicate bundle binding error when combining Bind and BindMixed, got %v", err)
	}

	dir := setupTempFixtureModule(t, map[string]string{
		"store.go": storeGo,
		"store_test.go": `package mixedfx

import (
	"fmt"
	"maps"
	"math"
	"strings"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
	"github.com/ironpark/homun/stateful"
)

func _(s Store) {
	spec.Stateful(s)
	ids := spec.Bundle("IDs")
	ids.BindMixed(s.Get, "id")
	ids.Bind(s.Copy, "from")
	ids.BindMixed(s.Copy, "to")
}

type storeModel struct {
	data map[string]int
	ids  stateful.Bundle[string]
}

func (m storeModel) clone() storeModel {
	return storeModel{
		data: maps.Clone(m.data),
		ids:  m.ids.Clone(),
	}
}

type storeSpec struct {
	gotLiveGet  *int
	gotMissGet  *int
	gotLiveCopy *int
	gotMissCopy *int
}

func (storeSpec) InitSUT() Store { return newMemStore() }
func (storeSpec) InitModel() storeModel {
	return storeModel{data: make(map[string]int)}
}
func (storeSpec) BundleIDs(m storeModel) stateful.Bundle[string] { return m.ids }

func (storeSpec) ModelCreate(m *storeModel, args StoreCreateArgs, gotRes0 string) error {
	m.data[gotRes0] = args.Val
	m.ids.Add(gotRes0)
	return nil
}

func (s storeSpec) ModelGet(m *storeModel, args StoreGetArgs, gotRes0 int, gotRes1 bool) error {
	wantV, wantOK := m.data[args.Id]
	if gotRes1 != wantOK || gotRes0 != wantV {
		return fmt.Errorf("Get(%q) got=(%d,%v) want=(%d,%v)", args.Id, gotRes0, gotRes1, wantV, wantOK)
	}
	if wantOK {
		if s.gotLiveGet != nil {
			*s.gotLiveGet++
		}
	} else {
		if s.gotMissGet != nil {
			*s.gotMissGet++
		}
	}
	return nil
}

func (s storeSpec) ModelCopy(m *storeModel, args StoreCopyArgs, gotRes0 bool) error {
	v, ok := m.data[args.From]
	if gotRes0 != ok {
		return fmt.Errorf("Copy(%q,%q) got=%v want=%v", args.From, args.To, gotRes0, ok)
	}
	if ok {
		if _, toExisted := m.data[args.To]; toExisted {
			if s.gotLiveCopy != nil {
				*s.gotLiveCopy++
			}
		} else {
			if s.gotMissCopy != nil {
				*s.gotMissCopy++
			}
		}
		m.data[args.To] = v
		m.ids.Add(args.To)
	}
	return nil
}

func TestMixedBundleSequentialAndParallel(t *testing.T) {
	var liveGet, missGet, liveCopy, missCopy int
	stSpec := storeSpec{
		gotLiveGet:  &liveGet,
		gotMissGet:  &missGet,
		gotLiveCopy: &liveCopy,
		gotMissCopy: &missCopy,
	}

	suite := NewStoreSuite(stSpec).
		MaxSteps(25).
		WithGetUnboundArgs(func(_ storeModel, gens *StoreGetArgsGens) {
			gens.Id = gen.Const("missing-id")
		}).
		WithGetMixedProb(0.6).
		WithCopyUnboundArgs(func(_ storeModel, gens *StoreCopyArgsGens) {
			gens.To = gen.OneOf("synth-a", "synth-b")
		}).
		WithCopyMixedProb(0.5)

	if err := suite.Validate(); err != nil {
		t.Fatalf("expected valid mixed bundle suite, got %v", err)
	}

	homun.Check(t, stateful.Property(suite.Config()), homun.WithChecks(40), homun.WithSeed(42))
	if liveGet == 0 || missGet == 0 {
		t.Fatalf("expected mixed Get(id?) to hit both live and synthetic paths: live=%d miss=%d", liveGet, missGet)
	}
	if liveCopy == 0 || missCopy == 0 {
		t.Fatalf("expected mixed Copy(from, to?) to hit both live and synthetic destinations: live=%d miss=%d", liveCopy, missCopy)
	}

	// Parallel linearizability check with mixed handles.
	parSpec := storeSpec{}
	parSuite := NewStoreSuite(parSpec).
		MaxSteps(10).
		WithGetUnboundArgs(func(_ storeModel, gens *StoreGetArgsGens) {
			gens.Id = gen.Const("missing-id")
		})
	pCfg := parSuite.ParallelConfig(func(m storeModel) storeModel { return m.clone() })
	pCfg.MaxPrefixSteps = 4
	pCfg.Workers = 2
	pCfg.MaxParallelSteps = 4
	homun.Check(t, stateful.ParallelProperty(pCfg), homun.WithChecks(15), homun.WithSeed(99))

	// Invalid probabilities must be rejected by Validate().
	for _, badProb := range []float64{-0.1, 1.01, math.NaN()} {
		bad := NewStoreSuite(parSpec).WithGetMixedProb(badProb)
		err := bad.Validate()
		if err == nil || !strings.Contains(err.Error(), "WithGetMixedProb") {
			t.Fatalf("expected Validate error for prob=%v, got %v", badProb, err)
		}
	}
}
`,
	})

	_, src, err := codegen.Run(codegen.Options{Dir: dir})
	if err != nil {
		t.Fatalf("codegen.Run failed: %v\n%s", err, string(src))
	}
	if _, _, err := codegen.Run(codegen.Options{Dir: dir, Check: true}); err != nil {
		t.Fatalf("codegen.Run(Check: true) failed immediately after generation: %v", err)
	}
	code := string(src)
	if !strings.Contains(code, "WithGetMixedProb(p float64)") || !strings.Contains(code, "WithCopyMixedProb(p float64)") {
		t.Fatalf("expected With<Method>MixedProb methods:\n%s", code)
	}
	if !strings.Contains(code, "poolIDs.GenOr(b.mixedProbGet, gens.Id)") {
		t.Fatalf("expected Bundle.GenOr call for Get.id:\n%s", code)
	}
	if !strings.Contains(code, "poolIDs.Gen()") {
		t.Fatalf("expected strict Bundle.Gen() call for Copy.from:\n%s", code)
	}
	if !strings.Contains(code, "poolIDs.GenOr(b.mixedProbCopy, gens.To)") {
		t.Fatalf("expected Bundle.GenOr call for Copy.to:\n%s", code)
	}

	runGo(t, dir, "test", "-count=1", "-race", "./...")
}
