# CLI

このセクションは `tazuna` バイナリが提供するすべてのサブコマンドの仕様を、
1 コマンド 1 ページで網羅します。

ページは規約書として読まれることを想定しています。
コマンドの選び方や運用上の使い分けは [ガイド](../../guides/index.md) を、
そもそも各コマンドが何を解いているかは [概念](../../concepts/index.md) を参照してください。

## サブコマンド一覧

- [`tazuna init`](./init.md) — includes ベースの `tazuna.yaml` 雛形を生成する
- [`tazuna apply`](./apply.md) — `tazuna.yaml` をクラスタに反映する（state を書き戻す）
- [`tazuna build`](./build.md) — クラスタに触らずにレンダリング結果を出力する
- [`tazuna check`](./check.md) — `tazuna.yaml` の妥当性を検証する
- [`tazuna destroy`](./destroy.md) — Tazuna 管理リソースをクラスタから削除する
- [`tazuna plan`](./plan.md) — Build 結果とライブクラスタをフィールド単位で diff する
- [`tazuna status`](./status.md) — State に記録された managed リソースの readiness を出す
- [`tazuna state list`](./state-list.md) — State に記録されているリソースを一覧する
- [`tazuna state diff`](./state-diff.md) — Build 結果と State の差分を出す
- [`tazuna state drift`](./state-drift.md) — State とライブクラスタの drift を検知する
- [`tazuna secret-to-genesissecret`](./secret-to-genesissecret.md) — 既存 Secret を 1Password と GenesisSecret に書き出す
- [`tazuna tags`](./tags.md) — `tazuna.yaml` に書かれているタグを一覧する
- [`tazuna version`](./version.md) — バージョン情報を出力する

## グローバルフラグ

すべてのサブコマンドが継承する persistent フラグです。

| フラグ              | エイリアス | 型     | デフォルト    | 説明 |
|---------------------|------------|--------|---------------|------|
| `--file-path`       | `-f`       | string | `tazuna.yaml` | `tazuna.yaml` のパス。 |
| `--log-level`       | `-l`       | string | `info`        | ログレベル。`debug` / `info` / `warn` / `error` のいずれか。 |
| `--otlp-endpoint`   | -          | string | `""`          | OpenTelemetry の OTLP/gRPC エンドポイント（例: `localhost:4317`）。空文字なら no-op tracer が使われ外部依存ゼロのまま動く。 |
| `--otlp-insecure`   | -          | bool   | `false`       | OTLP exporter でプレーンテキスト gRPC を使う（TLS 無し）。付けなければ TLS（ホストのルート CA で検証）で送る。平文の collector（ローカルの Jaeger など）に送るときだけ付ける。 |
| `--version`         | -          | -      | -             | ルートコマンドにのみ付くフラグ。バージョン情報を出して終了する。`tazuna version` と等価。 |

## 共通の振る舞い

### kubeconfig

クラスタアクセスを行うサブコマンドは、起動時に kubeconfig をロードし、
**current-context が指すクラスタ** に対して動作します。
`--kubeconfig` 相当のフラグは Tazuna 側では持たず、kubeconfig は次の順で決まります。

1. `KUBECONFIG` 環境変数が未設定で、Pod 内で動いている（in-cluster config が使える）なら、
   その Pod の ServiceAccount で in-cluster の API サーバに接続します。
2. それ以外は kubectl と同じ解決ルール（`KUBECONFIG`、なければ `~/.kube/config`）で
   kubeconfig を読み、その current-context に接続します。

### 接続先の検証

`tazuna.yaml` に `spec.contextMatches` / `spec.serverMatches` / `spec.clusterUID` の
いずれかが設定されている場合、**クラスタに触る直前** に接続先を照合します。
照合する context 名と API サーバ URL は、接続に使うクライアントと同じ kubeconfig の
読み込みから取ります。

- 評価が走るコマンド: `plan` / `apply` / `destroy`
- 評価が走らないコマンド: `build` / `check` / `status` / `state list` /
  `state diff` / `state drift` / `tags` / `version` / `secret-to-genesissecret`

`contextMatches` の評価モードは `spec.contextMatchMode`（`or` / `and`、デフォルト `or`）に従います。
詳細は [`tazuna.yaml` スキーマ - contextMatches](../tazuna-yaml.md#contextmatches) /
[serverMatches](../tazuna-yaml.md#servermatches) / [clusterUID](../tazuna-yaml.md#clusteruid) を参照。

### tazuna.yaml のバリデーション

`apply` / `build` / `destroy` / `check` / `tags` は、いずれも実行の最初に
`tazuna.yaml` をロードしてバリデーションします。
バリデーションで失敗するとクラスタには触れません。
チェック項目の一覧は [`tazuna.yaml` スキーマ - バリデーションのまとめ](../tazuna-yaml.md#バリデーションのまとめ) を参照。

加えて、`tazuna.yaml` をロードする **すべて** のコマンド（上記に `plan` / `status` /
`state list` / `state diff` / `state drift` を含む）で、ロード時点で
`spec.minimumSupportedTazunaVersion` と実行中の tazuna のバージョンが比較されます。
実行中のバージョンが下回る場合はその場でエラー終了します。詳細は
[`tazuna.yaml` スキーマ - `minimumSupportedTazunaVersion`](../tazuna-yaml.md#minimumsupportedtazunaversion) を参照。

### 終了コード

| 終了コード | 意味 |
|------------|------|
| `0`        | 成功 |
| `1`        | 失敗。標準エラーに `error: ...` 形式でエラーが出力されます。 |
| `2`        | `--exit-code` を付けた [`plan`](./plan.md) / [`state diff`](./state-diff.md) / [`state drift`](./state-drift.md) で、差分または drift が見つかった。エラーではないので標準エラーには何も出ません。 |

`1` は CI でそのまま失敗扱いにできます。
`2` を返すのは `--exit-code` を付けた `plan` / `state diff` / `state drift` だけです。
フラグを付けなければ、差分があっても `0` で終わります。

`destroy` は、環境変数 `TAZUNA_DESTROY_EXECUTABLE=true` が無いと `1` で終わります
（[`tazuna destroy`](./destroy.md#振る舞い)）。

## 環境変数

CLI フラグに加えて、Tazuna が参照する環境変数を一覧にしておきます。

| 環境変数                       | 値          | 影響するコマンド   | 効果 |
|--------------------------------|-------------|--------------------|------|
| `TAZUNA_DESTROY_EXECUTABLE`    | `true`      | `destroy`          | これが `true` に設定されていない限り、`destroy` は実体の削除を行いません。プロンプトで Yes と答えても、この環境変数が無ければ何も起こりません。 |
| `KUBECONFIG`                   | パス        | クラスタを触る全コマンド | 通常の kubectl と同じ kubeconfig 解決ルールに従います。 |

> 旧 `TAZUNA_STATE_SYNC_DELETE` 環境変数は、`tazuna state sync` の削除に伴って廃止されています。
> `removed` 分類のリソースを削除したい場合は [`tazuna apply --sync --prune`](./apply.md#state-連携---sync----prune----atomic) を使ってください。
