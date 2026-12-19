![homun](docs/assets/banner.webp)

[![CI](https://github.com/ironpark/homun/actions/workflows/ci.yml/badge.svg)](https://github.com/ironpark/homun/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/ironpark/homun.svg)](https://pkg.go.dev/github.com/ironpark/homun)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

[English](README.md) | [한국어](README.ko.md) | [日本語](README.ja.md) | 简体中文

**面向 Go 1.27+ 的属性测试（PBT）、状态机测试（Stateful）、线性一致性（Linearizability）与确定性仿真测试（DST）框架 — 生成与缩减路径零反射，100% Go 标准库运行时。**

`homun` 将属性测试、基于模型的并发线性一致性验证，以及确定性网络／HTTP／磁盘／时钟仿真统一构建在同一套 Choice-Tape 引擎之上，提供两阶段 shortlex 缩减、严格 `v1:` 重放、静态代码生成（`homun gen`）与 GPU 交互式轨迹分析器（`homun ui`）。

> **初次使用 `homun`？** 建议从 **[分步教程](docs/TUTORIAL.md)**（[한국어](docs/TUTORIAL.ko.md)）入手，或直接运行 `go test -v -race ./examples/...` 体验下方完整示例。

![homun 在并发测试中捕获过期读取故障；在属性测试中将 [157, 178] 缩减为最小反例 [100]，并通过 Choice-Tape 精确重放。](docs/assets/homun.svg)

| 资源 | 内容概览 |
| --- | --- |
| **[分步教程](docs/TUTORIAL.md)** ([KO](docs/TUTORIAL.ko.md)) | 7 部分实战指南：PBT → 生成器 → `Cover`/统计 → 模糊测试与语料库 → 状态机 → 并发与 `synctest` → `homun gen` |
| **[基础 PBT 与模糊测试示例](examples/basic/basic_test.go)** | `homun.Check`、正则／递归／标准类型生成器、`t.Cover` 与 `WithStats`、缩减演示、`homun.Fuzz` |
| **[状态机与并发线性化示例](examples/stateful/)** | 顺序 `stateful.Run`、Call/Step 规则、并发 `RunParallel` 线性化校验、`UseSyncTest` 及 [实战配方](examples/stateful/recipes_test.go) |
| **[端到端实战案例](examples/e2e/)** | 7 个完整系统案例：[WAL KV](examples/e2e/wal_kv_e2e_test.go)、[HTTP 会话网关](examples/e2e/http_session_server_e2e_test.go)、[Mini-Raft 租约 DST](examples/e2e/dst_leader_lease_kv_e2e_test.go)、[崩溃一致虚拟盘 WAL](examples/e2e/dst_wal_disk_e2e_test.go)、[DST+磁盘+线性化聚合包](examples/e2e/dst_linearize_bundle_e2e_test.go)、[真实 `net/http` Transport DST](examples/e2e/dst_http_transport_e2e_test.go)、[按节点虚拟时钟租约 DST](examples/e2e/dst_clock_lease_e2e_test.go) |
| **[静态代码生成示例](examples/codegen/)** | 生产代码零改动的结构体（泛型、递归、标准库领域类型）与状态接口（`ArgsGens`、严格与混合 `spec.Bundle`）— `homun/spec` |
| **[架构与设计文档](docs/DESIGN.md)** | [核心与 Choice-Tape](docs/DESIGN.md) · [生成器与定向探索](docs/GENERATORS.md) · [状态机与线性化](docs/STATEFUL.md) · [确定性仿真 (`sim`)](docs/DST.md) · [CLI 与代码生成](docs/CODEGEN.md) |
| **[缩减质量基准测试](bench/shrinking/REPORT.md)** | 对比 `rapid v1.3.0`：[jlink/shrinking-challenge](bench/shrinking/REPORT.md)（**99.5%**） · [Hypothesis 质量套件](bench/shrinking/REPORT-quality.md)（**100.0%**） |
| **[AI 代理技能包](.agents/skills/homun/SKILL.md)** | 跨代理 Agent Skills（`agy`, Codex, Claude Code）：`npx skills add ironpark/homun` |
| **[更新日志 (CHANGELOG)](CHANGELOG.md)** | 版本发布说明与 Choice-Tape Schema 兼容性记录 |

---

## 核心亮点

### 核心引擎与智能探索
- **100% Go 标准库运行时**：根模块 `github.com/ironpark/homun`（含 `gen`、`stateful`、`sim`）**零外部依赖**；CLI（`cmd/homun`）位于独立子模块，`x/tools` 与 `ggui` 绝不会污染应用 `go.mod`。
- **Go 1.27+ 现代 API 与零反射热路径**：采用具体类型泛型方法（`t.Draw("xs", gen.SliceOf(...))`、`g.Map`、`g.FlatMap`、`g.Filter`），生成与缩减路径完全不使用运行时反射。
- **统一 Choice-Tape 缩减与严格重放**：一套两阶段 shortlex 缩减器同时驱动标量、递归结构、差分测试、状态机、并发与 DST 测试，支持确定性 `v1:` 重放令牌、本地失败缓存与 `testdata/homun/` 回归语料库。
- **深度缺陷自动探索模式**：
  - **多核并行**：跨并行度结果完全一致的 `WithWorkers` / `HOMUN_WORKERS`，以及单次运行收集多个独立缺陷的 `WithMaxFailures`。
  - **Swarm 与覆盖率引导探索**：`WithSwarm()`（按次迭代动态裁剪权重分支子集）与 `WithCoverageGuided()`（结合 `go test -cover` 实时 `testing.Coverage()` + 结构／标签新颖度 + `SpliceTape` 交叉变异），无需手写目标函数即可深入稀有分支。
  - **定向搜索、差分测试与原生模糊测试**：`t.Target`/`t.TargetNamed` 爬山搜索、`homun.CheckDiff` 路径级结构对比，以及与 Go 原生 `testing.F` 无缝集成的 `homun.Fuzz`。

### 状态机与并发线性一致性
- **规则一次编写，顺序与并发通用**：使用 `stateful.StaticRule`、`Rule` 或 `BundleRule`（通过 `Bundle[T]` 管理动态句柄池，通过 `ObserveIndeterminate` 表达不确定超时）编写 Call/Step 规范。
- **内置线性化校验器**：`stateful.RunParallel` 提供精确的 `BestPrefix` / `Blocked` 故障定位、`FinalSnapshot` 崩溃恢复校验，以及基于 `UseSyncTest` 的虚拟时间气泡测试。

### 全栈确定性仿真（`homun/sim`）
在 Go 1.27 `testing/synctest` 气泡内以毫秒级速度仿真多节点分布式系统，并支持统一缩减与严格重放：
- **虚拟网络（`sim.Network[M]`）**：基于静默点封存（quiescent sealing）的确定性消息路由，支持非对称断链、延迟、丢包、乱序、重复与节点崩溃／重启（`sim.Actions`）。
- **TCP / HTTP 传输层（`sim.Transport`）**：标准兼容的 `net.Listener`、`net.Conn`（半关闭、分片、虚拟超时、可选重传）与 `http.Transport.DialContext` — 无需修改任何业务代码即可直接对 Go `net/http` 服务端和客户端进行确定性仿真。
- **崩溃一致虚拟磁盘（`sim.Disk`）**：区分 `File.Sync` 与 `SyncDir` 的双平面写时复制（CoW）虚拟文件系统，支持 `ArmPowerLoss` 操作中断电、穷举 `CrashStates`、Linux `FsyncClearDirty`、撕裂写与 `ENOSPC`（`sim.DiskActions`）。
- **按节点独立虚拟时钟（`sim.Clock`）**：为每个节点提供独立的 wall + monotonic 双时钟，支持初始偏移、漂移速率（`0.1x–10x`）、NTP 前后跳变与速率感知定时器（`sim.ClockActions`）。
- **异步 DST 线性一致性（`stateful.History[M]`）**：无需 `RunParallel`，在 `Config.Final` 静默点直接验证重叠异步客户端 RPC 的线性一致性。

### 生产零侵入代码生成与可视化调试
- **零侵入 `homun gen`**：从领域结构体（标签、泛型、自递归与互递归）及接口（`ArgsGens`、严格与 `?` 混合 `-bundle` 句柄池）仅生成 `*_homun_test.go`，生产源码绝不引入 `homun`。
- **GPU 轨迹分析器（`homun ui`）**：在单个 `CGO_ENABLED=0` 应用中交互式查看统一 `HOMUN_TRACE_JSON` 聚合包（`DST Sequence` 与集群拓扑、支持虚拟时间双向联动的 `Linearize Timeline`、`Disk Trace` 与 `Corpus Explorer`）。

---

## 缩减质量基准测试

使用相同生成器、随机种子（`1..100`）与默认缩减预算实测（`go1.27.4 darwin/arm64`，`make bench-shrinking`）：

| 测试套件 | 最优达成率 (`homun` vs `rapid v1.3.0`) | 全种子最优题数 | 平均缩减评估次数 | 总耗时 | 详细报告 |
| --- | --- | --- | --- | --- | --- |
| **jlink/shrinking-challenge** (13 × 100 种子) | **99.5%** (1293/1300) vs 63.7% | **11/13** vs 4/13 | **109** vs 4,529 | **0.34s** vs 10.91s | [`REPORT.md`](bench/shrinking/REPORT.md) |
| **Hypothesis `test_shrink_quality`** (46 × 100 种子) | **100.0%** (4600/4600) vs 79.4% | **46/46** vs 34/46 | **90** vs 4,340 | **1.75s** vs 39.51s | [`REPORT-quality.md`](bench/shrinking/REPORT-quality.md) |

### 特性对比（`homun` vs `rapid v1.3.0`）

| 能力维度 | `homun` | `rapid v1.3.0` |
| --- | --- | --- |
| **运行时依赖与 Go 版本** | 根模块纯标准库（`cmd/homun` 隔离）；Go 1.27+ | 纯标准库；Go 1.23+ |
| **结构体与接口生成** | 零反射 `homun gen`（`*_homun_test.go`、标签、泛型、自／互递归、状态机与 `-bundle`） | 运行时反射 `rapid.Make[T]()`（不支持接口／状态机代码生成） |
| **缩减引擎** | 两阶段 Choice-Tape（99.5% / 100.0%，均约 90–109 次） | 比特流缩减（63.7% / 79.4%，均约 4,340–4,529 次） |
| **状态机与线性一致性** | 顺序 `Run`、Call/Step 规则、`Bundle[T]`、`RunParallel` 与 DST `History` 线性化（`BestPrefix`/`Blocked`） | 顺序 `StateMachine`；无内置线性一致性校验器 |
| **虚拟时间与 DST（`sim`）** | `SyncTest` + `sim.Network`、`sim.Transport` (`net.Conn`/`http`)、`sim.Disk`、`sim.Clock` | `rapid.SyncTest` (Go 1.25+)；无 DST 网络／磁盘／时钟组件 |
| **引导探索与多核并行** | `t.Target`、`WithSwarm`、`WithCoverageGuided`、`t.Cover` (Wilson UCB)、`WithWorkers`、`WithMaxFailures` | 未内置 |
| **差分测试** | `homun.CheckDiff` / `DiffProperty`（双克隆隔离、路径级结构差异） | 需手动编写 |
| **模糊测试、重放与 UI** | `homun.Fuzz`、严格 `v1:` `Replay`、本地缓存、`homun replay/corpus` 与 GPU `homun ui` | `rapid.MakeFuzz`、failfile 自动保存与重放、seed/checks 参数 |

---

## 环境要求与安装

需要 **Go 1.27+**。

```bash
# 运行时库（纯 Go 标准库）
go get github.com/ironpark/homun

# 可选：安装代码生成、重放、语料库与 GPU 可视化 CLI (`homun gen/replay/corpus/ui`)
go install github.com/ironpark/homun/cmd/homun@latest

# 可选：安装跨代理 AI 编程技能包 (agy, Codex, Claude Code)
npx skills add ironpark/homun
```

---

## 快速开始

### 1. 属性测试（Property-Based Testing）

在 `homun.Check` 回调中使用 `t *homun.T` 遮蔽外层 `*testing.T`，确保每次迭代的断言失败、日志和 `Cleanup` 相互隔离，并在缩减期间安全重跑：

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

### 2. 组合生成器

API 约定：**构造与组合函数**位于 `gen` 包（`gen.SliceOf`、`gen.MapOf`、`gen.PtrOrNil`、`gen.OneOf`、`gen.Weighted`），**转换操作**为 `homun.Gen[T]` 的泛型方法（`Map`、`FlatMap`、`Filter`）。复杂结构使用 `homun.Custom` 组合：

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

### 3. 定向探索（`t.Target`）、Swarm 与覆盖率引导

通过输出需要**最大化**的有限启发式指标（最小化可传 `-metric`），引导测试探索极端输入或深层状态；也可直接开启 `homun.WithSwarm()`（`HOMUN_SWARM=1`）和／或 `homun.WithCoverageGuided()`（`HOMUN_COVERAGE_GUIDED=1`），无需手写目标函数即可自动深入复杂分支：

```go
homun.Check(t, func(t *homun.T) {
	xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 100), 0, 50))
	sum := 0
	for _, v := range xs {
		sum += v
	}
	t.Target(float64(sum)) // 最大化 sum；多指标可使用 t.TargetNamed("label", score)
	// 断言不变量...
}, homun.WithChecks(300))
```

### 4. 差分测试（`homun.CheckDiff`）与原生 Go 模糊测试

将候选实现 `Candidate` 与参考实现 `Reference` 在双克隆隔离下对比，失败时输出路径级结构差异；任意 `homun` 属性都可通过 `homun.Fuzz` 直接接入 Go 原生 `testing.F`：

```go
homun.CheckDiff(t, homun.DiffSpec[[]byte, Parsed]{
	Gen:       gen.Bytes(0, 64),
	Clone:     slices.Clone[[]byte],
	Reference: parseSlow,
	Candidate: parseFast,
	Equal:     func(ref, cand Parsed) bool { return ref == cand },
})
```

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

### 5. 状态机与并发线性一致性测试

使用 `stateful.StaticRule` / `Rule` / `BundleRule` 将被测系统调用与纯参考模型转移解耦，同一套规则既可顺序执行（`stateful.Run`），也可并发验证线性一致性（`stateful.RunParallel`）：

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

// 顺序状态机测试
stateful.Run(t, baseCfg)

// 并发线性一致性测试 (+ Go 1.27 testing/synctest 虚拟时间气泡)
stateful.RunParallel(t, stateful.ParallelConfig[*KVStore, kvModel]{
	Config:           baseCfg,
	Workers:          3,
	MaxPrefixSteps:   3,
	MaxParallelSteps: 4,
	ParallelRetries:  5,
	CloneModel:       cloneKVModel,
	EqualModel:       equalKVModel,
	HashModel:        hashKVModel,
	UseSyncTest:      true,
})
```

### 6. 静态代码生成（`homun gen`）与 CLI

在 `*_test.go` 中通过 `github.com/ironpark/homun/spec` 声明规则即可生成 `gen_homun_test.go`，生产代码完全无需改动（无需导入 `homun`、无需结构体标签、无需 `//go:generate`）：

```go
//go:generate homun gen

func _(o *Order) {
	spec.Struct(o)
	spec.Len(&o.ID, 4, 16)
	spec.Custom(&o.Email, genEmail)
	spec.Len(&o.Items, 1, 5)
	spec.Range(&o.Timeout, time.Second, 30*time.Second)
	spec.Ignore(&o.internalID)
}

func _(c Cache) { spec.Stateful(c) }
```

```bash
homun test -inject=os,time,sched,net,rand [-inject-deps] -v -race ./... # 通过 -overlay 将零修改 stdlib 接入 sim 与 sched
homun explore -duration=15m -out=artifacts -summary=github ./...        # 编译一次连续探索（去重、重放验证、CI 报告与语料晋升）
homun replay <token-or-file>                                  # 解析并查看重放元数据与选择值
homun replay -snippet=TestSortRegression <token-or-file>      # 生成可直接粘贴的 homun.Replay 回归测试
homun replay -run='^TestMyProp$' [-pkg=./...] <token-or-file> # 通过 go test 执行隔离的严格重放
homun corpus list [-dir=testdata/homun]                       # 查看已提交的 .replay 语料库
homun corpus prune [-dir=testdata/homun] [-dry-run]           # 安全清理损坏或重复条目
homun ui [-corpus=testdata/homun] [trace.json]                # 启动 GPU 轨迹可视化分析器
homun ui -demo -lang=ko                                       # 默认跟随系统语言，可指定 en、ko 或 ja。未匹配时使用英语。
homun ui -source-root=. trace.json                            # 按 K 播放或暂停，并查看记录位置对应的 Go 源码
```

---

## 内置标准生成器（`homun/gen`）

- **基础类型**：`Bool`, `Byte`, `Rune`, `RuneFrom`, `ASCII`, `AlphaNumRune`
- **整型**：`Int`, `Int8`, `Int16`, `Int32`, `Int64`, `IntRange`, `IntMin`, `IntMax`, `Uint`, `Uint8`, `Uint16`, `Uint32`, `Uint64`, `Uintptr`, `UintRange`, `UintMin`, `UintMax`
- **浮点与复数**：`Float32`, `Float64` (`WithSpecialFloats()`), `FloatRange`, `Complex64`, `Complex128`, `ComplexRange`
- **字符串与字节**：`String`, `StringN`, `StringOf`, `StringAlphaNum`, `StringUTF8`, `StringUTF8Edge`, `StringRegex`, `Bytes`, `BytesRegex`
- **集合与组合子**：`SliceOf`, `SortedSliceOf`, `UniqueSliceOf`, `UniqueSliceBy`, `Permutation`, `MapOf`, `MapOfValues`, `PtrOrNil`, `Const`, `OneOf`, `OneOfGen`, `Weighted` (`Weight`), `Recursive`
- **标准库领域类型**：`UUIDv4`, `UUIDv7`, `Time`, `TimeZone`, `TimeWithZone`, `Duration`, `SQLNull` (`sql.Null[T]`), `BigInt`, `BigIntRange`, `BigRat` (`math/big`), `IPAddr`, `IPPrefix`, `AddrPort`, `NetIP`, `NetIPNet`, `MACAddr`, `URL`, `ParsedURL`, `URLValues`, `JSONValue`, `JSONRawMessage`, `JSONTextValue`, `FSPath`, `FileMode`, `HTTPMethod`, `HTTPHeader`, `HTTPCookie`, `Email`, `MailAddress`

---

## 故障重放、缓存与常用环境变量

属性测试失败时，`homun` 会自动缩减反例并输出单行重放命令：

```bash
HOMUN_REPLAY='v1:<propHash>:<count>:<schemaHash>:<hex>' go test -run '^TestMyProp$'
```

| 环境变量 | 说明 |
| --- | --- |
| `HOMUN_CHECKS=<n>` | 覆盖每次 `homun.Check` 的测试次数（默认 `100`） |
| `HOMUN_WORKERS=<n>` | 确定性多核 `ModeCheck` 工作线程数（`homun.WithWorkers(n)`） |
| `HOMUN_SEED=<uint64>` | 固定随机种子以实现完全确定性探索 |
| `HOMUN_REPLAY=<token>` | 严格重放单个编码后的 Choice-Tape 令牌 |
| `HOMUN_SAVE_CORPUS=1` | 将缩减后的失败用例持久化至 `testdata/homun/`（`CI=true` 时忽略） |
| `HOMUN_CORPUS_PRUNE=1\|dry-run` | 清理或预览已确认 Schema 过期的语料库条目（`CI=true` 时忽略） |
| `HOMUN_CORPUS_STRICT=1` | 若语料库存在损坏、哈希不匹配或过期条目则使测试失败（推荐 CI 开启） |
| `HOMUN_HTML_TIMELINE=1\|<dir>` | 在并发或 DST 最终缩减失败时导出独立 HTML 时间线 |
| `HOMUN_TRACE_JSON=1\|<dir>\|<file.json>` | 导出 `homun.trace.v1` JSON 轨迹（可直接用 `homun ui` 打开） |
| `HOMUN_NO_CACHE=1` | 跳过本地失败缓存 |
| `HOMUN_NO_TARGET=1` | 关闭定向爬山搜索（仍保留分数校验与被动记录） |
| `HOMUN_SWARM=1` | 启用确定性 Swarm Testing（`homun.WithSwarm()`） |
| `HOMUN_COVERAGE_GUIDED=1` | 启用覆盖率引导 Choice-Tape 探索（`homun.WithCoverageGuided()`，强制顺序执行） |
| `HOMUN_STATS=1` | 输出 `Label` / `Classify` / `Cover` / `Target` 分布统计表 |
| `HOMUN_MAX_SHRINKS=<n>` | 最大缩减评估次数（默认 `1000`） |
| `HOMUN_MAX_DRAWS=<n>` | 单次迭代最大选择抽取次数（默认 `100000`） |
| `HOMUN_MAX_FAILURES=<n>` | 单次运行最多收集并分别缩减的独立失败签名数（默认 `1`） |
| `HOMUN_SHRINK=any` | 允许缩减过程中切换到不同的失败签名 |

---

## 可运行示例

`examples/` 下所有示例均可通过 `go test -race ./examples/...` 直接运行验证：

- [`examples/basic/basic_test.go`](examples/basic/basic_test.go) — 基础 PBT、标准生成器、`FlatMap`、缩减演示、`homun.Fuzz`
- [`examples/stateful/`](examples/stateful/) — 顺序 `stateful.Run`、并发 `stateful.RunParallel`、`UseSyncTest`、[实战配方](examples/stateful/recipes_test.go)
- [`examples/e2e/`](examples/e2e/) — 端到端完整案例：
  - [`wal_kv_e2e_test.go`](examples/e2e/wal_kv_e2e_test.go) — CRC32 帧 WAL + 检查点压缩 + 故障注入 + `t.TargetNamed` + 崩溃恢复
  - [`http_session_server_e2e_test.go`](examples/e2e/http_session_server_e2e_test.go) — HTTP 会话与钱包网关（`Bundle[T]`、`UseSyncTest`、`ObserveIndeterminate`、`t.Target`）
  - [`dst_leader_lease_kv_e2e_test.go`](examples/e2e/dst_leader_lease_kv_e2e_test.go) — 3 节点 Mini-Raft 租约复制 KV 确定性仿真（`sim.Network` + `homun.SyncTest`）
  - [`dst_wal_disk_e2e_test.go`](examples/e2e/dst_wal_disk_e2e_test.go) — 崩溃一致 WAL + 检查点 KV（`sim.Disk`、`DiskActions`、`ArmPowerLoss`、`CrashStates`）
  - [`dst_linearize_bundle_e2e_test.go`](examples/e2e/dst_linearize_bundle_e2e_test.go) — 3 副本 KV（`sim.Network` + `sim.Disk` + 异步 `stateful.History` 线性化 + `homun ui` 聚合包导出）
  - [`dst_http_transport_e2e_test.go`](examples/e2e/dst_http_transport_e2e_test.go) — 基于 `sim.Transport`（`net.Listener`/`net.Conn`）+ `sim.Disk` + `stateful.History` 运行零修改 Go `net/http.Server` / `http.Client`
  - [`dst_clock_lease_e2e_test.go`](examples/e2e/dst_clock_lease_e2e_test.go) — 按节点 `sim.Clock` + `sim.ClockActions` 捕获 NTP 墙钟跳变与单调时钟漂移脑裂缺陷
- [`examples/codegen/`](examples/codegen/) — 生产零侵入结构体与状态接口（`Cache`、`Repository[K, V]`、`BlobStore`、`SessionStore`）

更多细节请参阅 [`docs/TUTORIAL.md`](docs/TUTORIAL.md) 及模块化架构文档（[`docs/DESIGN.md`](docs/DESIGN.md)、[`docs/GENERATORS.md`](docs/GENERATORS.md)、[`docs/STATEFUL.md`](docs/STATEFUL.md)、[`docs/DST.md`](docs/DST.md)、[`docs/SCHED.md`](docs/SCHED.md)、[`docs/CODEGEN.md`](docs/CODEGEN.md)）。
