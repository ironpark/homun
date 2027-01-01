# `homun` v0.16.1 종합 코드리뷰 리포트

기준 커밋: `8fc6c91` (`v0.16.1`), Go `1.27.5`  
대상 범위: Git 추적 프로덕션 Go 코드 전체 **72,064 LOC** (36개 패키지, 4개 Go 모듈)

---

## 1. 범위 및 점검 기준

### 모듈 그룹

| ID | 모듈 그룹 | 포함 패키지 / 경로 | Prod LOC |
| --- | --- | --- | ---: |
| **M1** | Core & Choice-Tape | 루트 `.`, `internal/{tape,valfmt,atomicfile,collections,testhook,tracesite}` | ~14.5k |
| **M2** | Gen, Chaos, Oracle & Spec | `gen/`, `internal/{regexgen,runeset}`, `chaos/`, `oracle/`, `spec/` | ~6.0k |
| **M3** | Stateful & Linearize | `stateful/`, `internal/linearize/`, `internal/difftest/` | ~6.5k |
| **M4** | DST Simulation | `sim/` (Network, Transport/HTTP, Disk/Root, Clock/Ticker, Inject) | ~11.9k |
| **M5** | Scheduler & Inject Shims | `sched/`, `inject/{os,net,time,sync,path/filepath,math/rand,math/rand/v2}`, `internal/{goregistry,injectrt}` | ~7.2k |
| **M6** | Codegen & Overlay Compiler | `cmd/homun/internal/{codegen,overlay}`, `cmd/homun/test.go` | ~11.3k |
| **M7** | CLI, Explore & UI/SVG | `cmd/homun/*.go`, `cmd/homun/internal/{explore,replaytoken,collections,ui}` | ~12.4k |

### 6대 기술 점검 관점

| ID | 관점 | 점검 내용 |
| --- | --- | --- |
| **P1** | 정확성 · 엣지케이스 | 로직 버그, off-by-one, 정수 오버플로/랩어라운드, NaN/Inf/nil/zero-value 경계, 에러/패닉 처리 |
| **P2** | 동시성 · 수명주기 | 데이터 레이스, 락 순서/데드락, 콜백·I/O 중 락 보유, 고루틴/타이머/FD/서브프로세스 누수, `synctest`·`WithWorkers` 격리 |
| **P3** | 결정론 · 리플레이 · 계약 | Choice-Tape 스키마 안정성, strict `ModeReplay`, 맵 순회/벽시계/전역 RNG 누수, zero-tape 종료, shortlex 단조성, `FailureID`·모듈 경계 |
| **P4** | 보안 · 견고성 · 이식성 | 경로 순회/심볼릭 링크 탈출, 명령·플래그·프로토콜 인젝션, 비신뢰 입력 DoS, XSS/이스케이핑, Windows/32-bit 이식성 |
| **P5** | API 설계 · 인체공학 | Go 1.27 API 규칙(`Gen[T]` 메서드 vs `gen` 자유 함수), zero-value·옵션 상호작용, 문서-구현 일치, 진단·CLI 일관성 |
| **P6** | 성능 · 유지보수 · 테스트 공백 | 핫패스 할당/$O(N^2)$ 병목, 모듈 간 중복 drift, 거대 함수 복잡도, 고위험 경로 테스트 커버리지 공백 |

### 정적 베이스라인

