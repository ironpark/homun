# homun 튜토리얼

[English](TUTORIAL.md) | 한국어

이 가이드는 첫 속성 기반 테스트(PBT) 작성부터 Go 1.27 `testing/synctest`를 활용한 병렬 선형화 검증, `homun gen` 정적 코드 생성까지 `homun`의 모든 기능을 단계별로 다룹니다.

본문의 모든 패턴은 [`examples/`](../examples/) 아래에 실행 가능한 완전한 코드로 포함되어 있습니다.

---

## 준비 사항

```bash
go version # Go 1.27+
go get github.com/ironpark/homun
go install github.com/ironpark/homun/cmd/homun@latest # 선택 사항: 코드 생성 및 코퍼스 CLI
```

---

## 1장: 첫 번째 속성 기반 테스트

전통적인 단위 테스트는 개발자가 직접 고른 몇 개의 입력만 검증합니다. 속성 기반 테스트는 생성되는 **모든 입력**에 대해 성립해야 하는 **불변식(invariant)**을 선언합니다.

```go
package mypkg_test

import (
	"slices"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestSortInvariants(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(-1000, 1000), 0, 64))

		sorted := slices.Clone(xs)
		slices.Sort(sorted)

		if len(sorted) != len(xs) {
			t.Fatalf("length changed: %d != %d", len(sorted), len(xs))
		}
		if !slices.IsSorted(sorted) {
			t.Fatalf("not sorted: %v", sorted)
		}
	})
}
```

### 왜 `t *homun.T`로 섀도잉하나요?

콜백 파라미터 이름을 바깥 `*testing.T`와 같은 `t *homun.T`로 두는 것을 권장합니다.
- `t.Fatalf`, `t.Errorf`, `t.Cleanup`, `t.Logf`가 해당 반복 단위로 **완전 격리**되어 축소기가 수백 번 안전하게 재실행할 수 있습니다.
- 바깥 `*testing.T.Fatalf`를 직접 호출하면 `runtime.Goexit()`가 발생해 축소를 이어갈 수 없습니다.

### 실패 보고서 읽기와 즉시 재현

속성이 실패하면 `homun`이 Choice-Tape를 최소 반례로 자동 축소한 뒤 복사해서 바로 실행할 수 있는 재현 명령을 출력합니다.

```text
homun: property failed after shrinking (assert(@calc_test.go:19), status=converged, runs=18, choices=25->3)
drawn:
  xs = []int{100}
failure:
  sum 100 >= 100
reproduce:
  HOMUN_REPLAY=v1:9f2a1c04:3:3a1204c98e71a021:01c80100 go test -run=^TestSum$
  HOMUN_NO_CACHE=1 HOMUN_SEED=42 go test -run=^TestSum$
```

또한 로컬 환경에서는 마지막 실패 테이프가 리포지토리 밖(`os.UserCacheDir()/homun/`)에 자동 캐시되므로, 버그를 고치고 `go test`만 다시 돌려도 방금 찾은 최소 반례부터 즉시 재검증합니다.

### 차등 테스트 (`homun.CheckDiff`)

느리지만 단순한 참조 구현(`Reference`)과 최적화된 후보 구현(`Candidate`)을 비교할 때는 `homun.CheckDiff`(또는 `Fuzz`/`Replay`용 `homun.DiffProperty`)로 출력과 에러 일치 여부를 간결하게 검증할 수 있습니다.

```go
homun.CheckDiff(t, homun.DiffSpec[[]byte, Parsed]{
	Gen:       gen.Bytes(0, 64),
	Clone:     slices.Clone[[]byte], // Reference/Candidate 호출 전 2회 복제해 변이 오염 차단
	Reference: parseReference,
	Candidate: parseOptimized,
	Equal:     func(ref, cand Parsed) bool { return ref == cand },
})
```

불일치가 발생하면 방향성 실패 ID(`diff:value_mismatch`, `diff:ref_err_only`, `diff:cand_err_only`, 또는 `EqualErr` 지정 시 `diff:err_mismatch`)가 자동 부여되며 `HOMUN_STATS=1`에서 `diff:ok` / `diff:both_err` 분포를 확인할 수 있습니다.

---

## 2장: 도메인 생성기 만들기

