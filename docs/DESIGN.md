# `homun` — Go 1.27+ 속성 기반 · 상태 머신 테스팅 프레임워크 설계 문서

> **Module:** `github.com/ironpark/homun`  
> **Target Go Version:** Go 1.27+ (`go1.27.4` 실측 검증 완료)  
> **Status:** v2.0 — Architecture Reviewed & Converged (`agy` + `fable` + `astra` 합의안)

---

## 목차

1. [개요 및 핵심 컨셉](#1-개요-및-핵심-컨셉)
2. [Go 1.27+ 언어·표준 기능 및 컴파일러 실측 제약](#2-go-127-언어표준-기능-및-컴파일러-실측-제약)
3. [전체 아키텍처 및 패키지 레이아웃](#3-전체-아키텍처-및-패키지-레이아웃)
4. [코어 PBT 엔진 설계 (`homun`, `internal/tape`)](#4-코어-pbt-엔진-설계-homun-internaltape)
5. [표준 생성기 레이어 (`homun/gen`)](#5-표준-생성기-레이어-homungen)
6. [상태 머신 및 병렬 선형성 검증 (`homun/stateful`, `internal/linearize`)](#6-상태-머신-및-병렬-선형성-검증-homunstateful-internallinearize)
7. [정적 코드 생성기 (`cmd/homun`)](#7-정적-코드-생성기-cmdhomun)
8. [검증 및 정확성 보증 전략](#8-검증-및-정확성-보증-전략)
9. [단계별 구현 로드맵](#9-단계별-구현-로드맵)
10. [확정된 설계 결정 (ADR 요약)](#10-확정된-설계-결정-adr-요약)

---

## 1. 개요 및 핵심 컨셉

### 1.1 프로젝트 정체성: 왜 `homun`인가?

**`homun`(Homunculus)**은 연금술에서 탄생한 작은 인공 생명체를 뜻합니다.

1. **자동화된 검증 분신 (`go generate`):** 도메인 구조체와 인터페이스 정의에 정적 코드 생성으로 생명을 불어넣어, 수천 가지 입력과 상태 전이·동시성 시퀀스를 스스로 탐색하며 실제 시스템(SUT)의 결함을 찾아냅니다.
2. **최소 반례로의 증류 (Unified Shrinking):** 수십 단계의 무작위 실패 트레이스를 단일 Choice-Tape 축소 엔진으로 **3~4단계의 가장 작고 읽기 쉬운 최소 반례**로 압축합니다.

### 1.2 생태계 분석 및 `homun`의 포지셔닝

| 생태계 / 도구 | 강점 및 영감 요소 | Go에서의 공백 / `homun`의 차별화 |
| :--- | :--- | :--- |
| **`pgregory.net/rapid`** (Go 1위 PBT) | `Hypothesis` 영감 내부 축소, 제로 의존성, 상태 머신, `MakeFuzz` | 전역 함수 중심 API(`rapid.Map`), 구조체/인터페이스 정적 코드 생성 부재, 병렬 선형성 검증 미내장 |
| **`leanovate/gopter`** (Go 클래식 PBT) | QuickCheck/ScalaCheck 스타일 세밀한 조합자 | `reflect`/`any` 의존, 장황한 API, 현대 Go 제네릭·`testing.F` 통합 부족 |
| **`anishathalye/porcupine`** (Go 선형성 표준) | Wing & Gong 기반 선형성 검사 + 타임라인 시각화 | PBT/상태 머신 생성기·축소기와 분절되어 별도 하네스 작성 필요 |
| **`testing/synctest`** (Go 1.27 표준) | 가상 시계 + 고루틴 버블 기반 결정론적 동시성 테스트 | 단독으로는 무작위 시퀀스 생성·모델 검증·축소 미제공 → `homun/stateful`과 결합 시 타이머/TTL SUT 고속 검증 |
| **`Hypothesis`** (Python) | Conjecture 선택 시퀀스 축소, 실패 캐시 우선 재실행, `RuleBasedStateMachine` | `homun` 단일 Choice-Tape 엔진, 캐시 우선 재실행, 상태 머신 통합 설계의 핵심 레퍼런스 |
| **`proptest`** (Rust) | `proptest-derive`로 도메인 타입 생성기 자동 유도 | `homun`은 `cmd/homun` (`go generate`)으로 리플렉션 제로 정적 생성기 자동 유도 |

> **핵심 차별화 요약:** Go 1.27 제네릭 메서드 체이닝 자체는 컴파일러 제약상 보조 편의성(변환 메서드)에 해당합니다. `homun`의 본질적 차별점은 **① 단일 Choice-Tape로 통합된 PBT·Stateful 축소 품질, ② 동일 `Action`/`Observation` 모델로 순차 + `RunParallel` 선형성 검증 + `testing/synctest` 통합, ③ 제로 의존성 런타임과 `cmd/homun` 정적 코드 생성**입니다.

### 1.3 핵심 설계 원칙

1. **Zero-Reflection & Compile-Time Type Safety:** 코어 런타임은 리플렉션 없이 Go 1.27 제네릭과 정적 코드 생성으로 타입 안전성을 보장합니다. *(테스트 코드에서 `testing.TB` 메서드 집합 드리프트 감지 등 테스트 인프라에는 예외)*
2. **Single Source of Truth (단일 Choice-Tape 엔진):** 일반 PBT와 `stateful.Run`이 **별도의 축소기를 두지 않고 동일한 Choice-Tape 엔진**을 공유합니다. 따라서 상태 머신 테스트도 `Replay`, 코퍼스, `Fuzz`, 단일 예산·캐시 인프라를 그대로 누립니다.
3. **Zero Runtime Dependencies & Production Zero-Leak:** 루트 모듈(`github.com/ironpark/homun`)의 런타임 패키지는 Go 표준 라이브러리만 사용합니다. `cmd/homun`은 Phase 4에서 별도 서브모듈(`cmd/homun/go.mod`)로 분리해 소비자 `go.mod`/`go.sum`의 MVS 오염을 원천 차단하며, 생성 파일 기본값은 `*_homun_test.go`입니다.
4. **Clean SUT/Model Separation:** 상태 머신 `Action`은 SUT 호출(`Invoke`)과 모델 전이·검증(`Observation.Step`)을 분리해 순차 실행과 병렬 선형성 탐색을 하나의 명세로 통합합니다.
5. **Independent Verification (독립 오라클 검증):** 셀프 호스팅 메타 테스트의 맹점을 보완하기 위해, `homun`에 의존하지 않는 **순수 Go 완전열거(Exhaustive) 오라클**과 **격리 모듈 기반 `porcupine` 차등 테스트**로 코어 정확성을 검증합니다.

### 1.4 범위 및 비목표 (Scope & Non-Goals)

- **v1 In Scope:** 코어 Choice-Tape PBT 엔진, 표준 생성기(`homun/gen`), 단일 테이프 기반 상태 머신(`homun/stateful`), 병렬 선형성 검증(`RunParallel` + `testing/synctest`), 정적 코드 생성 CLI(`cmd/homun`).
- **v1 Non-Goals / Future:**
  - 변이 테스트(Mutation Testing) 엔진 구현 (Gremlins/mutest/Gooze 등 외부 도구와 CI에서 보완 조합)
  - 힐클라이밍 탐색(`Target`), `Zip*` 튜플 조합자, `SymbolicPool`, HTML 인터랙티브 타임라인, 협조적 스케줄러 훅(`fc.scheduler`), 다중 버그 개별 축소
  - **Future:** Quint / TLA+ 형식 명세 브릿지(`-from-quint`), 선택적 `Legal(m *M) bool` 고속 경로, TLA+ 참고 명세

---

## 2. Go 1.27+ 언어·표준 기능 및 컴파일러 실측 제약

로컬 `go1.27.4` 환경에서 직접 컴파일·확인한 기능과 제약을 설계 규약으로 못박습니다.

### 2.1 활용하는 Go 1.27+ 기능

| 기능 | 적용 위치 | 역할 |
| :--- | :--- | :--- |
| **제네릭 메서드** | `Gen[T].Map[U]`, `Gen[T].FlatMap[U]`, `(*T).Draw[V]` | 타입 추론 기반 값 변환 및 명령형 추출 (`gen.IntRange(0, m)`에서 `int64` 추론 포함) |
| **`(*rand.Rand).N[Int](n)`** | `internal/tape` 난수 백엔드 | 임의 정수 타입 제네릭 샘플링 |
| **`iter.Seq[T]`** | 축소 후보 지연 열거 | 불필요한 슬라이스 할당 없이 첫 채택 후보에서 즉시 단락 |
| **`uuid` 표준 패키지** | `gen.UUIDv4()` | 외부 의존성 없는 RFC 9562 UUID 결정론적 생성 |
| **`testing/synctest`** | `stateful.RunParallel` 버블 모드 | 가상 시계로 타이머·TTL·백오프 포함 동시성 SUT 고속 검증 |

### 2.2 실측된 Go 1.27 컴파일러 제약 및 API 규칙

1. **타입을 확장하는 제네릭 메서드는 컴파일 불가 (`instantiation cycle`):**
   - `func (g Gen[T]) Slice() Gen[[]T]`, `Ptr() Gen[*T]`, `Zip[U](Gen[U]) Gen[Pair[T, U]]`는 모두 `T instantiated as []T` 순환 에러로 컴파일되지 않습니다.
   - **API 규칙 명문화:** *"1차 API는 명령형 `t.Draw` / `homun.Custom`이며, 변환(`Map`, `FlatMap`, `Filter`)은 `Gen[T]` 메서드, 구성(`SliceOf`, `PtrOrNil`, `OneOf` 등)은 `gen.*` 자유 함수로 제공한다."*
2. **제네릭 타입 무공변성 (Invariance):**
   - `Gen[PutAction]`은 `Gen[Action]`에 대입할 수 없으며 `func As[I any, T I]` 업캐스트 헬퍼도 불가합니다.
   - `stateful.Config`의 등록형 `Actions` API(`stateful.ActionSpec`)로 업캐스트 지점을 한 곳으로 모읍니다.
3. **구체 타입 및 인터페이스 불가:**
   - 제네릭 메서드를 가진 `*homun.T`와 `Gen[T]`는 해당 제네릭 메서드로 인터페이스를 충족할 수 없습니다(구체 타입으로만 전달).
4. **타입 추론 경계:**
   - `gen.Const(nil)`은 추론 불가, `gen.OneOf("FREE", "PRO")`는 `Gen[string]`이므로 named type(`type Tier string`)에서는 `gen.OneOf[Tier](...)` 명시 인스턴스화가 필요합니다(`cmd/homun` 코드 생성기에 반영).

---

## 3. 전체 아키텍처 및 패키지 레이아웃

### 3.1 계층 아키텍처

```mermaid
flowchart TB
    subgraph CLI["Codegen Module (Phase 4: cmd/homun/go.mod)"]
        C1["Struct Generator<br/>(homun gen -type=...)"]
        C2["Stateful Suite Generator<br/>(homun gen -stateful=...)"]
    end

    subgraph UserTests["User Test Layer (*_test.go / *_homun_test.go)"]
        UT1["Property Tests<br/>homun.Check / homun.Fuzz / homun.Replay"]
        UT2["Stateful & Concurrent Tests<br/>stateful.Run / stateful.RunParallel"]
    end

    subgraph Runtime["Root Module: github.com/ironpark/homun (Zero External Deps)"]
        R_GEN["homun/gen<br/>Numbers, Strings, Collections, Combinators, UUID"]
        R_CORE["homun (Root Package)<br/>Gen[T], T, Check, Fuzz, Replay, Source Primitives"]
        R_STATE["homun/stateful<br/>Action[S,M], Observation[M], ActionSpec, Run, RunParallel"]
        R_LIN["internal/linearize<br/>Wing & Gong / Porcupine Backtracking Checker"]
        R_TAPE["internal/tape<br/>3-Mode Choice-Tape, Span Tree, Unified Shortlex Shrinker"]
    end

    subgraph Verification["Verification Layer"]
        V1["Plain-Go Exhaustive Oracles<br/>(Small Tape & Permutation Brute-Force)"]
        V2["Self-Hosting Meta-Property Tests"]
        V3["Differential Tests vs Porcupine<br/>(internal/difftest/go.mod)"]
    end

    CLI -. "generates *_homun_test.go" .-> UserTests
    UT1 --> R_CORE
    UT1 --> R_GEN
    UT2 --> R_STATE
    UT2 --> R_GEN
    R_GEN --> R_CORE
    R_STATE --> R_CORE
    R_STATE --> R_LIN
    R_CORE --> R_TAPE
    Verification -. "verifies" .-> R_TAPE
    Verification -. "verifies" .-> R_LIN
    Verification -. "verifies" .-> R_STATE
```

### 3.2 디렉터리 및 모듈 경계

```text
homun/
├── go.mod                          # module github.com/ironpark/homun (go 1.27, ZERO external deps)
├── homun.go                        # Check, Fuzz, Replay, Option, CodegenV1 compat guard
├── gen.go                          # Gen[T] (Map, FlatMap, Filter), Custom, primitive Source API
├── t.go                            # *homun.T (Draw[T], Assume, Label, Errorf/Fatalf, TB() opt-in)
├── corpus.go                       # Replay 헤더/직렬화, UserCacheDir 로컬 캐시, HOMUN_SAVE_CORPUS
├── gen/                            # github.com/ironpark/homun/gen
│   ├── numbers.go                  # Bool, IntRange[N], UintRange[N], FloatRange[F]
│   ├── strings.go                  # Rune, ASCII, String, StringAlphaNum, StringUTF8, StringRegex
│   ├── collections.go              # SliceOf, UniqueSliceOf, MapOf, PtrOrNil
│   ├── combinators.go              # Const, OneOf, OneOfGen, Weighted
│   └── stdlib.go                   # UUIDv4, Bytes (Phase 4+: Time, Duration)
├── stateful/                       # github.com/ironpark/homun/stateful
│   ├── stateful.go                 # Action[S,M], Observation[M], Observe, ActionSpec, Config, Run
│   ├── parallel.go                 # RunParallel, synctest 버블, atomic 타임스탬프 수집
│   └── stateful_meta_test.go       # 통합 축소기 1-/2-minimality & 의미 최소성 계측 테스트
├── internal/
│   ├── tape/                       # 3-Mode Choice-Tape, Span 기록, Unified Shortlex Shrinker
│   ├── linearize/                  # 선형성 탐색기 + 순수 Go 완전열거 오라클 테스트
│   ├── regexgen/                   # Phase 4: regexp/syntax 기반 문자열 생성기
│   └── difftest/                   # 별도 테스트 모듈 (go.mod -> porcupine 차등 테스트 격리)
│       └── go.mod
├── cmd/
│   └── homun/                      # Phase 4에 cmd/homun/go.mod로 분리 (x/tools 격리)
│       ├── main.go
│       └── internal/codegen/       # go/packages + go/types IR 분석 및 템플릿 렌더러
└── docs/
    └── DESIGN.md
```

> **모듈 무의존성 보증:** Phase 1~3까지는 단일 `go.mod`(표준 라이브러리 0 의존성, CI에서 `go list -deps ./...`로 검증)로 개발하고, `golang.org/x/tools`가 도입되는 Phase 4에 `cmd/homun/go.mod`를 분리합니다.

---

## 4. 코어 PBT 엔진 설계 (`homun`, `internal/tape`)

### 4.1 Choice-Tape 3모드 아키텍처 (`Check` / `Fuzz` / `Replay`)

코어 엔진은 단일 `Tape` 추상화 위에서 **서로 다른 규약을 갖는 3가지 실행 모드**를 엄격히 분리합니다.

| 모드 | 입력 소스 | 편향/크기 램프 | EOF / 범위 초과 처리 | 축소 수행 여부 |
| :--- | :--- | :--- | :--- | :--- |
| **`Check` (탐색)** | `math/rand/v2` 시드 + `size` 램프 | 적용 (choice 공간 경계값 편향) | 발생 안 함 (각 draw가 `[0, Max]`에서 직접 생성) | 실패 시 **Unified Shrinker** 실행 |
| **`Fuzz` (`testing.F`)** | Go 퍼저의 `[]byte` | 미적용 (순수 바이트 해석) | `Max=0` 무소비, `MaxUint64` 원본 8B, 그 외 `bitlen(Max)` 올림 바이트 LE 후 modulo 매핑. **제한적 0-fill** (draw/재시도/할당 상한 초과 시 기각) | **비활성화** (Go 퍼저 최소화와 충돌 방지; `go test` 재실행/Replay에서 축소) |
| **`Replay` (엄격 재현)** | 직렬화된 테이프 문자열 | **미적용** | **엄격 검증:** 헤더의 버전·`propID`·choice 수·`(kind, Max)` 해시 대조, clamp/0-fill **금지**, EOF·범위 초과·미소비 잔여 바이트 시 스키마 불일치 진단 | 미수행 (1회 정확 재현) |

#### 핵심 불변식 (Invariants)
1. **분포와 해석의 분리:** `size` 램프와 경계값 편향은 `Check` 모드에서 raw choice를 뽑는 **확률 분포만** 바꾸며, `Tape -> Go 값` 해석 함수에는 절대 영향을 주지 않습니다. 따라서 `Replay` 헤더에 `size`를 저장할 필요가 없습니다.
2. **0-Fill 종료 불변식:** 모든 생성기는 전부 `0`인 테이프 입력에서 반드시 유한 스텝 내 종료해야 합니다 (`0`은 항상 정지 비트 또는 기저 케이스). `Filter`는 `0`을 거부할 수 있으므로 재시도 상한 초과 시 반드시 `Discard` 처리합니다.
3. **고정/가변 길이 프레임 규약:**
   - 가변 길이 시퀀스(`SliceOf`, `MapOf`, `stateful` 스텝 루프)는 **`maxLen`에 도달한 경우에도 반드시 종료(stop) 비트를 기록**합니다. 그래야 중간 `SpanElement`를 삭제했을 때 뒤따르는 choice가 다음 continue 비트로 오해석되지 않습니다.
   - `minLen == maxLen`인 고정 길이만 continue 비트를 생략합니다.
   - 속성 실패로 조기 종료(early abort)한 경우 미실행 영역의 stop 비트까지 요구하지 않습니다.
4. **생성기 내부 제약 (`homun/gen` 공개 경로):** `homun` 루트 패키지는 `Gen[T]` 생성을 위한 제한된 프리미티브 API(`homun.MakeGen[T](func(*homun.Source) T)`)를 공개하여 `homun/gen`과 사용자 커스텀 생성기가 `internal/tape`에 직접 의존하지 않고도 원시 선택과 스팬을 기록할 수 있게 합니다. 생성기 내부(`Custom` 포함)에서는 `Draw`와 `Assume`만 허용하며 `Fatalf`/`Cleanup`/`Label`은 속성 본문에서만 유효합니다.

### 4.2 `internal/tape` 자료구조

```go
package tape

type SpanKind uint8

const (
	SpanLabel   SpanKind = iota // Draw 라벨 및 출력 경계
	SpanElement                 // 삭제 가능한 형제 단위 (슬라이스 원소, 맵 엔트리, stateful 스텝)
)

type Choice struct {
	Value uint64 // 0에 가까울수록 단순한 정규화 rank
	Max   uint64 // 허용 상한 [0, Max]
}

type Span struct {
	Start  int
	End    int // exclusive
	Parent int // -1이면 루트
	Kind   SpanKind
	Label  string
}

type Outcome uint8

const (
	OutcomePass           Outcome = iota
	OutcomeFail                   // 속성 실패 또는 패닉
	OutcomeDiscard                // Assume / Filter 상한 / draw·할당 상한 초과
	OutcomeOverrun                // Replay/축소 중 EOF 또는 범위 불일치
	OutcomeSchemaMismatch         // Replay 헤더/해시 불일치
)
```

#### 단순성 순서 (Simplicity Ordering)
- **부호 있는 정수 `IntRange(min, max)`:**
  - `min <= 0 <= max`인 경우 비대칭 범위를 포함한 일반화 ZigZag 매핑(예: `[-1, 3]` → `0, 1, -1, 2, 3`)으로 `Value == 0`이 항상 `0`에 대응.
  - `min > 0`이면 `min`이 `0`에 대응, `max < 0`이면 `max`가 `0`에 대응.
  - `Max + 1` 오버플로(`math.MaxUint64`)를 별도 분기로 처리.
- **문자열:** 길이 `0` 우선, 문자 rank `0..25`는 `'a'..'z'`, 이후 숫자/ASCII/유니코드 순.
- **포인터 `PtrOrNil`:** `0 -> nil`, `1 -> non-nil`.
- **스팬 기록 책임:** `Map`/`FlatMap`은 스팬을 추가 기록하지 않습니다. 스팬은 `Draw`, 가변 길이 컬렉션(`SpanElement`), `stateful` 스텝 루프만 기록합니다.

### 4.3 공개 API (`package homun`)

```go
package homun

import "testing"

// Gen[T]는 구체 제네릭 타입입니다.
// 규칙: 변환(Map, FlatMap, Filter)은 메서드, 구성(SliceOf, PtrOrNil 등)은 gen.* 자유 함수.
type Gen[T any] struct {
	draw func(s *Source) T
}

func (g Gen[T]) Map[U any](fn func(T) U) Gen[U]
func (g Gen[T]) FlatMap[U any](fn func(T) Gen[U]) Gen[U]
func (g Gen[T]) Filter(pred func(T) bool) Gen[T]

func Custom[T any](fn func(s *Source) T) Gen[T]

// T는 속성 테스트 실행 컨텍스트입니다.
// 콜백 인자 이름을 `t`로 써서 바깥 `*testing.T`를 섀도잉(실수 호출 방지)합니다.
// 주의: `testing.TB`를 임베딩하지 않아 Setenv/Parallel/TempDir 등의 누수를 원천 차단합니다.
type T struct { /* unexported */ }

// [Go 1.27 Generic Method] 타입 추론으로 타입 인자 생략 가능
func (t *T) Draw[V any](label string, g Gen[V]) V

// 격리된 테스트 메서드 집합 (testify assert/require의 TestingT 호환)
func (t *T) Assume(cond bool) // false 시 현재 입력 기각(Discard)
func (t *T) Label(name string)
func (t *T) Helper()
func (t *T) Name() string
func (t *T) Log(args ...any)
func (t *T) Logf(format string, args ...any)
func (t *T) Error(args ...any)
func (t *T) Errorf(format string, args ...any)
func (t *T) Fail()
func (t *T) Failed() bool
func (t *T) Fatal(args ...any)
func (t *T) Fatalf(format string, args ...any)
func (t *T) FailNow()
func (t *T) Skip(args ...any)    // Assume(false)와 동일 (이미 Fail 상태면 실패 보존)
func (t *T) Skipf(format string, args ...any)
func (t *T) SkipNow()
func (t *T) Cleanup(fn func())

// TB는 레거시 `func helper(tb testing.TB)` 연동을 위한 명시적 opt-in 어댑터입니다.
// Fatal*은 homun으로 라우팅, Setenv/Chdir은 명확한 메시지로 panic, Context()는 반복 단위 컨텍스트 반환.
func (t *T) TB() testing.TB

// 러너 API
func Check(t *testing.T, prop func(t *T), opts ...Option)
func Fuzz(f *testing.F, prop func(t *T), opts ...Option)
func Replay(t *testing.T, encoded string, prop func(t *T), opts ...Option)
```

> **실행 격리 및 `testing.T` 규칙:**
> - 속성 실행은 별도 고루틴을 띄우지 않고 **동일 고루틴에서 센티널 panic + `recover()`**로 `FailNow`/`SkipNow`/`Assume`을 제어합니다(`testing/synctest` 버블과 충돌 방지).
> - `defer`의 정상 종료 플래그로 `runtime.Goexit()`(바깥 `*testing.T.Fatal` 오남용 등)을 감지해 명확한 진단을 남깁니다. 단, 동일 고루틴에서 `runtime.Goexit()`은 복구해 축소 루프로 복귀할 수 없으므로 **바깥 `*testing.T.Fatal` 직접 호출은 축소 미지원**으로 명문화합니다(`t` 섀도잉으로 실수를 예방).
> - `t.Cleanup` 오류는 원본 실패 원인과 분리해 보존하며, 실제 바깥 `*testing.T`에 대한 실패 보고는 축소가 끝난 마지막에 단 1회만 수행합니다.
> - **환경변수 우선 제어:** `go test ./... -homun.seed=1`은 `homun`을 import하지 않는 패키지에서 플래그 에러를 유발하므로, `HOMUN_SEED`, `HOMUN_REPLAY`, `HOMUN_CHECKS`, `HOMUN_MAX_SHRINKS`, `HOMUN_SAVE_CORPUS=1`, `HOMUN_SHRINK=any` 환경변수를 1차 제어 수단으로 제공합니다.

### 4.4 통합 Shortlex 축소 엔진 (Unified Shrinker)

일반 PBT와 `stateful.Run`이 공유하는 단일 축소 파이프라인입니다.

#### 엄격한 비교 순서 (Shortlex) & 수렴 보장
- 모든 채택된 후보는 재실행 후 **실제로 소비된 canonical `(Choices, Spans)` 프리픽스**로 정규화됩니다.
- 채택 조건: `OutcomeFail` + 실패 시그니처 일치(기본) + **strict shortlex 감소** `(len(Choices), lexicographic(Choices[i].Value))`.
- 매 채택마다 shortlex가 엄격 감소하므로 **축소 그래프는 무순환(DAG)이며 유한 스텝 내 반드시 종료**합니다.

#### 축소 패스 (Fixpoint Loop + 공통 예산)
모든 패스는 공통 예산(`MaxShrinkRuns`, `MaxCandidates`, `ShrinkTimeout`)과 bounded dedup 캐시(정규화된 선택열 전체 해시 + 충돌 확인)를 공유합니다. 축소 재생 중 EOF/범위 초과는 `OutcomeOverrun`으로 기각합니다.

1. **Pass 1 — 형제 `SpanElement` 청크 삭제 (`ddmin`, 최악 $O(n^2)$):** 동일 부모 아래 연속된 `SpanElement` 청크를 2분할 → 4분할 → ... → 1개 단위로 삭제 시도.
2. **Pass 2 — 인접 형제 쌍 삭제 (`k=2` Pairwise Deletion):** `SpanElement[i:i+2]` 상쇄 쌍(예: `Push+Pop`, `Put+Delete`, `Acquire+Release`)을 동시 삭제 시도.
3. **Pass 3 — 개별 Choice 값 축소:** 각 `Choice.Value`를 `0` → 이진 탐색(`v/2`, `v - (v-lo)/2`) → `v-1`로 축소. *(비단조 오라클 대응: 마지막 무변화 순회에서 단일 삭제·인접쌍·정의한 값 이웃 `v-1`까지 전부 확인했을 때만 `Converged` 표기)*
4. **Pass 4 (Phase 2) — 동일 값 Choice 연동 낮추기:** 같은 값을 가진 복수 choice(예: 키 충돌을 유발하는 두 선택)를 동시에 낮추는 패스.
5. **Fixpoint 반복:** Pass 1~4 중 어느 하나라도 canonical tape를 줄이면 외부 루프를 재진입합니다.

#### 축소 종료 상태 및 실패 시그니처 정책
- 종료 상태 3분류: `Converged`(정의된 이웃에 대한 지역 최소 달성), `BudgetExhausted`(예산/시간 소진), `Flaky`(채택된 반례가 즉시 재현 실패).
- **기본 동일 실패 유지 (Q4 합의):**
  - 실패 시그니처 = `명시적 FailureID` 우선, 없으면 `(실패 종류 + 사용자 호출 위치 file:line + panic 타입)`. 동적 메시지 텍스트는 제외합니다.
  - 축소 중 **다른 시그니처의 더 작은 실패**를 만나면 버리지 않고 가장 작은 1건을 보관했다가 `"also found"` 섹션에 재현 문자열과 함께 병기합니다(남은 예산으로 추가 축소 가능).
  - `HOMUN_SHRINK=any` / `WithShrinkAnyFailure()`는 opt-in으로 제공합니다.

#### 직렬화 및 캐시 정책 (Q3 합의)
- **한 줄 재현 문자열 (`HOMUN_REPLAY`):** `v1:<propHash>:<count>:<schemaHash>:<varint-hex>` 포맷. `(kind, Max)` 시퀀스 해시를 헤더에 담아 문자열 비대화 없이 엄격 `Replay` 시 스키마 변경을 탐지합니다.
- **소스 트리 읽기 전용 기본값:** 기본 실행에서는 레포지토리 파일을 수정하지 않으며, 실패 시 항상 한 줄 재현 명령을 출력합니다.
  - 로컬 워크플로 개선(Phase 2+): 마지막 실패 캐시를 소스 트리 밖(`os.UserCacheDir()/homun/`)에 best-effort로 저장·우선 재실행합니다(쓰기 실패 및 `CI` 환경에서는 조용히 무시, stale 항목은 로그 1줄 후 스킵).
  - 영구 회귀 코퍼스 저장은 `HOMUN_SAVE_CORPUS=1` 명시 시에만 `testdata/homun/`에 원자적으로 기록하며, 회귀 실행 예산은 신규 탐색 예산(`WithChecks`)과 분리합니다.

---

## 5. 표준 생성기 레이어 (`homun/gen`)

`github.com/ironpark/homun/gen`은 `homun.MakeGen` / `homun.Source` 프리미티브만 사용해 리플렉션 제로 생성기를 제공합니다.

| 단계 | 카테고리 | 제공 API |
| :--- | :--- | :--- |
| **Phase 1 (MVP)** | 원시 숫자 | `Bool()`, `IntRange[N](min, max)`, `UintRange[N](min, max)`, `FloatRange[F](min, max)` *(기본 유한값, `WithSpecialFloats` opt-in)* |
| **Phase 1 (MVP)** | 문자 / 문자열 | `Rune()`, `ASCII()`, `String()`, `StringAlphaNum(min, max)`, `StringUTF8(min, max)`, `Bytes(min, max)` |
| **Phase 1 (MVP)** | 컬렉션 / 포인터 | `SliceOf(elem, min, max)`, `UniqueSliceOf(elem, min, max)`, `MapOf(k, v, min, max)`, `PtrOrNil(nilProb, elem)` |
| **Phase 1 (MVP)** | 조합자 / 표준 | `Const(v)`, `OneOf(vals...)`, `OneOfGen(gens...)`, `Weighted(w...)`, `UUIDv4()` |
| **Phase 4** | 확장 생성기 | `StringRegex(pattern)` (`internal/regexgen`), `UUIDv7()`, `Time(min, max)`, `Duration(min, max)` |

---

## 6. 상태 머신 및 병렬 선형성 검증 (`homun/stateful`, `internal/linearize`)

### 6.1 SUT 실행과 모델 전이의 분리 (`Action` / `Observation`)

순차 실행과 병렬 선형성 탐색을 단일 명세로 통합하기 위해, SUT 호출과 모델 검증을 분리합니다.

```go
package stateful

import (
	"fmt"
	"testing"

	"github.com/ironpark/homun"
)

// Observation은 SUT 호출이 반환한 불변 결과 스냅샷과 모델 검증 로직을 담습니다.
type Observation[M any] interface {
	fmt.Stringer         // 반환값 포함 타임라인/오류 출력용 (예: "Get(\"a\") -> (42, true)")
	Step(m *M) error     // 순차는 그대로, 병렬은 CloneModel 사본에 반복 적용 (nil == 합법 전이)
}

// Observe는 수작성 테스트에서 액션당 타입을 1개로 유지하기 위한 경량 어댑터입니다.
func Observe[M any](desc string, step func(m *M) error) Observation[M]

// Action은 단일 상태 전이 명령입니다.
type Action[S any, M any] interface {
	fmt.Stringer
	Pre(m M) bool                 // 읽기 전용 사전 조건
	Invoke(sut S) Observation[M]  // SUT만 실행 (모델 접근 금지)
}

// ActionSpec은 고정된 액션 종류 목록에 등록하는 명세입니다.
// 프레임워크가 액션 종류 인덱스를 고정 목록에서 선택하므로, 앞 스텝 삭제 시 뒤 스텝의 액션 종류가 밀리지 않습니다.
type ActionSpec[S any, M any] struct {
	Name   string
	Weight int
	Gen    func(m M) homun.Gen[Action[S, M]]
}

type Config[S any, M any] struct {
	MaxSteps       int
	NewSUT         func() S
	CloseSUT       func(S)               // 선택: 매 시도 종료 시 리소스 정리
	NewModel       func() M
	CloneModel     func(M) M             // RunParallel 시 필수 (분기별 깊은 복제)
	EqualModel     func(a, b M) bool     // 선택: 선형화 탐색 캐시 동등성 비교 (미제공 시 캐시 비활성)
	HashModel      func(M) uint64        // 선택: EqualModel과 함께 버킷 키로 사용
	UseSyncTest    bool                  // true 시 RunParallel을 Go 1.27 testing/synctest 버블에서 실행
	Actions        []ActionSpec[S, M]
	CheckInvariant func(sut S, m M) error // 선택: 순차 매 스텝 / 병렬 정지 시점 전역 불변식
}

func Run[S any, M any](t *testing.T, cfg Config[S, M], opts ...homun.Option)
func RunParallel[S any, M any](t *testing.T, workers int, cfg Config[S, M], opts ...homun.Option)
```

#### 엄격한 인터페이스 계약 (Contract)
- **`Observation` 불변성:** `Invoke`는 반환값의 슬라이스/맵/포인터를 경계에서 스냅샷해야 합니다.
- **`Step(m *M) error` 순수성:** 전달된 `*m`만 수정하며 절대 `sut`를 참조하지 않습니다. 도메인 오류(예: `ErrNotFound`)는 `Observation` 내부에 저장하고, `Step`의 `error` 반환은 오직 **명세 불일치(비합법 전이)**만 뜻합니다. `Step`이 에러를 반환하면 해당 `m` 사본은 폐기합니다.
- **모델 패닉 분리:** `Step`/`Pre` 내부 패닉은 SUT 버그가 아닌 테스트 명세/하네스 오류로 구분해 보고합니다.
- **병렬 `Pre` 의미론:** 병렬 구간에서 생성 시점의 `Pre`는 생성 힌트일 뿐 선형화 탐색의 강제 가지치기 조건으로 쓰지 않습니다(예: 두 워커가 마지막 원소를 동시 `Pop`할 때 빈 큐 반환도 합법 명세에 포함되어야 함).

### 6.2 단일 Choice-Tape 통합 실행 (`stateful.Run`)

`stateful.Run`은 별도 축소 엔진을 두지 않고 `homun.Check` 위의 표준 속성으로 실행됩니다.

```go
// 개념 흐름: 각 스텝이 단일 Choice-Tape의 SpanElement로 기록됨
for steps < maxSteps && drawContinueBit() {
    beginSpan(SpanElement)
    specIdx := drawFixedActionIndex(cfg.Actions) // 고정 ActionSpec 목록에서 선택
    act := draw(cfg.Actions[specIdx].Gen(model))
    if !act.Pre(model) {
        endSpan()
        continue // 후보 기각이 아닌 스텝 skip → 추후 Pass 1 삭제 대상
    }
    obs := act.Invoke(sut)
    if err := obs.Step(&model); err != nil {
        t.Fatalf(...)
    }
    if cfg.CheckInvariant != nil {
        if err := cfg.CheckInvariant(sut, model); err != nil {
            t.Fatalf(...)
        }
    }
    endSpan()
}
```

- **고정 `ActionSpec` 목록의 효과:** 앞선 스텝이 삭제되더라도 뒤 스텝의 액션 종류 choice(`specIdx`)가 다른 액션으로 변질되지 않습니다.
- **축소 일관성:** 코어 Unified Shrinker의 Pass 1(형제 `SpanElement` ddmin) + Pass 2(인접 쌍 삭제) + Pass 3/4(인자 값 및 동일 값 연동 축소)가 그대로 상태 머신 시퀀스를 최소 반례로 압축합니다.

### 6.3 병렬 선형성 검증기 (`RunParallel`, `testing/synctest`, `internal/linearize`)

1. **실행 구조:**
   - **Prefix Phase:** 순차 프리픽스를 실행해 초기 상태를 구성합니다.
   - **Plan Generation:** 프리픽스 종료 시점의 `model`에서 워커별 액션 계획을 미리 생성합니다(병렬 구간 중 워커들이 `*homun.T`나 `model`을 공유하지 않음).
   - **Parallel Phase:** `workers`개 고루틴이 barrier 출발 후 각 액션의 `Invoke(sut)`만 호출하며, 호출 직전/직후에 **공용 `atomic.Int64` 논리 타임스탬프**(`callSeq`, `retSeq`)와 워커 ID·가상 시각을 기록합니다. (`synctest` 가상 시각은 동일 시각 충돌이 발생하므로 `retSeq(A) < callSeq(B)` 논리 간선이 실시간 선행 관계의 진실의 원천입니다.)
   - **Quiescent Invariant Check:** 모든 워커 종료 후 `CheckInvariant`가 설정된 경우, 최종 SUT 상태가 선형화 가능한 최종 모델 상태 중 하나와 일치하는지 검사합니다.
2. **`testing/synctest` 버블 규약 (`UseSyncTest: true`):**
   - `synctest`의 가상 시계는 버블 내 모든 고루틴이 **durably blocked**(버블 내부 채널, `time.Sleep`, `sync.WaitGroup` 등)일 때만 진행합니다(`sync.Mutex` 경합, 외부 네트워크 I/O, busy loop는 제외).
   - 후보마다 새 `synctest.Test` 버블 안에서 SUT·타이머·채널을 생성하고, 루트 함수 반환 전 `cancel -> close -> join`으로 모든 자식 고루틴을 종료합니다.
   - `synctest.Test` 중첩 및 내부 `t.Run`/`t.Parallel`/`t.Deadline`은 금지되며, 실제 벽시계 타임아웃은 버블 밖에서 관리합니다.
3. **선형화 가능성 탐색 (`internal/linearize`):**
   - Wing & Gong / Porcupine 백트래킹 알고리즘으로 `retSeq(A) < callSeq(B)` 부분 순서를 보존하며 모든 `obs.Step(&clonedModel) == nil`을 만족하는 직렬 순서 존재 여부를 탐색합니다.
   - **완료 집합 표현:** 64개 초과 연산에 대비한 가변 비트셋(`[]uint64`) 사용.
   - **캐시 정확성:** `EqualModel`이 제공된 경우에만 `(completedBitset, modelHash)` 버킷 + `EqualModel` 동등성 확인으로 캐싱하며, `EqualModel == nil`이면 캐시를 끕니다.
   - **결과 3분류:** `Linearizable` / `NonLinearizable` / `Unknown`(미완료·패닉 호출 또는 탐색 노드/시간 예산 초과 — `Unknown`은 통과나 위반으로 혼동하지 않고 별도 보고).
4. **병렬 반례 축소 및 진단:**
   - 기록된 히스토리에서 임의 연산만 제거하면 거짓 위반(`Put(x,1)->Get(x)=1`에서 `Put` 삭제)이 생기므로, 병렬 축소는 **항상 새 SUT에서 후보 계획을 재실행·재수집**(경합 재현을 위해 후보당 N회 재시도 예산 배정)합니다.
   - 최초 탐지된 원본 히스토리는 별도 보존해 **"선형성 검사기 판정 재현"**과 **"실제 경합 재발"**을 구분하고, 실패 시 콘솔 **ASCII 타임라인**으로 출력합니다.

---

## 7. 정적 코드 생성기 (`cmd/homun`)

Phase 4에 별도 모듈 `cmd/homun/go.mod`로 구현하며 `golang.org/x/tools/go/packages`와 `go/types`를 사용해 리플렉션 제로 코드를 생성합니다.

### 7.1 CLI 명령 체계 및 출력 정책

```text
homun gen [flags]
  -type=TypeA,TypeB          도메인 구조체 생성기(Gens 구조체) 생성
  -stateful=IfaceA,IfaceB    인터페이스 기반 상태 머신 스위트 생성
  -out=<filename>            출력 파일 경로 (기본값: <source>_homun_test.go)
  -pkg=<pkgname>             출력 패키지명 (크로스 패키지 공유 시 `<pkg>test` 서브패키지 권장)
  -check                     CI용 드리프트 검사 (생성 결과가 기존 파일과 다르면 exit 1)
```

- **Production Zero-Leak:** 기본 출력은 `*_homun_test.go`입니다. `-out`이 `_test.go`로 끝나지 않을 때만 일반 `.go` 파일로 생성하며, 크로스 패키지 테스트 공유는 `ordertest` 같은 전용 테스트 헬퍼 서브패키지(`net/http/httptest` 관용)를 1급 패턴으로 문서화합니다.
- **버전 호환 가드:** 생성 파일 상단에 `var _ = homun.CodegenV1`을 포함해 생성기와 런타임 간 버전 스큐를 컴파일 타임에 차단합니다.
- **명시적 미지원 에러:** v1에서 미지원하는 형태(제네릭 인터페이스, 가변 인자, 함수/채널/`io.Reader` 파라미터, 핸들 반환 `Begin() Tx`)는 조용히 깨진 코드를 만들지 않고 생성 시 명확한 에러를 반환합니다.

### 7.2 도메인 구조체 생성기 (`homun gen -type=...`)

- **v1 태그 문법 (`homun:"..."`):** 쉼표 충돌을 피하기 위해 v1은 최소 안정 키만 지원합니다: `min`, `max`, `min_len`, `max_len`, `custom=<fn>`, `-`(제외). (복잡한 `regex`, `oneof`, 필드 간 제약은 Go 코드로 직접 `Gens` 필드를 덮어쓰는 것이 훨씬 안전하고 읽기 쉬움)
- **구조체 기반 `Gens` 패턴 (N개 `WithX` 메서드 대체):**
  ```go
  // 생성 코드 (order_homun_test.go)
  type OrderGens struct {
      ID       homun.Gen[uuid.UUID]
      UserTier homun.Gen[Tier]
      Items    homun.Gen[[]Item]
      Coupon   homun.Gen[*int64]
  }

  func DefaultOrderGens() OrderGens {
      return OrderGens{
          ID:       gen.UUIDv4(),
          UserTier: gen.OneOf[Tier]("FREE", "PRO", "ENTERPRISE"), // named type 명시 인스턴스화
          Items:    gen.SliceOf(DefaultItemGens().Gen(), 1, 10),
          Coupon:   gen.PtrOrNil(0.7, gen.IntRange[int64](500, 10000)),
      }
  }

  func (g OrderGens) Gen() homun.Gen[Order] { ... }
  ```
  사용자는 필드 하나만 바꿀 때 `og := DefaultOrderGens(); og.UserTier = gen.Const[Tier]("ENTERPRISE")`처럼 직관적으로 조합합니다.

### 7.3 인터페이스 기반 상태 머신 생성기 (`homun gen -stateful=...`)

- **메서드 단위 Args 구조체 & 빌더 훅:** 파라미터 이름 충돌과 상관 인자(`Transfer(from, to, amount)`) 한계를 피하기 위해 메서드별 `PutArgs` 구조체와 `WithPutArgs(func(M) homun.Gen[PutArgs])`, `PrePut(func(M, PutArgs) bool)` 빌더 메서드를 생성합니다(오타가 조용히 무시되는 선택적 `Pre*` 런타임 타입 단언 제거).
- **분리된 `Observation` 생성:** 각 메서드마다 불변 인자·반환값·도메인 오류를 캡처하는 `PutObservation[M]`을 생성하고, `Step(m *M) error`가 사용자의 `ModelPut(m *M, args PutArgs, gotErr error) error`를 호출합니다.
- 첫 파라미터가 `context.Context`인 메서드는 자동 감지해 생성 대상에서 제외하고 실행 시 컨텍스트를 주입합니다.

---

## 8. 검증 및 정확성 보증 전략

셀프 호스팅 테스트만으로는 프레임워크의 버그가 스스로를 은폐할 수 있으므로, **독립적인 순수 Go 오라클**을 최우선 검증 축으로 삼습니다.

| 검증 계층 | 대상 | 방법 (의존성 / 격리) |
| :--- | :--- | :--- |
| **1. 순수 Go 완전열거 오라클** *(homun 미사용)* | `internal/tape` 축소기, `internal/linearize` 검사기 | ① 길이 ≤ 4, `Max` ≤ 3 소형 테이프 전수 열거 → 지역 최소성 단언 + 전역 shortlex 대비 격차 측정<br/>② 연산 ≤ 7개(`7! = 5040`) 소형 히스토리 전체 실시간 순서 보존 순열 대조 + 상수 해시·동일 타임스탬프·`Unknown`·`maxLen` 삭제·비단조 오라클·예산 0/1 고정 회귀 테스트 |
| **2. 차등 테스트 (Differential)** | `internal/linearize` | 별도 중첩 모듈 `internal/difftest/go.mod`에서 `anishathalye/porcupine`과 대규모 무작위 히스토리 결과 교차 검증 (`Unknown`은 별도 집계) |
| **3. 셀프 호스팅 메타 속성 테스트** | 통합 축소기 (`stateful` 포함) | ① `Converged` 시 테이프 수준 1-/2-minimality 100% 단언, `BudgetExhausted` 시 실패 보존·예산 상한 단언<br/>② 상태 의존 인덱스 선택을 포함한 합성 오라클에서 의미 수준 minimality 비율 계측 |
| **4. Go 릴리스 가드 테스트** | `*homun.T.TB()` | 테스트 코드에서 `reflect`로 `testing.TB` 메서드 집합을 검사해 Go 버전 업그레이드 시 신규 메서드 누락을 CI에서 즉시 탐지 |

> **TLA+ 위치:** v1의 필수 DoD나 CI 게이트에는 포함하지 않습니다(선택적 참고 명세로 보류).

---

## 9. 단계별 구현 로드맵

런타임 API와 병렬 `Action`/`Observation` 계약을 실전 검증한 뒤 코드 생성기로 고정하기 위해 **RunParallel 프로토타입을 `cmd/homun`보다 선행**합니다.

```mermaid
flowchart LR
    P0["Phase 0<br/>Go 1.27 세팅<br/>(완료)"] --> P1["Phase 1 (MVP)<br/>3-Mode Choice-Tape<br/>Gen[T], *homun.T<br/>기본 gen/* + 오라클"]
    P1 --> P2["Phase 2<br/>stateful.Run 통합<br/>Action/Observation<br/>수작성 60줄 KV 데모"]
    P2 --> P3["Phase 3<br/>RunParallel + synctest<br/>linearize + 완전열거<br/>+ porcupine 차등"]
    P3 --> P4["Phase 4<br/>cmd/homun/go.mod<br/>-type / -stateful<br/>StringRegex + 캐시"]
```

| 단계 | 주요 산출물 | 완료 기준 (Definition of Done) |
| :--- | :--- | :--- |
| **Phase 1: Core PBT MVP** | `internal/tape` (3모드 + Unified Shortlex Shrinker + Replay 헤더), `homun` (`Gen[T]`, `*homun.T`, `TB()`, `Check`, `Fuzz`, `Replay`), `homun/gen` MVP 생성기 | Go 1.27 제네릭 메서드 컴파일·실행, 소형 테이프 완전열거 오라클 통과, `go test -fuzz` 연동 통과, `rapid` 대비 동일 속성 10개 축소 결과 벤치마크 비교, `go list -deps` 외부 의존성 0개 |
| **Phase 2: Stateful (단일 테이프 통합)** | `homun/stateful` (`Action`, `Observation`, `Observe`, `ActionSpec`, `Run`), `internal/tape` Pass 4(동일 값 연동 축소), `UserCacheDir` 로컬 실패 캐시 | **codegen 없이 60줄 안팎**으로 툼스톤 KV 상태 머신 테스트 작성 및 37단계 → 4단계 축소 통과, 테이프 수준 1-/2-minimality 메타 테스트 통과, `-race` 클린 |
| **Phase 3: RunParallel & Linearizability** | `internal/linearize`, `stateful.RunParallel` (`UseSyncTest` 포함, ASCII 타임라인), `internal/difftest` (`porcupine` 차등) | 락 누락 동시성 버그 자동 탐지·축소, 7연산 완전열거 오라클 + `porcupine` 차등 테스트 통과, `synctest` 버블 TTL 캐시 테스트 통과 |
| **Phase 4: `cmd/homun` 코드 생성기 & 완성도** | `cmd/homun/go.mod` (`-type`, `-stateful`, `-check`, `OrderGens`, `With<Method>Args`), `internal/regexgen`, `gen.Time`/`Duration`/`UUIDv7`, `HOMUN_SAVE_CORPUS=1` | Order 도메인 & KVStore 인터페이스 `go generate` 골든 테스트 통과, 프로덕션 빌드 무의존성 및 루트 `go.mod` 0 의존성 유지 확인 |

---

## 10. 확정된 설계 결정 (ADR 요약)

`fable`, `astra`와의 2차 설계 토론을 거쳐 모든 핵심 쟁점을 다음과 같이 확정했습니다.

| 항목 | 확정 결정 | 핵심 근거 |
| :--- | :--- | :--- |
| **축소기 아키텍처** | **단일 Choice-Tape 통합 축소기** (`stateful/shrink.go` 미도입) + 고정 `ActionSpec` 목록 | `stateful`도 `Replay`/코퍼스/`Fuzz`/단일 예산 공유; 고정 액션 목록으로 앞 스텝 삭제 시 액션 종류 변질 방지 |
| **상태 머신 인터페이스** | `Action.Invoke(S) Observation[M]` + `Observation.Step(m *M) error` + `Observe` 어댑터 | 순차 에르고노믹스(map in-place 갱신, 상세 에러)와 병렬 선형화(불변 관측 + `CloneModel` 반복 적용) 동시 충족 |
| **Q1. 컨텍스트 타입** | **`*homun.T`** (`testing.TB` 비임베딩 + 명시적 `t.TB()` opt-in 어댑터) | 콜백 `t` 섀도잉으로 바깥 `testing.T.Fatal` 오용 방지, testify 호환 유지, `Setenv`/`Parallel`/`TempDir` 누수 원천 차단 |
| **Q2. 모듈 분리** | Phase 1~3 단일 `go.mod`(0 의존성), **Phase 4에 `cmd/homun/go.mod` 분리** | 소비자 `go.mod`/`go.sum` MVS 오염 원천 차단 + `homun.CodegenV1` 호환 가드 |
| **Q3. 코퍼스 기본값** | **소스 트리 기본 읽기 전용** + `HOMUN_SAVE_CORPUS=1` opt-in + Phase 2+ `UserCacheDir` 자동 캐시 | git 노이즈/CI 불일치 방지와 "수정 후 직전 반례 우선 재실행" 워크플로 동시 달성 |
| **Q4. 축소 실패 유지** | **기본 동일 실패 시그니처 유지** (`HOMUN_SHRINK=any` opt-in) + 더 작은 타 시그니처 1건 `"also found"` 병기 | 원래 회귀 버그 유실 방지 + 우연히 발견된 더 단순한 다른 버그도 놓치지 않음 |
| **검증 전략** | **순수 Go 완전열거 오라클 + 격리 `porcupine` 차등 테스트 + 메타 테스트** (TLA+는 v1 비필수) | 셀프 호스팅 맹점 제거, 모델-코드 괴리 없이 실제 Go 구현체 직접 검증 |
