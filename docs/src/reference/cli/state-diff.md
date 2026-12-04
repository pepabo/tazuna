# `tazuna state diff`

各 Manager の Build 結果と、クラスタに保存されている State を比較し、
リソース単位の差分を出力します。クラスタは変更しません。

```text
tazuna state diff [-f tazuna.yaml] [--exit-code]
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

`context_matches` の評価は行いません。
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

## フラグ

[グローバルフラグ](./index.md#グローバルフラグ) に加えて次を受け付けます。

| フラグ        | エイリアス | 型   | デフォルト | 説明 |
|---------------|------------|------|------------|------|
| `--exit-code` | -          | bool | `false`    | 差分の有無を終了コードで返します。差分なしは `0`、エラーは `1`、差分ありは `2` です。 |

`--exit-code` を付けなければ、差分があっても終了コードは `0` です。
`always-sync` も差分として数えるので、GenesisSecret を含む `tazuna.yaml` では常に `2` になります。

## 例

```bash
tazuna state diff
tazuna state diff -f tazuna.yaml
tazuna state diff -f tazuna.yaml --exit-code
```

## 関連

- 反映は [`tazuna apply --sync`](./apply.md#state-連携---sync----prune----atomic)
- ライブクラスタとの差分検知は [`tazuna state drift`](./state-drift.md)
- 全件レンダリング結果が欲しいときは [`tazuna build`](./build.md)
- 用語: [Diff type](../../concepts/glossary.md#diff-type) / [ContentHash](../../concepts/glossary.md#contenthash)
