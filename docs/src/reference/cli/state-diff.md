# `tazuna state diff`

各 Manager の Build 結果と、クラスタに保存されている State を比較し、
リソース単位の差分を出力します。クラスタは変更しません。

```text
tazuna state diff [-f tazuna.yaml] [--exit-code] [--output text|json]
```

## 振る舞い

1. `tazuna.yaml` をロードする。
2. 各 Manifest について、Manager の Build を呼び出して
   「いま `tazuna.yaml` から生成されるべきリソース」を組み立てる。
3. クラスタ上の State と突き合わせて、リソース単位で次のいずれかに分類して出力する。

| Diff type     | 意味 |
|---------------|------|
| `added`       | Build 結果には存在し、State には存在しない |
| `modified`    | 両方に存在するが、content hash が異なる |
| `removed`     | State にあるが、Build 結果には存在しない |
| `always-sync` | 差分計算をスキップし、常に同期する扱いの分類。`type: genesissecret` 由来の Secret はここに入る |

`contextMatches` の評価は行いません。
クラスタへの read アクセスのみを行い、何も変更しません。

Secret のハッシュは State に [ハッシュ鍵](../state.md#ハッシュ鍵) 付きで保存されているので、
`tazuna` namespace の Secret `tazuna-state-hash-key` も読みます。
鍵を入れる前の tazuna が保存した State（または鍵の Secret が無いとき）では、
Secret は内容が同じでも一度だけ `modified` として出ます。次の `apply` で解消します。

## `state drift` との違い

`state diff` と [`state drift`](./state-drift.md) はどちらも「差分」を表示しますが、
比較対象が違います。

| 観点         | `state diff`             | `state drift`              |
|--------------|--------------------------|----------------------------|
| 比較対象     | Build 結果 vs State      | State vs ライブクラスタ    |
| 検出する変化 | `tazuna.yaml` 側の変更   | 手動 `kubectl apply` / 手動削除 |
| 出力分類     | `added` / `modified` / `removed` / `always-sync` | `live-drifted` / `live-missing` |

`tazuna.yaml` 側の更新を反映していない drift か、クラスタ側を直接触られた drift かで
使うコマンドを切り替えると、ノイズの少ない監視を組み立てられます。

## JSON 出力

`--output json`（`-o json`）を付けると、表の代わりに JSON オブジェクトを 1 つだけ標準出力に書きます。
ログは標準エラーに出るので混ざりません。差分が無いときも `No changes detected.` ではなく JSON を出します。

```json
{
  "formatVersion": 1,
  "hasChanges": true,
  "manifests": [
    {
      "name": "ingress-nginx",
      "entries": [
        {
          "status": "modified",
          "key": "ingress-nginx/apps/Deployment/ingress-nginx/controller",
          "resource": {
            "group": "apps",
            "kind": "Deployment",
            "namespace": "ingress-nginx",
            "name": "controller"
          },
          "oldHash": "abc123...",
          "newHash": "def456..."
        }
      ]
    }
  ]
}
```

| フィールド | 説明 |
|------------|------|
| `formatVersion` | JSON の形式のバージョン。フィールドの削除や意味の変更をしたときに上げます。 |
| `hasChanges` | 差分があれば `true`。`--exit-code` の判定と同じです。 |
| `manifests[].name` | Manifest 名。差分のある Manifest だけが入ります。差分が無ければ `manifests` は空配列です。 |
| `manifests[].entries[].status` | `added` / `modified` / `removed` / `always-sync` |
| `manifests[].entries[].key` | [State key](../state.md#state-key) |
| `manifests[].entries[].resource` | State key を分解したもの。core group のリソースでは `group` が空文字、cluster-scoped のリソースでは `namespace` を省きます。 |
| `manifests[].entries[].oldHash` | State に保存されていたハッシュ。`modified` / `removed` のときだけ入ります。 |
| `manifests[].entries[].newHash` | Build 結果のハッシュ。`added` / `modified` / `always-sync` のときだけ入ります。 |

## フラグ

[グローバルフラグ](./index.md#グローバルフラグ) に加えて次を受け付けます。

| フラグ        | エイリアス | 型   | デフォルト | 説明 |
|---------------|------------|------|------------|------|
| `--exit-code` | -          | bool | `false`    | 差分の有無を終了コードで返します。差分なしは `0`、エラーは `1`、差分ありは `2` です。 |
| `--output`    | `-o`       | string | `text`   | 出力形式。`text` または `json`（[JSON 出力](#json-出力)）。 |

`--exit-code` を付けなければ、差分があっても終了コードは `0` です。
`always-sync` も差分として数えるので、GenesisSecret を含む `tazuna.yaml` では常に `2` になります。

## 例

```bash
tazuna state diff
tazuna state diff -f tazuna.yaml
tazuna state diff -f tazuna.yaml --exit-code
tazuna state diff -f tazuna.yaml --output json | jq -r '.manifests[].entries[] | select(.status == "removed") | .key'
```

## 関連

- 反映は [`tazuna apply --sync`](./apply.md#state-連携---sync----prune----atomic)
- ライブクラスタとの差分検知は [`tazuna state drift`](./state-drift.md)
- 全件レンダリング結果が欲しいときは [`tazuna build`](./build.md)
- 用語: [Diff type](../../concepts/glossary.md#diff-type) / [ContentHash](../../concepts/glossary.md#contenthash)
