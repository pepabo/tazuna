# v1 から v2 へ

このページは、v1 の最後のリリースから v2.0.0 へ上げるときに必要な対応をまとめます。

> **ダウングレードについて**
>
> v2 は State の形式を変えていないので、v1 に戻せます。

## アップグレード前のチェックリスト

上から順に確認してください。詳細は各項目のリンク先にあります。

### apply の挙動

- [ ] `wait: true` の Manifest に、`Ready` condition が `True` にならない Custom Resource や、
  Bound にならない PersistentVolumeClaim が含まれていないか確かめる
  （[Custom Resource / PVC の Ready 判定](#custom-resource--pvc-を-ready-になるまで待つ)）

## 追加で必要になる権限

ありません。

## 変更点の詳細

### apply の挙動

#### Custom Resource / PVC を Ready になるまで待つ

helmfile の `wait: true` と `tazuna status` の Ready 判定に、PersistentVolumeClaim と
Custom Resource などの汎用判定を追加しました。以前はこれらを取得できた時点で Ready としていました。

- PersistentVolumeClaim は `status.phase` が `Bound` になるまで待ちます。
  `Lost` になると、`wait` はタイムアウトを待たずにエラーで終わります（`status` では `Error` と表示されます）。
- Deployment などの個別の判定を持たない Kind（Custom Resource を含む）は、
  [kstatus](https://github.com/kubernetes-sigs/cli-utils/tree/master/pkg/kstatus) 互換の判定をします。
  - `status.observedGeneration` が `metadata.generation` より古い間、`Reconciling` condition が `True` の間、
    `Ready` condition が `True` でない間は待ちます。
  - `Stalled` condition が `True` になると、`wait` はタイムアウトを待たずにエラーで終わります（`status` では `Error` と表示されます）。
  - これらの condition や `status` を持たない ConfigMap / Secret / Service などは、これまでどおり取得できた時点で Ready です。

以前は待たずに通っていた `wait: true` の Manifest が、次の場合にタイムアウトまたはエラーで終わるようになります。

- cert-manager の `Certificate` など、`Ready` condition を出す Custom Resource が `Ready` にならない
- StorageClass の `volumeBindingMode` が `WaitForFirstConsumer` で、PVC を使う Pod が後続の Manifest にある
  （Pod ができるまで PVC が `Bound` にならない）

対応は次のいずれかです。

- Ready にならない原因（Issuer の設定漏れなど）を直す
- PVC を使う Pod を同じ Manifest に置くか、PVC を含む Manifest の `wait` を外す
- 待つ必要の無いリソースを、`wait: true` でない Manifest に分ける

条件の一覧は [`tazuna status` - Kind ごとの Ready 判定](../reference/cli/status.md#kind-ごとの-ready-判定) を参照してください。

## アップグレード手順

1. [チェックリスト](#アップグレード前のチェックリスト) の対応を済ませる。
2. tazuna を v2.0.0 に上げる。
3. `tazuna status` を実行し、`NotReady` / `Error` のリソースが無いことを確かめる。
4. `tazuna apply` を実行する。
5. `tazuna.yaml` に `minimumSupportedTazunaVersion: "2.0.0"` を設定し、v1 のバイナリで処理されないようにする。

```yaml
spec:
  minimumSupportedTazunaVersion: "2.0.0"
```
