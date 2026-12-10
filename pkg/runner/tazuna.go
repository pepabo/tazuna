package runner

import (
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sync"
	"time"

	"github.com/cockroachdb/errors"
	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/genesissecret"
	"github.com/pepabo/tazuna/pkg/manager"
	orasmanager "github.com/pepabo/tazuna/pkg/manager/oras"
	"github.com/pepabo/tazuna/pkg/op"
	"github.com/pepabo/tazuna/pkg/state"
	"github.com/pepabo/tazuna/pkg/testplugin"
	"github.com/pepabo/tazuna/pkg/tfstate"
	"github.com/pepabo/tazuna/pkg/varsource"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ApplyOptions は apply の挙動を切り替えるオプション群。
//
// Sync が true のとき、state を参照した差分適用モードになる。state を読んで Build()
// 出力との diff を取り、追加/変更のみを CreateOrUpdate する。差分ゼロのリソースは
// スキップする。
//
// Prune が true のとき、removed (state にあるが manifest に無い) リソースを Delete
// する。Sync が前提で、単独で指定された場合は呼び出し側でエラーにすること。
//
// MaxPrune は Prune のとき、1 manifest で削除してよいリソース数の上限。超える manifest は
// 何も変更せずにエラーにする。0 は無制限。Prune なしで正の値を指定するとエラーになる。
// また Prune では、ライブのオブジェクトに resource.PreventDeletionAnnotation が付いた
// リソースが削除対象にあると、その manifest は何も変更せずにエラーにする。
//
// Atomic が true のとき、Sync 時の state 保存を全 manifest 処理完了後にまとめて行う。
//
// Parallelism は dependsOn の同一層内で同時に適用する manifest 数の上限。
// 0 以下のときは defaultApplyParallelism を使う。
type ApplyOptions struct {
	Sync        bool
	Prune       bool
	MaxPrune    int
	Atomic      bool
	Parallelism int
}

// defaultApplyParallelism は ApplyOptions.Parallelism 未指定時の同時適用数の上限。
const defaultApplyParallelism = 10

// parallelism は ApplyOptions.Parallelism を正規化した値を返す。
func (o ApplyOptions) parallelism() int {
	if o.Parallelism <= 0 {
		return defaultApplyParallelism
	}
	return o.Parallelism
}

// TazunaRunner はTazuna操作を管理するオーバーオールな構造体
// これを用意し、各コマンドからはこの構造体を通して操作することで、
// Tazunaのロジックをそれぞれ拡張してビルドし、利用できるようにします
type TazunaRunner struct {
	logger       *slog.Logger
	tags         []string // マニフェストに適用するタグ
	k8sClient    client.Client
	opClient     op.Client // OnePasswordのクライアント
	orasPullOpts orasmanager.PullOptions
	applyOpts    ApplyOptions
	// managersOverride は主にテスト用途で manifest type -> Manager の差し替えを許容する。
	// nil の場合は setupManagers() で生成した本物のマネージャーが使われる。
	managersOverride map[string]manager.Manager
	// destroyWaitTimeout は destroy で削除したリソースが消えきるのを待つ上限
	// (Kind ごとのグループ単位)。0 のときは resource パッケージの既定値 (5 分) を使う。
	destroyWaitTimeout time.Duration
	// providersBaseDir は ProviderConfig 内の相対 path (envfile.path 等) を解決する
	// ためのディレクトリ。通常は tazuna.yaml のディレクトリで、Apply/Build/Destroy/
	// StateDiff の入口で設定される。直接 ApplyToCluster 等を呼ぶテストでは空のままで
	// 構わない (envfile provider を使わない限り影響しない)。
	providersBaseDir string
	// environment は -e/--environment フラグの値。include ファイルを Go template として
	// 描画する際に {{ .Environment }} へ注入される。tazuna.yaml 本体は cliutil 側で描画
	// 済みだが、include ファイルは runner が展開時に読み込むためここで保持する。
	environment string
	// restConfig は helmfile manager が render 時に cluster から Capabilities
	// (KubeVersion / APIVersions) を discover するために使う。cluster に接続する
	// コマンド (plan/apply/destroy/build) では cmd 層で WithRESTConfig を通じて
	// 設定する。テストや state_drift/status など render を行わない経路では nil で
	// 構わない。
	restConfig *rest.Config
	// allowCapabilitiesFallback は restConfig があるのに discovery に失敗した場合でも
	// helm SDK の DefaultCapabilities で render を続けるかどうか。デフォルト (false)
	// ではエラーにする。cluster を変更しない build でのみ WithCapabilitiesFallback で
	// 有効にする。
	allowCapabilitiesFallback bool
	// discoveryCacheRoot は helmfile manager が discovery の結果を置くディスクキャッシュの
	// ルート。空ならキャッシュを使わない。cluster を変更しない build でのみ、cmd 層から
	// WithDiscoveryCacheRoot で渡す。
	discoveryCacheRoot string
	// colorMode は plan 出力への ANSI カラー付与モード。未設定 (空文字列) は auto 相当。
	colorMode ColorMode
	// outputFormat は plan / state diff / state drift の出力形式。未設定 (空文字列) は text 相当。
	outputFormat OutputFormat
	// tfstateResolver は spec.tfstates[] の名前付き tfstate ソースを解決する。
	// cmd 層で tazuna.yaml 描画に使ったものを WithTFStateResolver で受け取り、
	// include の描画 / helmfile vars / tfstate Secret provider と state のキャッシュを
	// 共有する。未設定の場合は expandIncludes の入口で spec.tfstates から構築する。
	tfstateResolver *tfstate.Resolver
	// showSecrets が true のとき、build は Secret の値を伏せずに平文で出力する。
	// --show-secrets フラグから WithShowSecrets で設定する。
	showSecrets bool

	// hasher は state のハッシュ計算に使う。stateHasher で遅延して読み込む。
	// hasherEphemeral は、鍵の Secret が無かったので一時鍵で作ったことを表す。
	hasherMu        sync.Mutex
	hasher          *state.Hasher
	hasherEphemeral bool
}

type RunnerOption func(*TazunaRunner)

func NewTazunaRunner(
	logger *slog.Logger,
	k8sClient client.Client,
	opClient op.Client,
	opts ...RunnerOption) *TazunaRunner {
	// nilロガーで生成された場合のpanicを避けるため、ログを破棄するロガーへフォールバックする
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	r := TazunaRunner{
		logger:    logger,
		k8sClient: k8sClient,
		opClient:  opClient,
	}

	for _, o := range opts {
		o(&r)
	}
	return &r
}

// setupManagers は manifest type -> Manager のマップを組み立てる。
// providers にはユーザ宣言の Secret provider 一覧を渡す。registry には組み込みの
// "default-op" provider が opClient ありの場合に自動登録されるため、tazuna.yaml で
// providers を一切宣言しなくても従来挙動 (1Password のみ利用可能) が保たれる。
// providers の baseDir は registry 構築時に envfile path 解決のために使う。
// environment は helmfile manager の {{ .Environment.Name }} に伝播される。
// tfstates は helmfile vars の `from: tfstate` と tfstate 型 Secret provider が使う
// Resolver で、spec.tfstates が空なら nil でもよい。
func setupManagers(
	k8sClient client.Client,
	opClient op.Client,
	orasOpts orasmanager.PullOptions,
	providers []v1.ProviderConfig,
	providersBaseDir string,
	environment string,
	restConfig *rest.Config,
	allowCapabilitiesFallback bool,
	discoveryCacheRoot string,
	tfstates *tfstate.Resolver,
) (map[string]manager.Manager, error) {
	registry, err := buildProviderRegistry(opClient, providers, providersBaseDir, tfstates)
	if err != nil {
		return nil, err
	}

	m := make(map[string]manager.Manager)
	m[string(v1.ManifestTypeGenesisSecret)] = manager.NewGenesisSecret(k8sClient, registry)
	kustomizeManager := manager.NewKustomize(k8sClient)
	m[string(v1.ManifestTypeKustomize)] = kustomizeManager
	helmfileManager := manager.NewHelmfile(k8sClient, opClient).WithEnvironment(environment).WithRESTConfig(restConfig).WithCapabilitiesFallback(allowCapabilitiesFallback).WithDiscoveryCacheRoot(discoveryCacheRoot).WithTFStateResolver(tfstates)
	m[string(v1.ManifestTypeHelmfile)] = helmfileManager
	// ORAS managerはartifact pull後にhelmfile/kustomize managerへ委譲する
	m[string(v1.ManifestTypeORAS)] = newORASManager(helmfileManager, kustomizeManager, orasOpts, varsource.Resolver{Op: opClient, TFStates: tfstates})

	return m, nil
}

// buildProviderRegistry は Secret provider レジストリを構築する。
// opClient が nil でなければ "default-op" が登録され、その後ユーザ宣言の
// providers[] をパースして個別 provider を登録する。providersBaseDir は
// envfile provider の相対 path 解決に使う (tazuna.yaml のディレクトリ)。
// tfstates は tfstate 型 provider が参照する Resolver。
func buildProviderRegistry(opClient op.Client, providers []v1.ProviderConfig, providersBaseDir string, tfstates *tfstate.Resolver) (*genesissecret.ProviderRegistry, error) {
	registry := genesissecret.NewProviderRegistry()

	// 組み込みの default 1Password provider を登録する。opClient が nil でも
	// (Fetch が呼ばれない構成 = secrets が空の manifest など) 登録だけはしておく
	// ことで、`.spec.provider` 未指定 manifest の "default-op" 解決を維持する。
	// 実際に Fetch を呼ぶ secrets を持つ manifest で opClient が nil の場合は
	// 既存挙動と同じく Fetch 内で nil deref / 空 client エラーになる。
	if err := registry.Register(v1.DefaultOnePasswordProviderName, genesissecret.NewOnePasswordProvider(opClient)); err != nil {
		return nil, errors.Wrap(err, "failed to register default 1Password provider")
	}

	for i, pc := range providers {
		if err := registerProvider(registry, pc, providersBaseDir, tfstates); err != nil {
			return nil, errors.Wrapf(err, "failed to register provider[%d] %q", i, pc.Name)
		}
	}

	return registry, nil
}

// registerProvider は 1 つの ProviderConfig を registry に登録する。
// 型ごとの分岐と必須フィールド検査をここで集約する。
func registerProvider(registry *genesissecret.ProviderRegistry, pc v1.ProviderConfig, baseDir string, tfstates *tfstate.Resolver) error {
	if pc.Name == "" {
		return fmt.Errorf("provider name must not be empty")
	}
	if pc.Name == v1.DefaultOnePasswordProviderName {
		return fmt.Errorf("provider name %q is reserved", v1.DefaultOnePasswordProviderName)
	}

	switch pc.Type {
	case v1.ProviderTypeOnePassword:
		// 現状 OnePassword provider はユーザ定義経路でも default と同じ opClient を
		// 流用するため、別名で複数登録する用途以外の利用は想定していない。
		return fmt.Errorf("provider %q: explicit %q type is not supported yet; use the built-in %q instead",
			pc.Name, v1.ProviderTypeOnePassword, v1.DefaultOnePasswordProviderName)
	case v1.ProviderTypeEnvFile:
		if pc.EnvFile == nil || pc.EnvFile.Path == "" {
			return fmt.Errorf("provider %q (envfile): envfile.path is required", pc.Name)
		}
		// 相対 path は tazuna.yaml のディレクトリを基準に解決する
		path := pc.EnvFile.Path
		if !filepath.IsAbs(path) && baseDir != "" {
			path = filepath.Join(baseDir, path)
		}
		return registry.Register(pc.Name, genesissecret.NewEnvFileProvider(path))
	case v1.ProviderTypeTFState:
		if pc.TFState == nil || pc.TFState.Source == "" {
			return fmt.Errorf("provider %q (tfstate): tfstate.source is required", pc.Name)
		}
		if !tfstates.Has(pc.TFState.Source) {
			return fmt.Errorf("provider %q (tfstate): tfstate source %q is not declared in spec.tfstates", pc.Name, pc.TFState.Source)
		}
		return registry.Register(pc.Name, genesissecret.NewTFStateProvider(tfstates, pc.TFState.Source))
	case "":
		return fmt.Errorf("provider %q: type is required", pc.Name)
	default:
		return fmt.Errorf("provider %q: unsupported type %q", pc.Name, pc.Type)
	}
}

// newORASManager は ORAS manager を組み立てて返します。
// docker config.json ベースの credential 解決に失敗した場合は anonymous fallback で続行します。
// secrets は oras.auth の usernameFrom / passwordFrom の解決に使います。
func newORASManager(helmfileManager, kustomizeManager orasmanager.DelegateManager, opts orasmanager.PullOptions, secrets orasmanager.SecretResolver) *orasmanager.ORAS {
	resolver, err := orasmanager.NewCredentialResolver()
	if err != nil {
		slog.Default().Debug("oras: failed to load docker credential store, falling back to anonymous",
			slog.String("error", err.Error()))
		resolver = orasmanager.NewCredentialResolverWithStore(nil)
	}
	resolver.WithSecretResolver(secrets)
	factory := orasmanager.NewRemoteRepositoryFactory(resolver)
	puller := orasmanager.NewCachingPuller(factory)
	return orasmanager.NewWithOptions(puller, helmfileManager, kustomizeManager, opts)
}

func setupTestPlugins(k8sClient client.Client) map[string]testplugin.Plugin {
	m := make(map[string]testplugin.Plugin)
	m[string(v1.TestPluginTypeWaitUntil)] = testplugin.NewWaitUntil(k8sClient)
	m[string(v1.TestPluginTypeExistNonExist)] = testplugin.NewExistNonExist(k8sClient)
	return m
}

// ConvertManifestPathFromCwd は tazuna.yaml からの相対パスを cwd 起点のパスに
// 書き換えます。呼び出し元の Manifests スライスを破壊しないよう、専用の
// バッキング配列にコピーしてから書き換えます。Apply 等が Tazuna を値で受け取って
// いてもスライスヘッダはバッキング配列を共有するため、コピーしないと同じ
// Tazuna を二度渡すと baseDir が二重に prefix される問題が起きます。
func (t *TazunaRunner) ConvertManifestPathFromCwd(baseDir string, tazuna *v1.Tazuna) {
	if len(tazuna.Spec.Manifests) == 0 {
		return
	}
	copied := make([]v1.Manifest, len(tazuna.Spec.Manifests))
	copy(copied, tazuna.Spec.Manifests)
	for mi := range copied {
		copied[mi].Path = filepath.Join(baseDir, copied[mi].Path)
	}
	tazuna.Spec.Manifests = copied
}

func WithTags(tags []string) RunnerOption {
	return func(r *TazunaRunner) {
		r.tags = tags
	}
}

// WithEnvironment は -e/--environment フラグの値を設定します。include ファイルを
// Go template として描画する際の {{ .Environment }} に注入されます。未指定時は
// 空文字列のままで、従来どおり include ファイルはそのまま解釈されます。
func WithEnvironment(environment string) RunnerOption {
	return func(r *TazunaRunner) {
		r.environment = environment
	}
}

// WithRESTConfig は helmfile manager が cluster から Capabilities を discover する
// ための rest.Config を設定します。cluster に接続する CLI コマンド (plan/apply/
// destroy/build) で cmd 層から渡します。未設定時は helm SDK の DefaultCapabilities
// で render されるため、k8s 1.22+ で削除された古い GVK を条件分岐する chart
// (karpenter の policy/v1beta1 PDB フォールバック等) を含む release の plan が
// 失敗する原因になります。
func WithRESTConfig(cfg *rest.Config) RunnerOption {
	return func(r *TazunaRunner) {
		r.restConfig = cfg
	}
}

// WithCapabilitiesFallback は helmfile manager が cluster からの discovery に失敗した
// 場合に、エラーにせず helm SDK の DefaultCapabilities で render を続けるようにします。
// 一時的な API 障害で普段と異なるマニフェストが適用されるのを防ぐため、plan/apply/
// destroy/state diff では使わず、cluster を変更しない build でのみ指定します。
func WithCapabilitiesFallback() RunnerOption {
	return func(r *TazunaRunner) {
		r.allowCapabilitiesFallback = true
	}
}

// WithDiscoveryCacheRoot は helmfile manager が cluster の discovery の結果を置く
// ディスクキャッシュのルートディレクトリを設定します。未設定 (空文字) の場合は
// キャッシュを使いません。ローカルのキャッシュは書き込める人なら改ざんでき、render に
// 使う Capabilities を変えられるため、cluster を変更しない build でのみ指定し、
// plan / apply / destroy / state diff では指定しないでください。
func WithDiscoveryCacheRoot(root string) RunnerOption {
	return func(r *TazunaRunner) {
		r.discoveryCacheRoot = root
	}
}

// WithTFStateResolver は tazuna.yaml の描画に使った tfstate.Resolver を設定します。
// cliutil.LoadTazunaYAML が返す Resolver を渡すことで、tazuna.yaml 本体・include
// ファイル・helmfile vars・tfstate Secret provider の間で state の読み込みが 1 回に
// まとまります。未設定 (nil) の場合は runner が spec.tfstates から自前で構築します。
func WithTFStateResolver(r *tfstate.Resolver) RunnerOption {
	return func(t *TazunaRunner) {
		t.tfstateResolver = r
	}
}

// ensureTFStateResolver は tfstateResolver が未設定なら spec.tfstates から構築します。
// 相対パス (local backend の path) は tazuna.yaml のディレクトリから解決します。
func (t *TazunaRunner) ensureTFStateResolver(tazuna *v1.Tazuna, tazunaYAMLPath string) error {
	if t.tfstateResolver != nil {
		return nil
	}
	r, err := tfstate.NewResolver(t.logger, tazuna.Spec.TFStates, filepath.Dir(tazunaYAMLPath), nil)
	if err != nil {
		return errors.Wrap(err, "invalid spec.tfstates")
	}
	t.tfstateResolver = r
	return nil
}

// WithORASPullOptions は ORAS manager に渡す PullOptions を設定します。
// CLI フラグ (--no-cache / --offline) からの値を伝搬するために使います。
func WithORASPullOptions(opts orasmanager.PullOptions) RunnerOption {
	return func(r *TazunaRunner) {
		r.orasPullOpts = opts
	}
}

// WithApplyOptions は apply の挙動オプション (--sync / --prune / --atomic) を設定します。
// 既存呼び出しを壊さないため、未指定時はゼロ値 (= 従来挙動) のままになります。
func WithApplyOptions(opts ApplyOptions) RunnerOption {
	return func(r *TazunaRunner) {
		r.applyOpts = opts
	}
}

// WithColorMode は plan 出力の ANSI カラー付与モードを設定します。
// 未設定時は ColorModeAuto と同じ挙動になります。
func WithColorMode(mode ColorMode) RunnerOption {
	return func(r *TazunaRunner) {
		r.colorMode = mode
	}
}

// WithOutputFormat は plan / state diff / state drift の出力形式を指定します。
// 未設定時は text です。
func WithOutputFormat(format OutputFormat) RunnerOption {
	return func(r *TazunaRunner) {
		r.outputFormat = format
	}
}

// WithShowSecrets は build の出力で Secret の値を伏せずに平文で出すようにします。
// 未設定時は伏せます (maskSecretsInBuildOutput 参照)。
func WithShowSecrets() RunnerOption {
	return func(r *TazunaRunner) {
		r.showSecrets = true
	}
}

// WithDestroyWaitTimeout は destroy で削除したリソースが消えきるのを待つ上限を設定します。
// Kind ごとのグループ単位で適用されます。0 以下なら既定値 (5 分) を使います。
func WithDestroyWaitTimeout(d time.Duration) RunnerOption {
	return func(r *TazunaRunner) {
		r.destroyWaitTimeout = d
	}
}

// WithManagersOverride はテスト用にマネージャーマップを差し替えるオプションです。
// 本番コードからは使わない想定で、依存関係や並列実行の挙動を fake manager で
// 検証するためのフックを提供します。
func WithManagersOverride(managers map[string]manager.Manager) RunnerOption {
	return func(r *TazunaRunner) {
		r.managersOverride = managers
	}
}
