# `tazuna apply`

`tazuna.yaml` で宣言された Manifest 群をクラスタへ反映します。
Tazuna の中心となるコマンドです。

```text
tazuna apply [-f tazuna.yaml] [--tags ...] [--no-cache | --offline]
             [--sync [--prune [--max-prune N]] [--atomic]] [--parallelism N]
```

## 振る舞い

実行順序は次のとおりです。クラスタに触れるのは 5 以降です。

1. `tazuna.yaml` をロードしてバリデーションする。
2. `spec.contextMatches` / `spec.serverMatches` / `spec.clusterUID` が設定されていれば、
   接続先の context 名 / API サーバ URL / `kube-system` の UID と照合する。合致しなければ即終了する。
3. `--tags` でフィルタする。
   選ばれた Manifest の `dependsOn` にタグで除外された Manifest が含まれていれば、
   クラスタに触れずにエラー終了する（依存先のタグも `--tags` に含める）。
4. `manifests[]` を **`dependsOn` から導出した層** に分割する。
   `dependsOn` が 1 つも使われていなければ層数 = manifest 数となり、
   従来の宣言順・順次実行と完全に同じ挙動になる。
5. 適用対象の Manifest すべての **state ロック**（`tazuna` namespace の Lease）を取る。
   別の `apply` が保持していれば、どの Manifest も適用せずにエラー終了する。
   ロックは 9 の後まで保持し、終了時に解放する（[State のロック](../state.md#ロック) 参照）。
6. 各層内のマニフェストを **並列に**（最大 `--parallelism` 件）対応 Manager に渡し、クラスタへ反映する。
   1 つでも失敗したら、その層の残りをキャンセルして終了する。
7. 各 Manifest の apply 成功後、`tests` を実行する。
8. apply とテストが成功した Manifest について **state ConfigMap** に
   content hash と、適用後のライブから取った [liveHash](../state.md#livehash) を書き戻す
   （以降の `state diff` / `state drift` / `plan` の起点）。
   Secret のハッシュは [ハッシュ鍵](../state.md#ハッシュ鍵) で計算する。鍵の Secret が無ければ作る。
9. すべての Manifest 適用後、`spec.tests`（全体 Tests）を実行する。

`dependsOn` の挙動は [`dependsOn` による DAG 実行](../../concepts/depends-on.md) を参照してください。

## State 連携 (--sync / --prune / --atomic)

`tazuna apply` は **デフォルトでも state ConfigMap を書き込む** 設計です。
以前は別コマンドだった `tazuna state sync` の役割は、`--sync` フラグを付けた
`apply` に統合されました（後述の「移行: 旧 `state sync` からの置き換え」参照）。

| フラグ        | 振る舞い |
|---------------|----------|
| なし          | すべての Manifest を Manager の `Apply()` 経由で **無条件に** 反映し、その後 state を保存する。Manifest から消したリソースは削除せず、state のエントリも残す（後で `--sync --prune` を流すと削除される）。 |
| `--sync`      | 差分モードに切り替わる。各 Manager の `Build()` 結果と保存 state を比較し、`added` / `modified` / `always-sync` 分類のリソースだけを `CreateOrUpdate` する。 |
| `--sync --prune` | 上記に加え、**state にあって Build 結果に無い** リソース（`removed`）を `Delete` する。`--sync` 必須。 |
| `--sync --atomic` | 各 Manifest の state 保存を後段にまとめる。途中で 1 つでもエラーが出たら state は **一切更新せず** 終了する。まとめて保存する途中で失敗した場合は、保存済みの Manifest の state を元に戻す。クラスタに適用したリソースは戻さない。`--sync` 必須。 |

`--prune` / `--atomic` を `--sync` 無しで指定するとバリデーションエラーになります。

## prune の歯止め

レンダリング事故（values の取り違え、kustomize の path の誤りなど）で Build 結果がごっそり減ると、
`--sync --prune` は State にある Namespace / CRD / PVC などをまとめて削除してしまいます。
これを止める仕組みが 2 つあります。どちらも、引っかかった Manifest は **apply も prune も
State の保存もせず** にエラー終了します（終了コード `1`）。
判定は Manifest ごとに、その Manifest のリソースに触れる前に行います。
同じ層で並列に処理している他の Manifest や、前の層の Manifest の反映は戻しません。

- **`--max-prune N`**: 1 つの Manifest で prune するリソースが `N` 件を超えたら止める。
  `0`（デフォルト）は無制限。`--prune` 必須で、負数はエラーになる。
  件数には、種類ごとクラスタから消えていて State から外すだけのもの（CRD を手で消した CR など）は含めない。
- **削除保護アノテーション**: prune の対象のうち、**クラスタ上のオブジェクト** に
  `tazuna.pepabo.com/prevent-deletion: "true"` が付いているものがあれば止める。
  エラーメッセージに保護されたリソースを挙げる。

  ```yaml
  metadata:
    annotations:
      tazuna.pepabo.com/prevent-deletion: "true"
  ```

  - 値は `true` / `false`（`True` / `1` / `0` なども可）で解釈する。`false` 系なら保護しない。
    それ以外の解釈できない値は、取り違えで消さないよう保護として扱う。
  - prune の対象は Build 結果から消えているため、判定にはライブのオブジェクトを使う。
    Manifest に書いたアノテーションは、一度 `apply` してクラスタに載ってから効く。
  - 保護を外すには、アノテーションを `"false"` にした（または消した）Manifest を一度 `apply` するか、
    `kubectl annotate <resource> tazuna.pepabo.com/prevent-deletion-` で外す。
    Manifest から消したリソースは `apply` で更新できないので、後者を使う。
  - [`tazuna destroy`](./destroy.md#削除保護) も同じアノテーションのリソースを削除しない。
  - 通常 `apply` での Job / Pod の作り直し（Delete → Create）は対象外。

## フラグ

[グローバルフラグ](./index.md#グローバルフラグ) に加えて次を受け付けます。

| フラグ        | エイリアス | 型       | デフォルト | 説明 |
|---------------|------------|----------|------------|------|
| `--tags`      | `-t`       | []string | `[]`       | 指定したタグのいずれかが付いている Manifest だけを処理対象にします（OR 評価）。 |
| `--no-cache`  | -          | bool     | `false`    | `type: oras` の Manifest で、キャッシュを使わずに常に registry から再取得します。 |
| `--offline`   | -          | bool     | `false`    | `type: oras` の Manifest で、registry へのアクセスを禁止します。キャッシュにヒットしなければエラーになります。 |
| `--sync`      | -          | bool     | `false`    | 差分モードを有効化。state と Build 結果の差分のみを反映する。 |
| `--prune`     | -          | bool     | `false`    | state にあって Build 結果に無いリソースを削除する。`--sync` 必須。 |
| `--max-prune` | -          | int      | `0`        | 1 つの Manifest で prune してよいリソース数の上限。超える Manifest は何も変更せずにエラー終了する。`0` は無制限。`--prune` 必須。 |
| `--atomic`    | -          | bool     | `false`    | 全 Manifest 成功後にまとめて state を保存する。途中エラーで state を変更しない（適用したリソースは戻さない）。`--sync` 必須。 |
| `--parallelism` | -        | int      | `10`       | `dependsOn` の同じ層で同時に apply する Manifest 数の上限。1 以上。 |

`--no-cache` と `--offline` は同時に指定できません。

## 例

```bash
# 通常の apply (state は自動保存される)
tazuna apply -f tazuna.yaml

# タグで絞り込み
tazuna apply -f tazuna.yaml --tags web,batch

# 差分モード: state と差があるリソースだけを反映
tazuna apply -f tazuna.yaml --sync

# 差分モード + 不要リソースの削除
tazuna apply -f tazuna.yaml --sync --prune

# 1 Manifest あたり 5 件を超える prune は止める
tazuna apply -f tazuna.yaml --sync --prune --max-prune 5

# 差分モード + atomic (途中エラーで state を更新しない)
tazuna apply -f tazuna.yaml --sync --atomic

# OTLP/gRPC エンドポイントに trace を流す
tazuna apply -f tazuna.yaml --otlp-endpoint=localhost:4317 --otlp-insecure
```

## 移行: 旧 `tazuna state sync` からの置き換え

以前の Tazuna には `tazuna state sync` という別コマンドがあり、`state` と Build 結果の
差分を反映する役割を担っていました。本リファクタでこのコマンドは **削除** され、
`tazuna apply --sync` へ統合されています。対応関係は次のとおりです。

| 旧コマンド                                            | 新コマンド                                          |
|-------------------------------------------------------|-----------------------------------------------------|
| `tazuna state sync`                                   | `tazuna apply --sync`                               |
| `TAZUNA_STATE_SYNC_DELETE=true tazuna state sync`     | `tazuna apply --sync --prune`                       |
| `tazuna state sync --atomic`                          | `tazuna apply --sync --atomic`                      |

挙動上の違いとして、新しい `apply` は **`--sync` を付けなくても state を保存する** ように
なっています（旧 `apply` は state を一切書きませんでした）。これにより、`apply` 一発で
`state list` / `state diff` / `state drift` / `plan` / `status` が常に意味のある結果を返す
ようになっています。

## 関連

- 評価される [`contextMatches`](../tazuna-yaml.md#contextmatches) /
  [`serverMatches`](../tazuna-yaml.md#servermatches) / [`clusterUID`](../tazuna-yaml.md#clusteruid)
- フィルタの仕様は [`manifests[].tags`](../tazuna-yaml.md#tags)
- 反映前にレンダリングだけ確認したい場合は [`tazuna build`](./build.md)
- フィールド単位の dry-run diff は [`tazuna plan`](./plan.md)
- 反映後の readiness 確認は [`tazuna status`](./status.md)
- State 差分の参照は [`tazuna state diff`](./state-diff.md) / [`tazuna state drift`](./state-drift.md)
- 既存リソースを取り外す場合は [`tazuna destroy`](./destroy.md)
- DAG 実行モデル: [`dependsOn` による DAG 実行](../../concepts/depends-on.md)