`homun`의 Go 1.27 API 규칙은 단순합니다.
- **생성/조합자**는 `homun/gen` 패키지의 자유 함수(`gen.IntRange`, `gen.SliceOf`, `gen.MapOf`, `gen.PtrOrNil`, `gen.OneOf`, `gen.Weighted`, `gen.Recursive`, `gen.SortedSliceOf`).
- **변환**은 `homun.Gen[T]`의 제네릭 메서드(`g.Map`, `g.FlatMap`, `g.Filter`).

### 명령형 구조체 생성기 (`homun.Custom`)

여러 필드를 조합할 때는 `homun.Custom`을 사용합니다. (`*homun.Source.Draw`는 생성기만 받으며, 라벨은 최상위 `*homun.T.Draw`에 붙입니다.)

```go
type Request struct {
	ID       string
	ClientIP netip.Addr
	Endpoint string
	Body     []byte
}

reqGen := homun.Custom(func(s *homun.Source) Request {
	return Request{
		ID:       s.Draw(gen.UUIDv7()).String(),
		ClientIP: s.Draw(gen.IPAddr()),      // 또한 gen.IPPrefix(), gen.AddrPort() 지원
		Endpoint: s.Draw(gen.URL()),         // 유니코드 엣지 케이스는 gen.StringUTF8Edge(0, 64)
		Body:     s.Draw(gen.JSONValue(3)),  // Go 1.27 encoding/json/v2 기반 결정적 RFC 8259 JSON
	}
})
```

### 의존 생성 (`FlatMap`)

앞에서 뽑은 값이 뒤 생성기의 범위를 결정할 때(예: 생성된 슬라이스 안의 유효 인덱스 선택) `.FlatMap`을 사용합니다.

```go
pairGen := gen.SliceOf(gen.IntRange(0, 100), 1, 20).FlatMap(func(xs []int) homun.Gen[SliceAndIndex] {
	return gen.IntRange(0, len(xs)-1).Map(func(idx int) SliceAndIndex {
		return SliceAndIndex{Items: xs, Index: idx}
	})
})
```

### 깊이 제한 재귀 구조 (`gen.Recursive`)

`gen.Recursive(maxDepth, base, extend)`는 AST·트리·중첩 JSON 같은 재귀 구조를 지연(lazy) 구성합니다. 선택 0이 항상 기저(`base`)이므로 0-테이프 종료가 보장되고, 축소 시 깊은 트리가 최소 리프로 자연스럽게 줄어듭니다.

```go
exprGen := gen.Recursive(3,
	gen.IntRange(-10, 10).Map(func(v int) *Expr { return &Expr{Val: v} }),
	func(sub homun.Gen[*Expr]) homun.Gen[*Expr] {
		return homun.Custom(func(s *homun.Source) *Expr {
			return &Expr{
				Op:    s.Draw(gen.OneOf[byte]('+', '-')),
				Left:  s.Draw(sub),
				Right: s.Draw(sub),
			}
		})
	},
)
```

---

## 3장: 입력 분포 검증 (`Classify`, `Cover`, `WithStats`)

속성 테스트에서 가장 위험한 실수는 빈 슬라이스·음수·캐시 히트 같은 핵심 엣지 케이스가 한 번도 생성되지 않는데 테스트가 조용히 통과해 버리는 **공허한 통과(vacuous pass)**입니다.

`t.Classify`와 `t.Cover`로 입력 분포를 명시적으로 검증하세요.

```go
homun.Check(t, func(t *homun.T) {
	xs := t.Draw("xs", gen.SliceOf(gen.IntRange(-100, 100), 0, 20))
	t.Classify("empty", len(xs) == 0)
	t.Cover("non_empty", 50, len(xs) > 0)
	t.Cover("has_negative", 30, slices.ContainsFunc(xs, func(v int) bool { return v < 0 }))
	// ... 불변식 검증 ...
}, homun.WithChecks(100), homun.WithStats())
```

- **CI 오탐 방지**: `t.Cover`는 **99.95% Wilson 상한 신뢰구간**을 사용합니다. 빠른 스모크 실행(`HOMUN_CHECKS=10`)에서 우연히 표본이 적게 나왔을 때는 실패 대신 `[WARN]`으로 안내하며, 실제 분포 결함이 있을 때만 확실하게 실패합니다.
- `HOMUN_STATS=1 go test -v ./...` 또는 `homun.WithStats()`로 전체 분포 표를 확인할 수 있습니다.

