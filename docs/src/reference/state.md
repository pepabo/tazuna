# State の内部構造

State は、Tazuna が「自分が入れたリソース」を追跡するための記録です。
クラスタ内の **ConfigMap** に保存され、`tazuna state list` / `tazuna state diff` /
`tazuna state drift` / `tazuna status` / `tazuna plan` の起点になります。
書き込みは `tazuna apply` の成功時に自動で行われます（`--sync` 有無を問わず）。
Manifest から消したリソースのエントリは、`--prune` で削除するまで State に残ります（`--sync` 有無を問わず）。
`tazuna destroy` は、Manifest のリソースを消しきったあとにその Manifest の ConfigMap を削除します。

このページでは State の保存形式と、それを支える State key / ContentHash / Diff type の
仕様をまとめます。

## 保存場所

State は **クラスタ内** に保存されます。Tazuna のローカルファイルやリモートストレージは使いません。

| 要素           | 値                                |
|----------------|-----------------------------------|
| Namespace      | `tazuna`（無ければ自動作成される） |
| ConfigMap 名   | `tazuna-state-<manifest-name>`    |
| 形式           | `ConfigMap.data` に key/value で 1 リソース 1 エントリ |

1 つの Manifest が 1 つの ConfigMap に対応します。
`includes` 展開後の各 Manifest 名はユニーク（[`tazuna.yaml` の `name`](./tazuna-yaml.md#name) 参照）なので、
ConfigMap 名は衝突しません。

### サイズの上限

ConfigMap の `data` は key と value の合計で **1MiB** までです。
State がこれを超える場合、`apply` は ConfigMap を書き込む前に、サイズとエントリ数を添えてエラー終了します。
1 エントリはおおむね 150〜250 byte なので、数千リソースを 1 つの Manifest にまとめると上限に近づきます。
その場合は Manifest を分割してください。

## ロック

同じ Manifest に対して `apply` が同時に走ると（CI と手元など）、後から保存した側が
先に保存した側の State を上書きし、追加されたリソースが追跡から外れることがあります。
これを防ぐため、`tazuna apply` は State を読む前に **Manifest ごとのロック** を取ります。

| 要素         | 値 |
|--------------|----|
| 種類         | `coordination.k8s.io/v1` の Lease |
| Namespace    | `tazuna` |
| Lease 名     | `tazuna-lock-<manifest-name>` |
| holder       | `<hostname>/<pid>/<乱数>` |
| 有効期間     | 60 秒。保持中は 20 秒ごとに更新する |

- 対象は `apply`（`--sync` / `--prune` / `--atomic` の有無を問わない）と `destroy` です。
  `--tags` で除外した Manifest と、`name` の無い Manifest はロックしません。
- `plan` / `state list` / `state diff` / `state drift` / `status` は State を書かないので、ロックしません
  （`plan` は server-side dry-run の patch を送りますが、クラスタも State も変更しません）。
- 適用対象の Manifest のロックを最初にすべて取り、`spec.tests` まで終わってから解放します。
  1 つでも別の `apply` が保持していれば、どの Manifest も適用せずに終了コード 1 で終わります。
  エラーメッセージには保持者と有効期限が出ます。待ち合わせはしないので、必要なら CI 側で直列化するか再実行してください。
- 保持者が異常終了して解放されなかったロックは、有効期限（最後の更新から 60 秒）が過ぎると次の `apply` が引き継ぎます。
  保持者がもういないと分かっていれば、`kubectl -n tazuna delete lease tazuna-lock-<manifest-name>` で即座に解放できます。
- 実行中にロックを失った場合（他者に奪われた・60 秒間更新できなかった）、`apply` はそれ以降のリソース適用と State 保存を止めてエラー終了します。

`apply` を実行する主体には、`tazuna` namespace の ConfigMap に加えて Lease と
[ハッシュ鍵](#ハッシュ鍵) の Secret の権限が必要です
（`tazuna` namespace が無い場合に作成するため、cluster-scoped の `namespaces` の get / create も必要です）。

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: tazuna-state
  namespace: tazuna
rules:
- apiGroups: [""]
  resources: ["configmaps"]
  verbs: ["get", "create", "update"]
- apiGroups: ["coordination.k8s.io"]
  resources: ["leases"]
  verbs: ["get", "create", "update", "delete"]
# ハッシュ鍵。create は resourceNames で絞れないので別のルールにする
- apiGroups: [""]
  resources: ["secrets"]
  resourceNames: ["tazuna-state-hash-key"]
  verbs: ["get"]
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["create"]
```

`state diff` / `state drift` を実行する主体には、ConfigMap の get に加えて、
ハッシュ鍵の Secret（`tazuna-state-hash-key`）の get が必要です。

`destroy` を実行する主体には、`tazuna` namespace の ConfigMap の get / delete と、
Lease の get / create / update / delete が必要です（ハッシュ鍵は使いません）。
`tazuna` namespace が無い場合に作成するため、`namespaces` の get / create も必要です。

## State key

State key は、ConfigMap 内の 1 エントリを指す識別子です。
構造体としては `manifestName` / `group` / `kind` / `namespace` / `name` を持ち、
文字列化のフォーマットは次の 2 通りです。

| リソースのスコープ | 形式                                                  | パート数 |
|--------------------|-------------------------------------------------------|----------|
| namespaced         | `{manifest}/{group}/{kind}/{namespace}/{name}`        | 5        |
| cluster-scoped     | `{manifest}/{group}/{kind}/{name}`                    | 4        |

`group` は core group（`""`）の場合は空セグメントになります。
例: core/v1 の `ConfigMap`（namespaced）であれば、`my-manifest//ConfigMap/default/my-cm` のように
2 つ目のスラッシュ間が空になります。

### API version とスコープの扱い

State key には **API version を含めません**。
`v1beta1` から `v1` への昇格のように apiVersion だけが変わっても、同じオブジェクトは同じ key になります。
削除（`apply --sync --prune`）やライブオブジェクトの取得（`state drift` / `status`）で使う version は、
クラスタの discovery 情報（RESTMapper）から preferred version を引きます。
種類そのものがクラスタから消えている場合（CRD ごと削除された等）は、オブジェクトも存在しないものとして扱います。

`namespace` セグメントの有無は、manifest に書かれた `metadata.namespace` ではなく
**リソースの種類のスコープ** で決まります。
`defaultNamespace` は cluster-scoped リソースにも注入されますが、key にも ContentHash にも入りません。
そのため `defaultNamespace` を変えても、cluster-scoped リソースが `removed` と判定されて
`--prune` で削除されることはありません。
スコープは RESTMapper で判定し、まだクラスタに登録されていない CRD のカスタムリソースについては、
同じ Manifest 内の CRD 定義（`spec.scope`）を使います。
どちらでも判定できない場合は `metadata.namespace` の有無で判定し、警告を出します。

### schema version と旧形式からの移行

`_metadata` の `schemaVersion` は、key 形式のバージョンを表します。

| `schemaVersion` | key 形式 |
|-----------------|----------|
| なし（= 1）     | `{manifest}/{group}/{version}/{kind}/[{namespace}/]{name}`（旧形式） |
| `2`             | `{manifest}/{group}/{kind}/[{namespace}/]{name}`（現行） |

旧形式の State は、読み込むときに自動で現行形式へ変換されます。手作業での移行は不要です。

- key から version を取り除きます。同じオブジェクトが複数の version で記録されていた場合は、1 つのエントリにまとめます。
- cluster-scoped リソースの key に残っていた注入 namespace を、RESTMapper の判定に基づいて取り除きます。

変換後の State は、次に保存されるとき（`apply`、または差分がある `apply --sync`）に現行形式で書き直されます。

> **ダウングレードについて**
>
> 現行形式で書き直された State は、旧バージョンの Tazuna では正しく読めません
> （key のパート数が変わるため、別のリソースとして解釈されます）。
> 旧バージョンに戻す場合は、`tazuna-state-*` ConfigMap を削除してから `apply` し直してください。

### ConfigMap data key へのエンコード

Kubernetes の `ConfigMap.data` の key は `[-._a-zA-Z0-9]+` しか許さず、`/` を含められません。
そのため Tazuna は ConfigMap への書き込み時に State key 文字列の `/` を `__` に置換します。
読み込み時には逆変換します。

```text
state key:    nginx/apps/Deployment/default/nginx
data key:     nginx__apps__Deployment__default__nginx
```

Kubernetes の DNS-1123 名（manifest 名 / group / namespace / name）に `_` は含まれないため、
`__` は安全なセパレータとして使えます。

## State エントリ (`StateEntry`)

各エントリは ConfigMap 上 1 つの value として、次の JSON 形で書き込まれます。

```json
{"contentHash":"<hex sha256>","liveHash":"<hex sha256>"}
```

Secret（`v1` の `Secret`）のエントリだけは、[ハッシュ鍵](#ハッシュ鍵) による HMAC-SHA256 になります。

```json
{"contentHash":"hmac-sha256:<鍵 ID>:<hex>","liveHash":"hmac-sha256:<鍵 ID>:<hex>"}
```

| フィールド    | 型     | 説明 |
|---------------|--------|------|
| `contentHash` | string | Build 結果（apply した内容）に対するハッシュ。`state diff` / `apply --sync` が使う。詳細は [ContentHash](#contenthash) 参照。 |
| `liveHash`    | string | apply 直後のライブから、tazuna が所有するフィールドだけを取り出したハッシュ。`state drift` が使う。詳細は [liveHash](#livehash) 参照。記録しない古い tazuna が保存した State では省略される。 |

## `_metadata` キー

ConfigMap には予約キー `_metadata` がもう 1 つ入ります。
これは State エントリではなく、State 全体のメタ情報です。

```json
{"gitCommitHash":"<sha>","lastSyncedAt":"<rfc3339>","schemaVersion":2}
```

| フィールド       | 型     | 説明 |
|------------------|--------|------|
| `gitCommitHash`  | string | 同期時に記録された git commit hash。 |
| `lastSyncedAt`   | string | 同期時刻。 |
| `schemaVersion`  | int    | State key 形式のバージョン。詳細は [schema version と旧形式からの移行](#schema-version-と旧形式からの移行) 参照。 |

Manifest の `name` には `_metadata` は使えません
（[`tazuna.yaml` の `name`](./tazuna-yaml.md#name) で予約語として扱われています）。
この衝突を避けるためのガードです。

## ContentHash

ContentHash は、各リソースの YAML 表現から計算される SHA-256 の hex 文字列です。
Tazuna は **server-side で付与される field** と **`status`** を除いて計算します。

除外するフィールド:

| フィールド                    | 除外理由 |
|-------------------------------|----------|
| `metadata.resourceVersion`    | クラスタの世代管理用、適用ごとに変動するため |
| `metadata.uid`                | クラスタ採番、適用ごとに変動するため |
| `metadata.creationTimestamp`  | クラスタ採番、適用ごとに変動するため |
| `metadata.generation`         | クラスタ採番、適用ごとに変動するため |
| `metadata.managedFields`      | server-side apply の追跡情報 |
| `metadata.selfLink`           | クラスタ採番 |
| `status`                      | コントローラが書く動的フィールド |
| `metadata.annotations."tazuna.pepabo.com/applied-content-hash"` | Tazuna が Job / Pod に付与する再作成判定用の値（[Job / Pod の再作成判定](#job--pod-の再作成判定) 参照） |

計算手順:

1. オブジェクトを JSON マーシャル / アンマーシャルして deep copy する。
2. 上記の除外対象フィールドを削除する。
3. 残りを JSON マーシャルする。
4. SHA-256 を取り hex 文字列化する。

`status` を含めると Pod の再起動などで毎回ハッシュが変わってしまうので、
**「`tazuna.yaml` から見て同じ状態か」** を判定できる粒度に絞っています。

Secret では、手順 4 の SHA-256 の代わりに [ハッシュ鍵](#ハッシュ鍵) で HMAC-SHA256 を取ります。

### Job / Pod の再作成判定

Job と Pod は spec の大半が immutable で Server-Side Apply では更新できないため、
Tazuna は Delete → Create で適用します。ただし作り直すのは **内容に変更があるときだけ** です。

1. desired の ContentHash を計算し、`tazuna.pepabo.com/applied-content-hash`
   アノテーションとして付与したうえで作成する。
2. 次回の apply では、ライブのアノテーションと desired の ContentHash を比較する。
   一致すれば何もしない（Job は再実行されない）。
3. 一致しない、またはアノテーションが無い場合は `propagationPolicy: Background` で削除し、
   削除完了を待ってから作成し直す。旧 Job の Pod もガベージコレクションで消えます。

この判定は `--sync` の有無や Manifest の種類（helmfile / kustomize）を問わず行われます。
アノテーションは ContentHash の計算対象から外しているので、`state diff` / `state drift` /
`plan` の差分には現れません。

> アノテーションを付与しない旧バージョンの Tazuna で作成した Job / Pod は、
> アップグレード後の初回 apply で 1 回だけ再作成されます。

## liveHash

liveHash は、`state drift` が「apply した後にライブが変わったか」を判定するための基準です。
ContentHash は Build 結果のハッシュなので、API サーバが入れるデフォルト値や
コントローラが足すフィールドを含むライブとは比べられません。

計算手順:

1. ライブオブジェクトの `metadata.managedFields` から、field manager が `tazuna` で
   `subresource` が空のエントリを集める（Server-Side Apply の `Apply` と、
   Job / Pod を作成したときの `Update` の両方）。
2. それらのフィールド集合に含まれるフィールドごとに、ライブでの値を取り出す。
   子フィールドを持つ要素（コンテナのようなリストの要素など）は、要素全体ではなく「存在するか」だけを記録する。
   所有していない子フィールドがハッシュに入らないようにするためです。
   所有しているのにライブに無いフィールドは「無い」と記録する。
3. フィールドのパスで並べて JSON にし、SHA-256 を取り hex 文字列化する
   （Secret では [ハッシュ鍵](#ハッシュ鍵) で HMAC-SHA256 を取る）。

記録するタイミング:

| 操作 | liveHash |
|------|----------|
| `apply`（`--sync` なし） | Build したすべてのリソースについて、適用後（`spec.tests` まで終わった後）に取り直す |
| `apply --sync` | 今回適用した（`added` / `modified` / `always-sync`）リソースだけ取り直す。適用しなかったリソースは前回の値を引き継ぐ |
| Manifest から消えて State に残しているリソース | 前回の値を引き継ぐ |
| `type: genesissecret` の Manifest | 記録しない（`state drift` の対象外） |

`state drift` は、ライブの version を RESTMapper の preferred version で取得してから同じ手順でハッシュを取り、liveHash と比べます。
記録時も同じ version で取得するので、manifest に書いた apiVersion に左右されません。

## ハッシュ鍵

Secret の ContentHash / liveHash は値を含めて計算するので、ただの SHA-256 だと、
State の ConfigMap を読める人が短いパスワードやポート番号のような値を総当たりで当てられます
（ConfigMap は Secret より広い範囲に読み取りを許していることが多いため）。
ConfigMap に salt を一緒に置いても、salt が見えるので防げません。

そこで Secret のエントリだけ、Secret に置いた鍵による HMAC-SHA256 にします。
ConfigMap だけを読める人は鍵を知らないので、値を当てても照合できません。

| 要素        | 値 |
|-------------|----|
| 種類        | `v1` の Secret |
| Namespace   | `tazuna` |
| Secret 名   | `tazuna-state-hash-key` |
| 中身        | `data.key` に 32 バイトの乱数 |
| 作成        | `apply` が State を保存するとき、無ければ作る。`state diff` / `state drift` は作らない |

ハッシュは `hmac-sha256:<鍵 ID>:<hex>` の形式です。
鍵 ID は鍵から導いた 16 文字の識別子で、どの鍵で作ったハッシュかを見分けるのに使います（鍵そのものは分かりません）。
Secret 以外のエントリは、これまでどおり鍵なしの SHA-256 です。
Job / Pod に付ける `tazuna.pepabo.com/applied-content-hash` アノテーションも鍵なしのままです。

### 今の鍵で作っていない Secret のハッシュ

鍵を入れる前の tazuna が保存した Secret のハッシュ（鍵なしの SHA-256）と、
鍵の Secret を消して作り直す前のハッシュは、今の鍵では照合できません。次のように扱います。

| 操作 | 挙動 |
|------|------|
| `state diff` | `modified` として出る |
| `apply --sync` | `modified` として一度だけ再適用し、今の鍵で書き直す |
| `apply`（`--sync` なし） | 今の鍵で書き直す |
| `state drift` | 基準なしとして扱い、`live-drifted` を出さない（[`liveHash` が無い State](./cli/state-drift.md#livehash-が無い-state) と同じ） |
| State の保存 | Manifest から消えて State に残しているエントリも含め、今の鍵で作っていないハッシュは空にする |

このため、アップグレード後（または鍵の Secret を消した後）の最初の `apply` で、
鍵なしのハッシュは State から消えます。

`state diff` / `state drift` の実行時に鍵の Secret が無い場合は、その実行の間だけ使う一時鍵で計算し、
`state hash key Secret is not found` という警告ログを出します。
一時鍵のハッシュは State のどれとも一致しないので、上の表と同じ扱いになります。

鍵の Secret を消すと、次の `apply` で新しい鍵が作られ、Secret のエントリは上の表の扱いを一度通ります。
鍵の漏えいが疑われるときは、Secret を消してから `apply --sync` を実行してください。

## Diff type

`tazuna state diff` と `tazuna apply --sync` は、`Build` 結果と既存 State の比較結果を
**Diff type** で分類します。

| Diff type     | 意味                                                    | `apply --sync` の挙動 |
|---------------|---------------------------------------------------------|-----------------------|
| `added`       | Build 結果に存在し、State に無い                        | 反映する              |
| `modified`    | 両方に存在するが、ContentHash が異なる                  | 反映する              |
| `removed`     | State に存在し、Build 結果に無い                        | デフォルトはスキップ。`--prune` のときだけ削除（[`--max-prune` と削除保護](./cli/apply.md#prune-の歯止め) で止められる） |
| `always-sync` | 差分計算をスキップし、常に同期扱いとする                 | 反映する              |

`state diff` の出力は **`added` → `modified` → `removed` → `always-sync`** の順、
同 Diff type 内は State key 昇順で安定ソートされます。

### `always-sync` の対象

現バージョンでは、`type: genesissecret` 由来の Secret が `always-sync` 分類になります。
これらは Provider 側を真実の源として毎回同期する性質を持ち、ContentHash で差分判定できる対象ではありません。
詳細は [GenesisSecret スキーマ - State と always-sync](./genesis-secret.md#state-と-always-sync) を参照してください。

## 関連

- 操作する CLI: [`tazuna state list`](./cli/state-list.md) /
  [`tazuna state diff`](./cli/state-diff.md) /
  [`tazuna state drift`](./cli/state-drift.md) /
  [`tazuna status`](./cli/status.md) /
  [`tazuna plan`](./cli/plan.md) /
  [`tazuna apply --sync`](./cli/apply.md#state-連携---sync----prune----atomic)
- 用語: [State](../concepts/glossary.md#state) /
  [State key](../concepts/glossary.md#state-key) /
  [ContentHash](../concepts/glossary.md#contenthash) /
  [ハッシュ鍵](#ハッシュ鍵) /
  [Diff type](../concepts/glossary.md#diff-type) /
  [always-sync](../concepts/glossary.md#always-sync)
