# `tazuna status`

State ConfigMap に記録されている **managed リソース** を順に取得し、
それぞれの readiness を一覧表示します。
クラスタへの read アクセスのみを行い、何も変更しません。

```text
tazuna status [-f tazuna.yaml]
```

## 振る舞い

1. `tazuna.yaml` をロードする。
2. 各 Manifest について、対応する State ConfigMap を読む。
3. State に記録されている各リソースを GVK / namespace / name で
   クラスタから取得する。
4. 取得結果から readiness を判定し、3 カラムで出力する。

`contextMatches` の評価は行いません。

## 判定基準

| ステータス  | 判定基準 |
|-------------|----------|
| `Ready`     | 実体が取得でき、Kind に応じた Ready 判定に通った |
| `NotReady`  | 実体は取得できたが、Ready 判定に通らなかった |
| `Missing`   | State には記録されているが、ライブクラスタで NotFound |
| `Error`     | NotFound 以外のエラーが取得時に発生した（権限不足、API server エラー等） |

### Kind ごとの Ready 判定

Ready 判定は Kind（group を含む）に応じて分岐します。Deployment / StatefulSet / DaemonSet / Pod /
Job / CustomResourceDefinition / PersistentVolumeClaim は Kind ごとの条件で判定し、**それ以外の Kind（Custom Resource を含む）は
[kstatus](https://github.com/kubernetes-sigs/cli-utils/tree/master/pkg/kstatus) 互換の汎用判定** をします。
別の group にある同名 Kind の Custom Resource（例: `example.com/v1` の `Deployment`）も汎用判定で扱います。

`metadata.generation` を持つ Deployment / StatefulSet / DaemonSet は、どれも
`status.observedGeneration >= metadata.generation`（コントローラが最新の spec を観測済み）であることが前提です。
更新直後の古い status のままでは `Ready` になりません。

| Kind          | Ready の条件 |
|---------------|--------------|
| `Deployment`  | `spec.replicas`（未指定なら 1）を `desired` として、`status.updatedReplicas` / `status.replicas` / `status.readyReplicas` / `status.availableReplicas` がすべて `desired` と等しい。旧 Pod が残っている間は `Ready` にならない（`replicas: 0` でも同じ） |
| `StatefulSet` | `status.replicas` と `status.readyReplicas` が `spec.replicas`（未指定なら 1）と等しい。`updateStrategy.type: OnDelete` ならこれだけで `Ready`。`rollingUpdate.partition` が 1 以上なら `status.updatedReplicas >= replicas - partition`。それ以外は `status.updatedReplicas == replicas` かつ `status.currentRevision == status.updateRevision` |
| `DaemonSet`   | `status.numberReady` と `status.numberAvailable` が `status.desiredNumberScheduled` と等しい。`OnDelete` 以外では `status.updatedNumberScheduled` も等しい。対象ノードが 0（`desiredNumberScheduled == 0`）なら `Ready` |
| `Pod`         | `status.phase == "Running"` かつ `Ready` condition が `True` |
| `Job`         | `Complete` condition が `True`。`Failed` condition が `True` の場合は `Error` |
| `CustomResourceDefinition` | `Established` condition が `True` |
| `PersistentVolumeClaim` | `status.phase == "Bound"`。`Lost` の場合は `Error` |
| その他（汎用判定） | 下記の汎用判定に従う |

汎用判定は、次の順に見て最初に当てはまったもので決まります。

1. `status.observedGeneration` があり、`metadata.generation` より小さい → `NotReady`
2. `Stalled` condition が `True` → `Error`
3. `Reconciling` condition が `True` → `NotReady`
4. `Ready` condition がある → その `status` が `True` なら `Ready`、それ以外（`False` / `Unknown`）は `NotReady`
5. どれにも当てはまらない → `Ready`

`status.observedGeneration` を持たないリソースでは 1 を判定しません。
status や上記の condition を持たない ConfigMap / Secret / Service / Ingress 等は 5 に当たるので、
readiness 概念を本来持たないリソースを `NotReady` で塗りつぶすことはありません。
cert-manager の `Certificate` や Flux / Crossplane のリソースなど、`Ready` / `Reconciling` / `Stalled` の
condition を出す Custom Resource は、その condition に従って判定されます。
これらの condition を出さない Custom Resource で固有の readiness を見たい場合は、
別途 [Test plugin](../test-plugin.md) の `WaitUntil` を CEL で書くのが筋となります。

## 出力フォーマット

3 カラム（STATUS / KIND / NAMESPACE/NAME）で出します。cluster-scoped リソースは
NAMESPACE/NAME 列に namespace が付かず NAME のみが出ます。

```text
Manifest: ingress-nginx
  STATUS    KIND                 NAMESPACE/NAME
  Ready     Deployment           ingress-nginx/controller
  Ready     Service              ingress-nginx/controller
  Ready     ConfigMap            ingress-nginx/controller
  NotReady  Deployment           ingress-nginx/admission-webhook
  Missing   Secret               ingress-nginx/missing-tls

Manifest: cloud-credentials
  (no state)
```

State がまだ作られていない（一度も apply / sync されていない）Manifest は
`(no state)` と表示されます。

## フラグ

[グローバルフラグ](./index.md#グローバルフラグ) 以外に固有フラグはありません。

## 例

```bash
tazuna status
tazuna status -f tazuna.yaml
tazuna status -f tazuna.yaml --otlp-endpoint=localhost:4317 --otlp-insecure
```

## 関連

- 宣言 vs State の差分は [`tazuna state diff`](./state-diff.md)
- 手動変更の検知は [`tazuna state drift`](./state-drift.md)
- 適用は [`tazuna apply`](./apply.md)
- 用語: [State](../../concepts/glossary.md#state)
