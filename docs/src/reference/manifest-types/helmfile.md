# `type: helmfile`

`helmfile` Manifest は、[helmfile](https://github.com/helmfile/helmfile) 形式 (のサブセット)
で記述された複数の Helm release を、**`helmfile template` 相当でレンダリングしてから
クラスタへ反映** する Manifest type です。

> **互換性について**
> Tazuna は helmfile 本体には依存しません。`helmfile.yaml` の **サブセット** を独自に解釈し、
> 内部的に Helm パッケージ (`helm.sh/helm/v3`) の **in-memory render**
> (`action.Install{ClientOnly, DryRun}`) でマニフェストを生成します。形式・着想は helmfile
> から得ていますが、helmfile そのものではありません。サポートするフィールドは
> [対応する helmfile サブセット](#対応する-helmfile-サブセット) を参照してください。

レンダリング結果の YAML は unstructured オブジェクトに変換し、Server-Side Apply
(FieldOwner=`tazuna`) でクラスタへ適用します。helm の release 履歴はクラスタ側に
保存しません（helm rollback は使えません）。ブートストラップにおいては rollback よりも
宣言的な再生成を優先する、というスタンスです。

> 以前の実装は helmfile 本体の `app.Template` を呼び、その標準出力をグローバルに
> `os.Stdout` を差し替えてキャプチャしていました。これは並列 apply 時にレンダリング結果が
> 混線し得るバグの温床でしたが、in-memory render への移行により根治しています。

## `path`

`helmfile.yaml`（または `helmfile.yaml.gotmpl`）ファイル、もしくはそれらが置かれている
**ディレクトリ** を指します。ディレクトリを指定した場合は
`helmfile.yaml.gotmpl` → `helmfile.yaml` → `helmfile.yml.gotmpl` → `helmfile.yml`
の順で探索します。
**`tazuna.yaml` 自身のディレクトリ起点** の相対パスで書きます。

## 対応する helmfile サブセット

以下の `helmfile.yaml` の構造を解釈します。

```yaml
repositories:                   # 省略可。chart を <alias>/<chart> 形式で参照する場合に宣言する
  - name: <alias>
    url: <リポジトリ URL>        # https://... もしくは oci://...
    # username: <basic 認証ユーザ>  # 省略可 (HTTP(S) リポジトリのみ)
    # password: {{ .Values.<var 名> }}  # 平文は不可。下記参照
    # oci: true                    # url が oci:// でない registry を OCI 扱いにする場合

releases:
  - name: <release 名>
    namespace: <namespace>      # 省略時は defaultNamespace で補完
    chart: <chart 参照>          # 下記のいずれか
    version: <バージョン>        # リモート chart では必須、ローカルチャートでは情報用
    values:
      - <value ファイルへの相対パス>
      - <インラインの値 (map)>
```

- `helmfile.yaml` 自体を Go テンプレートとして評価します。`.StateValues.<name>` /
  `.Values.<name>` で [`vars`](#vars) を参照でき、`default` などの
  [sprig](https://masterminds.github.io/sprig/) 関数が使えます。
  ただし `env` / `expandenv` は使えません (ORAS 経由で取得したリモートの
  helmfile が実行者の環境変数を読み取るのを防ぐため)。環境変数は
  [`vars`](#vars) の `from: env` で明示的に渡してください。
- `repositories[].password` は平文で書けません。`from: env` / `op` / `tfstate` の
  [`vars`](#vars) をテンプレートで **そのまま** 参照してください
  (`password: {{ .Values.repoPassword }}`)。描画後の `password` がそれらの var の
  いずれの値とも一致しない場合 (直書き、`from: static` の var、`tazuna.hint.yaml` の
  `default`、var の値を加工したもの) は、chart を取得する前にエラーになります。

  ```yaml
  # tazuna.yaml
  manifests:
    - name: app
      type: helmfile
      path: ./app/helmfile.yaml.gotmpl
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
- 定義されていない vars (typo を含む) を参照するとエラーになります。
  `<no value>` や空文字のまま描画されることはありません。
  `{{ .Values.foo | default "x" }}` も `foo` が未定義ならエラーになるため、
  省略可能な値は `{{ get .Values "foo" | default "x" }}` や
  `{{ if hasKey .Values "foo" }}` で参照してください。
  `.gotmpl` の values ファイルも同じ扱いです。
- `chart` は次の 3 形式に対応します。
  - **ローカルチャートへの相対パス** (例: `./mychart`、`charts/mychart`)。
    相対パスは `helmfile.yaml` のあるディレクトリ起点で解決します。
  - **OCI チャート参照** (例: `oci://public.ecr.aws/karpenter/karpenter-crd`)。
    `version` を指定し、helm registry client 経由で pull します。
  - **リポジトリ alias 形式** (`<alias>/<chart>`、例: `argo-cd/argo-cd`)。
    `<alias>` が `repositories:` で宣言された名前と一致する場合、その `url`
    (HTTP(S) or OCI) から `version` の chart を pull します
    (`helm repo add` は不要)。`<alias>` が未宣言の場合は従来どおりローカル
    相対パスとして解決します。
- `values` は value ファイルのパスとインライン map を順にマージし、最後に
  [`extraValueFiles`](#固有フィールド) を上書きとしてマージします。
- [`type: oras`](./oras.md) で取得した artifact 内の helmfile では、`values` の
  ファイルパスとローカルチャートのパスは artifact root 配下の相対パスに限られます。
  絶対パスや artifact root の外を指すパスはエラーになります
  ([セキュリティ上の注意](./oras.md#セキュリティ上の注意) を参照)。

### サブセット外の記述はエラーになる

`helmfile.yaml` はテンプレートを評価したあと **strict** にパースします。次の場合は、chart を取得・render する前に
エラーで終わります (`build` / `plan` / `apply` / `destroy` / `state diff` / `chart list` など helmfile を読むすべてのコマンド。
[`type: oras`](./oras.md) で取得した helmfile も同じです)。

- 上の構造に無いキーを書いた。helmfile 本体にあって tazuna が対応していないキーは
  `helmfile keys not supported by tazuna: releases[0].set (...)` のように、それ以外 (typo など) は
  `unknown helmfile keys: releases[0].namspace` のように、位置付きで示します。
- 同じキーを 2 回書いた。
- `---` で区切った YAML ドキュメントが 2 つ以上ある (helmfile の多段構成は未対応。中身が空のドキュメントは数えません)。
- `releases[].name` / `releases[].chart` / `repositories[].name` / `repositories[].url` が無い。
- `repositories[].name` が重複している。

helmfile 本体の主な未対応キーと、tazuna での代わりの書き方は次のとおりです。

| helmfile のキー | tazuna での代わり |
|-----------------|-------------------|
| `environments` / トップレベルの `values` | [`vars`](#vars) で値を渡し、`{{ .Values.<name> }}` で参照する。環境名は `{{ .Environment.Name }}` で参照でき、tazuna の `-e/--environment` フラグの値が入る (未指定時は `"default"`) |
| `helmfiles` | helmfile ごとに `tazuna.yaml` の manifest を分ける |
| `kubeVersion` / `apiVersions` | [`kubeVersion`](#固有フィールド)。API versions は cluster から discover する |
| `releases[].needs` | `tazuna.yaml` の `dependsOn` で manifest の順序を決める |
| `releases[].set` / `setString` | `values` にインラインの map で書く |
| `releases[].wait` / `waitForJobs` / `timeout` | [`wait` / `timeoutSeconds`](#固有フィールド) |
| `releases[].installed` | release を helmfile から消す |

このほか `helmDefaults` / `bases` / `hooks` (release の前後でコマンドを実行する機能) / `commonLabels` /
`releases[].{secrets,labels,condition,createNamespace,kubeContext,strategicMergePatches,jsonPatches,transformers,postRenderer}` /
`repositories[].{caFile,certFile,keyFile,skipTLSVerify,passCredentials}` なども未対応です。
これらが必要な場合は helmfile でレンダリングした結果を [`type: kustomize`](./kustomize.md) などで取り込んでください。
chart 側の helm hook (`helm.sh/hook` アノテーション) の扱いは
[chart の helm hook](#chart-の-helm-hook) を参照してください。

## chart の helm hook

Tazuna は helm release を作らず、render した結果を Server-Side Apply します。
そのため chart の helm hook (`helm.sh/hook` アノテーション付きのリソース) は、
helm のように「install / upgrade の前後で一度だけ実行する」ことはできません。
代わりに、hook の event に応じて次のように扱います。

| hook の event | 扱い |
|---------------|------|
| `pre-install` / `pre-upgrade` のどちらかを含む | 通常リソースとして、release 本体の **前** に並べて適用する |
| 上記を含まず、`post-install` / `post-upgrade` のどちらかを含む | 通常リソースとして、release 本体の **後** に並べて適用する |
| 上記のどちらも含まない (`test` / `pre-delete` / `post-delete` / `pre-rollback` / `post-rollback` のみ) | 適用せず、hook ごとに警告ログを出す |

- hook 同士の順序は helm と同じで、`helm.sh/hook-weight` の昇順、同じ weight なら
  Kind の install 順、名前の順です。
- 適用する hook は `build` / `plan` の出力、state、`destroy` の削除対象にも含まれます。
  `helm.sh/hook*` アノテーションは付いたまま適用されます。
- 適用の **順序** は前後しますが、pre 系 hook (Job など) の **完了** は待ちません。
  すべてのリソースを適用したあとに、`wait: true` なら hook の Job も含めて
  [Ready 待ち](#wait-の挙動) が走ります。
- `helm.sh/hook-delete-policy` は解釈しません。hook のリソースは成功後も削除されずに残ります。
- hook の Job は、ほかの Job と同じく **内容に変更があるときだけ** 作り直されて再実行されます
  ([Job / Pod の再作成判定](../state.md#job--pod-の再作成判定))。
  `ttlSecondsAfterFinished` で完了後に消える Job は、次の `apply` でもう一度作られて実行されます。

例えば ingress-nginx の admission webhook 用の証明書を作る Job (`pre-install,pre-upgrade`) と、
webhook 設定に CA を書き込む Job (`post-install,post-upgrade`) は、どちらも適用されます。

## 固有フィールド

`manifests[].helmfile` のオブジェクトに書きます。

| フィールド            | 型                                | 必須 | デフォルト | 説明 |
|-----------------------|-----------------------------------|------|------------|------|
| `vars`                | map\<string, [HelmFileVar](#helmfilevar)\> | - | `{}` | helmfile に渡す変数。詳細は [vars](#vars) 参照。 |
| `includeCRDs`         | bool                              | -    | `false`    | helmfile template に `--include-crds` 相当を渡します。 |
| `defaultNamespace`    | string                            | -    | `""`       | レンダリング結果のリソースで `metadata.namespace` が未指定のものに付与する namespace。 |
| `extraValueFiles`     | [string]                          | -    | `[]`       | helmfile template に追加で渡す `--values` ファイル群。 |
| `wait`                | bool                              | -    | `false`    | `true` のとき、`Apply` 後に対象リソースが Ready になるまで待ちます。詳細は [wait の挙動](#wait-の挙動) 参照。 |
| `timeoutSeconds`      | int                               | -    | `0`        | `wait` の最大待機秒数。`0` のときは内部で `300` 秒（5 分）が使われます。 |
| `kubeVersion`         | string                            | -    | `""`       | helmfile template に渡す `--kube-version` の値。未指定のときは cluster から discover した値を使います。指定しても `.Capabilities.APIVersions` は cluster から discover した値になります。cluster に接続できるのに discovery に失敗した場合、`plan` / `apply` / `destroy` / `state diff` はエラーで停止します（`build` のみ警告を出して helm の既定値で描画します）。一部の API group だけが取得できない場合は、取得できた分を使って続行します。 |

## `vars`

`vars` のキーは helmfile 側の変数名、値が [HelmFileVar](#helmfilevar) です。

`tazuna.yaml` のロード時、`vars` は次の順序で解決されます。

1. 各 var の `from` (`env` / `static` / `op` / `tfstate`) に応じて値を取得する。
2. 同じディレクトリに [`tazuna.hint.yaml`](../tazuna-hint-yaml.md) があれば、`tazuna.hint.yaml` の
   検証・デフォルト注入を行う。

`vars` に書かないでも `tazuna.hint.yaml` の `default` から値が入る、というケースもあります。
逆に `tazuna.hint.yaml` の制約に違反するとここでエラーになります。

### HelmFileVar

| フィールド     | 型                                | 必須 | 説明 |
|----------------|-----------------------------------|------|------|
| `from`         | string                            | ◯    | 値の取得元。`env` / `static` / `op` / `tfstate` のいずれか。 |
| `env`          | string                            | △ (※) | `from: env` のとき必須。参照する環境変数名。 |
| `static`       | string                            | △ (※) | `from: static` のときに使う。スカラー値。 |
| `staticSlice`  | [string]                          | △ (※) | `from: static` のときに使う。スライス値。 |
| `staticMap`    | map\<string, string\>             | △ (※) | `from: static` のときに使う。マップ値。 |
| `op`           | [OnePasswordVaultSelector](#onepasswordvaultselector) | △ (※) | `from: op` のとき必須。 |
| `tfstate`      | [TFStateRef](#tfstateref)         | △ (※) | `from: tfstate` のとき必須。 |

(※) `from` の値に応じて、`env` / `static` 系のいずれか 1 つ / `op` / `tfstate` が必須です。
`from: static` の場合、`static` / `staticSlice` / `staticMap` のうち **1 つだけ** が設定されている必要があります。

### OnePasswordVaultSelector

| フィールド | 型     | 必須 | 説明 |
|------------|--------|------|------|
| `key`      | string | ◯    | フィールドを `id` で参照するか `label` で参照するか。`id` または `label`。 |
| `vault`    | string | ◯    | 1Password の Vault 名。 |
| `item`     | string | ◯    | 1Password の Item 名。 |
| `field`    | string | ◯    | 取得するフィールド。`key` が `id` ならフィールドの ID、`label` ならラベル。 |

### TFStateRef

| フィールド | 型     | 必須 | 説明 |
|------------|--------|------|------|
| `source`   | string | ◯    | `spec.tfstates[].name` のいずれか。 |
| `address`  | string | ◯    | tfstate 内の値のアドレス（例: `output.vpc_id`、`aws_subnet.private[0].id`）。書式は [tfstate 参照 - アドレスの書式](../tfstate.md#アドレスの書式) を参照。 |

`from: tfstate` の値は tfstate の型のまま（string / number / bool / list / map）渡されます。
値が `null` の場合はエラーになります。

## `wait` の挙動

`wait: true` のとき、`Apply` の終わりに対象リソース全部の Ready 待ちが走ります。
2 秒間隔で polling し、`timeoutSeconds`（未指定なら 300 秒）を超えるとエラー。

各 Kind の Ready 判定は [`tazuna status`](../cli/status.md#kind-ごとの-ready-判定) と同じです。

| Kind          | Ready 条件 |
|---------------|------------|
| `Deployment`  | 最新世代を観測済みで、`spec.replicas`（未指定なら 1）の全 replica が更新済み・Ready・available。旧 Pod が残っていない |
| `StatefulSet` | 最新世代を観測済みで、全 replica が Ready。RollingUpdate なら更新も完了している（`partition` を考慮。`OnDelete` なら更新は待たない） |
| `DaemonSet`   | 最新世代を観測済みで、スケジュール対象の全ノードの Pod が Ready・available・更新済み（`OnDelete` なら更新は待たない）。対象ノードが 0 なら即 Ready |
| `Pod`         | `status.phase == "Running"` かつ `Ready` condition が `True` |
| `Job`         | `Complete` condition が `True`。`Failed` condition が `True` になった時点で、タイムアウトを待たずにエラー |
| `CustomResourceDefinition` | `Established` condition が `True` |
| `PersistentVolumeClaim` | `status.phase == "Bound"`。`Lost` になった時点で、タイムアウトを待たずにエラー |
| その他        | kstatus 互換の汎用判定（[詳細](../cli/status.md#kind-ごとの-ready-判定)）。`Reconciling` condition が `True`、`Ready` condition が `True` 以外、`status.observedGeneration` が古い間は待つ。`Stalled` condition が `True` になった時点で、タイムアウトを待たずにエラー。これらを持たない `ConfigMap` / `Secret` / `Service` などは取得できれば即 Ready |

Job は完了まで待つため、時間のかかる Job があるとその分 `Apply` も長くなります。
`ttlSecondsAfterFinished` によって完了後に削除され、待機中に Job が見つからなくなった場合は、完了したものとみなします。
PersistentVolumeClaim は、StorageClass の `volumeBindingMode` が `WaitForFirstConsumer` だと、その PVC を使う Pod ができるまで `Bound` になりません。
PVC を使う Pod を後続の manifest に置いている場合は、PVC を含む manifest で `wait: true` にするとタイムアウトします。

`wait` で待ちきれないリソース固有の条件（Custom Resource の status など）を表現したい場合は、
[Test plugin](../test-plugin.md) の `WaitUntil`（CEL 式）を使うほうが柔軟です。

## 振る舞い

| 操作      | 内部処理 |
|-----------|----------|
| `Build`   | helm の in-memory render の結果 YAML を返す。 |
| `Apply`   | render 結果を unstructured 化し、`defaultNamespace` を補完して順に Server-Side Apply。Job / Pod は内容に変更があるときだけ Delete → Create（[Job / Pod の再作成判定](../state.md#job--pod-の再作成判定)）。`wait` が `true` なら Ready 待ち。 |
| `Destroy` | render 結果を unstructured 化し、`defaultNamespace` を補完して削除対象にする。削除の順序・待機・State の扱いは [`tazuna destroy`](../cli/destroy.md#削除の順序と対象) を参照（`wait` の設定には関係なく、消えきるまで待つ）。 |

`Apply` / `Destroy` / `Build` のいずれも render の段階で `vars` を解決します。
解決に失敗した場合（環境変数未設定、1Password の Item にフィールドが無い等）はクラスタには触れずに失敗します。

## discovery のキャッシュ

render で使う `.Capabilities.KubeVersion` / `.Capabilities.APIVersions` は、cluster の discovery から取得します。
`build` だけは、discovery の結果を `$XDG_CACHE_HOME/tazuna`（未設定なら `~/.cache/tazuna`）の下の `discovery/` と `http/` にキャッシュします。

キャッシュに有効期限はなく、実行のたびに ETag で API server に問い合わせ直します。
cluster 側が変わっていなければ本文を受け取らずにキャッシュを使い、CRD の追加などで変わっていれば新しい内容を取得します。

`plan` / `apply` / `destroy` / `state diff` はキャッシュを使わず、毎回 discovery します。
キャッシュのディレクトリに書き込める人は、キャッシュを書き換えて render に使う Capabilities を変えられるためです（ETag による問い合わせでは書き換えを検出できません）。
cluster を変更するコマンドや、その判断に使うコマンドには、検証できないキャッシュを使いません。
`build` の出力を CI の判定に使う場合は、キャッシュのディレクトリを他のジョブと共有しないでください。

`build` に `--no-cache` を付けると、キャッシュを読み書きせずに discovery します。
キャッシュの置き場所を決められない場合（`HOME` が無いなど）や、キャッシュの書き込みに失敗した場合も、キャッシュなしで続行します。

## 例

```yaml
manifests:
  - name: cert-manager
    type: helmfile
    path: ./helmfile/cert-manager
    helmfile:
      includeCRDs: true
      wait: true
      timeoutSeconds: 120
      vars:
        clusterIssuerEmail:
          from: env
          env: CLUSTER_ISSUER_EMAIL
        dnsProviderApiToken:
          from: op
          op:
            key: label
            vault: example-vault
            item: dns-provider
            field: dns-provider-api-token
        extraLabels:
          from: static
          staticMap:
            managed-by: tazuna
            tier: platform
        hostedZoneId:
          from: tfstate
          tfstate:
            source: dns            # spec.tfstates[].name
            address: output.hosted_zone_id
```

## 関連

- helmfile.vars の制約: [`tazuna.hint.yaml` スキーマ](../tazuna-hint-yaml.md)
- `from: tfstate`: [tfstate 参照](../tfstate.md)
- 用語: [helmfile](../../concepts/glossary.md#helmfile) /
  [Helm](../../concepts/glossary.md#helm) /
  [1Password](../../concepts/glossary.md#1password)