```text
homun: label distribution (100 passing checks):
  [PASS] has_negative                81/100   ( 81.00%, required >= 30.00%, 99.95% UB 90.60%)
  [PASS] non_empty                   87/100   ( 87.00%, required >= 50.00%, 99.95% UB 94.50%)
  [INFO] empty                       13/100   ( 13.00%)
```

### 극단 입력으로 탐색 유도하기 (`t.Target` / `t.TargetNamed`)

순수 무작위 샘플링으로 도달하기 어려운 버퍼 포화·좁은 수치 구간·깊은 상태 큐를 찾을 때는 최대화할 유한 휴리스틱 점수를 `t.Target(score)`로 전달합니다(최소화는 `-metric`):

```go
homun.Check(t, func(t *homun.T) {
	xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 100), 0, 50))
	sum := 0
	for _, v := range xs {
		sum += v
	}
	t.Target(float64(sum)) // Choice-Tape 힐클라이밍으로 sum 최대화
	// ... 불변식 검증 ...
}, homun.WithChecks(300), homun.WithStats())
```

- 여러 지표를 동시에 최적화하려면 `t.TargetNamed("label", score)`를 사용합니다(기본 체크 예산에서는 라벨 3개 이하 권장).
- 상태 기반 테스트에서는 `stateful.Config.AfterStep: func(t *homun.T, sut S, m M) { t.Target(float64(len(m))) }`로 깊은 상태를 유도할 수 있습니다.
- `t.Cover`와 함께 쓰면 워밍업 이후의 비편향 무작위 표본(`Result.CoverChecks`)으로만 커버리지를 평가해 오탐을 방지합니다. `homun.WithNoTargeting()` 또는 `HOMUN_NO_TARGET=1`로 언제든 끌 수 있습니다.

---

## 4장: 네이티브 Go 퍼징과 회귀 코퍼스

### `go test -fuzz` 연동

모든 `homun` 속성은 Go 내장 커버리지 기반 퍼저에 그대로 연결됩니다.

```go
func FuzzDecode(f *testing.F) {
	homun.Fuzz(f, func(t *homun.T) {
		doc := t.Draw("doc", gen.JSONValue(3))
		// 파서/디코더 검증...
	}, homun.WithPropID("decode_json"))
}
```

- `go test -fuzz=FuzzDecode` 실행 중에는 처리량을 위해 `homun` 축소(및 코퍼스 저장)를 생략합니다.
- 일반 `go test`에서 실패 시드를 재실행할 때는 `homun`이 최소 반례로 자동 축소하며, 로컬에서 `HOMUN_SAVE_CORPUS=1`을 지정하면(`CI=true` 제외) 엄격한 `ModeReplay` 사전 검증을 통과한 테이프를 `testdata/homun/`에 저장합니다. `homun.Check` 테스트에 같은 `homun.WithPropID("decode_json")`를 지정하면 `homun.Fuzz`가 저장한 회귀 케이스를 자동으로 함께 재실행합니다.

### 영구 회귀 코퍼스 저장 및 관리

발견한 반례를 git에 커밋해 영구 회귀 테스트로 고정하려면:

```bash
HOMUN_SAVE_CORPUS=1 go test -run '^TestMyProp$'
# testdata/homun/<TestMyProp>_<hash>/<tapeHash>.replay 에 저장 (CI=true에서는 자동 비활성)
```

커밋된 `.replay` 파일은 `homun.Check` 실행마다 무작위 탐색보다 먼저 자동 재실행됩니다(`homun.Fuzz`는 `testdata/fuzz/<FuzzName>/`을 재실행하며, 동일한 `homun.WithPropID`를 지정하면 저장한 `.replay` 회귀 항목을 `homun.Check`와 공유합니다). 한 테스트 함수에 `homun.Check`가 여러 개라면 `homun.WithPropID("my_prop")`로 안정적인 ID를 부여하세요. CLI로 코퍼스를 조회하거나 손상·중복·스키마 만료(stale) 항목을 안전하게 정리할 수 있습니다.