- 루트 모듈 `zero-dep-check` (Go 1.27 stdlib 100%), 4개 모듈 `go vet`, `codegen-check`, `skill-check`, Git 추적 파일 `gofmt` **모두 통과**.
- 로컬 환경 참고: [Makefile](../Makefile#L5-L21)의 `fmt-check`(`gofmt -l .`)와 `vet`(`go vet ./...`)이 비추적 디렉터리(`/target/`, `/drafts/`)까지 순회하므로 제외 처리가 필요함.

> 상태 표기: `[ ]` 미수정 · `[x]` 수정 완료 · `[~]` 보류 (Choice-Tape 스키마 변경 또는 호환성 파괴 API 변경 필요)

---

## 2. 최우선 발견 사항 (High — H1~H9)

| ID | 상태 | 모듈/관점 | 위치 | 요약 |
| --- | --- | --- | --- | --- |
| **H1** | `[x]` | M6 (P2, P3) | [select_rewrite.go](../cmd/homun/internal/overlay/select_rewrite.go#L290-L405), [sched_rewrite.go](../cmd/homun/internal/overlay/sched_rewrite.go#L239-L269) | Lowered 다중-comm `select`가 수신 LHS 대입 **뒤에** `sched.Point()`를 호출해 1-토큰 직렬화를 위반하고, 블로킹 fallback과 `for range ch`에 send-panic 토큰 재획득 및 `abortCh`/`enterNativeBlock` 처리가 누락됨. (`7e39500`) |
| **H2** | `[x]` | M1 (P1, P3, P4, P6) | [golit.go](../internal/valfmt/golit.go#L205-L239), [golit.go](../internal/valfmt/golit.go#L404-L436) | `quoteGoStringLiteral`이 `hi := len(s)`로 이진 탐색해 4096B 경계 문자열에서 OOB 패닉(`any(nil)`로 변질)을 유발하고, 전체 문자열 선인용 및 무제한 맵 키 정렬(`maxSortScan`/값 타이브레이커 부재)로 메모리 폭증·비결정성을 유발함. (`c0dfc74`) |
| **H3** | `[x]` | M1 (P2) | [exec.go](../exec.go#L299-L372) | `startShrinkWorkerPool`이 `workerPropFactory()`의 `runtime.Goexit()`(`tb.Fatal`/`tb.SkipNow`)를 감지하지 못해 `readyCh` 수신에서 영구 데드락 발생. (`c0dfc74`) |
| **H4** | `[x]` | M4 (P2) | [clock.go](../sim/clock.go#L757-L808) | `sim.NodeClock.Sleep`이 `st.closed` 검사와 `NewTimer` 등록을 분리된 락 구간에서 수행해 동시 `Clock.Close()` 시 패닉 대신 `synctest` 버블 데드락 발생. (`9f67ec6`) |
| **H5** | `[x]` | M2 (P2), M7 (P1, P2) | [process.go](../oracle/process.go#L162-L181), [process.go](../oracle/process.go#L478-L507), [reconcile.go](../cmd/homun/internal/explore/reconcile.go#L226-L231), [runner.go](../cmd/homun/internal/explore/runner.go#L594-L619) | `Wait()` 이후 PGID 재사용 레이스 상태에서 `syscall.Kill(-pid, SIGKILL)`을 호출해 무관한 프로세스 그룹을 오살상할 수 있으며, `verifyReplay`에는 `cmd.Cancel`도 미설정됨. (`149a893`, `a9c1803`) |
| **H6** | `[x]` | M1 (P4), M7 (P3, P4) | [homun.go](../homun.go#L1386-L1446), [replay.go](../replay.go#L177-L215), [corpus.go](../cmd/homun/corpus.go#L400-L490), [reconcile.go](../cmd/homun/internal/explore/reconcile.go#L239-L248) | `HOMUN_REPLAY_EVENTS`/`HOMUN_CORPUS_PRUNE_EVENTS`가 비이스케이프 TSV 프로토콜이라 멀티라인 `FailureID`가 `verifyReplay`에서 항상 실패하고, 제어문자를 포함한 파일명/`propID`로 위조 `STALE` 삭제 레코드 주입이 가능함. `removeStaleEventConfined`도 `propSubdir`/`fileName` 단일 세그먼트 및 `.replay` 확장자 검증이 미흡함. (`149a893`) |
| **H7** | `[x]` | M6 (P3, P4) | [symbols.go](../cmd/homun/internal/overlay/symbols.go#L85-L141), [symbols.go](../cmd/homun/internal/overlay/symbols.go#L272-L296), [symbols.go](../cmd/homun/internal/overlay/symbols.go#L499-L533), [overlay.go](../cmd/homun/internal/overlay/overlay.go#L740-L836) | Closed-world 우회 구멍: `-inject=os`에 `crypto/tls.LoadX509KeyPair` 및 `os/exec.{Command,CommandContext,LookPath}` 누락, `-inject=net`에 `(*crypto/tls.Dialer).{Dial,DialContext}` 누락, `-inject=rand`에 `crypto/rand.{Read,Int,Prime,Text}` 가드 누락. (`7e39500`) |
| **H8** | `[x]` | M5/M6/M7 (P4, P6) | [lockdep.go](../sched/lockdep.go#L70-L135), [canvas_dst.go](../cmd/homun/internal/ui/canvas_dst.go#L57-L68), [canvas_sched.go](../cmd/homun/internal/ui/canvas_sched.go#L142-L172), [topology.go](../cmd/homun/internal/ui/topology.go#L95-L125), [patch.go](../cmd/homun/internal/overlay/patch.go#L59-L70), [clone.go](../cmd/homun/internal/codegen/clone.go#L86-L104) | 비선형 메모리·CPU 폭증 트랩: `lockdep` $O(d^3)$ 무제한 엣지·미캐싱 심볼화, UI 전이별 `maps.Clone`($O(E\cdot N)$)·토폴로지 $O(N^2\cdot C)$ 프레임 스캔, `applyBytePatches` $O(P\cdot L)$ 버퍼 재복사, `codegen` 미메모이제이션 $O(2^D)$ DAG 탐색. (`7e39500`, `718bf73`) |
| **H9** | `[x]` | M1 (P5), M6 (P5) | [stateful.go](../cmd/homun/internal/codegen/stateful.go#L237-L554), [clone.go](../cmd/homun/internal/codegen/clone.go#L109-L143), [homun.go](../homun.go#L1235-L1375), [fuzz.go](../fuzz.go#L31-L44), [replay.go](../replay.go#L156-L164) | 제거된 구형 플래그(`-skip-methods`, `-custom-args`, `-bundle`) 안내가 에러/생성 코드에 잔존하고, `Check`/`Run`/`Fuzz`/`Replay`가 nil `prop`을 사전 검증하지 않아 호출자 실수가 슈링킹·캐시/코퍼스 오염으로 이어짐. (`c0dfc74`, `718bf73`) |

> **검증 시 제외된 오탐**: `cmd/homun/replay.go`의 `"uuid"` import 매칭은 Go 1.27 표준 라이브러리에 `uuid` 패키지가 실제로 존재하므로 stdlib 오류는 아님. 단, `strings.Contains(bodyStr, spec.prefix)`가 주석/문자열 리터럴까지 스캔해 미사용 import를 생성하는 결함은 실재하므로 M7 항목에 포함함.

---

## 3. 모듈별 상세 발견 사항 (Medium / Low / Deferred)

### M1. Core Engine & Choice-Tape

- `[x]` **[Medium · P3]** [gen.go](../gen.go#L160-L186), [source.go](../internal/tape/source.go#L314-L316): `Source.Repeat` 종료 마커 `_ = s.inner.Draw(0)`이 `AtReplayBoundary()`를 확인하지 않아 `i == maxLen - 1` 중단 실패 수정 후 리플레이가 `OverrunSignal`로 깨지며, 반대로 `AtReplayBoundary()` 소비 가드가 없어 후행에 새로 추가된 `Repeat(0, ...)`가 무음 통과함. (`c0dfc74`)
- `[x]` **[Medium · P4]** [report.go](../report.go#L95-L98), [report.go](../report.go#L204-L224): `panicVal`/`cleanupErrs`를 `valfmt.Format` 대신 `%v`로 포맷해 순환 참조 패닉·출력 폭주·`0x...` 포인터 누출 위험이 있음. (`c0dfc74`)
- `[x]` **[Medium · P4]** [corpus.go](../corpus.go#L47-L55): `loadCachedReplay`가 `os.Root`/`IsRegular`/크기 상한 없이 `os.ReadFile` 호출. (`c0dfc74`)
- `[x]` **[Medium · P2]** [exec.go](../exec.go#L492-L515): 병렬 슈링킹에서 `deadlockCount >= maxSyncTestDeadlockShrinks`가 `sCfg.Aborted`에 미연동되어 `ShrinkBudgetExhausted` 대신 `ShrinkConverged`로 보고됨. (`c0dfc74`)
- `[x]` **[Medium · P1]** [diff.go](../internal/valfmt/diff.go#L494-L514): `diffMap` tie-group에서 `st.nodes += totalSubNodes`를 결과 출력 루프 전에 더해 이미 계산된 diff 라인이 `limitReached()`에 의해 버려짐. (`c0dfc74`)
- `[x]` **[Low · P3]** [diff.go](../internal/valfmt/diff.go#L573-L601): `largeMapsEqual`이 비동등 대용량 맵에서 `MapRange` 순서에 따라 `st.nodes`를 가변 소진함. (`c0dfc74`)
- `[x]` **[Medium · P6]** [t.go](../t.go#L88-L96), [t.go](../t.go#L968-L1002): `newT`가 `labels`/`helpers` 맵을 선할당하고 `snapshotStats`가 `maps.Copy`로 5개 맵을 복제함. (`c0dfc74`)
- `[x]` **[Medium · P6]** [coverage_engine.go](../coverage_engine.go#L192-L196), [coverage_engine.go](../coverage_engine.go#L417-L482): `seenSchemas`, `seenLabels`, `seenLabelCombos`, `seenCoverHits`, `seenSometimesHits`에 상한이 없어 장기 soak 시 메모리 무한 증가 가능. (`c0dfc74`)
- `[x]` **[Medium · P5]** [homun.go](../homun.go#L1302-L1310): `Run()`의 `gaveUp` 경로에서 `Result.FailureSig`가 `""`로 비어 있음(`"gave_up"` 누락). (`c0dfc74`)
- `[x]` **[Medium · P5]** [report.go](../report.go#L155-L174): `if seed != 0` 조건으로 `WithSeed(0)`이 실패 리포트 재현 명령에서 누락됨. (`c0dfc74`)
- `[x]` **[Low · P3]** [fuzz.go](../fuzz.go#L79): 코퍼스 저장 검증이 `sRes.BestSig.Matches(verifyOut.sig)` 대신 구조체 `==` 비교를 사용함. (`c0dfc74`)
- `[x]` **[Low · P1/P4]** [codec.go](../internal/tape/codec.go#L142-L145): `maxHexLen` `int64` 오버플로 가드 및 `count > len(payload)` 검사 누락(`cmd/homun/internal/replaytoken`과 drift). (`c0dfc74`)
- `[x]` **[Low · P1/P3]** [source.go](../internal/tape/source.go#L255-L276): `SubSchemaHash`에서 `sp.Start < startChoice` 스킵 시 `relParent` 인덱스가 재매핑되지 않음. (`c0dfc74`)
- `[x]` **[Low · P2/P4]** [corpus.go](../corpus.go#L398-L406): `appendPruneReport`에 프로세스 내 뮤텍스 부재. (`c0dfc74`)
- `[x]` **[Low · P6]** [site.go](../internal/tracesite/site.go): 단위 테스트 부재(`0.0%` 커버리지). (`c0dfc74`)
- `[x]` **[Medium · P4]** [report.go](../report.go#L49-L58), [atomicfile.go](../internal/atomicfile/atomicfile.go#L15-L43): 공유 `/tmp/homun-{traces,timelines}` 및 일반 디렉터리 소유자/심볼릭 링크 검증 추가(`atomicfile_{unix,other}.go`, 시스템 sticky `/tmp` 허용).
- `[x]` **[Medium · P5]** [t.go](../t.go#L115-L157), [options.go](../options.go#L71-L225): `Branch.Weight == 0` 기본값 `1` 동작 및 `HOMUN_*` 환경변수 우선순위/옵션 상호작용 문서 보강.

### M2. Generators, Chaos, Oracle & Spec

- `[x]` **[Medium · P1]** [process.go](../oracle/process.go#L584-L603): `readLineLimit`이 `\n` 없는 부분 EOF에서 `(out, nil)`을 반환해 중도 크래시를 `oracle:decode`로 오분류하고 죽은 프로세스를 유지함. (`a9c1803`)
- `[x]` **[Medium · P4]** [process.go](../oracle/process.go#L369-L373): `json.Unmarshal` 실패 시 `p.proc`을 정리하거나 `p.faulted = true`로 두지 않아 스트림 탈동기화 발생. (`a9c1803`)
- `[x]` **[Medium · P1/P3/P4/P5]** [process.go](../oracle/process.go#L300-L358): `CallContext`가 스폰/쓰기 전에 `ctx.Err()`를 확인하지 않으며(`spawnLocked`도 `context.Background()` 사용), `context.Canceled`를 `oracle:timeout`/`ErrTimeout`으로 뭉뚱그리고 원인 에러 체인을 버림. (`a9c1803`)
- `[x]` **[Low · P4]** [process.go](../oracle/process.go#L183-L189): `stderrSuffix`가 제어문자/ANSI 시퀀스를 그대로 노출함. (`a9c1803`)
- `[x]` **[Medium · P2/P3]** [sql.go](../chaos/sql.go#L264-L343): `SQLController.unpop`이 `driver.ErrSkip` 시 앞선 `SQLFaultAmbiguousCommit`보다 앞에 재삽입해 FIFO 순서를 깨고, `Clear`/`SetSchedule` 이후 스테일 fault를 되살림. (`a9c1803`)
- `[x]` **[Medium · P2]** [sql.go](../chaos/sql.go#L376-L431): `chaosDriverConnector`에 `closed` 플래그가 없고 `OpenConnector` 중 락을 보유해 동시 `DB.Close()` 시 커넥터 누수·이중 `Close` 위험. (`a9c1803`)
- `[x]` **[Medium · P2]** [http.go](../chaos/http.go#L508-L540): `truncatedReadCloser.Close`가 동기화 없이 `t.rc`를 드레인해 `Read()`와 데이터 레이스 및 스트림 정체 블로킹 유발. (`a9c1803`)
- `[x]` **[Low/Medium · P1/P5]** [http.go](../chaos/http.go#L268-L276), [sql.go](../chaos/sql.go#L162-L172): `HTTPController`/`SQLController` zero-value 사용 시 `byKind` nil 맵 패닉 및 `serializationErr == nil` 무음 반환. (`a9c1803`)
- `[x]` **[Medium · P5]** [doc.go](../chaos/doc.go#L21-L26): `SQLFaultAmbiguousCommit`의 autocommit `ErrSQLAmbiguousCommit` 반환 및 `Controller[F]`/`FaultAction` 문서 누락. (`a9c1803`)
- `[x]` **[Medium · P4]** [regexgen.go](../internal/regexgen/regexgen.go#L79-L87), [strings.go](../gen/strings.go#L265-L276): 중첩 반복 확장 예산 미검사 및 printable-ASCII 클램핑 미문서화. (`a9c1803`)
- `[x]` **[Low/Medium · P3/P5]** [stdlib.go](../gen/stdlib.go#L59-L67): `gen.Time`의 동일 경계 분기에서 `.Round(0)` 누락으로 monotonic clock이 남음. (`a9c1803`)
- `[x]` **[Medium · P6]** [ergonomics.go](../gen/ergonomics.go#L687-L711), [stdlib_domain.go](../gen/stdlib_domain.go#L588-L606): `gen.TimeStep` fast path의 `*big.Int` 힙 할당 및 `gen.TimeZone` 105개 고정 로케이션 매번 재할당. (`a9c1803`)
- `[x]` **[Medium · P6]** [process_test.go](../oracle/process_test.go): `HOMUN_ORACLE_READY_HANG=1`, `ReadyLine` 실패, `CallContext` 취소, `Fixture` 검증 패닉 테스트 공백. (`a9c1803`)
- `[x]` **[Medium · P2/P4]** [proc_windows.go](../oracle/proc_windows.go): Windows 전용 Job Object(`JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE` + `TerminateJobObject`) 프로세스 트리 종료 추가 및 크로스 컴파일 검증 완료.
- `[x]` **[Medium · P5]** [stdlib_domain.go](../gen/stdlib_domain.go#L21-L47), [collections.go](../gen/collections.go#L169-L184), [combinators.go](../gen/combinators.go#L91-L120): `PtrOrNil(0|1)`/`OrNil(0|1)`을 `SQLNull(0|1)`의 0-draw/직접-draw 경계 스키마로 통일(`CHANGELOG.md` Schema Evolution Note 기록).

### M3. Stateful Testing & Linearizability

- `[x]` **[Medium · P1/P3/P5]** [rule.go](../stateful/rule.go#L126-L140), [rule.go](../stateful/rule.go#L198-L213): `buildRuleObservation`이 래핑된 `IndeterminateResult` 에러를 `errors.AsType`으로 언래핑하지 않아 `Rule`/`StaticRule`/`BundleRule`과 `RuleErr` 동작이 불일치함. (`9fda3d1`)
- `[x]` **[Medium · P2/P3]** [parallel_attempt.go](../stateful/parallel_attempt.go#L95-L120): `runInSyncTestBubble`이 Windows `syncTestWindowsInitOnce` 워밍업과 `injectrt.BeginSyncTestBubble`/`RunBubbleTeardowns`를 건너뜀. (`9fda3d1`)
- `[x]` **[Medium · P4]** [parallel_attempt.go](../stateful/parallel_attempt.go#L177-L185): `closeSUTSafe`가 `UseSyncTest: true`일 때 `CloseSUT`의 `runtime.Goexit()`을 감지하지 못함. (`9fda3d1`)
- `[x]` **[Medium · P2]** [parallel.go](../stateful/parallel.go#L314-L330), [parallel_attempt.go](../stateful/parallel_attempt.go#L265-L275): `RunParallel`이 `t.Context()` 취소 전에 `CloseSUT`를 실행해 `stateful.Run`/`testing.T` 종료 순서를 역전시킴. (`9fda3d1`)
- `[x]` **[Medium · P5]** [rule_ergonomics.go](../stateful/rule_ergonomics.go#L593-L601): 복사된 `SeqRule` `ActionSpec`이 `RunParallel`에 유입되면 `seqRuleAction.Invoke`가 DFS 백트래킹 중 실제 SUT 코드를 실행함. (`9fda3d1`)
- `[x]` **[Low · P5]** [parallel.go](../stateful/parallel.go#L647-L652): `ModelPanicOp < 0`일 때 `res.linRes.Reason` 대신 `(op -1)` 출력. (`9fda3d1`)
- `[x]` **[Medium · P4]** [cache.go](../internal/linearize/cache.go#L105-L175): `maxUnhashedBucketLen = 64`가 `c.hash == nil`일 때만 적용되어 충돌하는 `HashModel` + `Timeout: -1`에서 $O(N^2)$ CPU 행 발생. (`9fda3d1`)
- `[x]` **[High/Medium · P6]** [linearize.go](../internal/linearize/linearize.go#L400-L404), [linearize.go](../internal/linearize/linearize.go#L550-L575): 소진된 DFS 노드마다 독점 소유 중인 `state`를 다시 `CloneModel`하고 `HashModel` 및 버킷 스캔을 중복 실행. 또한 매 노드/엣지마다 `time.Now()` 호출. (`9fda3d1`)
- `[x]` **[Medium · P6]** [history.go](../stateful/history.go#L300-L346), [rule.go](../stateful/rule.go#L461), [bundle.go](../stateful/bundle.go#L213): `History.Check` 통과 시 불필요한 ASCII 타임라인 렌더링; `Step error.Error` 문자열 부분 일치 오판; `BundleRule`/`BundleSpec`의 불필요한 `Items()` 슬라이스 복제. (`9fda3d1`)
- `[x]` **[Low · P1/P4]** [timeline.go](../internal/linearize/timeline.go#L43-L57), [html.go](../internal/linearize/html.go#L63-L69), [json.go](../internal/linearize/json.go#L68-L89): 극단 `int64` `CallSeq`/`ReturnSeq` 오버플로 및 음수 `Workers`/`leftPct` 미클램핑. (`9fda3d1`)
- `[x]` **[Medium · P6]** [linearize_test.go](../internal/linearize/linearize_test.go#L322-L336): `EqualModel` 패닉 복구 테스트가 실제로 캐시 충돌을 일으키거나 결과를 단언하지 않음. (`9fda3d1`)
- `[x]` **[Medium · P5]** [parallel.go](../stateful/parallel.go#L67-L76): `ParallelConfig.UseSyncTest` 섀도잉 필드 제거 — 임베딩된 `Config.UseSyncTest` 단일 필드로 승격 통일. (`9351e87`)

### M4. Deterministic Simulation (`sim/`)

- `[x]` **[Medium · P4/P6]** [transport_conn.go](../sim/transport_conn.go#L741-L812): `Conn.ooo` 총 바이트/엔트리 상한 부재($O(W^2)$ DoS), `seq + len(data)` `uint64` 랩어라운드, `drainOOOLocked` $O(K^2)$ 선형 스캔. (`9f67ec6`)
- `[x]` **[Medium · P6]** [transport_conn.go](../sim/transport_conn.go#L300-L307), [transport_conn.go](../sim/transport_conn.go#L864-L897): `Conn.Read`의 매 호출 `copy` 시프트($O(B^2)$), `c.unacked` 축소 시 `clear()` 누락으로 페이로드 배열 핀닝, `Conn.Write` 청크 수 계산 오버플로. (`9f67ec6`)
- `[x]` **[Medium · P4]** [inject.go](../sim/inject.go#L303-L409): Windows 확장 경로(`\\?\...`, `\\.\...`)가 `filepath.Rel` 볼륨 불일치로 `MountDisk` 접두사 매칭을 우회함. (`9f67ec6`)
- `[x]` **[Medium · P6]** [delivery.go](../sim/delivery.go#L563-L570), [delivery.go](../sim/delivery.go#L620-L626): `hasFuturePending` 및 `PumpFiltered`가 매 스텝 전체 대기 큐 페이로드를 딥클론함. (`9f67ec6`)
- `[x]` **[Low · P1]** [delivery.go](../sim/delivery.go#L499-L516): `Network.Duplicate`가 `EventDropFull`에서 정규화된 `rootID` 대신 `orig.id`를 기록함. (`9f67ec6`)
- `[x]` **[Low · P1]** [disk_actions.go](../sim/disk_actions.go#L146-L156): `diskActionTornBytes`에서 `units > math.MaxInt/2 + 1` 시 음수 시프트 패닉. (`9f67ec6`)
- `[x]` **[Low · P4]** [disk_root.go](../sim/disk_root.go#L24-L39): `Disk.Truncate`가 POSIX 모델에서 OS 의존적 `filepath.ToSlash` 사용. (`9f67ec6`)
- `[x]` **[Low · P5]** [clock.go](../sim/clock.go#L918-L945): `Timer.{Stop,Reset}`의 nil/zero-value 가드 누락(형제 `Ticker`와 불일치). (`9f67ec6`)
- `[x]` **[Medium · P5]** [inject.go](../sim/inject.go#L159-L189), [network.go](../sim/network.go#L191-L194), [disk_faults.go](../sim/disk_faults.go#L567-L571), [disk_trace.go](../sim/disk_trace.go#L63-L68): 문서-구현 정합성(`SetStrictDiskMount`, `sim.New`, `Disk.PowerLoss`, `DiskConfig.Clock` lock-free 계약, `NodeClock` post-`Close` 계약). (`9f67ec6`)
- `[x]` **[Medium · P6]** [transport.go](../sim/transport.go#L624-L650), [transport_conn.go](../sim/transport_conn.go#L408-L419): 공개 API `Transport.ResetNodeConns` 및 `Conn.CloseRead` 테스트 커버리지 `0%`. (`9f67ec6`)

### M5. Controlled Concurrency & Stdlib Inject Shims

- `[x]` **[Medium · P1]** [chan.go](../sched/chan.go#L106-L119): `Tracked`가 `if s.finished`를 `if s.aborted`보다 먼저 검사해 중단 이후 지연 호출되는 콜백을 스킵하지 못함. (`7e39500`)
- `[x]` **[Medium · P2]** [sched.go](../sched/sched.go#L455-L489): 미조인 watchdog 고루틴이 `sched.Run` 반환 직후 `FailureStuck` 패닉 또는 `onWatchdog` 레이스를 유발할 수 있음. (`7e39500`)
- `[x]` **[Medium · P3]** [cond_map_pool.go](../sched/cond_map_pool.go#L387-L425): `sched.Map`에 크로스-버블 `FailureSharedLock` 감지 누락 및 `mapPoint`의 중복 `lookupCurrent`/`captureUserPC` 호출. (`7e39500`)
- `[x]` **[Medium · P5]** [cond_map_pool.go](../sched/cond_map_pool.go#L76-L86), [cond_map_pool.go](../sched/cond_map_pool.go#L135-L139): 외부 고루틴과 `Cond` 동시 접근 시 `"inside controlled bubble"` 및 `sched.Go` 힌트를 출력하는 오해 소지 진단. (`7e39500`)
- `[x]` **[Medium · P5]** [sched.go](../sched/sched.go#L40-L73), [sched.go](../sched/sched.go#L672): `FailureLockOrder` 접두사 계약 문서화 및 `hasRunnableLocked` 무할당 체크. (`7e39500`)
- `[x]` **[Medium · P6]** [deadlock.go](../sched/deadlock.go#L228-L236): `sweepResidualLocksLocked`가 `globalLockMu` 보유 중 워커 로컬 슬라이스/맵(`removeAllHeldLock`, `delete`)을 변경함. (`7e39500`)
- `[x]` **[Medium · P2/P5]** [net.go](../inject/net/net.go#L196-L231), [net.go](../inject/net/net.go#L331-L349): `ListenConfig.Listen` 바인딩 시 `ctx == nil` 패닉 누락; `Dialer.DialContext` 취소/타임아웃 경합 시 `context.Canceled`를 `context.DeadlineExceeded`로 오변환. (`7e39500`)
- `[x]` **[Medium · P6]** [chan.go](../sched/chan.go#L160-L165), [chan.go](../sched/chan.go#L258-L277), [os.go](../inject/os/os.go#L240-L257): `sched.Send` 닫힌 채널 패닉 복구, `sched.TimeAfterFunc`, `inject/os.Create` 테스트 공백. (`7e39500`)
- `[x]` **[Low · P3]** [schedule.go](../sched/schedule.go#L75-L85): `off = (frac * span) / (scheduleMaxFrac + 1)` 단일 단조 공식으로 통일(`CHANGELOG.md` Schema Evolution Note 기록).
- `[x]` **[Low · P5]** [sched.go](../sched/sched.go#L200): 미사용 공개 타입 `sched.Scheduler`를 비공개 `scheduler`로 전환. (`813a62a`)

### M6. Codegen & Overlay Compiler

- `[x]` **[Medium · P1]** [spec_runner.go](../cmd/homun/internal/codegen/spec_runner.go#L339-L341): `isSyntheticTestMain`이 `GoFiles` 확인 없이 `.test` 접미사만으로 판별해 `module example.test`의 실제 `package main`에서 실패함. (`718bf73`)
- `[x]` **[Medium · P1]** [spec_discover.go](../cmd/homun/internal/codegen/spec_discover.go#L641-L729): `substituteTypeParams`가 익명 `*types.Struct`/`*types.Signature`/`*types.Tuple`/`*types.Interface` 내부 타입 파라미터를 치환하지 못함. (`718bf73`)
- `[x]` **[Low · P1]** [spec_scan.go](../cmd/homun/internal/codegen/spec_scan.go#L194-L220): `extractFileBuildConstraint`가 `/* ... */` 블록 주석 안의 `package ` 줄에서 스캔을 중단함. (`718bf73`)
- `[x]` **[Medium · P3/P4]** [overlay.go](../cmd/homun/internal/overlay/overlay.go#L377-L399): GOPATH(`p.Module == nil`) + `-inject-deps` 시 루트 패키지까지 누락되어 리라이트 0건으로 무음 통과. (`7e39500`)
- `[x]` **[Medium · P4/P6]** [overlay.go](../cmd/homun/internal/overlay/overlay.go#L122-L186), [overlay.go](../cmd/homun/internal/overlay/overlay.go#L447-L495): `verifyOverlaidPackages`의 불필요한 `NeedTypesInfo` 및 디스크 재독; `OutDir`에 `0o644` 및 심볼릭 링크 미검사 쓰기. (`7e39500`)
- `[x]` **[Medium · P4/P5]** [test.go](../cmd/homun/test.go#L158-L169), [test.go](../cmd/homun/test.go#L218-L235), [test.go](../cmd/homun/test.go#L486-L500): `GOFLAGS` `-C` 거부 누락, `-cover=false` 허용 누락, `--` 두 번 전달 시 패키지 오파싱, 0-리라이트 경고 누락, `-keep-overlay` 빌드 실패 시 경로 미출력. (`7e39500`)
- `[x]` **[Medium · P5]** [stateful.go](../cmd/homun/internal/codegen/stateful.go#L1037-L1042), [typegen.go](../cmd/homun/internal/codegen/typegen.go#L193-L891): 제네릭 번들 메서드의 `Default...ArgsGens()` 힌트에 타입 파라미터 인자 누락, 구형 태그명 `min_len`/`max_len` 잔존. (`718bf73`)
- `[x]` **[Medium · P6]** [clone.go](../cmd/homun/internal/codegen/clone.go#L259), [constraints.go](../cmd/homun/internal/codegen/constraints.go#L105-L157): `sync/atomic.Value` no-copy 정책 drift. (`718bf73`)
- `[x]` **[Medium · P6]** [patch.go](../cmd/homun/internal/overlay/patch.go#L59-L118): 패치 저수준 순서/겹침/성능 단위 테스트 부재. (`7e39500`)
- `[x]` **[Medium · P5]** [stateful.go](../cmd/homun/internal/codegen/stateful.go#L990): `spec.Bundle` 바인딩 메서드에서 무효 `With<Method>Args` 및 런타임 충돌 검사를 생성하지 않도록 변경해 컴파일 타임에 차단. (`e09f732`)

### M7. CLI, Explore Runner & Visual UI/SVG

- `[x]` **[Medium · P1/P3/P5]** [replay.go](../cmd/homun/replay.go#L384-L415): `-emit-go -out` import 감지가 주석·문자열 리터럴까지 `strings.Contains`로 검색해 미사용 import 컴파일 실패를 유발함(`go/parser` AST 셀렉터 분석으로 교체). 또한 `-out` 쓰기가 심볼릭 링크를 따름. (`149a893`)
- `[x]` **[Medium · P5]** [main.go](../cmd/homun/main.go#L133-L137): `homun help`의 `replay Flags:`에 `-emit-go`/`-out` 누락. (`149a893`)
- `[x]` **[Medium · P1/P3]** [runner.go](../cmd/homun/internal/explore/runner.go#L88-L111), [runner.go](../cmd/homun/internal/explore/runner.go#L276-L283), [runner.go](../cmd/homun/internal/explore/runner.go#L547-L619): 호출자 `ctx` 취소가 `duration_elapsed`(`err = nil`)로 오분류, `sigDone` close defer 순서 역전, `t2jCmd.Start()` 실패 시 파이프 FD 누수, watcher 고루틴 미조인. (`149a893`)
- `[x]` **[Medium · P1/P3]** [dedup.go](../cmd/homun/internal/explore/dedup.go#L184-L285): `stageTraceFile` 실패 시 기존 유효 `StagedTracePath` 유실, `existing.Known` 갱신과 `addedNewNonKnown` 불일치. (`149a893`)
- `[x]` **[Medium · P5]** [build.go](../cmd/homun/internal/explore/build.go#L47-L61): 음수 `-max-failures`/`-max-findings`/`-round-timeout`을 기본값으로 무음 치환. (`149a893`)
- `[x]` **[Low · P4]** [report.go](../cmd/homun/internal/explore/report.go#L346-L374): `FormatConsoleSummary`가 `Summary` 외 필드(`Package`, `PropID`, `FailureSig`, `Warnings`, 명령줄)에 `stripANSI` 미적용. (`149a893`)
- `[x]` **[Medium · P4]** [corpus.go](../cmd/homun/corpus.go#L383-L388), [replay.go](../cmd/homun/replay.go#L154-L246), [test2json.go](../cmd/homun/internal/explore/test2json.go#L99-L206): 무제한 IPC 파일 읽기 및 `s.Tests` 맵 성장. (`149a893`)
- `[x]` **[Medium · P4/P5]** [trace.go](../cmd/homun/internal/ui/trace.go#L278-L398): `LoadFile`의 `O_NOFOLLOW`/정규 파일 가드 누락, `SchemaVersion` 미검증, `homun svg` 호출 시 `"homun ui:"` 접두사 출력. (`718bf73`)
- `[x]` **[Medium · P1/P4/P6]** [svg_sections.go](../cmd/homun/internal/ui/svg_sections.go#L166-L820), [svg.go](../cmd/homun/internal/ui/svg.go#L170-L208), [svg.go](../cmd/homun/internal/ui/svg.go#L520-L524), [canvas_disk.go](../cmd/homun/internal/ui/canvas_disk.go#L121-L183): `maxEvents` 미적용 구간 상한, `layout.end` `int64` 오버플로, `svgWrap` 생략 기호 누락, `WriteSVG` 심볼릭 링크 거부, `canvas_disk` 32-bit 인덱스 오버플로. (`718bf73`)
- `[x]` **[Medium · P5]** [tab_linearize.go](../cmd/homun/internal/ui/tab_linearize.go#L17-L20): `"unknown"` 판정이 UI(빨간색)와 SVG(주황색) 간 상이함. (`718bf73`)
- `[x]` **[Medium · P6]** [ui.go](../cmd/homun/ui.go#L12-L65), [corpus.go](../cmd/homun/corpus.go#L172-L174): `runUI` 인자 검증 및 `corpus prune -stale` CI 거부 분기 테스트 공백. (`718bf73`)

---

## 4. 검증된 아키텍처 강점

- **루트 100% stdlib & 제로-리크 경계**: 루트 모듈과 하위 런타임 패키지(`gen`, `stateful`, `sim`, `sched`, `chaos`, `oracle`, `spec`, `inject/*`, `internal/*`) 모두 외부 의존성이 0개이며, `examples/codegen/` 프로덕션 파일에 `homun` import 유출이 없음.
- **결정론적 병렬 실행 & 시뮬레이션**: `runParallel`의 `ReorderBuffer` 인덱스 순 커밋, 병렬 슈링커의 최저 인덱스 커밋, `sim.Network`의 quiescent sealing·정렬 키·128-bit 시계 스케일링, `sim.Disk` 2-plane 저널/크래시 투영, `internal/linearize` WGL 조기 반환 프루닝 및 Porcupine 차분 검증이 견고함.
- **출력 이스케이핑 위생**: `sim/html.go`, `internal/linearize/html.go`, `ui/svg.go`, `explore/report.go` 전반에서 HTML/XML/Markdown 인젝션 방어가 일관되게 적용됨.
- **Go 1.27 `testing.TB` 및 UI 다국어 정합성**: `*homun.T`의 Go 1.27 `testing.TB` 23개 메서드 래핑 및 `ui` 한국어/일본어 로케일 키 누락 0건 확인.

---

## 5. 단계별 수정 커밋 로드맵

1. **Commit 1** (`7853d10`, `docs`): 본 리포트 작성 (`docs/CODE_REVIEW_v0.16.1.md`).
2. **Commit 2** (`c0dfc74`, `core,valfmt`): H2, H3, H9(코어), M1 Medium/Low 항목 수정 및 회귀 테스트 추가.
3. **Commit 3** (`149a893`, `ipc,cli,explore`): H5(`explore`), H6(JSONL 전환 및 경로 검증), M7 Explore/Replay/Corpus 항목 수정.
4. **Commit 4** (`a9c1803`, `oracle,chaos,gen`): H5(`oracle`), M2 Medium/Low 항목 및 `gen` 핫패스·`regexgen` 가드 수정.
5. **Commit 5** (`9fda3d1`, `stateful,linearize`): M3 `RunParallel` `UseSyncTest` 생명주기 통일, wrapped `IndeterminateResult`, 선형화 캐시 상한·중복 제거.
6. **Commit 6** (`9f67ec6`, `sim`): H4(`NodeClock.Sleep` 레이스), TCP OOO/버퍼 상한, Windows 확장 경로 매칭, 누락 테스트(`ResetNodeConns`, `CloseRead`) 보강.
7. **Commit 7** (`7e39500`, `sched,inject,overlay`): H1(`select` 1-토큰/abort/패닉 복구), H7(closed-world 우회 차단), H8(`lockdep` 상한, `applyBytePatches` 선형화), M5/M6-Overlay 수정.
8. **Commit 8** (`718bf73`, `codegen,ui,cli`): H8(`codegen` 메모이제이션, `ui` 체크포인트/토폴로지), H9(구형 플래그 안내 제거), `Makefile` `/target/`·`/drafts/` 제외, `CHANGELOG.md` 및 본 문서 최종 갱신.
9. **Pre-1.0 API 정리** (`9351e87`, `813a62a`, `e09f732`): 보류(`[~]`)되었던 공개 API 정리 3건(`ParallelConfig.UseSyncTest` 섀도잉 제거, `sched.Scheduler` 비공개 전환, `spec.Bundle` 바인딩 메서드의 `With<Method>Args` 생성 생략) 완료.
