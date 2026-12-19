![homun](docs/assets/banner.webp)

[![CI](https://github.com/ironpark/homun/actions/workflows/ci.yml/badge.svg)](https://github.com/ironpark/homun/actions/workflows/ci.yml)
[![Go Reference](https://pkg.go.dev/badge/github.com/ironpark/homun.svg)](https://pkg.go.dev/github.com/ironpark/homun)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

[English](README.md) | [한국어](README.ko.md) | 日本語 | [简体中文](README.zh-CN.md)

**Go 1.27+ 向けプロパティベーステスト（PBT）・ステートフル・線形化可能性（Linearizability）・決定論的シミュレーションテスト（DST）フレームワーク — 生成・縮小パスでリフレクション不使用、100% Go 標準ライブラリランタイム。**

`homun` は、プロパティベーステスト・モデルベース並行性検証・決定論的ネットワーク／HTTP／ディスク／クロックシミュレーションを単一の Choice-Tape エンジン上に統合します。2段階 shortlex シュリンカー、厳密な `v1:` リプレイ、静的コード生成（`homun gen`）、GPU ビジュアルトレースインスペクタ（`homun ui`）をまとめて提供します。

> **`homun` が初めての方へ**: まずは **[ステップバイステップ・チュートリアル](docs/TUTORIAL.md)**（[한국어](docs/TUTORIAL.ko.md)）を読むか、`go test -v -race ./examples/...` で下記のサンプルを動かしてみてください。

![homun が並列テストで古い値の読み込みバグを検出します。プロパティテストでは [157, 178] を最小反例 [100] に縮小し、Choice-Tape から失敗を再現します。](docs/assets/homun.svg)

| リソース | 内容 |
| --- | --- |
| **[チュートリアル](docs/TUTORIAL.md)** ([KO](docs/TUTORIAL.ko.md)) | 全7章のハンズオンガイド: PBT → ジェネレータ → `Cover`/統計 → ファジング＆コーパス → Stateful → 並列＆`synctest` → `homun gen` |
| **[基本 PBT・ファジング例](examples/basic/basic_test.go)** | `homun.Check`、正規表現・再帰・標準型ジェネレータ、`t.Cover` & `WithStats`、縮小デモ、`homun.Fuzz` |
| **[Stateful・並列線形化例](examples/stateful/)** | 逐次 `stateful.Run`、Call/Step ルール、並列 `RunParallel` 線形化検証、`UseSyncTest`、[実践レシピ](examples/stateful/recipes_test.go) |
| **[エンドツーエンド実例](examples/e2e/)** | 7つのフルスタック例: [WAL KV](examples/e2e/wal_kv_e2e_test.go)、[HTTP セッションゲートウェイ](examples/e2e/http_session_server_e2e_test.go)、[Mini-Raft リース DST](examples/e2e/dst_leader_lease_kv_e2e_test.go)、[クラッシュ整合 Disk WAL](examples/e2e/dst_wal_disk_e2e_test.go)、[DST+Disk+線形化バンドル](examples/e2e/dst_linearize_bundle_e2e_test.go)、[実 `net/http` Transport DST](examples/e2e/dst_http_transport_e2e_test.go)、[ノード別 Clock リース DST](examples/e2e/dst_clock_lease_e2e_test.go) |
| **[静的コード生成例](examples/codegen/)** | プロダクション無改変の構造体（ジェネリクス・再帰・標準ドメイン型）および状態インタフェース（`ArgsGens`、strict・混合 `spec.Bundle`）— `homun/spec` |
| **[アーキテクチャ設計書](docs/DESIGN.md)** | [コア＆Choice-Tape](docs/DESIGN.md) · [ジェネレータ＆ターゲット探索](docs/GENERATORS.md) · [Stateful＆線形化](docs/STATEFUL.md) · [DST (`sim`)](docs/DST.md) · [CLI＆コード生成](docs/CODEGEN.md) |
| **[縮小品質ベンチマーク](bench/shrinking/REPORT.md)** | `rapid v1.3.0` 比較: [jlink/shrinking-challenge](bench/shrinking/REPORT.md)（**99.5%**） · [Hypothesis 品質スイート](bench/shrinking/REPORT-quality.md)（**100.0%**） |
| **[AI エージェントスキル](.agents/skills/homun/SKILL.md)** | 共通 Agent Skills パッケージ（`agy`, Codex, Claude Code）: `npx skills add ironpark/homun` |
| **[変更履歴 (CHANGELOG)](CHANGELOG.md)** | リリースノートおよび Choice-Tape スキーマ互換性メモ |

---

## 主な特長

### コアエンジンと高度な探索
- **100% Go 標準ライブラリランタイム**: ルートモジュール `github.com/ironpark/homun`（`gen`, `stateful`, `sim` を含む）は**外部依存ゼロ**。CLI（`cmd/homun`）は別モジュールに隔離されているため、`x/tools` や `ggui` がアプリの `go.mod` に混入しません。
- **Go 1.27+ の書き心地とリフレクションレスなホットパス**: 具体型のジェネリックメソッド（`t.Draw("xs", gen.SliceOf(...))`, `g.Map`, `g.FlatMap`, `g.Filter`）を採用し、生成・縮小パスで実行時リフレクションを行いません。
- **統一 Choice-Tape 縮小と厳密なリプレイ**: 単一の2段階 shortlex シュリンカーがスカラー・再帰・差分・ステートフル・並列・DST テスト全体に一貫動作し、決定論的な `v1:` リプレイトークン、ローカル失敗キャッシュ、`testdata/homun/` 回帰コーパスを提供します。
- **深いバグを自動で掘り当てる探索モード**:
  - **マルチコア**: 並列ワーカー数に依存せず同一結果を保証する `WithWorkers` / `HOMUN_WORKERS` と、複数バグを一度に収集・縮小する `WithMaxFailures`。
  - **Swarm & カバレッジ誘導探索**: `WithSwarm()`（試行ごとの分岐サブセット化）と `WithCoverageGuided()`（`go test -cover` のリアルタイム `testing.Coverage()` + 構造／ラベル新規性 + `SpliceTape` 交叉）により、手動スコア関数なしで深い分岐を自動探索します。
  - **ターゲット・差分・ファジング**: `t.Target`/`t.TargetNamed` ヒルクライミング、`homun.CheckDiff` のパス単位構造差分、ネイティブ `homun.Fuzz`（`testing.F`）連携。

### ステートフル＆並行線形化可能性検証
- **ルールを一度書けば逐次・並列の両方で検証**: `stateful.StaticRule` / `Rule` / `BundleRule`（`Bundle[T]` による動的ハンドルプール、`ObserveIndeterminate` による曖昧なタイムアウト）で Call/Step 仕様を記述します。
- **組み込み線形化可能性チェッカー**: `stateful.RunParallel` が `BestPrefix` / `Blocked` による失敗箇所特定、`FinalSnapshot` クラッシュ検証、`UseSyncTest` 仮想時間バブルとともに並行履歴を検証します。

### フルスタック決定論的シミュレーション（`homun/sim`）
Go 1.27 の `testing/synctest` バブル上でマルチノード分散システムをミリ秒単位でシミュレーションし、そのまま縮小・再現できます。
- **ネットワーク（`sim.Network[M]`）**: 静止点シーリングに基づくメッセージルーティング — 非対称分断、遅延、ドロップ、順序入替、重複、ノードクラッシュ／再起動（`sim.Actions`）。
- **TCP / HTTP（`sim.Transport`）**: 標準互換の `net.Listener`、`net.Conn`（half-close・チャンク分割・仮想デッドライン・任意再送）、`http.Transport.DialContext` — 既存の Go `net/http` サーバ＆クライアントを無改変で DST に載せられます。
- **仮想ディスク（`sim.Disk`）**: `File.Sync` と `SyncDir` を分離した2平面 CoW クラッシュ整合ファイルシステム — `ArmPowerLoss`、網羅的 `CrashStates`、Linux `FsyncClearDirty`、torn write、`ENOSPC`（`sim.DiskActions`）。
- **ノード別仮想クロック（`sim.Clock`）**: ノードごとに独立した wall + monotonic クロック — skew、ドリフト倍率（`0.1x–10x`）、NTP 前後 wall ジャンプ、倍率追従タイマー（`sim.ClockActions`）。
- **非同期 DST 線形化（`stateful.History[M]`）**: `RunParallel` を使わず `Config.Final` 内で重複する非同期クライアント RPC 履歴の線形化可能性を検証。

### Zero-Leak コード生成とビジュアルデバッグ
- **Production Zero-Leak `homun gen`**: 構造体（タグ・ジェネリクス・自己／相互再帰）およびインタフェース（`ArgsGens`、strict・`?` 混合 `-bundle` プール）から `*_homun_test.go` のみを生成。プロダクションコードは `homun` を一切 import しません。
- **GPU トレースインスペクタ（`homun ui`）**: 統合 `HOMUN_TRACE_JSON` バンドル（`DST Sequence` + クラスタトポロジ、仮想時間クロスリンク対応 `Linearize Timeline`、`Disk Trace`、`Corpus Explorer`）を単一の `CGO_ENABLED=0` アプリで対話的に解析できます。

---

## 縮小品質ベンチマーク

同一ジェネレータ・シード（`1..100`）・既定縮小予算での実測比較（`go1.27.4 darwin/arm64`, `make bench-shrinking`）：

| スイート | 最適到達率 (`homun` vs `rapid v1.3.0`) | 全シード最適課題 | 平均縮小評価回数 | 総実行時間 | レポート |
| --- | --- | --- | --- | --- | --- |
| **jlink/shrinking-challenge** (13 × 100 seeds) | **99.5%** (1293/1300) vs 63.7% | **11/13** vs 4/13 | **109** vs 4,529 | **0.34s** vs 10.91s | [`REPORT.md`](bench/shrinking/REPORT.md) |
| **Hypothesis `test_shrink_quality`** (46 × 100 seeds) | **100.0%** (4600/4600) vs 79.4% | **46/46** vs 34/46 | **90** vs 4,340 | **1.75s** vs 39.51s | [`REPORT-quality.md`](bench/shrinking/REPORT-quality.md) |

### 機能比較（`homun` vs `rapid v1.3.0`）

| 機能領域 | `homun` | `rapid v1.3.0` |
| --- | --- | --- |
| **ランタイム＆Go バージョン** | ルート標準ライブラリのみ（`cmd/homun` 分離）; Go 1.27+ | 標準ライブラリのみ; Go 1.23+ |
| **構造体・インタフェース生成** | リフレクション不使用 `homun gen`（`*_homun_test.go`, タグ, ジェネリクス, 自己/相互再帰, 状態＆`-bundle`） | 実行時リフレクション `rapid.Make[T]()`（インタフェース・状態コード生成なし） |
| **縮小エンジン** | 2段階 Choice-Tape（99.5% / 100.0%, 平均 90〜109回） | ビットストリーム（63.7% / 79.4%, 平均 4,340〜4,529回） |
| **ステートフル＆線形化検証** | 逐次 `Run`、Call/Step ルール、`Bundle[T]`、`RunParallel` & DST `History` 線形化（`BestPrefix`/`Blocked`） | 逐次 `StateMachine`; 組み込み線形化チェッカーなし |
| **仮想時間＆DST（`sim`）** | `SyncTest` + `sim.Network`, `sim.Transport` (`net.Conn`/`http`), `sim.Disk`, `sim.Clock` | `rapid.SyncTest` (Go 1.25+); DST ネットワーク／ディスク／クロックなし |
| **誘導探索＆マルチコア** | `t.Target`, `WithSwarm`, `WithCoverageGuided`, `t.Cover` (Wilson UCB), `WithWorkers`, `WithMaxFailures` | 組み込みなし |
| **差分テスト** | `homun.CheckDiff` / `DiffProperty`（二重クローン隔離、パス単位構造差分） | 手動実装 |
| **ファジング・リプレイ・UI** | `homun.Fuzz`、厳密 `v1:` `Replay`、ローカルキャッシュ、`homun replay/corpus` & GPU `homun ui` | `rapid.MakeFuzz`、failfile 保存／再現、seed/checks フラグ |

---

## 動作要件とインストール

**Go 1.27+** が必要です。

```bash
# ランタイムライブラリ（標準ライブラリのみ）
go get github.com/ironpark/homun

# 任意: コード生成・リプレイ・コーパス・GPU ビジュアルインスペクタ CLI (`homun gen/replay/corpus/ui`)
go install github.com/ironpark/homun/cmd/homun@latest

# 任意: AI コーディングエージェント共通スキルのインストール (agy, Codex, Claude Code)
npx skills add ironpark/homun
```

---

## クイックスタート

### 1. プロパティベーステスト

`homun.Check` 内のコールバック引数を `t *homun.T` として外側の `*testing.T` をシャドーイングすることで、各イテレーションの失敗・ログ・`Cleanup` が隔離され、縮小中も安全に再評価されます。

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

### 2. ジェネレータの組み合わせ

API ルール：**生成・合成関数**は `gen` パッケージの自由関数（`gen.SliceOf`, `gen.MapOf`, `gen.PtrOrNil`, `gen.OneOf`, `gen.Weighted`）、**変換**は `homun.Gen[T]` のジェネリックメソッド（`Map`, `FlatMap`, `Filter`）です。構造体の命令的な構築には `homun.Custom` を使います。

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

### 3. ターゲット探索（`t.Target`）・Swarm・カバレッジ誘導探索

有限のヒューリスティックスコアを**最大化**（最小化したい場合は `-metric`）することで、バッファ飽和や深いキューなど極端な入力へ探索を誘導できます。手動スコアなしで深い状態や分岐を探索したい場合は、`homun.WithSwarm()`（`HOMUN_SWARM=1`）や `homun.WithCoverageGuided()`（`HOMUN_COVERAGE_GUIDED=1`）を有効にしてください。

```go
homun.Check(t, func(t *homun.T) {
	xs := t.Draw("xs", gen.SliceOf(gen.IntRange(0, 100), 0, 50))
	sum := 0
	for _, v := range xs {
		sum += v
	}
	t.Target(float64(sum)) // sum を最大化; 複数指標は t.TargetNamed("label", score)
	// 不変条件を検証...
}, homun.WithChecks(300))
```

### 4. 差分テスト（`homun.CheckDiff`）とネイティブ Go ファジング

`Candidate` 実装を `Reference` オラクルと二重クローン隔離＋構造的パス差分で比較できます。任意の `homun` プロパティは `homun.Fuzz` でそのまま Go の `testing.F` に接続可能です。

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

### 5. ステートフル＆並行線形化テスト

副作用を伴う SUT 呼び出しと純粋な参照モデル遷移を `stateful.StaticRule` / `Rule` / `BundleRule` で分離して記述すると、同一ルールで逐次（`stateful.Run`）と並列線形化検証（`stateful.RunParallel`）の両方を実行できます。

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

// 逐次モデルベーステスト
stateful.Run(t, baseCfg)

// 並列線形化検証 (+ Go 1.27 testing/synctest 仮想時間バブル)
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

### 6. 静的コード生成（`homun gen`）と CLI

`*_test.go` に `github.com/ironpark/homun/spec` で宣言を書くだけで `gen_homun_test.go` を生成できます（プロダクションファイルは `homun` の import・構造体タグ・`//go:generate` を一切必要としません）。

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
homun test -inject=os,time,sched,net,rand [-inject-deps] -v -race ./... # 無改変の stdlib を -overlay で sim・sched 実行
homun explore -duration=15m -out=artifacts -summary=github ./...        # 1回コンパイル連続探索（重複排除・リプレイ検証・CIレポート）
homun replay <token-or-file>                                  # リプレイメタデータと選択値の確認
homun replay -snippet=TestSortRegression <token-or-file>      # homun.Replay 回帰テストコード出力
homun replay -run='^TestMyProp$' [-pkg=./...] <token-or-file> # go test 経由で厳密リプレイ実行
homun corpus list [-dir=testdata/homun]                       # .replay コーパス一覧表示
homun corpus prune [-dir=testdata/homun] [-dry-run]           # 破損・重複エントリの安全な整理
homun ui [-corpus=testdata/homun] [trace.json]                # GPU トレースインスペクタ起動
homun ui -demo -lang=ja                                       # 既定はシステム言語。en、ko、ja に未対応の環境では英語で表示
homun ui -source-root=. trace.json                            # K で再生・一時停止し、記録された位置の Go ソースを表示
```

---

## 標準ジェネレータ（`homun/gen`）

- **プリミティブ**: `Bool`, `Byte`, `Rune`, `RuneFrom`, `ASCII`, `AlphaNumRune`
- **整数**: `Int`, `Int8`, `Int16`, `Int32`, `Int64`, `IntRange`, `IntMin`, `IntMax`, `Uint`, `Uint8`, `Uint16`, `Uint32`, `Uint64`, `Uintptr`, `UintRange`, `UintMin`, `UintMax`
- **浮動小数点・複素数**: `Float32`, `Float64` (`WithSpecialFloats()`), `FloatRange`, `Complex64`, `Complex128`, `ComplexRange`
- **文字列・バイト列**: `String`, `StringN`, `StringOf`, `StringAlphaNum`, `StringUTF8`, `StringUTF8Edge`, `StringRegex`, `Bytes`, `BytesRegex`
- **コレクション・コンビネータ**: `SliceOf`, `SortedSliceOf`, `UniqueSliceOf`, `UniqueSliceBy`, `Permutation`, `MapOf`, `MapOfValues`, `PtrOrNil`, `Const`, `OneOf`, `OneOfGen`, `Weighted` (`Weight`), `Recursive`
- **標準ライブラリ型**: `UUIDv4`, `UUIDv7`, `Time`, `TimeZone`, `TimeWithZone`, `Duration`, `SQLNull` (`sql.Null[T]`), `BigInt`, `BigIntRange`, `BigRat` (`math/big`), `IPAddr`, `IPPrefix`, `AddrPort`, `NetIP`, `NetIPNet`, `MACAddr`, `URL`, `ParsedURL`, `URLValues`, `JSONValue`, `JSONRawMessage`, `JSONTextValue`, `FSPath`, `FileMode`, `HTTPMethod`, `HTTPHeader`, `HTTPCookie`, `Email`, `MailAddress`

---

## 失敗再現・キャッシュ・主な環境変数

失敗時は最小反例へ縮小した上で 1 行のリプレイコマンドを出力します。

```bash
HOMUN_REPLAY='v1:<propHash>:<count>:<schemaHash>:<hex>' go test -run '^TestMyProp$'
```

| 環境変数 | 効果 |
| --- | --- |
| `HOMUN_CHECKS=<n>` | `homun.Check` のチェック回数（既定 `100`） |
| `HOMUN_WORKERS=<n>` | 決定論的マルチコア `ModeCheck` ワーカー数（`homun.WithWorkers(n)`） |
| `HOMUN_SEED=<uint64>` | 決定論的探索用 PRNG シード固定 |
| `HOMUN_REPLAY=<token>` | 単一 Choice-Tape トークンの厳密リプレイ |
| `HOMUN_SAVE_CORPUS=1` | 縮小済み失敗テープを `testdata/homun/` へ保存（`CI=true` では無効） |
| `HOMUN_CORPUS_PRUNE=1\|dry-run` | スキーマ失効済みコーパスエントリの整理／プレビュー（`CI=true` では無効） |
| `HOMUN_CORPUS_STRICT=1` | 破損・ハッシュ不一致・失効コーパス検出時に失敗させる（CI 推奨） |
| `HOMUN_HTML_TIMELINE=1\|<dir>` | 並列／DST の最終縮小失敗時に単一 HTML タイムラインを書き出し |
| `HOMUN_TRACE_JSON=1\|<dir>\|<file.json>` | `homun.trace.v1` JSON トレースを書き出し（`homun ui` で閲覧可能） |
| `HOMUN_NO_CACHE=1` | ローカル失敗キャッシュを無効化 |
| `HOMUN_NO_TARGET=1` | ターゲットヒルクライミングを無効化 |
| `HOMUN_SWARM=1` | 決定論的 Swarm Testing を有効化（`homun.WithSwarm()`） |
| `HOMUN_COVERAGE_GUIDED=1` | カバレッジ誘導 Choice-Tape 探索を有効化（`homun.WithCoverageGuided()`、逐次実行） |
| `HOMUN_STATS=1` | `Label` / `Classify` / `Cover` / `Target` の分布統計表を出力 |
| `HOMUN_MAX_SHRINKS=<n>` | 最大縮小評価回数（既定 `1000`） |
| `HOMUN_MAX_DRAWS=<n>` | 1 イテレーションあたりの最大 draw 回数（既定 `100000`） |
| `HOMUN_MAX_FAILURES=<n>` | 1 回の実行で収集・個別縮小する異なる失敗シグネチャ上限（既定 `1`） |
| `HOMUN_SHRINK=any` | 異なる失敗シグネチャへの縮小遷移を許可 |

---

## 実行可能なサンプル

`examples/` 配下のサンプルはすべて `go test -race ./examples/...` で実行できます。

- [`examples/basic/basic_test.go`](examples/basic/basic_test.go) — 基本 PBT、標準ジェネレータ、`FlatMap`、縮小デモ、`homun.Fuzz`
- [`examples/stateful/`](examples/stateful/) — 逐次 `stateful.Run`、並列 `stateful.RunParallel`、`UseSyncTest`、[実践レシピ](examples/stateful/recipes_test.go)
- [`examples/e2e/`](examples/e2e/) — フルスタック実例:
  - [`wal_kv_e2e_test.go`](examples/e2e/wal_kv_e2e_test.go) — CRC32 フレーム WAL + チェックポイントコンパクション + 障害注入 + `t.TargetNamed` + クラッシュ復旧
  - [`http_session_server_e2e_test.go`](examples/e2e/http_session_server_e2e_test.go) — HTTP セッション＆ウォレットゲートウェイ（`Bundle[T]`, `UseSyncTest`, `ObserveIndeterminate`, `t.Target`）
  - [`dst_leader_lease_kv_e2e_test.go`](examples/e2e/dst_leader_lease_kv_e2e_test.go) — 3ノード Mini-Raft リーダーリース KV シミュレーション（`sim.Network` + `homun.SyncTest`）
  - [`dst_wal_disk_e2e_test.go`](examples/e2e/dst_wal_disk_e2e_test.go) — クラッシュ整合 WAL + チェックポイント KV（`sim.Disk`, `DiskActions`, `ArmPowerLoss`, `CrashStates`）
  - [`dst_linearize_bundle_e2e_test.go`](examples/e2e/dst_linearize_bundle_e2e_test.go) — 3レプリカ KV（`sim.Network` + `sim.Disk` + 非同期 `stateful.History` 線形化 + `homun ui` バンドル出力）
  - [`dst_http_transport_e2e_test.go`](examples/e2e/dst_http_transport_e2e_test.go) — `sim.Transport`（`net.Listener`/`net.Conn`）+ `sim.Disk` + `stateful.History` 上で無改変動作する Go `net/http.Server` / `http.Client`
  - [`dst_clock_lease_e2e_test.go`](examples/e2e/dst_clock_lease_e2e_test.go) — ノード別 `sim.Clock` + `sim.ClockActions` による NTP wall ジャンプおよび単調クロックドリフト Split-Brain 検出
- [`examples/codegen/`](examples/codegen/) — Production Zero-Leak 構造体および状態インタフェース（`Cache`, `Repository[K, V]`, `BlobStore`, `SessionStore`）

詳細は [`docs/TUTORIAL.md`](docs/TUTORIAL.md) およびアーキテクチャ設計書（[`docs/DESIGN.md`](docs/DESIGN.md), [`docs/GENERATORS.md`](docs/GENERATORS.md), [`docs/STATEFUL.md`](docs/STATEFUL.md), [`docs/DST.md`](docs/DST.md), [`docs/SCHED.md`](docs/SCHED.md), [`docs/CODEGEN.md`](docs/CODEGEN.md)）をご参照ください。