```bash
homun replay <token-or-file>                                  # 메타데이터 및 디코딩된 선택 값 조회
homun replay -snippet=TestMyPropRegression <token-or-file>    # 복사해 바로 쓸 수 있는 homun.Replay 테스트 생성
homun replay -run='^TestMyProp$' <token-or-file>              # go test 기반 엄격 리플레이 실행
homun corpus list
homun corpus prune -dry-run
homun corpus prune -stale -dry-run
homun corpus prune -stale
```

---

## 5장: 순차 상태 기반 테스트 (`stateful.Run`)

모델 기반 테스트는 실제 **SUT(System Under Test)**와 단순한 인메모리 **참조 모델(Reference Model)**을 무작위 연산 시퀀스 위에서 대조합니다.

일반적인 경우에는 Call/Step 규칙 빌더(`stateful.StaticRule`, `stateful.Rule`, `stateful.BundleRule`)로 보일러플레이트 없이 액션을 정의할 수 있으며, Go 1.27이 모든 타입 파라미터를 자동 추론합니다.

```go
getSpec := stateful.StaticRule(
	"Get", 2, keyGen,
	func(sut *KVStore, key string) getResult {
		val, ok := sut.Get(key)
		return getResult{val: val, ok: ok}
	},
	func(m *kvModel, key string, got getResult) error {
		wantVal, wantOK := m.data[key]
		if got.ok != wantOK || got.val != wantVal {
			return fmt.Errorf("got (%d, %v), want (%d, %v)", got.val, got.ok, wantVal, wantOK)
		}
		return nil
	},
)
```

무인자 규칙에는 `gen.Const(struct{}{})`를 사용하고, 전제 조건이나 가변 인자의 이중 복제 격리가 필요하면 `stateful.RuleOpts[M, A]{Pre: ..., CloneArgs: ...}`를 전달합니다. `stateful.ObserveIndeterminate`가 필요한 경우에만 `stateful.Action[S, M]`을 직접 구현하세요.

`stateful.Run`으로 실행합니다.

```go
stateful.Run(t, stateful.Config[*KVStore, kvModel]{
	MaxSteps: 30,
	NewSUT:   NewKVStore,
	NewModel: newKVModel,
	Actions: []stateful.ActionSpec[*KVStore, kvModel]{
		putSpec,
		getSpec,
		delSpec,
	},
	CheckInvariant: func(sut *KVStore, m kvModel) error {
		if !maps.Equal(sut.Snapshot(), m.data) {
			return fmt.Errorf("state diverged")
		}
		return nil
	},
})
```

`stateful.Run`은 `homun`의 단일 Choice-Tape 위에서 실행되므로, 35단계 실패 시퀀스도 2~4단계 최소 반례로 자동 축소되며 `HOMUN_REPLAY`, 회귀 코퍼스, `Fuzz`가 모두 동일하게 동작합니다. 통과한 반복은 `HOMUN_STATS=1`에서 확인할 수 있는 `action:<name>`(및 `stateful:empty_plan` / `stateful:all_pre_skipped`) 라벨을 자동 기록합니다.

### 동적 리소스 풀 (`stateful.Bundle[T]`)

세션 토큰·행 ID·파일 디스크립터처럼 SUT가 실행 시점에 동적으로 핸들을 발급할 때는 모델 안에 `stateful.Bundle[ID]`를 두고 `stateful.BundleRule`(또는 `BundleSpec`)로 후속 액션을 연결합니다.

```go
type sessionModel struct {
	sessions stateful.Bundle[string]
	active   map[string]bool
}

// Create step 내부: m.sessions.Add(id)
// Close step 내부:  m.sessions.Remove(id)

readSpec := stateful.BundleRule(
	"Read", 3,
	func(m sessionModel) stateful.Bundle[string] { return m.sessions },
	nil, // 핸들 외 추가 인자 없음
	func(sut *SessionMgr, id string, _ struct{}) bool { return sut.IsActive(id) },
	func(m *sessionModel, id string, _ struct{}, got bool) error {
		if got != m.active[id] {
			return fmt.Errorf("session %q active=%v, want %v", id, got, m.active[id])
		}
		return nil
	},
)
```

