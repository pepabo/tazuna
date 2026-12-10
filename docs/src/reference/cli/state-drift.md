# `tazuna state drift`

State ConfigMap に記録されたリソースと、**ライブクラスタ上の実体** を突き合わせて、
手動で変更されたリソース（`live-drifted`）や、State には残っているが
ライブから取り除かれたリソース（`live-missing`）を検知します。
クラスタへの read アクセスのみを行い、何も変更しません。

```text
tazuna state drift [-f tazuna.yaml] [--exit-code] [--output text|json]
```

## 振る舞い

1. `tazuna.yaml` をロードする。
2. 各 Manifest について、対応する State ConfigMap（`tazuna` namespace の
   `tazuna-state-<manifest-name>`）を読む。
3. State に記録された各リソースを GVK / namespace / name で **クラスタから取得** する。
4. 取得できたリソースから、**tazuna が所有しているフィールドだけ** を取り出してハッシュを取る。
   State に記録された、apply 直後の同じハッシュ（`liveHash`）と突き合わせる。
5. 一致しないものを `live-drifted`、取得自体に失敗（NotFound）したものを
   `live-missing` として出力する。

`contextMatches` の評価は行いません。
`tazuna state diff` と異なり、**Build 結果は使いません**。State に記録された
ハッシュとライブの実体を比較するだけです。

## 何を drift とみなすか

tazuna は Server-Side Apply（field manager `tazuna`）で適用するので、tazuna が書いた
フィールドはライブオブジェクトの `metadata.managedFields` に tazuna の所有として記録されます。
`state drift` が見るのは、この **tazuna が所有しているフィールド** だけです。

| ライブで起きたこと                                                  | 判定            |
|---------------------------------------------------------------------|-----------------|
| tazuna が書いたフィールドを `kubectl edit` / `patch` / `scale` などで別の値にした | `live-drifted`  |
| tazuna が書いたフィールドを消した                                    | `live-drifted`  |
| 別の field manager が `--force-conflicts` 付きの apply で、tazuna のフィールドを別の値に書き換えた | `live-drifted`  |
| API サーバがデフォルト値を入れた、コントローラがアノテーションや `status` を足した | drift ではない  |
| tazuna が書いていないフィールドを手で足した                          | drift ではない  |
| リソース自体を消した                                                | `live-missing`  |

drift ではない行は、いずれも `apply` し直しても元に戻らない変更です。
`state drift` は「`apply` し直すと戻る変更」を検知する、と考えると分かりやすくなります。

基準の `liveHash` は、`apply` が適用直後のライブから記録します。`apply --sync` では、
今回適用したリソースの `liveHash` だけを記録し直します。適用しなかったリソースは
前回の値を引き継ぐので、手で変えた内容が基準に吸収されることはありません。

### `liveHash` が無い State

`liveHash` を記録しない古い tazuna が保存した State では、比べる基準がありません。
その場合 `live-drifted` は出さず、リソースごとに
`no baseline recorded for live drift detection; re-run apply to enable it` という警告ログを出します
（`live-missing` は判定し、HASH 列に `(no baseline)` と出します）。一度 `apply` すると `liveHash` が記録されます。

