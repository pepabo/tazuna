# `tazuna plan`

`tazuna.yaml` で宣言された Manifest を Build した結果と、**ライブクラスタの状態** を
比較し、apply したらどう変わるかをフィールド単位で出力します。
既存のリソースは server-side dry-run で比較します。クラスタは何も変更しません。

```text
tazuna plan [-f tazuna.yaml] [--tags ...] [--no-cache | --offline]
```

## 振る舞い

1. `tazuna.yaml` をロードする。
2. `--tags` でフィルタする。
3. 各 Manifest を対応する Manager の `Build()` でレンダリングする。
4. レンダリング結果を `client.Object` 群に変換する。
5. 各オブジェクトを GVK / namespace / name で **クラスタから取得** する。
6. 取得できなかった（NotFound）オブジェクトは `+ to be created` 扱いで出力する。
7. 取得できたオブジェクトは、`apply` と同じ Server-Side Apply（field manager `tazuna`、
   `--force-conflicts` 相当）を **dry-run** で送る。API サーバが返す「適用後の姿」と
   live を unified diff にして、差分があれば `~` で出力する。
8. Job / Pod は dry-run を送らず、`apply` と同じく
   `tazuna.pepabo.com/applied-content-hash` アノテーションで作り直しの要否を判定する。
   作り直す場合は `-/+` で出力する。

ライブクラスタへ問い合わせる前に、`apply` と同じく
[`contextMatches` / `serverMatches` / `clusterUID`](./index.md#接続先の検証)
で接続先を検証します。合致しなければクラスタには触れずに終了します。

## server-side dry-run で比較する理由

Build 結果をそのまま live と比べると、API サーバが入れたデフォルト値
（Deployment の `strategy` や `progressDeadlineSeconds`、Service の `clusterIP` や
`sessionAffinity` など）や、コントローラが足したフィールドがすべて差分に出てしまいます。
dry-run の結果は、デフォルト値、admission webhook による書き換え、他の field manager が
所有するフィールドを含んだ「apply した後の姿」なので、apply で実際に変わる箇所だけが差分に出ます。

dry-run は API サーバの認可を通るので、`plan` の実行主体には次の権限が必要です。

- 対象リソースの `get`
- 既存の対象リソースへの `patch`（dry-run でも patch として認可されます）

dry-run が失敗した場合（admission webhook に拒否された、immutable なフィールドを
変えようとしている、など）、`plan` はそのリソース名を含むエラーで終了します。
`apply` でも同じ理由で失敗するので、apply の前に気付けます。

まだ存在しないリソースには dry-run を送りません。作成先の namespace が同じ apply で
作られる場合などに、dry-run が失敗するのを避けるためです。

## 出力フォーマット

```text
Manifest: nginx
  + Deployment/default/nginx-new (to be created)
  ~ ConfigMap/default/nginx-conf
        spec:
          replicas: 1
    +     replicas: 3

Manifest: cert-manager
  + Issuer/cert-manager/letsencrypt-prod (to be created)

Manifest: migrate
  -/+ Job/default/db-migrate (to be recreated)
        ...
```

- `+ <Kind/ns/name> (to be created)` — ライブクラスタにまだ存在しないリソース
- `~ <Kind/ns/name>` — 存在し、apply するとフィールドが変わるリソース。直下に
  live と dry-run 結果の unified diff（`k8s.io/apimachinery/pkg/util/diff.Diff`）が
  インデント付きで続く
- `-/+ <Kind/ns/name> (to be recreated)` — apply で削除してから作り直す Job / Pod。
  直下に live と Build 結果の unified diff が続く。こちらは dry-run ではないので、
  live を Build 結果に書かれたフィールドの範囲に絞ってから比べる（デフォルト値や
  コントローラが付けたラベルは出ない）

差分が無い場合は `No changes detected.` の 1 行だけが出ます。

### 差分計算時に除外されるフィールド

ノイズを避けるため、live と dry-run 結果の比較前に次のフィールドは取り除かれます。

- `metadata.resourceVersion` / `uid` / `generation`
- `metadata.managedFields`
- `metadata.creationTimestamp` / `selfLink`
- `status`
- `metadata.annotations."tazuna.pepabo.com/applied-content-hash"`

### Secret の値のマスク

`plan` の出力は CI のログや PR のコメントに残るため、Secret（`v1` の `Secret`）の値は
diff に出しません。比較の前に、live と dry-run 結果の両方で次の値を placeholder に置き換えます。

- `data` / `stringData` のすべての値
- `metadata.annotations."kubectl.kubernetes.io/last-applied-configuration"`
  （過去に client-side の `kubectl apply` で適用された Secret は、ここに `data` を丸ごと持っています）

unified diff は変更行の前後も文脈行として出すので、変わっていないキーの値も伏せます。
キーごとの置き換え方は次のとおりで、値そのものは出さずに、どのキーが変わるかだけが分かります。

| live と dry-run 結果の関係 | live 側 | dry-run 結果側 |
|----------------------------|---------|----------------|
| 両方にあり、値が同じ       | `(sensitive value)` | `(sensitive value)`（差分に出ない） |
| 両方にあり、値が違う       | `(sensitive value)` | `(sensitive value, changed)` |
| 片方にだけある（追加 / 削除） | `(sensitive value)` | `(sensitive value)` |

```text
Manifest: db
  ~ Secret/default/db-creds
    @@ -2,7 +2,8 @@
      "apiVersion": "v1",
      "data": {
       "host": "(sensitive value)",
    -  "password": "(sensitive value)",
    +  "password": "(sensitive value, changed)",
    +  "port": "(sensitive value)",
       "username": "(sensitive value)"
      },
      "kind": "Secret",
```

値の長さやハッシュの一部も出しません。低エントロピーな値は、ハッシュから総当たりで
復元できてしまうためです。

## スキップされる Manifest

- `name` が空の Manifest
- `type: genesissecret`（[always-sync](../../concepts/glossary.md#always-sync) のため
  plan のフィールド diff という概念に合わない）

## フラグ

[グローバルフラグ](./index.md#グローバルフラグ) に加えて次を受け付けます。

| フラグ        | エイリアス | 型       | デフォルト | 説明 |
|---------------|------------|----------|------------|------|
| `--tags`      | `-t`       | []string | `[]`       | 指定タグのいずれかが付いている Manifest だけを plan 対象にします（OR 評価）。 |
| `--no-cache`  | -          | bool     | `false`    | `type: oras` の Manifest で、キャッシュを使わずに常に registry から再取得します。 |
| `--offline`   | -          | bool     | `false`    | `type: oras` の Manifest で、registry へのアクセスを禁止します。キャッシュにヒットしなければエラーになります。 |

`--no-cache` と `--offline` は同時に指定できません。

## 例

```bash
tazuna plan
tazuna plan -f tazuna.yaml
tazuna plan -f tazuna.yaml --tags web,batch
tazuna plan -f tazuna.yaml --otlp-endpoint=localhost:4317 --otlp-insecure
```

## 関連

- 実際に反映するときは [`tazuna apply`](./apply.md)
- State 起点の差分は [`tazuna state diff`](./state-diff.md)
- 手動変更の検知は [`tazuna state drift`](./state-drift.md)