`Bundle[T]`는 copy-on-write 구조이며 단일 choice로 순번 인덱스를 선택합니다. `stateful.RunParallel`에서는 매 재시도마다 새 SUT에서 prefix를 다시 실행한 뒤 워커 액션을 새로 발급된 핸들에 자동으로 재바인딩합니다.

---

## 6장: 병렬 선형화 검증 & `testing/synctest`

`Action.Invoke`와 `Observation.Step`이 분리되어 있으므로, **동일한 액션 정의**를 그대로 `stateful.RunParallel`에 넘겨 동시성 경합과 비선형화 버그를 탐지할 수 있습니다.

```go
baseCfg.UseSyncTest = true // Go 1.27 testing/synctest 가상 시간 버블!
stateful.RunParallel(t, stateful.ParallelConfig[*KVStore, kvModel]{
	Config:           baseCfg,
	Workers:          3,
	MaxPrefixSteps:   3,
	MaxParallelSteps: 4,
	ParallelRetries:  5,
	AttemptTimeout:   2 * time.Second, // 뮤텍스/채널 교착 시 go test hang 방지
	CloneModel:       cloneKVModel,
	EqualModel:       equalKVModel,    // 충돌 안전 백트래킹 캐시 활성화 (탐색 10배 이상 가속)
	HashModel:        hashKVModel,
	FinalSnapshot: func(sut *KVStore) func(kvModel) error {
		// 정지 시점(CloseSUT 직전)에 단 1회 스냅샷을 캡처해 순수 클로저를 반환합니다.
		// 클로저가 SUT를 참조하지 않으므로 synctest 버블 밖에서 실제 LinearizeTimeout으로 검증됩니다.
		snap := sut.Snapshot()
		return func(finalM kvModel) error {
			if !maps.Equal(snap, finalM.data) {
				return fmt.Errorf("final snapshot %v != model %v", snap, finalM.data)
			}
			return nil
		}
	},
})
```

`RunParallel` 실전 팁:
- **`EqualModel`(과 `HashModel`)을 꼭 지정하세요**: 충돌 안전 메모이제이션 캐시가 활성화되어 백트래킹 노드 수가 대폭 줄어듭니다.
- **병렬 최종 상태 검증은 `FinalSnapshot`을 우선 사용하세요**: SUT를 정지 시점에 1회만 읽고 DFS는 순수 메모리 클로저로 수행합니다.
- **불확정/타임아웃 연산 (`stateful.ObserveIndeterminate`)**: 병렬 RPC가 타임아웃되어 서버 반영 여부가 불확실할 때 `stateful.ObserveIndeterminate("timeout", step)`을 반환하면 검사기가 반영/미반영 경로를 모두 탐색합니다.
- **HTML 타임라인 시각화**: `HOMUN_HTML_TIMELINE=1`(또는 `HOMUN_HTML_TIMELINE=/tmp/out`)으로 실행하면 최종 축소 실패에 대해 독립 HTML 스윔레인 리포트를 1회 저장합니다.
- **가상 시간 TTL 테스트 (`UseSyncTest: true` 또는 `homun.SyncTest(t, fn)`)**: 액션 안의 `time.Sleep(2 * time.Hour)`도 `synctest` 버블 안에서 마이크로초 만에 완료됩니다. 상태 기반 테스트가 아닌 일반 속성에서 가상 시간이나 버블 범위의 `t.Context()`/`t.Cleanup`이 필요하면 `homun.SyncTest(t, func(t *homun.T) { ... })`로 감싸세요(실패와 버블 데드락 모두 정상 축소됩니다). (`CloseSUT`가 백그라운드 고루틴을 종료·join하고 반환해야 합니다.)
- **동시성·장애 주입·크래시 복구 레시피**: 협력적 `runtime.Gosched()` yield gap, 액션별 장애 enum(`0 = FaultNone`으로 불필요한 장애 자동 축소), `FinalSnapshot` 기반 크래시 복구(`onModelCrash(&m)` 호출 전 반드시 `finalM` 복제) 예제는 [`examples/stateful/recipes_test.go`](../examples/stateful/recipes_test.go)와 [`docs/STATEFUL.md`](STATEFUL.md)를 참고하세요.

---

## 7장: 정적 코드 생성 (`homun gen`)과 CI 통합

