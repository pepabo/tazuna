# `tazuna build`

`tazuna.yaml` で宣言された Manifest 群をレンダリングし、結果を標準出力に書き出します。
**クラスタは変更しません。** apply 前のプレビューや、別ツールへのパイプ入力として使います。

Secret の値はデフォルトで伏せて出力します（[Secret の値のマスク](#secret-の値のマスク)）。
伏せた出力は `kubectl` に渡せないので、`kubectl diff` などに流すときは `--show-secrets` を付けます。

```text
tazuna build [-f tazuna.yaml] [--tags ...] [--no-cache | --offline] [--show-secrets]
```

## 振る舞い

1. `tazuna.yaml` をロードしてバリデーションする。
2. `--tags` でフィルタする。
3. 各 Manifest を対応する Manager の Build に渡し、結果を連結する。
4. `--show-secrets` が無ければ Secret の値を伏せる。
5. 標準出力に書き出す。

`contextMatches` の評価は行いません。
クラスタへの reach も Manager の Build 実装次第ですが、
組み込みの Manager は基本的に kubeconfig を要求しません
（ORAS の registry pull は別途ネットワークアクセスを行います）。

### Secret の値のマスク

`build` の出力は CI のログやアーティファクトに残りやすいため、Secret（`v1` の `Secret`。
`kind: List` の `items` 内も含む）の次の値を伏せて出力します。
GenesisSecret が Provider（1Password など）から取った値に加え、helmfile / kustomize / ORAS が描画した Secret も対象です。

- `data` / `stringData` のすべての値
- `metadata.annotations."kubectl.kubernetes.io/last-applied-configuration"`
  （client-side の `kubectl apply` が付けるアノテーションで、`data` を丸ごと含みます）

キーは残し、値だけを次のマップに置き換えます。どのキーが出力されるかは分かりますが、値は分かりません。

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: db
  namespace: platform
stringData:
  HOST:
    masked: (sensitive value)
  PASSWORD:
    masked: (sensitive value)
type: Opaque
```

置き換える値を文字列ではなくマップにしているのは、伏せた出力を誤ってクラスタに適用させないためです。
`data` / `stringData` / `annotations` はどれも値が文字列の型なので、伏せた Secret は
`kubectl apply`（client-side / server-side とも）でも `kubectl diff` でも API server に拒否されます。
文字列の placeholder にすると `stringData` ではそのまま受け付けられ、
実際の Secret が placeholder で上書きされてしまいます。
ただし拒否されるのは Secret だけなので、同じ出力に含まれる Secret 以外のリソースは適用されます。

Secret を 1 件でも伏せたときは、その旨を警告ログ（標準エラー出力）に出します。

Secret を含まないドキュメントはバイト列をそのまま出力します。
Secret を含むドキュメントだけは YAML として出し直すので、そのドキュメントのコメントやキーの並びは保たれません。

#### 別ツールに渡すときは `--show-secrets` が必須

デフォルトの出力は上記のとおり `kubectl` に渡せません。
次のように描画結果を別ツールに流すときは、`--show-secrets` を付けて平文で出力します。

```bash
tazuna build -f tazuna.yaml --tags web --show-secrets | kubectl diff -f -
```

`--show-secrets` の出力には Secret の値が平文で含まれます。
CI のログやアーティファクトに残さないでください。
クラスタとの差分をレビューに残したい場合は、Secret の値を伏せる [`tazuna plan`](./plan.md) を使います。

## フラグ

[グローバルフラグ](./index.md#グローバルフラグ) に加えて次を受け付けます。

| フラグ        | エイリアス | 型       | デフォルト | 説明 |
|---------------|------------|----------|------------|------|
| `--tags`      | `-t`       | []string | `[]`       | 指定したタグのいずれかが付いている Manifest だけを処理対象にします（OR 評価）。 |
| `--no-cache`  | -          | bool     | `false`    | キャッシュを使いません。`type: oras` の Manifest は常に registry から再取得し、helmfile の描画に使う cluster の discovery もキャッシュなしで取得します（[discovery のキャッシュ](../manifest-types/helmfile.md#discovery-のキャッシュ)）。 |
| `--offline`   | -          | bool     | `false`    | `type: oras` の Manifest で、registry へのアクセスを禁止します。キャッシュにヒットしなければエラーになります。 |
| `--show-secrets` | -       | bool     | `false`    | Secret の値を伏せずに平文で出力します。出力を `kubectl` などに渡すときは必須です。 |

`--no-cache` と `--offline` は同時に指定できません。

## 例

```bash
tazuna build -f tazuna.yaml
tazuna build -f tazuna.yaml --tags web
tazuna build -f tazuna.yaml --show-secrets | kubectl diff -f -
```

## 関連

- 反映する場合は [`tazuna apply`](./apply.md)
- 差分は [`tazuna state diff`](./state-diff.md)
- Secret の値を伏せたままクラスタとの差分を見るなら [`tazuna plan`](./plan.md)
