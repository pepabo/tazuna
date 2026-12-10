# Drift モニタリング

このページは、`tazuna state diff` と `tazuna state drift` を **定期的に回して drift を
可視化する運用** の作り方をまとめます。
コマンドの仕様は [`tazuna state diff`](../reference/cli/state-diff.md) と
[`tazuna state drift`](../reference/cli/state-drift.md) を、
State の中身の仕様は [State の内部構造](../reference/state.md) を参照してください。

## 2 種類の drift

Tazuna が見える drift には方向の違う 2 種類があります。

| 名称               | 何の差か                                  | 検知に使うコマンド                                   |
|--------------------|-------------------------------------------|------------------------------------------------------|
| 宣言 drift         | `tazuna.yaml` から生成すべきリソース vs State | [`tazuna state diff`](../reference/cli/state-diff.md) |
| ライブ drift       | State vs ライブクラスタの実体              | [`tazuna state drift`](../reference/cli/state-drift.md) |

**宣言 drift** は「`tazuna.yaml` を更新したのに反映していない」「Manifest を外したのに
クラスタには残っている」を捉えます。**ライブ drift** は「`tazuna.yaml` は変えていないのに、
誰かが直接 `kubectl apply` した」「クラスタ側で手で消された」を捉えます。

## 何を drift と呼ぶか（宣言 drift）

ここでの drift は、`tazuna.yaml` から生成されるべきリソース集合（**Build 結果**）と、
クラスタ内 State に記録されているリソース集合の差です。
これは `tazuna state diff` の出力そのものに当たります。

| Diff type     | 検出されるケース | drift の典型例 |
|---------------|------------------|----------------|
| `added`       | Build 結果に存在し、State に無い | `tazuna.yaml` を更新して Manifest を増やしたが、まだ反映していない |
| `modified`    | 両方に存在するが内容が違う       | Helm values 変更、kustomize overlay 変更、image tag 更新の未反映 |
| `removed`     | State にあって Build 結果に無い  | Manifest を `tazuna.yaml` から外したが、リソースはクラスタに残っている |
| `always-sync` | 常に同期扱い                     | GenesisSecret 由来 Secret。drift ではなく「毎回チェックする箇所」 |

`tazuna state diff` は **クラスタの実体までは見ていません**。
クラスタに対して手で `kubectl apply` した結果（State には無いリソース）は
ここでは検出されません。Tazuna の管理対象外として無視されます。

## 出力フォーマット

`tazuna state diff` は Manifest 単位で次のような出力を出します。

```text
Manifest: ingress-nginx
  STATUS         RESOURCE                                                     HASH
  modified       ingress-nginx/apps/Deployment/ingress-nginx/controller       abc123... -> def456...

Manifest: cloud-credentials
  STATUS         RESOURCE                                                     HASH
  always-sync    cloud-credentials//Secret/default/cloud-credentials          xyz789...
```

差分が無い場合は次の 1 行だけが出ます。

```text
No changes detected.
```

「drift なし」の判定には `--exit-code` を使います。
差分なしは `0`、エラーは `1`、差分ありは `2` で終わります。
`--exit-code` を付けないと、差分があっても終了コードは `0` のままです。

## 監視のかたち

実運用での「drift モニタリング」は次のいずれか（または組み合わせ）になります。

### a. CI ジョブを定期実行する

GitHub Actions の `schedule` で 1 日に数回 `tazuna state diff` を回し、出力を保存します。

- **メリット**: 既存の CI 認証を再利用できる。差分が出たら Slack 等に投げやすい。
- **デメリット**: クラスタ接続情報を CI に持ち込む必要がある。短い周期には向かない。

ポイント:

- ジョブには **クラスタへの read 権限だけ** あれば足ります（`tazuna state diff` は
  クラスタを変更しません）。`tazuna` namespace の State（ConfigMap）に加えて、
  [ハッシュ鍵](../reference/state.md#ハッシュ鍵) の Secret `tazuna-state-hash-key` の get が要ります。
- 出力を `tazuna state diff -f path/to/tazuna.yaml --exit-code > diff.txt` のようにファイルに落とし、
  終了コードが `2` のときだけ通知を投げると、無風時のノイズが消えます。

### b. クラスタ内 Job として走らせる

`tazuna` バイナリを含むコンテナイメージを用意し、CronJob として定期実行する方法です。

- **メリット**: 認証は ServiceAccount に閉じる。短い周期にしやすい。
- **デメリット**: イメージのビルド・配布が必要。CI と同じ `tazuna.yaml` リポジトリへの
  アクセスを Job 側にも持たせる必要がある。

`type: oras` を使って `tazuna.yaml` 一式を OCI artifact として配布しておくと、Job 側で
リポジトリの clone を持たずに済みます（[`tazuna apply --offline`](../reference/cli/index.md#環境変数)
と組み合わせると registry も不要になります）。

## 通知の組み立て

通知側で読みたい情報は次の 3 つです。

- どの **Manifest** に差分があるか
- どの **Diff type** か（特に `removed` は注意）
- どの **リソース** か（State key の形式で）

State key の形式は `manifest/group/version/kind/namespace/name`（cluster-scoped は
`namespace` 抜き）で固定なので、grep ベースの後段処理に十分なります。
詳細は [State の内部構造 - State key](../reference/state.md#state-key) を参照してください。

後段で機械的に処理するなら、表を grep するより `--output json` を使うほうが確実です。
Manifest・Diff type・リソースがそれぞれフィールドに分かれて出ます
（形式は [`tazuna state diff` の JSON 出力](../reference/cli/state-diff.md#json-出力) を参照）。

```bash
# removed のエントリだけを State key で列挙する
tazuna state diff -f tazuna.yaml --output json \
  | jq -r '.manifests[].entries[] | select(.status == "removed") | .key'
```

通知の最小プロトタイプ:

```bash
rc=0
tazuna state diff -f tazuna.yaml --exit-code > diff.txt || rc=$?
case "$rc" in
  0) ;;  # 差分なし
  2) curl -X POST "$SLACK_WEBHOOK_URL" --data "$(jq -Rs '{text: .}' < diff.txt)" ;;
  *) exit "$rc" ;;  # tazuna 自体のエラー。ジョブを失敗させる
esac
```

`grep -q "No changes detected."` で判定すると、tazuna 自体がエラーで止まったときも
「差分あり」として通知されてしまいます。終了コードで分けると、エラーと差分を区別できます。

`jq -Rs '{text: .}'` は、`diff.txt` の中身を **生文字列のまま** Slack の Incoming Webhook が
期待する `{"text": "..."}` 形式 JSON に包み直すための定型です（`-R` で raw 入力、`-s` で
全行を 1 つの文字列にスラープ）。

## 検知後の対応

drift が出たときの選択肢は次のいずれかです。

- **意図した変更だった**: `tazuna apply`（`--sync` を付けると差分のみ反映）で State を
  クラスタに追従させる。
- **意図しない変更だった**:
  - **`modified`**: 誰がいつ変えたかを git log / クラスタの監査ログ等で追い、
    変更を巻き戻すか `tazuna.yaml` 側に取り込むかを判断する。
  - **`added`**: `tazuna.yaml` 側に Manifest を増やしたが反映していない、というケースが多い。
    意図に合わせて apply するか、`tazuna.yaml` 側を元に戻す。
  - **`removed`**: Tazuna から Manifest を外したが、リソースはクラスタに残っている。
    [`tazuna destroy`](../reference/cli/destroy.md) の `--tags` 絞り込みや、
    `tazuna apply --sync --prune` で片付ける。
- **GenesisSecret の `always-sync`**: drift ではないので通知から除外して構いません。

## ライブ drift の検知

`tazuna state diff` が「Build 結果 vs State」だけを見るのに対し、
[`tazuna state drift`](../reference/cli/state-drift.md) は「State vs ライブクラスタ」を
比較します。`tazuna.yaml` を変えていなくても、tazuna が書いたフィールドを
`kubectl edit` / `patch` などで手で書き換えたリソースや、`kubectl delete` で消えたリソースが検知できます。
API サーバが入れたデフォルト値や、コントローラが足したアノテーションは drift になりません。
判定の詳細は [`tazuna state drift` - 何を drift とみなすか](../reference/cli/state-drift.md#何を-drift-とみなすか)
を参照してください。

```bash
# 30 分ごとに live drift をチェックして Slack に投げる例
rc=0
tazuna state drift -f tazuna.yaml --exit-code > drift.txt || rc=$?
case "$rc" in
  0) ;;  # drift なし
  2) curl -X POST "$SLACK_WEBHOOK_URL" --data "$(jq -Rs '{text: .}' < drift.txt)" ;;
  *) exit "$rc" ;;
esac
```

出力分類は `live-drifted`（tazuna が書いたフィールドが変わった）と `live-missing`（クラスタから消えている）の
2 種類です。

`live-drifted` の基準は `apply` のたびに State へ記録されます（[liveHash](../reference/state.md#livehash)）。
基準を記録しない古い tazuna で apply した State では、一度 `apply` し直すまで `live-drifted` は出ません。

ライブ drift と宣言 drift を **両方** モニタリングするのが推奨構成です。前者は
クラスタ運用者のオペレーションミスを、後者は GitOps パイプラインの reach の問題を、
それぞれ別にあぶり出せます。

## 関連

- コマンド仕様: [`tazuna state diff`](../reference/cli/state-diff.md) /
  [`tazuna state drift`](../reference/cli/state-drift.md) /
  [`tazuna apply`](../reference/cli/apply.md)
- State の内部構造: [State の内部構造](../reference/state.md)
- 用語: [Diff type](../concepts/glossary.md#diff-type) /
  [always-sync](../concepts/glossary.md#always-sync)