생성기와 상태 테스트 보일러플레이트를 직접 작성하지 마세요. `*_test.go`에 `github.com/ironpark/homun/spec`으로 스펙을 선언하면 되며, **프로덕션 파일은 전혀 수정할 필요가 없습니다** (`homun` import, 구조체 태그, `//go:generate` 모두 불필요).

```go
//go:generate homun gen

package shop

import (
	"time"

	"github.com/ironpark/homun/spec"
)

func _(o *Order) {
	spec.Struct(o)
	spec.Len(&o.ID, 4, 16)
	spec.Regex(&o.Email, `^[a-z]{3,10}@[a-z]{3,8}\.(com|io)$`)
	spec.OneOf(&o.Tier, "FREE", "PRO", "ENTERPRISE")
	spec.Custom(&o.CouponCode, genCouponCode)
	spec.Len(&o.Items, 1, 5)
	spec.Range(&o.Timeout, time.Second, 30*time.Second)
	spec.Ignore(&o.internalID)
}

func _(c Cache) {
	spec.Stateful(c)
}
```

`go generate ./...`를 실행하면 `go/types` 검증을 통과한 `gen_homun_test.go`(외부 `package shop_test` 스펙의 경우 `ext_gen_homun_test.go`)가 생성됩니다.

### 제네릭, `ArgsGens`, `spec.Bundle`, `spec.Skip`, `spec.CustomArgs` 지원

`homun gen`은 제네릭 구조체(`func _[T any](p *Page[T])`), 제네릭 인터페이스(`func _[K comparable, V any](r Repo[K, V])`), 포인터/Nullable 내부 요소 제약(`spec.Elem`, `spec.NullElem`), `spec.ComplexRange`, 메서드별 `ArgsGens` 빌더, 엄격/혼합 `spec.Bundle` 리소스 풀, 메서드 제외(`spec.Skip`), `io.Reader`·콜백 등 임의 파라미터 메서드(`spec.CustomArgs`)를 모두 지원합니다.

```go
func _[T any](p *Page[T])                 { spec.Struct(p) }
func _[K comparable, V any](r Repo[K, V]) { spec.Stateful(r) }

func _(b BlobStore) {
	spec.Stateful(b)
	spec.Skip(b.Close)
	spec.CustomArgs(b.Put)
}

func _(s SessionStore) {
	spec.Stateful(s)
	sessions := spec.Bundle("Sessions")
	sessions.Bind(s.Get, "id")
	sessions.Bind(s.Touch, "id")
	sessions.BindMixed(s.Revoke, "id")
}
```

- **`ArgsGens` 단일 필드·`Bundle.GenOr` 오버라이드**: 파라미터가 있는 모든 일반 상태 메서드에 `Default<Iface><Method>ArgsGens(...)`와 `.Gen()`이 자동 생성되므로, `With<Method>Args` 안에서 원하는 필드만 교체(예: `m.sessions.GenOr(...)` 혼합 생성)하면서 스키마 드리프트 없이 나머지 기본값을 그대로 유지할 수 있습니다.
- **엄격/혼합 `spec.Bundle` 리소스 풀**: `<Iface>Model`에 컴파일 타임 `Bundle<Pool>(m M) stateful.Bundle[T]`를 추가하고, 다중 파라미터 빈 풀 센티넬과 안전한 값 비교 가능 ID 제약(인터페이스/실수 거부)을 강제하며, 번들 바인딩 메서드에서 `With<Method>Args` 생성을 생략해 컴파일 타임에 충돌을 차단합니다(비바인딩/혼합 파라미터는 `With<Method>UnboundArgs` 사용). [`examples/codegen/`](../examples/codegen/)의 `SessionStore` 예제를 참고하세요.
- 제네릭 인터페이스의 가변 타입 파라미터(`[]byte` 등)는 `WithClone<T>(slices.Clone)` 또는 `NoClone<T>()`로 안전 가드가 동작하며, 불변 타입(`string`, `int`, 값 구조체)은 별도 설정 없이 바로 동작합니다.
- `io.Reader`처럼 한 번 읽으면 소진되는 인자는 `.Prepare<Method>(func(args Args) Args { ... })`로 매 재시도 직전 새 reader를 공급할 수 있으며, 다른 필드의 deep-clone 보호는 그대로 유지됩니다.
- `-tags=integration`으로 빌드 태그가 붙은 패키지를 로드하고 동일한 `//go:build` 헤더를 생성할 수 있으며, 생성된 suite 빌더의 `.AfterStep(fn)`으로 매 스텝마다 `t.Target(...)`를 연결할 수 있습니다.