Secret の `liveHash` が今の [ハッシュ鍵](../state.md#ハッシュ鍵) で作られていない場合も同じ扱いです
（鍵を入れる前の tazuna が保存した State や、鍵の Secret を消した後など）。

## `state diff` との違い

| 観点                | `state diff`                       | `state drift`                      |
|---------------------|------------------------------------|------------------------------------|
| 比較対象            | Build 結果 vs State                | State vs ライブクラスタ            |
| クラスタ read       | State ConfigMap のみ               | State + 各リソース実体             |
| 検出できるもの      | `tazuna.yaml` 側の変更             | tazuna が書いたフィールドの手動変更 / 手動削除 |
| GenesisSecret       | 常に `always-sync`                 | スキップ                           |

`state diff` は「`tazuna.yaml` を更新したのにまだ反映していない」を検知し、
`state drift` は「`tazuna.yaml` は変えていないのに、誰かがクラスタを触った」を
検知する、と覚えると棲み分けが分かりやすくなります。

## 出力フォーマット

drift が見つかった場合、Manifest 単位で次のように出力します。

```text
Manifest: ingress-nginx
  STATUS         RESOURCE                                                     HASH
  live-drifted   ingress-nginx/apps/Deployment/ingress-nginx/controller       def456... (stored: abc123...)
  live-missing   ingress-nginx//ConfigMap/ingress-nginx/extra                 (stored: zzz999...)
```

drift が無い場合は次の 1 行だけが出ます。

```text
No drift detected.
```

デフォルトでは drift の有無で終了コードは変わりません。CI で「drift あり」を
検知したい場合は `--exit-code` を付けます。drift があれば終了コード `2` で終わります。

### JSON 出力

`--output json`（`-o json`）を付けると、表の代わりに JSON オブジェクトを 1 つだけ標準出力に書きます。
ログは標準エラーに出るので混ざりません。drift が無いときも `No drift detected.` ではなく JSON を出します。

```json
{
  "formatVersion": 1,
  "hasDrift": true,
  "manifests": [
    {
      "name": "ingress-nginx",
      "entries": [
        {
          "status": "live-drifted",
          "key": "ingress-nginx/apps/Deployment/ingress-nginx/controller",
          "resource": {
            "group": "apps",
            "kind": "Deployment",
            "namespace": "ingress-nginx",
            "name": "controller"
          },
          "storedHash": "abc123...",
          "liveHash": "def456..."
        },
        {
          "status": "live-missing",
          "key": "ingress-nginx//ConfigMap/ingress-nginx/extra",
          "resource": {
            "group": "",
            "kind": "ConfigMap",
            "namespace": "ingress-nginx",
            "name": "extra"
          },
          "storedHash": "zzz999..."
        }
      ]
    }
  ]
}
```

| フィールド | 説明 |
|------------|------|
| `formatVersion` | JSON の形式のバージョン。フィールドの削除や意味の変更をしたときに上げます。 |
| `hasDrift` | drift があれば `true`。`--exit-code` の判定と同じです。 |
| `manifests[].name` | Manifest 名。drift のある Manifest だけが入ります。drift が無ければ `manifests` は空配列です。 |
| `manifests[].entries[].status` | `live-drifted` / `live-missing` |
| `manifests[].entries[].key` | [State key](../state.md#state-key) |
| `manifests[].entries[].resource` | State key を分解したもの。core group のリソースでは `group` が空文字、cluster-scoped のリソースでは `namespace` を省きます。 |
| `manifests[].entries[].storedHash` | State に保存されていた `liveHash` |
| `manifests[].entries[].liveHash` | ライブから計算したハッシュ。`live-missing` のときは入りません。 |

## スキップされる Manifest

次の Manifest は drift 検知対象外として **スキップ** されます。

- `name` が空の Manifest（State key を作れないため）
- `type: genesissecret`（[always-sync](../../concepts/glossary.md#always-sync) 設計上、
  毎回 Provider から再取得するためそもそも drift という概念を持たない）
- State ConfigMap が空または存在しない Manifest（一度も apply / sync されていない）

GenesisSecret の Manifest は、`apply` でも `liveHash` を記録しません。

## フラグ

[グローバルフラグ](./index.md#グローバルフラグ) に加えて次を受け付けます。

| フラグ        | エイリアス | 型   | デフォルト | 説明 |
|---------------|------------|------|------------|------|
| `--exit-code` | -          | bool | `false`    | drift の有無を終了コードで返します。drift なしは `0`、エラーは `1`、drift ありは `2` です。 |
| `--output`    | `-o`       | string | `text`   | 出力形式。`text` または `json`（[JSON 出力](#json-出力)）。 |

## 例

```bash
tazuna state drift
tazuna state drift -f tazuna.yaml
tazuna state drift -f tazuna.yaml --exit-code
tazuna state drift -f tazuna.yaml --output json
tazuna state drift -f tazuna.yaml --otlp-endpoint=localhost:4317 --otlp-insecure
```

## KinD での再現手順

手元で `live-drifted` を再現するには次の手順がもっとも簡単です。

```bash
# 1. 普通に適用して state を作る
tazuna apply -f tazuna.yaml

# 2. tazuna が書いたフィールドを、手で別の値に変更する
#    (manifest と同じ値を書いても所有権は移らないので drift にはならない)
kubectl -n default patch deployment nginx --type=merge \
  -p '{"spec":{"replicas":5}}'

# 3. drift を検知する
tazuna state drift -f tazuna.yaml
# => live-drifted エントリが 1 件出る
```

`live-missing` は手で `kubectl delete` すると同様に再現できます。

## 関連

- 宣言 vs State の差分は [`tazuna state diff`](./state-diff.md)
- drift モニタリングの組み立て方は [Drift モニタリング](../../operations/drift-monitoring.md)
- State に記録される `liveHash`: [State の内部構造](../state.md)
- 用語: [State](../../concepts/glossary.md#state) /
  [ContentHash](../../concepts/glossary.md#contenthash)
