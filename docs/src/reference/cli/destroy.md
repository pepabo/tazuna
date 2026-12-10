# `tazuna destroy`

Tazuna が管理しているリソースをクラスタから削除します。
事故を防ぐために **二段階のガード** が掛かっています。

```text
TAZUNA_DESTROY_EXECUTABLE=true tazuna destroy [-f tazuna.yaml] \
  [--tags ...] [--force] [--no-cache | --offline]
```

## 振る舞い

1. 環境変数 `TAZUNA_DESTROY_EXECUTABLE` が `true` でなければ、
   クラスタには **触れず** に終了コード `1` で終了する。
   `tazuna.yaml` の読み込みやプロンプトより前に判定する。
2. `tazuna.yaml` をロードしてバリデーションする。
3. `spec.contextMatches` / `spec.serverMatches` / `spec.clusterUID` が設定されていれば、
   接続先の context 名 / API サーバ URL / `kube-system` の UID と照合する。合致しなければ即終了する。
4. `--force` が無ければ、次のプロンプトを出して Y/N の確認を取る。
   No と答えた場合は何もせず終了コード `0` で終了する。

   ```text
   !!! All resources managed by Tazuna will be deleted !!!
   Are you sure you want to delete them?
   ```
5. ガードを通過した場合のみ、`--tags` フィルタに合う Manifest の
   [State ロック](../state.md#ロック) を取り、次の順で削除する。ロックはすべて終わってから解放する。
   他の `apply` / `destroy` がロックを持っていれば、何も削除せずに終了コード `1` で終わる。

## 削除の順序と対象

- **Manifest の順序**: `apply` の逆順。`dependsOn` があれば依存元を依存先より先に削除し、
  無ければ宣言の逆順に削除する。operator 本体（依存先）を先に消して、依存元の CR の finalizer が
  処理されずに残るのを防ぐため。
- **削除対象**: Manifest を render した結果と、その Manifest の [State](../state.md) に記録されている
  リソースの和集合。`apply --sync`（`--prune` なし）で Manifest から外して State に残しているリソースも消える。
  `name` の無い Manifest は State を持たないので、render 結果だけが対象になる。
  State に無いリソース（手で `kubectl apply` したものなど）は消さない。
- **Manifest 内の順序**: Kind ごとにまとめ、helm の uninstall と同じ順（workload → RBAC → CRD →
  ConfigMap / Secret → Namespace など）で削除する。helm が知らない Kind（CR など）は最初に削除する。
- **削除待ち**: Kind のまとまりごとに、すべて消えたのを確かめてから次へ進む。
  finalizer などで 5 分経っても消えなければ、残っているリソースを挙げてエラー終了する。
  そのとき、その Manifest の State は残す（再実行すれば続きから削除できる）。
  種類ごとクラスタから消えているもの（CRD を手で消した CR など）は、消えたものとして扱う。
- **State の削除**: Manifest のリソースがすべて消えたら、その Manifest の State ConfigMap
  （`tazuna-state-<manifest-name>`）を削除する。`tazuna` namespace とハッシュ鍵の Secret は、
  他の Manifest が使いうるので消さない。

GenesisSecret の Manifest は、Secret の値を取りに行かずに削除する（1Password に届かなくても消せる）。

実行主体に必要な権限は [State - ロック](../state.md#ロック) を参照。

## 削除保護

削除対象のうち、**クラスタ上のオブジェクト** に `tazuna.pepabo.com/prevent-deletion: "true"` が
付いているものが 1 つでもあれば、**何も削除せず** に終了コード `1` で終わる。State も消さない。
判定は削除を始める前に、`--tags` で選んだすべての Manifest の削除対象（render 結果と State にだけあるもの）に
まとめて行うので、保護に当たるまでに一部の Manifest だけが消えることはない。
エラーメッセージに保護されたリソースを挙げる。

値の解釈と保護の外し方は [`tazuna apply` - prune の歯止め](./apply.md#prune-の歯止め) と同じ。
保護したまま残りを消したい場合は、そのリソースを持つ Manifest を `--tags` で外す。

つまり「プロンプトで Yes」「`TAZUNA_DESTROY_EXECUTABLE=true`」の **両方** を満たさない限り、
リソースは消えません。

## フラグ

[グローバルフラグ](./index.md#グローバルフラグ) に加えて次を受け付けます。

| フラグ        | エイリアス | 型       | デフォルト | 説明 |
|---------------|------------|----------|------------|------|
| `--force`     | -          | bool     | `false`    | 削除前の確認プロンプトをスキップします。**環境変数のガードはスキップしません。** |
| `--tags`      | `-t`       | []string | `[]`       | 指定したタグのいずれかが付いている Manifest だけを削除対象にします（OR 評価）。 |
| `--no-cache`  | -          | bool     | `false`    | `type: oras` の Manifest で、キャッシュを使わずに常に registry から再取得します。 |
| `--offline`   | -          | bool     | `false`    | `type: oras` の Manifest で、registry へのアクセスを禁止します。 |

`--no-cache` と `--offline` は同時に指定できません。

## 環境変数

| 環境変数                       | 値     | 説明 |
|--------------------------------|--------|------|
| `TAZUNA_DESTROY_EXECUTABLE`    | `true` | これが設定されていない限り、`destroy` は何も削除しません。CI で誤って destroy が走るのを防ぐためのキルスイッチです。 |

## 例

```bash
TAZUNA_DESTROY_EXECUTABLE=true tazuna destroy
TAZUNA_DESTROY_EXECUTABLE=true tazuna destroy --tags experimental
TAZUNA_DESTROY_EXECUTABLE=true tazuna destroy --force
```

## 関連

- 評価される [`contextMatches`](../tazuna-yaml.md#contextmatches) /
  [`serverMatches`](../tazuna-yaml.md#servermatches) / [`clusterUID`](../tazuna-yaml.md#clusteruid)
- 反映側は [`tazuna apply`](./apply.md)