### CI 드리프트 검사

CI 파이프라인에서 `-check`를 실행하면 도메인 타입 변경 후 `go generate`를 누락한 PR을 즉시 잡아낼 수 있습니다.

```bash
homun gen -dir=./shop -check
```

---

## 8장: 결정론적 시뮬레이션(`sim`), 오버레이 주입(`homun test -inject`) & `homun ui`

프로덕션 코드를 수정하지 않고도 분산 프로토콜, 크래시 일관성 스토리지 엔진, 미묘한 동시성 인터리빙을 밀리초 단위로 검증하고 `v1:` 토큰으로 엄격히 재현할 수 있습니다.

1. **결정론적 네트워크·HTTP·디스크·시계 (`homun/sim`)**:
   - `homun.SyncTest(t, stateful.Property(cfg))` 안에서 `sim.New` + `sim.Actions`(파티션·비대칭 지연·드롭·크래시/재시작), `sim.NewTransport`(무수정 `net/http.Server`/`http.Client`), `sim.NewDisk` + `sim.DiskActions`(`PowerLoss`, `ArmPowerLoss`, `CrashStates`), `sim.NewClock` + `sim.ClockActions`(드리프트·NTP 점프)을 조합합니다.
   - `net.AttachTrace(t, "Title")` 및 `disk.AttachTrace(t, node)`(그리고 `Config.Final` 안의 `stateful.History`)를 연결해 두면 실패 시 통합 `homun.trace.v1` 번들 JSON을 내보내 `homun ui`에서 시각화할 수 있습니다.
     ```bash
     HOMUN_TRACE_JSON=/tmp/trace.json go test -run '^TestMyDST$' ./...
     homun ui /tmp/trace.json
     ```
2. **무침투 표준 라이브러리 오버레이 (`homun test -inject=os,time,sched`)**:
   - 프로덕션 패키지는 100% stdlib(`os`, `time`, `sync`, `go`, 채널)만 유지하고, 테스트에서 `sim.MountDisk` / `sim.BindClock` / `sched.Run`을 바인딩합니다.
     ```go
     func TestUnmodifiedCache(t *testing.T) {
     	homun.Check(t, func(t *homun.T) {
     		disk := sim.NewDisk(sim.DiskConfig{})
     		defer sim.MountDisk("/data", disk)()
     		sched.Run(t, sched.Config{PCTDepth: 2}, func(ctx context.Context) {
     			// os.WriteFile, sync.Mutex, go 등을 사용하는 무수정 프로덕션 코드 호출
     		})
     	}, homun.WithWorkers(1)) // 전역 MountDisk/BindClock 사용 시 필수
     }
     ```
   - 실행 커맨드:
     ```bash
     homun test -inject=os,time,sched -v ./...
     ```

---

## 다음 단계

- 바로 실행 가능한 예제: [`examples/basic`](../examples/basic/basic_test.go), [`examples/stateful`](../examples/stateful/), [`examples/e2e`](../examples/e2e/), [`examples/codegen`](../examples/codegen/)
- 주제별 아키텍처 설계 문서: [`docs/DESIGN.md`](DESIGN.md) (Choice-Tape & 축소기), [`docs/GENERATORS.md`](GENERATORS.md) (생성기 분포 & Targeted PBT), [`docs/STATEFUL.md`](STATEFUL.md) (`Bundle[T]` & 선형화), [`docs/DST.md`](DST.md) (`sim` 네트워크/전송/디스크/시계), [`docs/SCHED.md`](SCHED.md) (`sched` & `-inject`), [`docs/CODEGEN.md`](CODEGEN.md) (`homun` CLI)
- 축소 품질 벤치마크 리포트: [`bench/shrinking/REPORT.md`](../bench/shrinking/REPORT.md), [`bench/shrinking/REPORT-quality.md`](../bench/shrinking/REPORT-quality.md)
