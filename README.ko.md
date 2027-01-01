![homun](docs/assets/banner.webp)

[![CI](https://github.com/ironpark/homun/actions/workflows/ci.yml/badge.svg)](https://github.com/ironpark/homun/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/ironpark/homun.svg)](https://pkg.go.dev/github.com/ironpark/homun)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

[English](README.md) | 한국어 | [日本語](README.ja.md) | [简体中文](README.zh-CN.md)

**Go 1.27+ 속성 기반(PBT)·상태 기반(Stateful)·선형화(Linearizability)·결정론적 시뮬레이션(DST) 테스팅 프레임워크 — 생성·축소 무리플렉션, 100% Go 표준 라이브러리 런타임.**

`homun`은 속성 기반 테스트, 병렬 선형화 검증, 결정론적 네트워크·HTTP·디스크·가상 시계 시뮬레이션을 단일 Choice-Tape 엔진으로 통합합니다 — 2단계 shortlex 축소, 엄격한 `v1:` 리플레이, 정적 코드 생성(`homun gen`), GPU 시각화 인스펙터(`homun ui`)까지 한 번에 제공합니다.

> **`homun`이 처음이신가요?** **[단계별 실전 튜토리얼](docs/TUTORIAL.ko.md)**([English Tutorial](docs/TUTORIAL.md))부터 살펴보거나, 아래 예제를 `go test -v -race ./examples/...`로 바로 실행해 보세요.

![homun이 병렬 테스트에서 오래된 값을 읽는 오류를 찾습니다. 속성 테스트에서는 [157, 178]을 최소 반례 [100]으로 줄이고 Choice-Tape로 실패를 재현합니다.](docs/assets/homun.svg)

| 문서 / 예제 | 주요 내용 |
| --- | --- |
| **[단계별 튜토리얼](docs/TUTORIAL.ko.md)** ([EN](docs/TUTORIAL.md)) | 7장 구성 실전 가이드: PBT → 생성기 조합 → `Cover`/통계 → 퍼징·코퍼스 → Stateful → 병렬 선형화 & `synctest` → `homun gen` |
| **[기본 PBT & 퍼징 예제](examples/basic/basic_test.go)** | `homun.Check`, 정규식·재귀·표준 타입 생성기, `t.Cover` & `WithStats`, 축소 시연, `homun.Fuzz` |
| **[Stateful & 병렬 선형화 예제](examples/stateful/)** | 순차 `stateful.Run`, Call/Step 규칙, 병렬 `RunParallel` 선형화, `UseSyncTest`, [실전 레시피](examples/stateful/recipes_test.go) |
| **[실전 엔드-투-엔드 예제](examples/e2e/)** | 7개 풀스택 예제: [WAL KV](examples/e2e/wal_kv_e2e_test.go), [HTTP 세션 게이트웨이](examples/e2e/http_session_server_e2e_test.go), [Mini-Raft 리스 DST](examples/e2e/dst_leader_lease_kv_e2e_test.go), [크래시 일관성 Disk WAL](examples/e2e/dst_wal_disk_e2e_test.go), [DST+Disk+선형화 번들](examples/e2e/dst_linearize_bundle_e2e_test.go), [실제 `net/http` Transport DST](examples/e2e/dst_http_transport_e2e_test.go), [노드별 Clock 리스 DST](examples/e2e/dst_clock_lease_e2e_test.go) |
| **[정적 코드 생성 예제](examples/codegen/)** | 프로덕션 무수정 구조체(제네릭·재귀·stdlib 도메인 타입) 및 상태 인터페이스(`ArgsGens`, strict/혼합 `spec.Bundle`) — `homun/spec` 기반 |
| **[아키텍처 설계 문서](docs/DESIGN.md)** | [코어 & Choice-Tape](docs/DESIGN.md) · [생성기 & 타깃팅](docs/GENERATORS.md) · [Stateful & 선형화](docs/STATEFUL.md) · [DST (`sim`)](docs/DST.md) · [제어 동시성 (`sched`)](docs/SCHED.md) · [CLI & 코드젠](docs/CODEGEN.md) · [CI·야간 탐색 가이드](docs/CI.md) · [다언어 확장 Draft RFC](docs/POLYGLOT_DRAFT.md) |
| **[축소 품질 벤치마크](bench/shrinking/REPORT.md)** | `rapid v1.3.0` 대비: [jlink/shrinking-challenge](bench/shrinking/REPORT.md)(**99.5%**) · [Hypothesis 품질 스위트](bench/shrinking/REPORT-quality.md)(**100.0%**) |
| **[AI 에이전트 스킬](.agents/skills/homun/SKILL.md)** | 공용 Agent Skills (`agy`·Codex·Claude Code): `npx skills add ironpark/homun` |
| **[변경 이력 (CHANGELOG)](CHANGELOG.md)** | 버전별 변경 사항 및 Choice-Tape 스키마 호환성 안내 |

---

## 주요 특징

### 코어 엔진 & 지능형 탐색
- **100% Go 표준 라이브러리 런타임**: 루트 `github.com/ironpark/homun`(`gen`, `stateful`, `sim`)은 **외부 의존성 0개**입니다. CLI(`cmd/homun`)는 별도 모듈로 격리되어 `x/tools`나 `ggui`가 `go.mod`에 유입되지 않습니다.
- **Go 1.27+ 인체공학적 API & 무리플렉션 핫패스**: 구체 타입의 제네릭 메서드(`t.Draw("xs", gen.SliceOf(...))`, `g.Map`, `g.FlatMap`, `g.Filter`)를 쓰며 생성·축소 경로에서 런타임 리플렉션을 사용하지 않습니다.
- **통합 Choice-Tape 축소 & 엄격 리플레이**: 단일 2단계 shortlex 축소기가 스칼라·재귀·차등·상태·병렬·DST 테스트 전체에 일관 동작하며, 결정론적 `v1:` 리플레이 토큰, 로컬 실패 캐시, `testdata/homun/` 회귀 코퍼스를 지원합니다.
- **깊은 버그 자동 탐색 모드**:
  - **멀티코어**: 병렬 워커 수에 관계없이 동일한 결과를 보장하는 `WithWorkers` / `HOMUN_WORKERS` 및 다중 버그 수집 `WithMaxFailures`.
  - **Swarm·커버리지·CmpLog 유도 탐색**: `WithSwarm()`(시도별 분기 서브셋), `WithCoverageGuided()`(실시간 `testing.Coverage()` / `inject/cov` 블록·엣지 커버리지 + Redqueen `CmpLog` 피연산자 역추적 + 구조/라벨 신규성 + `SpliceTape` 교차), `homun explore -mode=adaptive`(UCB1 적응형 전략 스케줄러)로 매직 상수와 깊은 분기를 자동 돌파합니다.
  - **타깃·차등·퍼징**: `t.Target`/`t.TargetNamed` 힐클라이밍, `homun.CheckDiff` 경로 단위 구조적 diff, 네이티브 `homun.Fuzz`(`testing.F`) 연동.

### 상태 기반 & 병렬 선형화 검증
- **규칙 한 번 작성으로 순차·병렬 모두 검증**: `stateful.StaticRule`, `Rule`, `BundleRule`(`Bundle[T]` 동적 핸들 풀, `ObserveIndeterminate` 모호한 타임아웃)로 Call/Step 명세를 작성합니다.
- **내장 일관성 모델 검사기**: `stateful.RunParallel`과 `stateful.History`가 선형화(Linearizable)·순차(Sequential)·인과(Causal, `CallWithDeps`/`RecordWithDeps`) 일관성을 `BestPrefix`/`Blocked` 실패 진단, `FinalSnapshot` 크래시 검증, `UseSyncTest` 가상 시간 버블과 함께 검증합니다.

### 풀스택 결정론적 시뮬레이션 (`homun/sim`)
Go 1.27 `testing/synctest` 버블 안에서 다중 노드 분산 시스템을 밀리초 단위로 시뮬레이션하고 축소·재현합니다:
- **네트워크 (`sim.Network[M]`)**: 정지점 봉인 기반 메시지 라우팅 — 비대칭 단절, 지연, 드롭, 재정렬, 복제, 노드 크래시/재시작 (`sim.Actions`), 장애 복구 후 수렴 검증 (`sim.HealAndConverge`).
- **TCP / HTTP (`sim.Transport`)**: 표준 `net.Listener`, `net.Conn`(half-close·청킹·가상 데드라인·선택적 재전송), `http.Transport.DialContext` — 프로덕션 `net/http` 서버·클라이언트를 수정 없이 DST에 탑재.
- **가상 디스크 (`sim.Disk`)**: `File.Sync`와 `SyncDir`가 분리된 2-평면 CoW 크래시 일관성 파일시스템 — `ArmPowerLoss`, 전수 `CrashStates`, Linux `FsyncClearDirty`, torn write, `ENOSPC` (`sim.DiskActions`).
- **노드별 가상 시계 (`sim.Clock`)**: 노드별 독립 wall + monotonic 시계 — skew, 드리프트 속도(`0.1x–10x`), NTP 앞/뒤 wall 점프, 동적 타이머 재조정 (`sim.ClockActions`).
- **비동기 DST 선형화 (`stateful.History[M]`)**: `RunParallel` 없이도 `Config.Final`에서 중첩 클라이언트 RPC 히스토리를 선형화 검증.

### Zero-Leak 코드 생성 & 시각화 디버깅
- **Production Zero-Leak `homun gen` (`homun/spec`)**: `*_test.go`에서 `github.com/ironpark/homun/spec`으로 프로덕션 파일 수정 없이(태그·`//go:generate` 0개, 컴파일 타임 검증·IDE 리팩토링 지원) 구조체(제네릭·자기/상호 재귀·`spec.Elem`/`spec.NullElem`·`spec.ComplexRange`)와 상태 인터페이스(`ArgsGens`, strict/혼합 `spec.Bundle`)의 `gen_homun_test.go` / `ext_gen_homun_test.go`를 생성합니다. 프로덕션 코드는 `homun`을 전혀 import하지 않습니다.
- **GPU 트레이스 인스펙터 & CI 분석 (`homun ui`)**: 통합 `HOMUN_TRACE_JSON` 번들(`DST Sequence`·클러스터 토폴로지·가상 시간 크로스링크 `Linearize Timeline`·`Disk Trace`·`Concurrency`·`Corpus Explorer`)과 `homun explore` CI 리포트(`homun ui -explore=artifacts/report.json` — 베이스라인 비교·원클릭 트레이스 열기·`-emit-go` 명령)를 `CGO_ENABLED=0` 단일 앱에서 분석합니다. 재사용 가능한 [`.github/actions/explore`](.github/actions/explore/action.yml) GitHub Action([CI 가이드](docs/CI.md))과 바로 연동됩니다.

---

## 축소 품질 벤치마크

동일한 생성기·시드(`1..100`)·기본 축소 예산 기준 실측 비교 (`go1.27.4 darwin/arm64`, `make bench-shrinking`):

| 스위트 | 최적 도달률 (`homun` vs `rapid v1.3.0`) | 전 시드 최적 과제 | 평균 축소 평가 수 | 총 소요 시간 | 리포트 |
| --- | --- | --- | --- | --- | --- |
| **jlink/shrinking-challenge** (13개 × 100시드) | **99.5%** (1293/1300) vs 63.7% | **11/13** vs 4/13 | **109** vs 4,529 | **0.34s** vs 10.91s | [`REPORT.md`](bench/shrinking/REPORT.md) |
| **Hypothesis `test_shrink_quality`** (46개 × 100시드) | **100.0%** (4600/4600) vs 79.4% | **46/46** vs 34/46 | **90** vs 4,340 | **1.75s** vs 39.51s | [`REPORT-quality.md`](bench/shrinking/REPORT-quality.md) |

### 기능 비교 (`homun` vs `rapid v1.3.0`)

| 기능 영역 | `homun` | `rapid v1.3.0` |
| --- | --- | --- |
| **런타임 & Go 버전** | 루트 표준 라이브러리 전용 (`cmd/homun` 분리); Go 1.27+ | 표준 라이브러리 전용; Go 1.23+ |
| **구조체·인터페이스 생성** | Zero-reflection `homun gen` + `homun/spec` (`*_test.go` 선언, 제네릭, 자기/상호 재귀, 상태·`spec.Bundle`) | 런타임 리플렉션 `rapid.Make[T]()` (인터페이스·상태 코드젠 없음) |
| **축소 엔진** | 2단계 Choice-Tape (99.5% / 100.0%, 평균 90~109회) | 비트스트림 (63.7% / 79.4%, 평균 4,340~4,529회) |
| **상태·선형화 테스트** | 순차 `Run`, Call/Step 규칙, `Bundle[T]`, `RunParallel` & DST `History` 선형화 (`BestPrefix`/`Blocked`) | 순차 `StateMachine`; 내장 선형화 검사기 없음 |
| **가상 시간 & DST (`sim`)** | `SyncTest` + `sim.Network`, `sim.Transport` (`net.Conn`/`http`), `sim.Disk`, `sim.Clock` | `rapid.SyncTest` (Go 1.25+); DST 네트워크/디스크/시계 패키지 없음 |
| **유도 탐색 & 멀티코어** | `t.Target`, `WithSwarm`, `WithCoverageGuided`, `t.Cover` (Wilson UCB), `WithWorkers`, `WithMaxFailures` | 미내장 |
| **차등 테스트 (Differential)** | `homun.CheckDiff` / `DiffProperty` (이중 복제 격리, 경로 단위 구조적 diff) | 수동 작성 |
| **퍼징·리플레이·코퍼스·UI** | `homun.Fuzz`, 엄격 `v1:` `Replay`, 로컬 캐시, `homun replay/corpus` & GPU `homun ui` | `rapid.MakeFuzz`, failfile 저장/재현, seed/checks 플래그 |

---

## 요구 사항 및 설치

**Go 1.27+** 이상이 필요합니다.

```bash
# 런타임 라이브러리 (표준 라이브러리 전용)
go get github.com/ironpark/homun

# 선택 사항: 코드 생성·리플레이·코퍼스·GPU 시각화 CLI (`homun gen/replay/corpus/ui`)
go install github.com/ironpark/homun/cmd/homun@latest

# 선택 사항: AI 코딩 에이전트 공용 스킬 설치 (agy, Codex, Claude Code)
npx skills add ironpark/homun
```

---

## 빠른 시작

### 1. 속성 기반 테스트 (Property-Based Testing)

`homun.Check` 콜백의 파라미터를 `t *homun.T`로 선언해 바깥 `*testing.T`를 섀도잉합니다. 각 반복의 실패·로그·`Cleanup`이 격리되어 축소 중에도 안전하게 재실행됩니다.

```go
package mypkg_test

import (
	"slices"
	"testing"

	"github.com/ironpark/homun"
	"github.com/ironpark/homun/gen"
)

func TestSortIdempotent(t *testing.T) {
	homun.Check(t, func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(-1000, 1000), 0, 64))

		sorted := slices.Clone(xs)
		slices.Sort(sorted)

		if !slices.IsSorted(sorted) {
			t.Fatalf("not sorted: %v", sorted)
		}
	})
}
```

### 2. 생성기 조합

API 규칙: **생성/조합자**는 `gen` 패키지의 자유 함수(`gen.SliceOf`, `gen.MapOf`, `gen.PtrOrNil`, `gen.OneOf`, `gen.Weighted`)이고, **변환**은 `homun.Gen[T]`의 제네릭 메서드(`Map`, `FlatMap`, `Filter`)입니다. 구조체처럼 여러 필드를 조합할 때는 `homun.Custom`을 사용합니다.

```go
windowGen := homun.Custom(func(s *homun.Source) TimeWindow {
	return TimeWindow{
		ID:       s.Draw(gen.UUIDv7()).String(),
		Email:    s.Draw(gen.StringRegex(`[a-z]{3,10}@[a-z]{3,8}\.(com|dev)`)),
		Start:    s.Draw(gen.Time(start, end)),
		Duration: s.Draw(gen.Duration(time.Second, 24*time.Hour)),
	}
})
```

### 3. 타깃 속성 기반 테스트 (Targeted PBT, `t.Target`)

버퍼 포화, 좁은 경계 조건, 깊은 상태 큐처럼 순수 무작위 탐색으로 도달하기 어려운 영역을 탐색할 때 최대화할 유한 휴리스틱 점수를 `t.Target(score)`로 전달합니다(최소화는 `-metric`). `homun`은 워밍업 후 적응형 라인 서치와 구조 인식 `Repeat` 변이를 결합한 Choice-Tape 힐클라이밍으로 자동 전환하며, 발견된 실패는 그대로 최소 반례로 축소되고 엄격한 `Replay`를 지원합니다.

```go
homun.Check(t, func(t *homun.T) {
	xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 100), 0, 50))
	sum := 0
	for _, v := range xs {
		sum += v
	}
	t.Target(float64(sum)) // sum 최대화; 다중 지표는 t.TargetNamed("label", score) 사용
	// 불변식 검증...
}, homun.WithChecks(300))
```

상태 기반 테스트에서는 `stateful.Config.AfterStep` (`func(t *homun.T, sut S, m M)`) 훅에서 `t.Target(float64(len(m)))`를 호출해 깊은 상태를 유도할 수 있습니다. `homun.WithNoTargeting()` 또는 `HOMUN_NO_TARGET=1`로 언제든 비활성화할 수 있습니다. 수동 점수 함수 없이도 깊은 상태와 희귀 분기를 자동 탐색하려면 **Swarm Testing** (`homun.WithSwarm()` / `HOMUN_SWARM=1`) 및 **커버리지 유도 Choice-Tape 탐색** (`homun.WithCoverageGuided()` / `HOMUN_COVERAGE_GUIDED=1`, `go test -cover` 실시간 `testing.Coverage()` + 구조/라벨 신규성 + `SpliceTape` 교차)을 활성화할 수 있습니다.

### 4. 차등 테스트 (`homun.CheckDiff`) & 네이티브 Go 퍼징

`Candidate` 구현을 `Reference` 오라클과 비교할 때 이중 복제(`Clone`) 입력 격리와 방향성 실패 ID(`diff:value_mismatch`, `diff:ref_err_only`, `diff:cand_err_only`, `diff:err_mismatch`)를 기본 제공합니다.

```go
homun.CheckDiff(t, homun.DiffSpec[[]byte, Parsed]{
	Gen:       gen.Bytes(0, 64),
	Clone:     slices.Clone[[]byte],
	Reference: parseSlow,
	Candidate: parseFast,
	Equal:     func(ref, cand Parsed) bool { return ref == cand },
})
```

어떤 `homun` 속성(`homun.DiffProperty(spec)` 포함)이든 Go 내장 커버리지 기반 `testing.F` 퍼저에 바로 연결할 수 있습니다. `go test -fuzz=...` 실행 중에는 처리량을 위해 축소를 생략하고, 일반 `go test`에서 실패 시드를 재실행할 때는 자동으로 축소하며, 로컬에서 `HOMUN_SAVE_CORPUS=1`을 지정하면 엄격한 `ModeReplay` 사전 검증을 통과한 테이프를 `testdata/homun/`에 저장합니다. `homun.Fuzz`와 `homun.Check`에 동일한 `homun.WithPropID("...")`를 지정하면 회귀 코퍼스를 자동으로 공유합니다.

```go
func FuzzReverseRoundTrip(f *testing.F) {
	homun.Fuzz(f, func(t *homun.T) {
		xs := t.Draw("xs", gen.SliceOf(gen.IntRange(-50, 50), 0, 32))
		cp := slices.Clone(xs)
		slices.Reverse(cp)
		slices.Reverse(cp)
		if !slices.Equal(xs, cp) {
			t.Fatalf("mismatch: %v != %v", cp, xs)
		}
	}, homun.WithPropID("reverse_roundtrip"))
}
```

### 5. 상태 기반 & 병렬 선형화 테스트

`stateful.StaticRule`, `stateful.Rule`, `stateful.BundleRule`(일반 경로에서 명시적 타입 파라미터 불필요)을 사용해 부작용이 있는 SUT 호출과 순수 참조 모델 전이를 간결하게 분리할 수 있습니다. 동일한 규칙으로 순차 테스트와 병렬 테스트를 모두 실행합니다.

```go
putSpec := stateful.StaticRule(
	"Put", 3, putArgsGen,
	func(sut *KVStore, args putArgs) struct{} {
		sut.Put(args.key, args.val)
		return struct{}{}
	},
	func(m *kvModel, args putArgs, _ struct{}) error {
		m.data[args.key] = args.val
		return nil
	},
)
```

순차(`stateful.Run`) 및 병렬 선형화 검증(`stateful.RunParallel`) 실행 예시:

```go
// 순차 모델 기반 테스트
stateful.Run(t, baseCfg)

// 병렬 선형화 검증 (+ Go 1.27 testing/synctest 가상 시간 버블 선택)
stateful.RunParallel(t, stateful.ParallelConfig[*KVStore, kvModel]{
	Config:           baseCfg,
	Workers:          3,
	MaxPrefixSteps:   3,
	MaxParallelSteps: 4,
	ParallelRetries:  5,
	CloneModel:       cloneKVModel,
	EqualModel:       equalKVModel, // 충돌 안전 백트래킹 캐시 활성화
	HashModel:        hashKVModel,
	UseSyncTest:      true,         // synctest.Test 버블로 time.Sleep / 타이머 가상화
})
```

동시성 버그가 발견되면 `homun`이 병렬 스케줄을 최소 연산 집합으로 축소하고, 어떤 겹친 호출들이 유효한 순차 선형화를 갖지 못하는지 ASCII 타임라인으로 출력합니다. `HOMUN_HTML_TIMELINE=1`(또는 `HOMUN_HTML_TIMELINE=/출력/경로`)을 설정하면 최종 축소 실패에 대해 외부 의존성 없는 단일 HTML 스윔레인 타임라인을 1회 저장합니다. 통과한 반복은 `HOMUN_STATS=1`에서 확인할 수 있는 `action:<name>`(및 `stateful:empty_plan` / `stateful:all_pre_skipped`) 실행 라벨을 자동 기록합니다. RPC 타임아웃처럼 성공 여부가 모호한 연산은 커스텀 `Action`에서 `stateful.ObserveIndeterminate(desc, step)`을 반환합니다. 세션 ID·파일 디스크립터·행 ID처럼 동적으로 발급되는 핸들을 다루는 SUT는 모델에 `stateful.Bundle[ID]`를 넣고 `stateful.BundleRule`(또는 `BundleSpec`)로 후속 액션을 연결하면 `RunParallel`이 매 재시도마다 새 SUT 핸들을 자동으로 재바인딩합니다. 협력적 yield gap, 장애 주입, 크래시 복구 레시피는 [`examples/stateful/recipes_test.go`](examples/stateful/recipes_test.go)를 참고하세요.

### 6. 정적 코드 생성 (`homun gen` + `homun/spec`)

`*_test.go`의 최상위 `func _` / `func _[T any]` 블록에 구조체·상태 인터페이스 스펙을 선언합니다. 프로덕션 파일에는 `homun` import, 구조체 태그, `//go:generate`가 전혀 남지 않습니다.

```go
// homun_spec_test.go
package shop

//go:generate homun gen

import (
	"time"

	"github.com/ironpark/homun/gen"
	"github.com/ironpark/homun/spec"
)

func _(o *Order) {
	spec.Struct(o)
	spec.Len(&o.ID, 4, 16)
	spec.Custom(&o.Email, gen.Email)
	spec.Len(&o.Items, 1, 5)
	spec.Range(&o.Timeout, time.Second, 30*time.Second)
	spec.Ignore(&o.internalID)
}

func _(s SessionStore) {
	spec.Stateful(s)
	sessions := spec.Bundle("Sessions")
	sessions.Bind(s.Get, "id")
	sessions.BindMixed(s.Revoke, "id")
}
```

`go generate ./...`를 실행하면 `gen_homun_test.go` / `ext_gen_homun_test.go`가 생성되며, 테스트에서 `DefaultOrderGens()`와 `NewSessionStoreSuite(model)`을 바로 사용합니다.

```go
gens := DefaultOrderGens()
gens.Timeout = gen.Duration(2*time.Second, 10*time.Second) // 개별 필드 생성기 오버라이드 가능

homun.Check(t, func(t *homun.T) {
	order := t.Draw("order", gens.Gen())
	// 도메인 불변식 검증...
})
```

#### CLI 플래그 (`homun gen`)

| 플래그 | 설명 |
| --- | --- |
| `-dir=<dir>` | 대상 패키지 디렉터리 (기본값: `.`) |
| `-tags=<tags>` | 패키지 로드·타입 검사에 전달하고 생성 파일에 `//go:build` 헤더로 출력할 빌드 태그 |
| `-check` | CI 드리프트 검사 (기존 생성 파일과 다르거나 orphan이면 종료 코드 1 반환) |

#### `github.com/ironpark/homun/spec` 선언 프리미티브

| 프리미티브 | 설명 |
| --- | --- |
| `spec.Struct(x, opts...)` / `spec.Stateful(s, opts...)` | 최상위 `func _` / `func _[T any]` 스펙 마커 (옵션: `spec.Name("Stem")`, `spec.SkipUnexported()`) |
| `spec.Ignore(&x.F)` | 생성 제외 (제로값 유지) |
| `spec.Range` / `Min` / `Max` | 컴파일 타임 상수 기반 수치형·`time.Duration` 닫힌 범위 |
| `spec.ComplexRange(&x.Z, minR, maxR, minI, maxI)` | `complex64` / `complex128` 실수부·허수부 닫힌 범위 |
| `spec.TimeRange` / `TimeMin` / `TimeMax` | `time.Time` UTC 닫힌 범위 (`RFC3339` 또는 `YYYY-MM-DD`) |
| `spec.Len` / `MinLen` / `MaxLen` | `string`, 슬라이스, 맵 길이 범위 |
| `spec.Regex(&x.S, pat)` / `spec.OneOf(&x.K, v...)` | 정규식 문자열 또는 순서 보존 이산 후보 집합 |
| `spec.Custom(&x.F, fn)` | 패키지/외부 `func() homun.Gen[T]` 지정 (제네릭 헬퍼 및 `gen.Email` 등 지원) |
| `spec.Elem(&x.Ptr)` / `spec.NullElem(&x.Null)` | `*T` 또는 `sql.Null[T]` 내부 요소 언래핑 (모든 제약·`Custom`과 조합 가능) |
| `spec.Skip` / `CustomArgs` / `Bundle` (`Bind`, `BindMixed`) | 상태 메서드 제외, 커스텀 인자 훅(`Prepare<M>`), strict/혼합 `Bundle.GenOr` 핸들 풀 |

#### 리플레이, 코퍼스, 시각화 인스펙터 & SVG CLI (`homun replay`, `homun corpus`, `homun ui`, `homun svg`)

```bash
homun replay <token-or-file>                                  # 리플레이 토큰/파일 메타데이터 및 선택 값 조회
homun replay -snippet=TestSortRegression <token-or-file>      # 복사해 바로 쓸 수 있는 homun.Replay 회귀 테스트 생성
homun replay -run='^TestMyProp$' [-pkg=./...] <token-or-file> # 격리된 환경에서 go test 엄격 리플레이 실행
homun corpus list [-dir=testdata/homun]                       # 커밋된 .replay 파일 상태 조회
homun corpus prune [-dir=testdata/homun] [-dry-run]           # 손상된 v1 파일·중복 항목 안전 정리
homun corpus prune -stale [-pkg=./...] [-dry-run]             # HOMUN_CORPUS_PRUNE으로 스키마 만료(stale) 항목까지 검증·정리
homun ui [-corpus=testdata/homun] [trace.json]                # GPU 인터랙티브 DST / 선형화 / 코퍼스 / 디스크 / Concurrency 인스펙터 실행 (Ctrl+E로 SVG 내보내기)
homun ui -demo -lang=ko                                       # 기본은 시스템 언어이며 en, ko, ja 중 지정 가능. 미지원 언어는 영어로 표시
homun ui -source-root=. trace.json                            # K로 재생·일시정지하고 기록된 위치의 Go 소스 확인
homun svg [-o bug.svg] [-theme=auto|dark|light] trace.json    # DST·선형화·동시성·디스크 트레이스를 GitHub 안전한 단일 SVG 다이어그램으로 렌더링 (-demo 지원)
homun test -inject=os,time,sched,net,rand [-inject-cover] [-inject-deps] -v -race ./... # 무수정 stdlib 코드를 -overlay로 sim·sched에 연결 실행
homun explore -duration=15m -p=4 -frontier-dir=.homun-frontier -baseline=prev.json -sarif=explore.sarif -out=artifacts -summary=github ./... # 병렬 연속 탐색(베이스라인 비교·SARIF·영속 프론티어 코퍼스·CI 리포트)
```

---

## 표준 생성기 (`homun/gen`)

- **기본형**: `Bool`, `Byte`, `Rune`, `RuneFrom`, `ASCII`, `AlphaNumRune`
- **정수**: `Int`, `Int8`, `Int16`, `Int32`, `Int64`, `IntRange`, `IntMin`, `IntMax`, `Uint`, `Uint8`, `Uint16`, `Uint32`, `Uint64`, `Uintptr`, `UintRange`, `UintMin`, `UintMax`
- **실수·복소수**: `Float32`, `Float64` (`WithSpecialFloats()`), `FloatRange` (십진 그리드 + 선형 + IEEE-754 지수 정렬 subnormal/광역 티어), `Complex64`, `Complex128`, `ComplexRange`
- **문자열·바이트**: `String`, `StringN`, `StringOf`, `StringAlphaNum`, `StringUTF8`, `StringUTF8Edge`, `StringRegex`, `Bytes`, `BytesRegex`
- **컬렉션·조합자**: `SliceOf`, `SortedSliceOf`, `UniqueSliceOf`, `UniqueSliceBy`, `Permutation`, `MapOf`, `MapOfValues`, `PtrOrNil`, `Const`, `OneOf`, `OneOfGen`, `Weighted` (`Weight`), `Recursive`
- **표준 도메인 타입**: `UUIDv4`, `UUIDv7`, `Time`, `TimeZone`, `TimeWithZone`, `Duration`, `SQLNull` (`sql.Null[T]`), `BigInt`, `BigIntRange`, `BigRat` (`math/big`), `IPAddr` (`net/netip.Addr`), `IPPrefix` (`net/netip.Prefix`), `AddrPort` (`net/netip.AddrPort`), `NetIP`, `NetIPNet`, `MACAddr`, `URL`, `ParsedURL` (`*url.URL`), `URLValues`, `JSONValue` (`encoding/json/v2`), `JSONRawMessage`, `JSONTextValue` (`jsontext.Value`), `FSPath` (`fs.ValidPath`), `FileMode`, `HTTPMethod`, `HTTPHeader`, `HTTPCookie`, `Email`, `MailAddress` (`*mail.Address`)

---

## 실패 재현, 로컬 캐시 및 회귀 코퍼스

속성 테스트가 실패하면 `homun`이 최소 반례로 축소한 뒤 한 줄 재현 명령을 출력합니다.

```bash
HOMUN_REPLAY='v1:<propHash>:<count>:<schemaHash>:<hex>' go test -run '^TestMyProp$'
```

- **로컬 실패 캐시**: CI가 아닌 환경에서는 실패 테이프를 소스 트리 밖(`os.UserCacheDir()/homun/`)에 캐시해, 버그 수정 후 `go test`를 다시 돌리면 직전 반례부터 즉시 재검증합니다.
- **영구 회귀 코퍼스 (opt-in)**: 로컬에서 `HOMUN_SAVE_CORPUS=1`로 실행하면 실패 테이프를 `testdata/homun/<테스트>/`에 저장합니다. git에 커밋된 `.replay` 파일은 `homun.Check` 실행마다 무작위 탐색보다 먼저 자동 재실행됩니다(`homun.Fuzz`는 `testdata/fuzz/<FuzzName>/`을 재실행하며, 동일한 `homun.WithPropID`를 지정하면 저장한 `.replay` 회귀 항목을 `homun.Check`와 공유합니다).

### 환경변수

| 환경변수 | 동작 |
| --- | --- |
| `HOMUN_CHECKS=<n>` | `homun.Check` 반복 횟수 재정의 (기본값 `100`) |
| `HOMUN_WORKERS=<n>` | 결정론적 멀티코어 `ModeCheck` 워커 수 (`homun.WithWorkers(n)`, 병렬 `n >= 2` 간 동일 결과·`<= 2*n` 상한 윈도우; 동시 실행 안전한 속성에 사용, 비안전 속성은 `WithWorkers(1)` 고정) |
| `HOMUN_SEED=<uint64>` | 결정론적 탐색을 위한 PRNG 시드 고정 |
| `HOMUN_REPLAY=<token>` | 인코딩된 Choice-Tape 토큰을 엄격 모드로 단일 재실행 |
| `HOMUN_SAVE_CORPUS=1` | `Check` 및 비퍼징 `Fuzz`의 축소된 실패 테이프를 `testdata/homun/`에 저장 (엄격 `ModeReplay` 사전 검증, `CI=true`에서는 무시) |
| `HOMUN_CORPUS_PRUNE=1\|dry-run` | 테스트 실행 중 확인된 스키마 만료(stale) 코퍼스 정리 또는 미리보기 (`CI=true`에서는 무시; 다중 `Check` 테스트는 `homun.WithPropID` 권장) |
| `HOMUN_CORPUS_STRICT=1` | 실행된 속성의 `testdata/homun/` 디렉터리 항목 중 검증 불가·손상·`PropHash` 불일치·스키마 만료(stale) 항목이 있으면 테스트 실패 처리 (CI 권장) |
| `HOMUN_HTML_TIMELINE=1\|<dir>` | 병렬 테스트 및 DST(`sim.Network.AttachTrace`) 최종 축소 실패 시 독립 HTML 타임라인 1회 저장 (`1`은 `-artifacts` 시 `t.ArtifactDir()`, 미지정 시 `os.TempDir()/homun-timelines`) |
| `HOMUN_TRACE_JSON=1\|<dir>\|<file.json>` | 병렬 테스트 및 DST 최종 축소 실패 시 `homun.trace.v1` JSON 트레이스 저장 (`homun ui`로 바로 열람) |
| `HOMUN_NO_CACHE=1` | 로컬 실패 캐시 우회 |
| `HOMUN_NO_TARGET=1` | 타깃 힐클라이밍(`t.Target`/`t.TargetNamed`) 비활성화 (점수 유한성 검증과 `Result.TargetBest` 수동 기록은 유지) |
| `HOMUN_SWARM=1` | 결정론적 시도별 Swarm Testing 활성화 (`homun.WithSwarm()`, 가중 분기 서브셋·시퀀스 길이·엣지 편향 변조, Choice-Tape 스키마 변경 없음; 다중 분기 `t.Cover` 도달률을 낮출 수 있음) |
| `HOMUN_COVERAGE_GUIDED=1` | 커버리지 유도 Choice-Tape 탐색 활성화 (`homun.WithCoverageGuided()`, `go test -cover` 실시간 `testing.Coverage()` + 구조/라벨 신규성 + `SpliceTape` 교차; `WithWorkers`를 재정의하고 순차 실행) |
| `HOMUN_STATS=1` | `Label`(상태 테스트 자동 `action:<name>` 라벨 포함) / `Classify` / `Cover` / `Target` 분포 통계 표를 `t.Logf`로 출력 (`go test -v` 또는 실패 시 확인; `Cover` 임계값 미달 표는 옵션 없이도 자동 표시) |
| `HOMUN_MAX_SHRINKS=<n>` | 최대 축소 평가 횟수 재정의 (기본값 `1000`) |
| `HOMUN_MAX_DRAWS=<n>` | 단일 반복당 최대 choice draw 수 재정의 (기본값 `100000`) |
| `HOMUN_MAX_FAILURES=<n>` | 단일 실행에서 서로 다른 실패 시그니처를 최대 `n`건까지 각각 축소·수집 (`homun.WithMaxFailures(n)`, 기본값 `1`) |
| `HOMUN_SHRINK=any` | 다른 실패 시그니처로 바뀌더라도 축소 허용 (기본값은 최초 시그니처 보존) |

---

## 실행 가능한 예제

모든 예제는 `examples/` 아래에 있으며 `go test -race ./examples/...`로 바로 실행할 수 있습니다.

- [`examples/basic/basic_test.go`](examples/basic/basic_test.go) — 기본 PBT, `gen.StringRegex`/`UUIDv7`/`Time`/`Duration`, `FlatMap` 의존 생성, 축소 시연, `homun.Fuzz` 연동
- [`examples/stateful/`](examples/stateful/) — 순차 `stateful.Run`, 병렬 `stateful.RunParallel`, `UseSyncTest` 가상 시간 TTL 테스트, lost-update 동시성 버그 탐지, [`recipes_test.go`](examples/stateful/recipes_test.go)(협력적 yield gap, 액션별 장애 주입, `FinalSnapshot` 크래시 복구)
- [`examples/e2e/`](examples/e2e/) — 실전 엔드-투-엔드 대표 예제:
  - [`wal_kv_e2e_test.go`](examples/e2e/wal_kv_e2e_test.go) — CRC32 프레임 WAL + 체크포인트 컴팩션 + 장애 주입 + `t.TargetNamed` + 크래시 복구
  - [`http_session_server_e2e_test.go`](examples/e2e/http_session_server_e2e_test.go) — HTTP 세션·지갑 게이트웨이 (`Bundle[T]`, `UseSyncTest` 15분 가상 TTL, `ObserveIndeterminate`, `t.Target`)
  - [`dst_leader_lease_kv_e2e_test.go`](examples/e2e/dst_leader_lease_kv_e2e_test.go) — 3노드 Mini-Raft 리더 리스 복제 KV 시뮬레이션 (`sim.Network` + `homun.SyncTest`)
  - [`dst_wal_disk_e2e_test.go`](examples/e2e/dst_wal_disk_e2e_test.go) — 크래시 일관성 WAL + 체크포인트 KV (`sim.Disk`, `DiskActions`, `ArmPowerLoss`, `CrashStates`)
  - [`dst_linearize_bundle_e2e_test.go`](examples/e2e/dst_linearize_bundle_e2e_test.go) — 3복제본 KV (`sim.Network` + `sim.Disk` + 비동기 `stateful.History` 선형화 + `homun ui` `kind: "bundle"`)
  - [`dst_http_transport_e2e_test.go`](examples/e2e/dst_http_transport_e2e_test.go) — `sim.Transport`(`net.Listener`/`net.Conn`) + `sim.Disk` + `stateful.History` 위 수정 없는 Go `net/http.Server` · `http.Client` 결제 원장 DST
  - [`dst_clock_lease_e2e_test.go`](examples/e2e/dst_clock_lease_e2e_test.go) — 노드별 `sim.Clock` + `sim.ClockActions` 기반 wall-clock NTP 점프 및 단조 드리프트 리스 Split-Brain 탐지
- [`examples/codegen/`](examples/codegen/) — Production Zero-Leak 도메인 구조체 및 상태 인터페이스(`Cache`, `Repository[K, V]`, `BlobStore`, `ArgsGens`·`-bundle` 적용 `SessionStore`)

---

## 리포지토리 구조

```text
.
├── homun.go, gen.go, t.go, corpus.go, diff.go, synctest.go # 코어 PBT/Diff/SyncTest 러너, Gen[T], *homun.T, Swarm & Coverage-Guided
├── gen/                                # 무리플렉션 표준 생성기
├── stateful/                           # 순차 & 병렬 선형화 러너, History[M], Call/Step Rules, Bundle[T]
├── sim/                                # Go 1.27 결정론적 Network, TCP/HTTP Transport, 가상 Disk & 노드별 Clock (DST)
├── internal/
│   ├── tape/                           # Choice-Tape 코덱, 2단계 shortlex 축소기 & Targeted/Coverage 변이기
│   ├── linearize/                      # 백트래킹 선형화 검사기 + ASCII/HTML 타임라인
│   ├── regexgen/                       # regexp/syntax 기반 건전 정규식 생성기
│   ├── valfmt/                         # 안전 순환/예산 제한 값 포맷터
│   └── difftest/                       # 격리 서브모듈: porcupine 차등 검증 테스트
├── cmd/homun/                          # 격리 서브모듈: `homun` CLI (gen, replay, corpus, ui, version)
├── bench/shrinking/                    # 격리 서브모듈: rapid 대비 축소 품질 벤치마크
├── examples/                           # 실행 가능한 예제 (basic, stateful, e2e, codegen)
└── docs/                               # 튜토리얼 및 주제별 설계 문서 (DESIGN, GENERATORS, STATEFUL, DST, CODEGEN)
```

단계별 실전 가이드는 [`docs/TUTORIAL.ko.md`](docs/TUTORIAL.ko.md)를, 주제별 아키텍처 명세는 [`docs/DESIGN.md`](docs/DESIGN.md)([생성기 & Targeted PBT](docs/GENERATORS.md), [Stateful & 선형화](docs/STATEFUL.md), [결정론적 시뮬레이션(DST)](docs/DST.md), [CLI & 코드 생성](docs/CODEGEN.md))를 참고하세요.
