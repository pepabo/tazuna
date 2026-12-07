# v0 から v1 へ

このページは、v0.8.0 から v1.0.0 へ上げるときに必要な対応をまとめます。
v0.8.0 より古いバージョンから上げる場合も、このページの対応で足ります。

> **ダウングレードはできません**
>
> v1 の Tazuna は、`apply` のときに State を新しい形式（key 形式・ハッシュ形式）で書き直します。
> 書き直された State は v0 の Tazuna では正しく読めません。
> v0 に戻す場合は、`tazuna-state-*` ConfigMap を削除してから v0 で `apply` し直す必要があります
> （[State - schema version と旧形式からの移行](../reference/state.md#schema-version-と旧形式からの移行)）。

## アップグレード前のチェックリスト

上から順に確認してください。詳細は各項目のリンク先にあります。

### 設定ファイル

- [ ] `tazuna.yaml` / include ファイル / `tazuna.hint.yaml` の snake_case のキーを camelCase に直す
  （[キーの改名](#snake_case-のキーを-camelcase-に改名した)）
- [ ] `tazuna.yaml` / include ファイルに typo や重複キーが無いか確かめる（[strict パース](#tazunayaml-を-strict-にパースする)）
- [ ] helmfile.yaml で tazuna が解釈しないキー（`environments` / `helmDefaults` / `releases[].set` など）を使っていないか確かめる
  （[helmfile.yaml の strict パース](#helmfileyaml-を-strict-にパースする)）
- [ ] helmfile.yaml / `.gotmpl` の values ファイルで、未定義かもしれない vars を `get` / `hasKey` で参照する
  （[未定義 vars の参照](#helmfile-で未定義の-vars-を参照するとエラーになる)）
- [ ] GenesisSecret から `outputs[].kubernetesSecret.context` を消す（[GenesisSecret](#genesissecret-を-strict-にパースしcontext-を削除した)）
- [ ] `oras.auth.password` と helmfile の `repositories[].password` の平文をやめる（[認証情報](#認証情報)）

### 権限

- [ ] `apply` / `plan` / `destroy` / `state diff` / `state drift` の実行主体に権限を足す（[追加で必要になる権限](#追加で必要になる権限)）

### CI・運用

- [ ] `tazuna build | kubectl ...` のように `build` の出力を別ツールに流していれば `--show-secrets` を付ける
  （[build の Secret マスク](#build-が-secret-の値を伏せる)）
- [ ] `destroy` を `TAZUNA_DESTROY_EXECUTABLE` なしで呼んでいる CI があれば、終了コード 1 になることを踏まえて直す
  （[destroy の終了コード](#destroy-のガードが失敗終了になった)）
- [ ] `apply --tags` で、依存先（`dependsOn`）のタグを含めずに依存元だけを流していないか確かめる
  （[`--tags` と `dependsOn`](#--tags-で依存先を除外すると-apply-がエラーになる)）
- [ ] 同じ Manifest への `apply` が同時に走りうる CI は直列化する（[State のロック](#apply--destroy-が-state-をロックする)）
- [ ] Pod 内で `contextMatches` を使っていれば `serverMatches` / `clusterUID` に置き換える
  （[接続先の検証](#接続先の検証)）
- [ ] 平文の OTLP collector に送っていれば `--otlp-insecure` を付ける（[OTLP](#--otlp-insecure-のデフォルトを-false-にした)）
- [ ] registry に届かない環境で ORAS の tag 指定をキャッシュに頼っていれば `--offline` を付ける
  （[ORAS の tag 解決](#tag-指定の-reference-を毎回-registry-で解決する)）

### Go から組み込んでいる場合

- [ ] 独自 Manager に `Render` と `DestroyTargets` を実装する（[Manager インターフェース](#go-から組み込んでいる場合-1)）

## 追加で必要になる権限

v1 では、次の権限が追加で必要になります。既存の Role / ClusterRole に足してください。

| 実行するコマンド | 追加で必要な権限 | 理由 |
|------------------|------------------|------|
| `apply` | `tazuna` namespace の `coordination.k8s.io` `leases` の get / create / update / delete | [State のロック](#apply--destroy-が-state-をロックする) |
| `apply` | `tazuna` namespace の `secrets` の get（`tazuna-state-hash-key`）と create | [Secret ハッシュの鍵](#secret-のハッシュを鍵付き-hmac-にした) |
| `plan` | 対象リソースの `patch` | [server-side dry-run](#plan-が-server-side-dry-run-で比較する) |
| `destroy` | `tazuna` namespace の `configmaps` の get / delete、`leases` の get / create / update / delete、cluster スコープの `namespaces` の get / create | [destroy の変更](#destroy-の対象順序待ち合わせ) |
| `state diff` / `state drift` | `tazuna` namespace の `secrets` の get（`tazuna-state-hash-key`） | [Secret ハッシュの鍵](#secret-のハッシュを鍵付き-hmac-にした) |
| `plan` / `apply` / `destroy`（`clusterUID` を設定した場合のみ） | `kube-system` Namespace（cluster スコープの `namespaces`）の get | [接続先の検証](#接続先の検証) |

`tazuna` namespace に置く Role の全体像は [State - ロック](../reference/state.md#ロック) を参照してください。

## 変更点の詳細

### 設定ファイル

#### `tazuna.yaml` を strict にパースする

`tazuna.yaml` と include ファイルを strict にパースするようになりました。
未知のフィールド（typo）や重複キーは、以前は黙って無視されていましたが、エラーになります。

**対応**: `tazuna check` を実行し、エラーになったキーを直してください。

#### snake_case のキーを camelCase に改名した

`tazuna.yaml` / include ファイル / `tazuna.hint.yaml` の snake_case のキーを camelCase に揃えました。
旧キーを書くと、`spec.context_matches has been renamed to contextMatches` のように改名先を示すエラーで終わります。

| 場所 | 旧キー | 新キー |
|------|--------|--------|
| `spec` / `spec.environments.<name>` | `context_matches` | `contextMatches` |
| `spec` / `spec.environments.<name>` | `context_match_mode` | `contextMatchMode` |
| `tazuna.hint.yaml` の `vars.<name>` | `required_with` | `requiredWith` |
| `tazuna.hint.yaml` の `vars.<name>` | `required_without` | `requiredWithout` |

`tazuna.hint.yaml` は strict にはパースしませんが、旧キーは黙って無視せずにエラーにします。
上記のキー名を含むエラーメッセージや `hint` の表示も、新しい名前になりました。

`check --fix` などで `tazuna.yaml` を書き出すとき、省略していた `spec.tests` / `manifests[].tests` に
`tests: null` を出さなくなりました。

```yaml
# v0
spec:
  context_matches:
    - ^prod-
  context_match_mode: or

# v1
spec:
  contextMatches:
    - ^prod-
  contextMatchMode: or
```

#### helmfile.yaml を strict にパースする

helmfile.yaml（`.gotmpl` を含む。`type: oras` で取得した helmfile も同じ）を、テンプレートを評価したあとに
strict にパースするようになりました。tazuna が解釈しないキーは、以前は黙って無視されていましたが、エラーになります。

- helmfile 本体にあって tazuna が対応していないキー（`environments` / `helmDefaults` / `bases` / `helmfiles` /
  トップレベルの `values` / `releases[].needs` / `set` / `setString` / `installed` / `wait` / `timeout` / `labels` / `secrets` /
  `repositories[].caFile` など）は `helmfile keys not supported by tazuna: releases[0].set (...)` のように、
  typo などその他の未知のキーは `unknown helmfile keys: releases[0].namspace` のように、位置付きでエラーになります。
- 重複キー、`---` で区切った 2 つ目以降の空でないドキュメント（以前は黙って捨てていた）、
  `releases[].name` / `repositories[].name` / `repositories[].url` の欠落、`repositories[].name` の重複もエラーになります。
- `build` / `plan` / `apply` / `destroy` / `state diff` / `chart list` のどれも、chart を取得・render する前に失敗します。

これらのキーはもともと tazuna では効いていなかったので、消しても適用される内容は変わりません。

**対応**: 該当するキーを消すか、tazuna での書き方に置き換えてください。
代わりの書き方の一覧は [`type: helmfile` - サブセット外の記述はエラーになる](../reference/manifest-types/helmfile.md#サブセット外の記述はエラーになる) にあります。

#### helmfile で未定義の vars を参照するとエラーになる

helmfile.yaml と `.gotmpl` の values ファイルのテンプレートで、定義されていない vars（typo を含む）を参照するとエラーになるようになりました
（Go template の `missingkey=zero` から `missingkey=error` への変更）。以前は `<no value>` や空文字のまま描画されていました。

`{{ .Values.foo | default "x" }}` も、`foo` が未定義ならエラーになります。

**対応**: 省略可能な値は `get` か `hasKey` で参照してください。

```yaml
# v0
image: {{ .Values.image | default "nginx" }}

# v1
image: {{ get .Values "image" | default "nginx" }}
{{- if hasKey .Values "replicas" }}
replicas: {{ .Values.replicas }}
{{- end }}
```

#### GenesisSecret を strict にパースし、`context` を削除した

GenesisSecret の YAML を strict にパースするようになりました。
未知のフィールド（typo）や重複キーは `check` / `apply` / `build` / `destroy` でエラーになります。

あわせて `outputs[].kubernetesSecret.context` を削除しました。
このフィールドはもともと参照されておらず、Secret は常に current-context のクラスタに書かれていました。
`tazuna secret-to-genesissecret` で生成したファイルには `context: ""` が含まれるので、そのままでは未知フィールドとしてエラーになります。

**対応**: `context:` の行を削除してください。

```yaml
outputs:
  - kubernetesSecret:
      namespace: platform
      name: db
      context: ""   # この行を削除する
```

### 認証情報

#### `oras.auth.password` の平文を拒否する

`oras.auth.password` を平文で書くと、`check` / `plan` / `apply` などのバリデーションでエラーになるようになりました。
新設の `oras.auth.passwordFrom` で、helmfile の vars と同じ `from: env` / `op` / `tfstate` 形式で指定してください。

- ユーザ名も `oras.auth.usernameFrom` で参照できます。`username` の平文はこれまでどおり使えます。
- `username` と `usernameFrom` の併用はエラーです。
- `usernameFrom` / `passwordFrom` に `from: static` は使えません。

以前のドキュメントの例にあった `password: ${REGISTRY_TOKEN}` は展開されず、
`${REGISTRY_TOKEN}` という文字列がそのままパスワードとして送られていました。

```yaml
# v0
oras:
  auth:
    username: ci-bot
    password: ${REGISTRY_TOKEN}

# v1
oras:
  auth:
    username: ci-bot
    passwordFrom:
      from: env
      env: REGISTRY_TOKEN
```

詳細は [`type: oras` - ORASAuth](../reference/manifest-types/oras.md#orasauth) を参照してください。

#### helmfile の `repositories[].password` の平文を拒否する

helmfile.yaml の `repositories[].password` を平文で書くとエラーになるようになりました（ORAS 経由の helmfile も含む）。
`from: env` / `op` / `tfstate` の helmfile var をテンプレートで **そのまま** 参照する必要があります。
描画後の値がそれらの var の値と一致しない場合（直書き、`from: static` の var、`tazuna.hint.yaml` の `default`、
var の値を加工したもの）はエラーになります。

```yaml
# tazuna.yaml
helmfile:
  vars:
    repoPassword:
      from: env
      env: CHART_REPO_PASSWORD
```

```yaml
# helmfile.yaml.gotmpl
repositories:
  - name: private
    url: https://charts.example.com
    username: ci-bot
    password: {{ .Values.repoPassword }}
```

### CLI の挙動

#### `destroy` のガードが失敗終了になった

`destroy` は `TAZUNA_DESTROY_EXECUTABLE=true` が無いと終了コード 1 で終わるようになりました
（以前はログだけ出して 0 で終わっていました）。
判定は `tazuna.yaml` の読み込みと確認プロンプトより前に移したので、環境変数が無いときはプロンプトも出ません。

**対応**: 環境変数なしの `destroy` が成功することを前提にした CI があれば直してください。

#### `build` が Secret の値を伏せる

`build` が Secret（`v1` の `Secret`。`kind: List` の items 内も含む）の値をデフォルトで伏せるようになりました。
`data` / `stringData` の値と `kubectl.kubernetes.io/last-applied-configuration` アノテーションを
`{masked: "(sensitive value)"}` に置き換えます。

伏せた出力は `kubectl apply` / `kubectl diff` で API server に拒否されます。
Secret を含むドキュメントは YAML として出し直すため、そのドキュメントのコメントやキーの並びは保たれません。

**対応**: `build` の出力を別ツールに流している場合は `--show-secrets` を付けてください。
その出力は平文なので、CI のログに残さないでください。

```bash
tazuna build --tags web --show-secrets | kubectl diff -f -
```

詳細は [`tazuna build` - Secret の値のマスク](../reference/cli/build.md#secret-の値のマスク) を参照してください。

#### `plan` が server-side dry-run で比較する

`plan` が既存リソースとの比較に server-side dry-run（SSA + `dryRun=All`）を使うようになりました。
API server が入れるデフォルト値が差分として出なくなります。

- `plan` の実行主体に、対象リソースへの `patch` 権限が追加で必要になります（以前は `get` だけで動いていました）。
- dry-run が拒否されると（admission webhook、immutable なフィールドの変更など）、`plan` はエラーで終わります。
- Job / Pod は dry-run せず、作り直す場合は `-/+ ... (to be recreated)` と表示します。
- Secret の値は diff に出さず、`(sensitive value)` / `(sensitive value, changed)` に置き換えます
  （[`tazuna plan` - Secret の値のマスク](../reference/cli/plan.md#secret-の値のマスク)）。

#### `--tags` で依存先を除外すると `apply` がエラーになる

`apply --tags` で選んだ Manifest の `dependsOn` に、タグで除外された Manifest が含まれていると、
クラスタに触れずにエラーで終わるようになりました（以前は依存先を飛ばして依存元だけを適用していました）。
違反は `"<依存元>" depends on "<依存先>"` の形ですべて列挙されます。`plan` / `build` / `destroy` の挙動は変わりません。

**対応**: 依存先のタグも `--tags` に含めてください。

#### `apply` の並列数に上限を設けた

`dependsOn` の同じ層に入った Manifest を、上限なしではなく最大 10 件ずつ並列に適用するようになりました。
上限は `--parallelism` で変えられます。
また、同じ層の 1 件が失敗したら、実行中の残りをキャンセルし、まだ始まっていない Manifest には着手しないようになりました
（以前は残りを最後まで走らせていました）。

#### `--otlp-insecure` のデフォルトを `false` にした

`--otlp-endpoint` を指定すると、TLS（ホストのルート CA で検証）で OTLP collector に接続するようになりました。
平文で待ち受けている collector（`localhost:4317` の Jaeger など）に TLS で接続しようとすると、
trace の送信だけが失敗し、`failed to flush traces on tracer shutdown` の警告ログが出ます（コマンドは失敗しません）。

**対応**: 平文の collector に送る場合は `--otlp-insecure` を付けてください。
`OTEL_EXPORTER_OTLP_INSECURE=true` などの環境変数でも平文にできます。

### 接続先の検証

#### `contextMatches` の判定に使う context 名を、接続に使う設定から取る

`contextMatches` の判定に使う context 名を、クラスタに接続するクライアントと同じ kubeconfig の読み込みから取るようになりました
（以前は検証用に kubeconfig を読み直していました）。

`KUBECONFIG` が未設定の Pod 内では、クライアントは in-cluster config で接続するのに、
検証は `~/.kube/config` の current-context で行われていました。
この場合に `contextMatches` を設定していると、`plan` / `apply` / `destroy` はエラーで終わるようになりました。

**対応**: Pod 内で接続先を固定するには、新設の `serverMatches` / `clusterUID` を使ってください。

#### `serverMatches` / `clusterUID` を追加した

`spec.serverMatches`（API サーバ URL の正規表現）と `spec.clusterUID`（`kube-system` Namespace の UID）を追加しました。
`spec.environments.<name>` にも置けます（環境の値はルート直下を置き換え、継承しません）。
`clusterUID` を使う場合、`plan` / `apply` / `destroy` の実行主体に `kube-system` Namespace の `get` 権限が必要です。

```yaml
spec:
  serverMatches:
    - https://prod-tokyo\.example\.com:6443
  clusterUID: 8f2b5c1e-1d2a-4c3b-9e8f-0a1b2c3d4e5f
```

詳細は [`tazuna.yaml` - serverMatches](../reference/tazuna-yaml.md#servermatches) /
[clusterUID](../reference/tazuna-yaml.md#clusteruid) を参照してください。

### apply の挙動

#### `apply` / `destroy` が State をロックする

`apply` が Manifest ごとに `tazuna` namespace の Lease（`tazuna-lock-<manifest>`）で State をロックするようになりました。
同時に走った `apply` が互いの State を上書きするのを防ぎます。

- 同じ Manifest への `apply` が同時に走ると、後から来た側はどの Manifest も適用せずに終了コード 1 で終わります。待ち合わせはしません。
- `destroy` も同じロックを取ります。`apply` 中の Manifest を `destroy` しようとすると、何も消さずに終了コード 1 で終わります。
- 実行主体に `coordination.k8s.io` の `leases` への get / create / update / delete 権限が必要です。

**対応**: 権限を足し、同じ Manifest への `apply` が同時に走りうる CI は直列化してください。
詳細は [State - ロック](../reference/state.md#ロック) を参照してください。

#### State のサイズ上限を超えると保存前にエラーになる

State が ConfigMap の上限（`data` 合計 1MiB）を超える場合、保存前にサイズとエントリ数を添えてエラーで終わるようになりました
（以前は API エラーでした）。超える場合は Manifest を分割してください。

#### Ready 判定を厳しくした

helmfile の `wait: true` と `status` の Ready 判定を厳しくしました。

- Deployment / StatefulSet / DaemonSet は `status.observedGeneration` と更新済み replica 数を見るようになり、
  ロールアウトが終わるまで Ready になりません。
- Job は完了まで待つようになりました。Failed の Job があると、`wait` はタイムアウトを待たずにエラーで終わります（`status` では `Error` と表示されます）。
- CRD は Established になるまで待ちます。
- 対象ノードが 0 の DaemonSet は、タイムアウトせずに Ready と判定されるようになりました。

`wait: true` の Manifest は、以前より `apply` に時間がかかることがあります。
時間のかかる Job を含む場合は `timeoutSeconds` を見直してください。
条件の一覧は [`tazuna status` - Kind ごとの Ready 判定](../reference/cli/status.md#kind-ごとの-ready-判定) を参照してください。

#### chart の helm hook を適用する

helmfile の chart に含まれる helm hook のうち、`pre-install` / `pre-upgrade` / `post-install` / `post-upgrade` の hook を
通常リソースとして適用するようになりました（以前は黙って捨てていました）。

- pre 系は release 本体の前に、post 系は後に、`helm.sh/hook-weight` 順で並びます。
- `build` / `plan` の出力、State、`destroy` の削除対象にも含まれます。
- `helm.sh/hook-delete-policy` は解釈しないので、hook のリソースは成功後も残ります。
- `test` / `pre-delete` / `post-delete` / `pre-rollback` / `post-rollback` だけの hook は、これまでどおり適用しません。そのかわり hook ごとに警告ログを出します。

アップグレード後の最初の `apply` で、これまで適用されていなかった hook のリソース（Job など）が作られて実行されます。
`plan` で事前に確認してください。詳細は [`type: helmfile` - chart の helm hook](../reference/manifest-types/helmfile.md#chart-の-helm-hook) を参照してください。

#### Job / Pod を内容に変更があるときだけ作り直す

Job / Pod は、以前は `apply` のたびに削除して作り直していました（Job は毎回再実行されていました）。
v1 では、適用した内容のハッシュを `tazuna.pepabo.com/applied-content-hash` アノテーションに記録し、
内容が変わったときだけ作り直します。削除は `propagationPolicy: Background` で行うので、旧 Job の Pod も消えます。

- アノテーションの無い Job / Pod（v0 で作ったもの）は、アップグレード後の最初の `apply` で 1 回だけ作り直されます。
- 毎回の `apply` で Job が再実行されることを前提にしていた場合は、Job の内容（名前や引数など）を変えるか、
  `ttlSecondsAfterFinished` で完了後に消えるようにしてください。

あわせて、Job / Pod の作成に field manager `tazuna` を付けるようになりました（managedFields の manager 名が変わります）。

詳細は [State - Job / Pod の再作成判定](../reference/state.md#job--pod-の再作成判定) を参照してください。

#### helmfile の discovery に失敗したら止まる

helmfile の描画で cluster の discovery（`.Capabilities` の取得）に失敗した場合、
以前は helm の既定値（`KubeVersion=v1.20.0` など）で描画を続けていました。
v1 では、cluster に接続できるのに discovery に失敗すると、`plan` / `apply` / `destroy` / `state diff` はエラーで終わります。
一部の API group だけが取得できない場合は、取得できた分で続行して警告を出します。
`build` は、警告を出したうえで従来どおり既定値で描画します。

### destroy の挙動

#### `destroy` の対象・順序・待ち合わせ

`destroy` の挙動を大きく変えました。詳細は [`tazuna destroy`](../reference/cli/destroy.md#削除の順序と対象) を参照してください。

- **削除対象**: Manifest の render 結果に加えて、State に記録されたリソースも削除するようになりました。
  `apply --sync`（`--prune` なし）や `--sync` なしの `apply` で Manifest から外して State に残していたリソースも消えます。
- **Manifest の順序**: 宣言順ではなく `apply` の逆順（`dependsOn` の依存元 → 依存先、`dependsOn` が無ければ宣言の逆順）になりました。
- **Manifest 内の順序**: render 順ではなく、Kind ごとに helm の uninstall 順（CR → workload → RBAC → CRD → ConfigMap / Secret → Namespace など）になりました。
- **削除待ち**: Kind のまとまりごとに、リソースが消えきるまで待つようになりました（以前は Delete を投げて終わり）。
  finalizer などで 5 分経っても消えなければエラーで終わり、その Manifest の State は残します。
- **State の削除**: リソースを消しきった Manifest の State ConfigMap（`tazuna-state-<manifest>`）を削除するようになりました。
- **ロック**: `apply` と同じ State ロックを取ります。

`destroy` の実行主体に、`tazuna` namespace の `configmaps` の get / delete、`coordination.k8s.io` の `leases` の get / create / update / delete、
`namespaces` の get / create の権限が追加で必要です。

### State

State の形式は、アップグレード後に読み込むときと、最初の `apply` で保存するときに自動で変換されます。手作業での移行は不要です。
ただし、次の点に注意してください。

#### State key の形式を変えた

State key から API version と、manifest 変換時に注入される namespace（cluster-scoped リソースにも付いていたもの）を外しました。
apiVersion の昇格や `defaultNamespace` の変更で、同じオブジェクトが `added` と `removed` に分かれ、
`apply --sync --prune` で適用直後に削除される問題を防ぎます。

- key は `{manifest}/{group}/{kind}/[{namespace}/]{name}` になり、`_metadata` に `schemaVersion: 2` が入ります。
- 旧形式の State は読み込むときに自動で変換され、次に保存するときに新しい形式で書き直されます。
- 書き直した State は v0 では読めません（[冒頭の注意](#v0-から-v1-へ) を参照）。

State の ConfigMap を直接読んでいるスクリプトがあれば、新しい key 形式に合わせてください。
詳細は [State - State key](../reference/state.md#state-key) を参照してください。

#### `--sync` なしの `apply` でも、消したリソースを State に残す

`--sync` なしの `apply` は、以前は今回 render したリソースだけで State を作り直していました。
そのため Manifest から消したリソースが State から外れ、後で `apply --sync --prune` を流しても削除されずに orphan として残っていました。

v1 では、Manifest から消したリソースを State に残し、`--sync --prune` で削除できる旨の警告を出します。
v0 で Manifest から消したリソースは、すでに State から外れているので対象になりません。

#### `state drift` の判定に `liveHash` を使う

`state drift` の判定方法を変えました。描画結果のハッシュ（`contentHash`）ではなく、
`apply` 直後のライブから tazuna が所有するフィールド（managedFields）だけを取り出したハッシュ（新設の `liveHash`）と比べます。
デフォルト値やコントローラが足したフィールドは drift にならず、tazuna が書いていないフィールドを手で足しても drift になりません。

`liveHash` を持たない v0 の State では、アップグレード後に一度 `apply` するまで `live-drifted` を出しません
（リソースごとに警告ログを出します。`live-missing` は判定します）。
詳細は [`tazuna state drift` - 何を drift とみなすか](../reference/cli/state-drift.md#何を-drift-とみなすか) を参照してください。

#### Secret のハッシュを鍵付き HMAC にした

State に保存する Secret（`v1` の `Secret`）の `contentHash` / `liveHash` を、
Secret `tazuna/tazuna-state-hash-key` に置いた鍵による HMAC-SHA256（`hmac-sha256:<keyID>:<hex>`）にしました。
State の ConfigMap を読める人が、短い値を総当たりで当てられないようにするためです。Secret 以外のハッシュは変わりません。

アップグレード直後は、次のことが一度だけ起きます。

- `state diff` で Secret が `modified` に出て、`apply --sync` で再適用されます（以降は解消します）。
- `state drift` は、次の `apply` まで Secret の `live-drifted` を判定しません（警告ログを出します。`live-missing` は判定します）。
- 最初の `apply` で、旧形式の鍵なしハッシュは State から消えます（Manifest から外して State に残しているエントリも含む）。

権限は、`apply` の実行主体に `tazuna` namespace の `secrets` の get（`tazuna-state-hash-key`）と create、
`state diff` / `state drift` の実行主体に同じ Secret の get が必要です。
詳細は [State - ハッシュ鍵](../reference/state.md#ハッシュ鍵) を参照してください。

### ORAS

#### tag 指定の reference を毎回 registry で解決する

`type: oras` の tag 指定（`:v1` など）の reference は、online のとき毎回 registry で digest を解決するようになりました
（manifest の resolve のみ。展開済みの digest なら layer は取り直しません）。
registry 側でタグを付け替えると、`--no-cache` なしでも次の `apply` / `build` / `destroy` から新しい内容が使われます。

以前は一度 pull した tag は registry にアクセスせずキャッシュから返していました。
registry に到達できない環境で tag のキャッシュに頼っていた場合は、`--offline` を付けてください。
digest 指定（`@sha256:...`）の reference は、これまでどおりキャッシュがあれば registry にアクセスしません。

#### artifact の検証を厳しくした

- layer を、manifest に記載された digest と size で検証してから展開するようになりました。一致しない layer はエラーになります。
- 展開先を脱出する symlink / hardlink（他の symlink を経由するものも含む）と、展開先の中で解決できない symlink を拒否するようになりました。
- artifact 内の helmfile の `values:` のファイルパスとローカルチャートの `chart:` パスは、artifact root 配下の相対パスに限られるようになりました。
  絶対パスや artifact root の外を指すパスはエラーになります。tazuna.yaml 側の `delegate.helmfile.extraValueFiles` は対象外です。

正しく作られた artifact には影響しません。詳細は
[`type: oras` - 展開時の制約](../reference/manifest-types/oras.md#展開時の制約) /
[セキュリティ上の注意](../reference/manifest-types/oras.md#セキュリティ上の注意) を参照してください。

### Go から組み込んでいる場合

Go から tazuna をライブラリとして使い、独自の Manager を実装している場合だけ影響します。

- Manager インターフェースに `Render(ctx, logger, m) ([]client.Object, error)` を追加しました。
  `plan` / `state diff` / `apply --sync` は `Build` の出力ではなく `Render` の戻り値から State key を作ります。
  `Render` は `Apply` が適用するのと同じオブジェクト群を、クラスタを変更せずに返す必要があります。
- `Destroy(ctx, logger, m) error` を `DestroyTargets(ctx, logger, m) ([]client.Object, error)` に置き換えました。
  Manager は削除対象を返すだけで、削除の順序・待ち合わせ・State の削除は tazuna が行います。

## アップグレード手順

1. [チェックリスト](#アップグレード前のチェックリスト) の設定ファイルと権限の対応を済ませる。
2. tazuna を v1.0.0 に上げる。
3. `tazuna check` を実行し、設定ファイルのエラーが無いことを確かめる。
4. `tazuna plan` を実行し、差分を確かめる。v1 で初めて適用される helm hook のリソースが `+` で出ることがあります。
5. `tazuna apply` を実行する。最初の `apply` では次のことが起きます。
   - State が新しい形式で書き直され、`liveHash` と Secret の鍵付きハッシュが記録される
   - ハッシュ鍵の Secret（`tazuna/tazuna-state-hash-key`）が作られる
   - v0 で作った Job / Pod が 1 回だけ作り直される
6. `tazuna state drift` を実行し、警告ログ（`no baseline recorded ...`）が出なくなったことを確かめる。
7. `tazuna.yaml` に `minimumSupportedTazunaVersion: "1.0.0"` を設定し、v0 のバイナリで処理されないようにする。

```yaml
spec:
  minimumSupportedTazunaVersion: "1.0.0"
```

CI で `apply --sync` を使っている場合、手順 5 の最初の実行で Secret が一度だけ `modified` として再適用されます。
