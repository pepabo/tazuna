package manager

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"text/template"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/hint"
	"github.com/pepabo/tazuna/pkg/internal/spanutil"
	"github.com/pepabo/tazuna/pkg/op"
	"github.com/pepabo/tazuna/pkg/resource"
	"github.com/pepabo/tazuna/pkg/tfstate"
	"github.com/pepabo/tazuna/pkg/varsource"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sync/singleflight"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"github.com/Masterminds/sprig/v3"
	"github.com/cockroachdb/errors"
	"helm.sh/helm/v3/pkg/action"
	"helm.sh/helm/v3/pkg/chart/loader"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/cli"
	"helm.sh/helm/v3/pkg/downloader"
	"helm.sh/helm/v3/pkg/getter"
	"helm.sh/helm/v3/pkg/registry"
	"helm.sh/helm/v3/pkg/release"
	"helm.sh/helm/v3/pkg/repo"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/disk"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/yaml"
)

// Helmfile は helmfile (https://github.com/helmfile/helmfile) 形式の "サブセット" 互換
// レンダラです。helmfile 本体には依存せず、内部的に helm パッケージ
// (helm.sh/helm/v3) の in-memory render を用いて manifest を生成します。
//
// 設計上の意図 (TASKLIST 参照):
//   - helmfile.app.Template は結果を os.Stdout に書き出すため、従来は os.Stdout を
//     グローバルに差し替えてキャプチャしていた。これは並列 apply 時にレンダリング結果が
//     混線するバグの温床だった。helm の action.Install{ClientOnly,DryRun} は結果を
//     Go の値 (release.Manifest) として返すため、os.Stdout 差し替えが一切不要になる。
//   - helmfile.app は logger 未設定で segv するハックが必要だったが、helm では不要。
//
// インスピレーション元として helmfile をクレジットします。本実装が解釈する helmfile.yaml
// は以下のサブセットです (差分は docs/src/reference/manifest-types/helmfile.md を参照):
//   - repositories[].{name,url,username,password,oci}
//   - releases[].{name,namespace,chart,version,values}
//   - chart はローカルチャートへの相対パス、oci:// で始まる OCI チャート参照、または
//     <alias>/<chart> 形式のいずれか。<alias>/<chart> 形式は alias が repositories[] に
//     宣言されていれば、その url (HTTP(S) or OCI) から version の chart を pull する
//     (未宣言ならローカルパス扱い)。OCI は helm registry client 経由で pull する。
//   - values[] はファイルパス文字列、またはインライン map
//   - helmfile.yaml 自体の Go テンプレート (.StateValues / .Values) と sprig 関数
type Helmfile struct {
	client   client.Client
	opClient op.Client
	// tfstates は helmfile vars の `from: tfstate` を解決する。未設定 (nil) のまま
	// `from: tfstate` の var を使うとエラーになる。
	tfstates tfstate.Lookuper
	// environment は -e/--environment フラグの値。helmfile.yaml テンプレートの
	// {{ .Environment.Name }} に注入される。空文字なら "default"。
	environment string

	// restConfig は render 時に cluster から KubeVersion / APIVersions を discover
	// して helm の Capabilities に注入するために使う。nil の場合 (CI offline lint 等)
	// は helm SDK の DefaultCapabilities で render する (KubeVersion=v1.20.0 /
	// DefaultVersionSet)。cluster に接続できるコマンド (plan/apply/destroy/build)
	// では runner から WithRESTConfig で渡す。
	restConfig *rest.Config
	// discoveryOnce は plan/apply の 1 回の実行内で discovery 呼び出しを 1 回に抑える。
	discoveryOnce sync.Once
	cachedKubeVer *chartutil.KubeVersion
	cachedAPIs    chartutil.VersionSet
	discoveryErr  error
	// partialDiscoveryErr は一部の GroupVersion だけ discovery に失敗した場合の
	// エラー。取得できた分で render を続けるため fatal にはせず、警告にのみ使う。
	partialDiscoveryErr error
	// discoveryWarnOnce は discovery に関する警告を 1 回の実行で 1 回だけ出すために使う。
	discoveryWarnOnce sync.Once
	// allowCapabilitiesFallback が true の場合、restConfig が設定されていても
	// discovery に失敗したら helm SDK の DefaultCapabilities で render を続ける。
	// false (デフォルト) の場合は render をエラーにする。cluster を変更しない
	// オフライン用途の build でのみ true にする。
	allowCapabilitiesFallback bool
	// discoveryCacheRoot は discovery の結果を置くディスクキャッシュのルート
	// ($XDG_CACHE_HOME/tazuna など)。空の場合はキャッシュを使わない。
	// キャッシュは改ざんを検出できないため、cluster を変更しない build でのみ設定する
	// (newDiscoveryClient を参照)。
	discoveryCacheRoot string

	// chartFetches は同じ remote chart (HTTP(S) repository / OCI) の同時取得を 1 回に
	// まとめる。release の並列 render と manifest の並列 apply が同じ chart を参照すると、
	// helm の repository cache の同じパスへ同時にダウンロード・書き込みが走るため。
	// 同時でない後続の取得は従来どおり毎回行う (version 未指定時の解決結果を変えない)。
	chartFetches singleflight.Group
}

// DestroyTargets implements Manager.
func (h *Helmfile) DestroyTargets(ctx context.Context, logger *slog.Logger, m v1.Manifest) (objects []client.Object, retErr error) {
	ctx, span := otel.Tracer(managerTracerName).Start(ctx, "Helmfile.DestroyTargets",
		trace.WithAttributes(manifestSpanAttrs(m)...))
	defer func() {
		spanutil.RecordError(span, retErr)
		span.End()
	}()

	h.warnDiscoveryProblems(logger)
	objects, err := h.renderObjects(ctx, logger, &m)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	span.SetAttributes(attribute.Int("manifest.objects", len(objects)))
	return objects, nil
}

// Render implements Manager.
func (h *Helmfile) Render(ctx context.Context, logger *slog.Logger, m v1.Manifest) (objects []client.Object, retErr error) {
	ctx, span := otel.Tracer(managerTracerName).Start(ctx, "Helmfile.Render",
		trace.WithAttributes(manifestSpanAttrs(m)...))
	defer func() {
		spanutil.RecordError(span, retErr)
		span.End()
	}()

	h.warnDiscoveryProblems(logger)
	objects, err := h.renderObjects(ctx, logger, &m)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	span.SetAttributes(attribute.Int("manifest.objects", len(objects)))
	return objects, nil
}

// Apply implements Manager.
func (h *Helmfile) Apply(ctx context.Context, logger *slog.Logger, m v1.Manifest) (objects []client.Object, retErr error) {
	ctx, span := otel.Tracer(managerTracerName).Start(ctx, "Helmfile.Apply",
		trace.WithAttributes(manifestSpanAttrs(m)...))
	defer func() {
		spanutil.RecordError(span, retErr)
		span.End()
	}()

	// NOTE: helm の release は当てず、render した manifest を controller-runtime の
	//       client で apply する方針を維持する。これにより fake client を注入した
	//       ユニットテストが可能になり、また state 管理 (pkg/state) と組み合わせて
	//       kustomize / genesissecret と横断的に差分管理できる。helm rollback は
	//       利用できないが、クラスタ bootstrap という用途では不要とする。
	//
	// m.Helmfile の nil デフォルト補完は renderObjects -> render に集約しているため
	// ここでは行わない。renderObjects 呼び出し後は m.Helmfile が非 nil になる。
	h.warnDiscoveryProblems(logger)
	objects, err := h.renderObjects(ctx, logger, &m)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	span.SetAttributes(attribute.Int("manifest.objects", len(objects)))

	for _, obj := range objects {
		logger.DebugContext(ctx, "trying to create or update an object", slog.String("namespace", obj.GetNamespace()), slog.String("name", obj.GetName()), slog.String("kind", obj.GetObjectKind().GroupVersionKind().Kind))
		if err := resource.CreateOrUpdateForObject(ctx, h.client, logger, obj); err != nil {
			return nil, errors.WithStack(err)
		}
	}

	// Wait が設定されている場合は、リソースが Ready になるまで待つ
	if m.Helmfile.Wait {
		if err := resource.WaitForReady(ctx, h.client, logger, objects, m.Helmfile.TimeoutSeconds); err != nil {
			return nil, errors.WithStack(err)
		}
	}

	return objects, nil
}

func (h *Helmfile) ConstructHelmfileVars(ctx context.Context, m *v1.Manifest) (map[string]any, error) {
	vars := make(map[string]any)

	resolver := varsource.Resolver{Op: h.opClient, TFStates: h.tfstates}
	for k, v := range m.Helmfile.Vars {
		val, err := resolver.Resolve(ctx, k, v)
		if err != nil {
			return nil, errors.WithStack(err)
		}
		vars[k] = val
	}

	// hint処理: tazuna.hint.yamlが存在すれば検証・デフォルト注入を行う
	hintDir := filepath.Dir(m.Path)
	hintFile, err := hint.LoadHintFile(hintDir)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to load hint file from %s", hintDir)
	}
	if hintFile != nil {
		if err := hint.ValidateHint(hintFile); err != nil {
			return nil, errors.Wrap(err, "invalid hint file")
		}
		if err := hint.ValidateVarsAgainstHint(hintFile, m.Helmfile.Vars); err != nil {
			return nil, errors.Wrap(err, "vars validation against hint failed")
		}
		vars, err = hint.MergeVarsWithHint(hintFile, vars)
		if err != nil {
			return nil, errors.Wrap(err, "failed to merge vars with hint")
		}
	}

	return vars, nil
}

var _ Manager = &Helmfile{}

func NewHelmfile(client client.Client, opClient op.Client) *Helmfile {
	return &Helmfile{client: client, opClient: opClient}
}

// WithEnvironment は -e/--environment フラグの値を設定します。
// helmfile.yaml テンプレートの {{ .Environment.Name }} に反映されます。
func (h *Helmfile) WithEnvironment(environment string) *Helmfile {
	h.environment = environment
	return h
}

// WithTFStateResolver は helmfile vars の `from: tfstate` を解決する Lookuper を設定します。
func (h *Helmfile) WithTFStateResolver(l tfstate.Lookuper) *Helmfile {
	h.tfstates = l
	return h
}

// WithRESTConfig は render 時に cluster から Capabilities (KubeVersion / APIVersions)
// を discover するための rest.Config を設定します。nil の場合は helm SDK の
// DefaultCapabilities で render されるため、k8s 1.22+ で削除された古い GVK
// (例: policy/v1beta1 PodDisruptionBudget) が render されるチャートで plan/apply が
// 失敗します。cluster に接続できるコマンドでは必ず設定してください。
func (h *Helmfile) WithRESTConfig(cfg *rest.Config) *Helmfile {
	h.restConfig = cfg
	return h
}

// WithDiscoveryCacheRoot は discovery のディスクキャッシュを置くルートディレクトリを
// 設定します。discovery の結果は <root>/discovery/<host> に、HTTP レスポンスは
// <root>/http に置きます。空文字 (デフォルト) の場合はキャッシュを使いません。
// キャッシュの有効期限は 0 で、毎回 ETag で API server に再検証します。
//
// ローカルのキャッシュは、そのディレクトリに書き込める人なら改ざんでき、render に
// 使う Capabilities を変えられます (ETag を残して本文だけ書き換えると API server は
// 304 を返すため、再検証では防げない)。cluster を変更しない build でのみ設定し、
// plan / apply / destroy / state diff では設定しないでください。
func (h *Helmfile) WithDiscoveryCacheRoot(root string) *Helmfile {
	h.discoveryCacheRoot = root
	return h
}

// WithCapabilitiesFallback は discovery 失敗時に helm SDK の DefaultCapabilities で
// render を続けるかどうかを設定します。デフォルト (false) では、restConfig が
// 設定されているのに discovery に失敗すると render をエラーにします。一時的な API
// 障害時に普段と異なるマニフェストが apply / plan されるのを防ぐためです。
// cluster を変更しない build のようなオフライン用途でのみ true にします。
func (h *Helmfile) WithCapabilitiesFallback(allow bool) *Helmfile {
	h.allowCapabilitiesFallback = allow
	return h
}

// warnDiscoveryProblems は discovery の結果を確定させ、render を続けるが通常と
// 異なる Capabilities になる状況 (fallback 許可時の全体失敗、一部 GroupVersion の
// 部分失敗) を 1 回だけ警告します。fallback を許可していない全体失敗は
// renderRelease がエラーとして返すため、ここでは警告しません。
func (h *Helmfile) warnDiscoveryProblems(logger *slog.Logger) {
	if h.restConfig == nil || logger == nil {
		return
	}
	_, _, err := h.clusterCapabilities()
	h.discoveryWarnOnce.Do(func() {
		if err != nil && h.allowCapabilitiesFallback {
			logger.Warn("failed to discover cluster capabilities; rendering helmfile with helm default capabilities",
				"error", err.Error())
		}
		if h.partialDiscoveryErr != nil {
			logger.Warn("some API groups could not be discovered; rendering helmfile with the discovered subset",
				"error", h.partialDiscoveryErr.Error())
		}
	})
}

// clusterCapabilities は cluster から KubeVersion と APIVersions を取得して返します。
// restConfig が nil の場合は (nil, nil, nil) を返します。discovery に失敗した場合は
// (nil, nil, err) を返し、呼び出し側 (renderRelease) が allowCapabilitiesFallback に
// 応じてエラーにするか DefaultCapabilities にフォールバックするかを決めます。
// 一部の GroupVersion だけが取得できない部分失敗 (aggregated API の一時停止等) は
// helm と同様に取得できた分を採用し、partialDiscoveryErr に記録するだけにします。
// 結果は sync.Once でキャッシュされ、1 回の render 全体で 1 回の discovery で済みます。
func (h *Helmfile) clusterCapabilities() (*chartutil.KubeVersion, chartutil.VersionSet, error) {
	h.discoveryOnce.Do(func() {
		if h.restConfig == nil {
			return
		}
		dc, err := h.newDiscoveryClient()
		if err != nil {
			h.discoveryErr = errors.Wrap(err, "failed to create discovery client")
			return
		}
		sv, err := dc.ServerVersion()
		if err != nil {
			h.discoveryErr = errors.Wrap(err, "failed to get server version")
			return
		}
		kv, err := chartutil.ParseKubeVersion(sv.GitVersion)
		if err != nil {
			h.discoveryErr = errors.Wrapf(err, "invalid server version %q", sv.GitVersion)
			return
		}
		h.cachedKubeVer = kv

		// helm の DefaultVersionSet (kube 標準の core GVK 一式) をベースに、cluster に
		// 実在する GroupVersion と GroupVersion/Kind を追加していく。
		// karpenter chart のように templates 側が Capabilities.APIVersions.Has "policy/v1"
		// を条件分岐する場合はこれで v1 分岐が選ばれる。
		groups, resources, err := dc.ServerGroupsAndResources()
		if err != nil {
			// ServerGroupsAndResources は一部 GroupVersion が unavailable でも部分成功で
			// groups/resources を返す (ErrGroupDiscoveryFailed)。helm 自身も同様に
			// 部分結果を採用するため、その場合は取れた分だけ APIVersions に反映する。
			// それ以外 (API group 一覧自体が取れない等) は全体失敗として扱う。
			if !discovery.IsGroupDiscoveryFailedError(err) {
				h.cachedKubeVer = nil
				h.discoveryErr = errors.Wrap(err, "failed to get server groups and resources")
				return
			}
			h.partialDiscoveryErr = err
		}
		// DefaultVersionSet の backing array を共有しないようコピーしてから追加する。
		apis := append(chartutil.VersionSet{}, chartutil.DefaultVersionSet...)
		for _, g := range groups {
			for _, v := range g.Versions {
				apis = append(apis, v.GroupVersion)
			}
		}
		for _, rl := range resources {
			apis = append(apis, rl.GroupVersion)
			for _, r := range rl.APIResources {
				apis = append(apis, rl.GroupVersion+"/"+r.Kind)
			}
		}
		h.cachedAPIs = apis
	})
	return h.cachedKubeVer, h.cachedAPIs, h.discoveryErr
}

// newDiscoveryClient は Capabilities の取得に使う discovery client を返します。
// discoveryCacheRoot が設定されていれば、ディスクキャッシュ付きの client を返します。
//
// client-go のキャッシュは 2 層あり、どちらもキャッシュをそのまま返さないようにしています。
//   - discovery の結果のファイル (<root>/discovery/<host>): ファイルの mtime + TTL で
//     新しさを判定するので、TTL を 0 にしても mtime が未来 (時計のずれ、mtime を保った
//     キャッシュの復元、改ざん) なら API server に問い合わせずに使われてしまう。
//     作成直後に Invalidate し、この実行で書いたもの以外は読まないようにする。
//   - HTTP レスポンス (<root>/http): 毎回 ETag (If-None-Match) を付けて問い合わせ、
//     変更が無ければ 304 で本文の転送と parse を省く。
//
// キャッシュの読み書きに失敗した場合、client-go は API server から取り直すだけで
// エラーにはしません。
func (h *Helmfile) newDiscoveryClient() (discovery.DiscoveryInterface, error) {
	if h.discoveryCacheRoot == "" {
		return discovery.NewDiscoveryClientForConfig(h.restConfig)
	}
	dc, err := disk.NewCachedDiscoveryClientForConfig(
		h.restConfig,
		discoveryCacheDir(h.discoveryCacheRoot, h.restConfig.Host),
		filepath.Join(h.discoveryCacheRoot, "http"),
		0,
	)
	if err != nil {
		return nil, err
	}
	dc.Invalidate()
	return dc, nil
}

// discoveryCacheDir は API server ごとの discovery キャッシュのディレクトリを返します。
// kubectl の ~/.kube/cache/discovery/<host> と同じく host ごとに分けますが、host の
// scheme 以外の部分 (Rancher のようなプロキシ経由の path を含む) を 1 つのディレクトリ名に
// 平坦化し、英数字と '.' '-' '_' 以外は '_' に置き換えます。".." などで root の外を
// 指さないよう、'.' だけからなる名前も '_' にします。
func discoveryCacheDir(root, host string) string {
	h := strings.TrimPrefix(strings.TrimPrefix(host, "https://"), "http://")
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, h)
	if strings.Trim(safe, ".") == "" {
		safe = "_" + safe
	}
	return filepath.Join(root, "discovery", safe)
}

// Build implements Manager.
func (h *Helmfile) Build(ctx context.Context, logger *slog.Logger, m v1.Manifest) (result string, retErr error) {
	ctx, span := otel.Tracer(managerTracerName).Start(ctx, "Helmfile.Build",
		trace.WithAttributes(manifestSpanAttrs(m)...))
	defer func() {
		spanutil.RecordError(span, retErr)
		span.End()
	}()

	h.warnDiscoveryProblems(logger)

	// m.Helmfile の nil デフォルト補完は render に集約している。
	rendered, err := h.render(ctx, logger, &m)
	if err != nil {
		return "", errors.WithStack(err)
	}
	return rendered.YAML(), nil
}

// renderObjects は render の結果を client.Object 群へ変換します。
// Apply / Render / DestroyTargets が共通で利用します。
func (h *Helmfile) renderObjects(ctx context.Context, logger *slog.Logger, m *v1.Manifest) ([]client.Object, error) {
	rendered, err := h.render(ctx, logger, m)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	objects, err := rendered.Objects()
	if err != nil {
		return nil, errors.WithStack(err)
	}
	return objects, nil
}

// render は Apply / Render / DestroyTargets / Build で共通に使う描画結果を返します。
// m.Helmfile の nil デフォルト補完は renderYAML が行うため、ここで読む
// m.Helmfile.DefaultNamespace は補完後の値です。
func (h *Helmfile) render(ctx context.Context, logger *slog.Logger, m *v1.Manifest) (renderedManifest, error) {
	out, err := h.renderYAML(ctx, logger, m)
	if err != nil {
		return renderedManifest{}, err
	}
	return renderedManifest{yaml: out, defaultNamespace: m.Helmfile.DefaultNamespace}, nil
}

// renderYAML は helmfile.yaml (サブセット) を解釈し、各 release を helm の in-memory
// render に通して結合した manifest YAML 文字列を返します。os.Stdout には一切触れません。
// chart の helm hook のうち tazuna が適用しないもの (renderRelease 参照) は、
// logger が非 nil なら Warn ログに出します。render からのみ呼びます。
func (h *Helmfile) renderYAML(ctx context.Context, logger *slog.Logger, m *v1.Manifest) (string, error) {
	if m.Helmfile == nil {
		m.Helmfile = v1.DefaultHelmfile()
	}

	vars, err := h.ConstructHelmfileVars(ctx, m)
	if err != nil {
		return "", errors.Wrapf(err, "failed to construct helmfile vars for manifest %s", m.Path)
	}

	// m.Path はファイル (helmfile.yaml) でもディレクトリでも良い。ディレクトリの場合は
	// helmfile のデフォルト探索順でファイルを解決する (後方互換)。
	helmfilePath, err := resolveHelmfilePath(m.Path)
	if err != nil {
		return "", errors.WithStack(err)
	}

	raw, err := os.ReadFile(helmfilePath)
	if err != nil {
		return "", errors.Wrapf(err, "failed to read helmfile %s", helmfilePath)
	}

	// helmfile.yaml 自体を Go テンプレートとして解釈する (.StateValues / .Values)。
	rendered, err := renderHelmfileTemplate(helmfilePath, raw, vars, h.environment)
	if err != nil {
		return "", errors.Wrapf(err, "failed to render helmfile template %s", helmfilePath)
	}

	var spec helmfileSpec
	if err := yaml.Unmarshal(rendered, &spec); err != nil {
		return "", errors.Wrapf(err, "failed to parse helmfile %s", helmfilePath)
	}

	baseDir := filepath.Dir(helmfilePath)

	// repositories[] を alias→repository の map に変換する。release の chart が
	// `<alias>/<chart>` 形式のときにリモート chart として解決するために使う。
	if err := validateRepositoryPasswords(spec.Repositories, m.Helmfile.Vars, vars); err != nil {
		return "", errors.Wrapf(err, "invalid helmfile %s", helmfilePath)
	}
	repos := make(map[string]helmfileRepository, len(spec.Repositories))
	for _, r := range spec.Repositories {
		repos[r.Name] = r
	}

	// ExtraValueFiles は release 間で共通のため、release ごとに再読込せず
	// 一度だけ読み込んで共有する。
	extraValues := map[string]any{}
	for _, vf := range m.Helmfile.ExtraValueFiles {
		// extraValueFiles は tazuna.yaml に operator が書く信頼済みの入力なので、
		// ORAS 経由でも artifact root への制限は掛けない (root に "" を渡す)。
		merged, err := loadValueFile("", baseDir, vf, vars, h.environment)
		if err != nil {
			return "", errors.Wrapf(err, "failed to load extra value file %s", vf)
		}
		extraValues = mergeMaps(extraValues, merged)
	}

	// OCI chart 用の registry client は release ごとに生成せず共有する。
	// chart: oci://... の直接参照に加え、repositories[] で宣言された OCI repository の
	// `<alias>/<chart>` 参照も対象にする。
	var registryClient *registry.Client
	for i := range spec.Releases {
		if releaseNeedsOCI(&spec.Releases[i], repos) {
			rc, err := registry.NewClient()
			if err != nil {
				return "", errors.Wrap(err, "failed to create helm registry client")
			}
			registryClient = rc
			break
		}
	}

	// release は互いに独立に render できるため errgroup で並列化する。
	results := make([]renderedRelease, len(spec.Releases))
	g, _ := errgroup.WithContext(ctx)
	g.SetLimit(releaseRenderConcurrency)
	for i := range spec.Releases {
		g.Go(func() error {
			rel := &spec.Releases[i]
			out, err := h.renderRelease(m.ArtifactRoot, baseDir, rel, m.Helmfile, vars, extraValues, repos, registryClient)
			if err != nil {
				return errors.Wrapf(err, "failed to render release %q", rel.Name)
			}
			results[i] = out
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return "", err
	}

	// ログは release の宣言順に出す (並列 render の完了順に依存させない)。
	if logger != nil {
		for i, r := range results {
			relName := spec.Releases[i].Name
			if r.appliedHooks > 0 {
				logger.DebugContext(ctx, "rendering helm hooks as regular resources",
					slog.String("release", relName), slog.Int("hooks", r.appliedHooks))
			}
			for _, hk := range r.skippedHooks {
				logger.WarnContext(ctx, "skipping helm hook that tazuna does not run (only install/upgrade hooks are applied)",
					slog.String("manifest", m.Path),
					slog.String("release", relName),
					slog.String("kind", hk.Kind),
					slog.String("name", hk.Name),
					slog.String("events", strings.Join(hk.Events, ",")))
			}
		}
	}

	var docs [][]byte
	for _, r := range results {
		if trimmed := bytes.TrimSpace([]byte(r.manifest)); len(trimmed) > 0 {
			docs = append(docs, trimmed)
		}
	}

	return string(bytes.Join(docs, []byte("\n---\n"))), nil
}

// releaseRenderConcurrency は release render の並列数。helm の in-memory render は
// CPU バウンドのため控えめな値にする。
const releaseRenderConcurrency = 4

// defaultHelmfileNames は m.Path がディレクトリのときに探索する helmfile ファイル名の
// 優先順位。helmfile 本体の既定 (gotmpl 優先) に倣う。
var defaultHelmfileNames = []string{
	"helmfile.yaml.gotmpl",
	"helmfile.yaml",
	"helmfile.yml.gotmpl",
	"helmfile.yml",
}

// resolveHelmfilePath は m.Path がファイルならそのまま、ディレクトリなら既定名で
// helmfile ファイルを探索して返す。
func resolveHelmfilePath(path string) (string, error) {
	info, err := os.Stat(path)
	if err != nil {
		return "", errors.Wrapf(err, "failed to stat helmfile path %s", path)
	}
	if !info.IsDir() {
		return path, nil
	}
	for _, name := range defaultHelmfileNames {
		candidate := filepath.Join(path, name)
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", errors.Errorf("no helmfile found in directory %s (looked for %v)", path, defaultHelmfileNames)
}

// helmfileSpec は解釈可能な helmfile.yaml のサブセットです。
type helmfileSpec struct {
	Repositories []helmfileRepository `json:"repositories"`
	Releases     []helmfileRelease    `json:"releases"`
}

// helmfileRepository は helmfile.yaml の repositories[] エントリ (サブセット) です。
// release の chart が `<name>/<chart>` 形式のとき、name に一致する repository の
// url から chart を pull します。HTTP(S) と OCI (oci:// もしくは oci: true) の
// 双方に対応します。
type helmfileRepository struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Username string `json:"username"`
	Password string `json:"password"`
	// OCI は url が oci スキームでない場合でも OCI registry として扱うためのフラグです
	// (helmfile 互換)。url が oci:// で始まる場合は自動的に OCI と判定します。
	OCI bool `json:"oci"`
}

// validateRepositoryPasswords は repositories[].password が平文で書かれていないことを検査します。
//
// password を書く場合は、`from: env` / `op` / `tfstate` の helmfile var をテンプレートで
// そのまま参照する (`password: {{ .Values.repoPassword }}`) 必要があります。描画後の
// password が、それらの var のいずれかの解決値と完全に一致しなければエラーにします。
// helmfile.yaml への直書き、`from: static` の var、hint のデフォルト値は、資格情報が
// リポジトリに平文で載るため受け付けません。エラーメッセージに値は含めません。
func validateRepositoryPasswords(repos []helmfileRepository, declared map[string]v1.HelmFileVar, resolved map[string]any) error {
	secrets := map[string]bool{}
	for name, v := range declared {
		if !varsource.IsSecretSource(v.From) {
			continue
		}
		if s, ok := resolved[name].(string); ok && s != "" {
			secrets[s] = true
		}
	}
	for _, r := range repos {
		if r.Password == "" || secrets[r.Password] {
			continue
		}
		return errors.Errorf("repository %q: password must not be written in plain text; "+
			"pass it from a helmfile var with from: env, op or tfstate (e.g. password: {{ .Values.repoPassword }})", r.Name)
	}
	return nil
}

// helmfileRelease は 1 つの helm release 宣言です。
type helmfileRelease struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Chart     string `json:"chart"`
	Version   string `json:"version"`
	// Values はファイルパス文字列、またはインライン map のリストです。
	Values []any `json:"values"`
}

// renderedRelease は renderRelease の結果です。
type renderedRelease struct {
	// manifest は hook を含めて結合した manifest YAML です。
	manifest string
	// appliedHooks は manifest に含めた helm hook の件数です。
	appliedHooks int
	// skippedHooks は tazuna が適用しないため捨てた helm hook です。
	skippedHooks []skippedHook
}

// skippedHook は捨てた helm hook の識別情報です (警告ログ用)。
type skippedHook struct {
	Kind   string
	Name   string
	Events []string
}

// renderRelease は 1 release を helm の ClientOnly + DryRun install で render します。
// vars は values の .gotmpl render 時に .StateValues / .Values として注入され、
// extraValues は release 間で共有される追加 values (読み込み済み)、repos は
// repositories[] の alias→repository map、registryClient は OCI chart 用の共有 client
// (OCI chart がない場合は nil)。
// artifactRoot が空でなければ、release の values ファイルとローカル chart の
// パスをその配下に制限します (ORAS 経由の helmfile。resolveArtifactPath を参照)。
//
// chart の helm hook は install / upgrade 系のものだけ通常リソースとして manifest に
// 含めます (splitHooks 参照)。test / delete / rollback 系の hook は捨て、
// renderedRelease.skippedHooks で呼び出し側に返します。
func (h *Helmfile) renderRelease(artifactRoot, baseDir string, rel *helmfileRelease, cfg *v1.ManifestHelmfile, vars map[string]any, extraValues map[string]any, repos map[string]helmfileRepository, registryClient *registry.Client) (renderedRelease, error) {
	rr, err := h.renderReleaseManifest(artifactRoot, baseDir, rel, cfg, vars, extraValues, repos, registryClient)
	if err != nil {
		return renderedRelease{}, err
	}
	pre, post, skipped := splitHooks(rr.Hooks)

	var docs []string
	for _, hk := range pre {
		docs = append(docs, hk.Manifest)
	}
	docs = append(docs, rr.Manifest)
	for _, hk := range post {
		docs = append(docs, hk.Manifest)
	}
	var nonEmpty []string
	for _, d := range docs {
		if t := strings.TrimSpace(d); t != "" {
			nonEmpty = append(nonEmpty, t)
		}
	}
	return renderedRelease{
		manifest:     strings.Join(nonEmpty, "\n---\n"),
		appliedHooks: len(pre) + len(post),
		skippedHooks: skipped,
	}, nil
}

// splitHooks は helm hook を、本体より前に適用するもの (pre-install / pre-upgrade)、
// 本体より後に適用するもの (post-install / post-upgrade)、適用しないものに分けます。
//
// tazuna は helm release を作らず毎回 SSA で収束させるため、install と upgrade を
// 区別せず、どちらかの pre 系 event を持つ hook を pre、それ以外で post 系 event を
// 持つ hook を post とします。test / pre-delete / post-delete / pre-rollback /
// post-rollback だけを持つ hook は、apply 時に作ると意味が変わる (削除時の後始末 Job が
// 初回 apply で走る等) ため捨てます。
//
// helm (SortManifests) は hook を weight → Kind の InstallOrder → 名前の順に並べて
// 返すので、各グループ内の順序はそのまま保ちます。
func splitHooks(hooks []*release.Hook) (pre, post []*release.Hook, skipped []skippedHook) {
	for _, hk := range hooks {
		if hk == nil {
			continue
		}
		var isPre, isPost bool
		for _, ev := range hk.Events {
			switch ev {
			case release.HookPreInstall, release.HookPreUpgrade:
				isPre = true
			case release.HookPostInstall, release.HookPostUpgrade:
				isPost = true
			}
		}
		switch {
		case isPre:
			pre = append(pre, hk)
		case isPost:
			post = append(post, hk)
		default:
			events := make([]string, 0, len(hk.Events))
			for _, ev := range hk.Events {
				events = append(events, ev.String())
			}
			skipped = append(skipped, skippedHook{Kind: hk.Kind, Name: hk.Name, Events: events})
		}
	}
	return pre, post, skipped
}

// renderReleaseManifest は helm で 1 release を render し、hook を分離する前の
// release を返します。
func (h *Helmfile) renderReleaseManifest(artifactRoot, baseDir string, rel *helmfileRelease, cfg *v1.ManifestHelmfile, vars map[string]any, extraValues map[string]any, repos map[string]helmfileRepository, registryClient *registry.Client) (*release.Release, error) {
	if rel.Chart == "" {
		return nil, errors.Errorf("release %q has no chart", rel.Name)
	}

	actionCfg := new(action.Configuration)
	actionCfg.Log = func(string, ...any) {}

	// OCI チャート (chart: oci://... もしくは OCI repository の <alias>/<chart>) は
	// helm registry client 経由で pull する必要があるため、actionCfg.RegistryClient を
	// NewInstall 前に設定しておく (action.NewInstall が ChartPathOptions.registryClient に
	// コピーする)。
	if releaseNeedsOCI(rel, repos) {
		if registryClient == nil {
			return nil, errors.Errorf("release %q references an OCI chart but no registry client is available", rel.Name)
		}
		actionCfg.RegistryClient = registryClient
	}

	inst := action.NewInstall(actionCfg)
	inst.ClientOnly = true
	inst.DryRun = true
	// Replace により dry-run 時の release 名重複チェックを無効化する (再現性のため)。
	inst.Replace = true
	inst.ReleaseName = rel.Name
	inst.Namespace = rel.Namespace
	inst.IncludeCRDs = cfg.IncludeCRDs
	inst.Version = rel.Version

	// Capabilities (KubeVersion / APIVersions) の設定:
	//   - APIVersions は restConfig が設定されていれば cfg.KubeVersion の有無に関係なく
	//     cluster から discover した値を注入する。chart 内の
	//     {{ .Capabilities.APIVersions.Has "monitoring.coreos.com/v1" }} のような
	//     CRD の有無による分岐が、kubeVersion を明示した manifest でも実 cluster と
	//     一致した GVK で render される。
	//   - KubeVersion は cfg.KubeVersion が明示指定されていればそれを優先し
	//     (offline lint 互換)、なければ cluster から discover した値を使う。
	//   - restConfig が nil (cluster 未接続) なら helm SDK の DefaultCapabilities に委ねる。
	//   - restConfig があるのに discovery に失敗した場合は、普段と異なる Capabilities で
	//     render された manifest が apply / plan されないようエラーにする。
	//     allowCapabilitiesFallback (build 用) のときだけ DefaultCapabilities で続行する。
	discoveredKubeVer, discoveredAPIs, discoveryErr := h.clusterCapabilities()
	if discoveryErr != nil && !h.allowCapabilitiesFallback {
		return nil, errors.Wrapf(discoveryErr, "failed to discover cluster capabilities for release %q", rel.Name)
	}
	if discoveryErr == nil && discoveredAPIs != nil {
		inst.APIVersions = discoveredAPIs
	}
	if cfg.KubeVersion != "" {
		kv, err := chartutil.ParseKubeVersion(cfg.KubeVersion)
		if err != nil {
			return nil, errors.Wrapf(err, "invalid kubeVersion %q", cfg.KubeVersion)
		}
		inst.KubeVersion = kv
	} else if discoveryErr == nil && discoveredKubeVer != nil {
		inst.KubeVersion = discoveredKubeVer
	}

	chartPath, err := h.resolveChartPath(inst, artifactRoot, baseDir, rel.Chart, repos, registryClient)
	if err != nil {
		return nil, errors.WithStack(err)
	}

	chrt, err := loader.Load(chartPath)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to load chart %s", chartPath)
	}

	// release の values (ファイル + インライン) を順にマージし、最後に
	// extraValues (extraValueFiles の読み込み済みマージ結果) を上書きとして
	// マージする (helmfile の --values 相当)。
	values := map[string]any{}
	for _, v := range rel.Values {
		merged, err := loadValueEntry(artifactRoot, baseDir, v, vars, h.environment)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to load values for release %q", rel.Name)
		}
		values = mergeMaps(values, merged)
	}
	values = mergeMaps(values, extraValues)

	rls, err := inst.Run(chrt, values)
	if err != nil {
		return nil, errors.WithStack(err)
	}

	return rls, nil
}

// resolveChartPath は chart 参照をローカルの chart パス (ディレクトリ or .tgz) に解決します。
//   - oci://... の場合は helm registry client で pull し、cache 上の .tgz パスを返す。
//   - `<alias>/<chart>` 形式で alias が repositories[] に宣言されている場合は、その
//     repository (HTTP(S) or OCI) から chart を pull し、cache 上の .tgz パスを返す。
//   - それ以外はローカル chart とみなし、相対パスは baseDir 起点で解決する (従来挙動)。
//     artifactRoot が空でなければ、その配下に収まらないパスはエラーにする。
func (h *Helmfile) resolveChartPath(inst *action.Install, artifactRoot, baseDir, chartRef string, repos map[string]helmfileRepository, registryClient *registry.Client) (string, error) {
	if registry.IsOCI(chartRef) {
		// LocateChart は OCI 参照を pull し、HELM_REPOSITORY_CACHE 配下の
		// .tgz への絶対パスを返す。version は inst.ChartPathOptions.Version を参照する。
		cp, err := h.fetchChart(chartFetchKey("oci", chartRef, inst.Version), func() (string, error) {
			return inst.LocateChart(chartRef, cli.New())
		})
		if err != nil {
			return "", errors.Wrapf(err, "failed to pull oci chart %s", chartRef)
		}
		return cp, nil
	}

	// `<alias>/<chart>` 形式で alias が repositories[] に宣言されていれば、
	// リモート repository から pull する。宣言がなければローカルパスとして扱う
	// (後方互換: 既存のローカル chart 相対パスを壊さない)。
	if alias, chartName, ok := splitRepoAlias(chartRef); ok {
		if repo, found := repos[alias]; found {
			return h.resolveRepoChart(inst, repo, chartName, registryClient)
		}
	}

	chartPath, err := resolveArtifactPath(artifactRoot, baseDir, chartRef)
	if err != nil {
		return "", errors.Wrapf(err, "invalid local chart path %q", chartRef)
	}
	return chartPath, nil
}

// resolveArtifactPath は p を baseDir 起点で解決したパスを返します。
//
// artifactRoot が空の場合 (ローカルの helmfile manifest) は従来どおり、絶対パスは
// そのまま、相対パスは baseDir と結合して返します。
//
// artifactRoot が空でない場合 (ORAS で pull した artifact 内の helmfile) は、
// artifact 側の helmfile.yaml が信頼できない入力になりうるため、実行者の
// ~/.kube/config などを values として読み込まれないよう次を拒否します。
//   - 絶対パス
//   - symlink を解決した実体が artifactRoot の外を指すパス (`../` による脱出を含む)
//
// 展開時に root 外を指す symlink は extractor が拒否しているが、キャッシュの
// 改竄に備えて判定は filepath.EvalSymlinks 後の実体で行う。そのため存在しない
// パスもエラーになる (後段の読み込みも失敗するので挙動上の差はない)。
func resolveArtifactPath(artifactRoot, baseDir, p string) (string, error) {
	if artifactRoot == "" {
		if filepath.IsAbs(p) {
			return p, nil
		}
		return filepath.Join(baseDir, p), nil
	}

	if filepath.IsAbs(p) {
		return "", errors.Errorf("path %q is absolute; paths in an ORAS artifact must be relative and stay within the artifact root", p)
	}
	joined := filepath.Join(baseDir, p)

	realRoot, err := filepath.EvalSymlinks(artifactRoot)
	if err != nil {
		return "", errors.Wrapf(err, "failed to resolve artifact root %s", artifactRoot)
	}
	realPath, err := filepath.EvalSymlinks(joined)
	if err != nil {
		return "", errors.Wrapf(err, "failed to resolve path %q in artifact", p)
	}
	rel, err := filepath.Rel(realRoot, realPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", errors.Errorf("path %q escapes artifact root", p)
	}
	return joined, nil
}

// resolveRepoChart は repositories[] で宣言された HTTP(S) / OCI repository から
// chartName を pull し、ローカルの .tgz への絶対パスを返します。
//
// HTTP(S) repository については action.ChartPathOptions.LocateChart をそのまま
// 使わず、下記の findAndDownloadRepoChart で同等のロジックを直接呼び出します。
// LocateChart は「cwd に chartName と同名のファイル/ディレクトリが存在すれば
// repository を無視してそれをローカル chart として扱う」という互換動作
// (helm issue #7862) を内蔵しており、alias で明示的に repository を指定して
// いるにもかかわらず、tazuna の実行時カレントディレクトリ (build 対象の
// manifests リポジトリ) にたまたま同名のディレクトリが存在するだけで
// 誤って解決されてしまう。ここは repositories[] の宣言によって repository
// からの取得だと確定しているため、cwd の内容に左右されてはならない。
func (h *Helmfile) resolveRepoChart(inst *action.Install, hfRepo helmfileRepository, chartName string, registryClient *registry.Client) (string, error) {
	if repositoryIsOCI(hfRepo) {
		if registryClient == nil {
			return "", errors.Errorf("repository %q is an OCI registry but no registry client is available", hfRepo.Name)
		}
		ref := ociChartRef(hfRepo.URL, chartName)
		cp, err := h.fetchChart(chartFetchKey("oci", ref, inst.Version), func() (string, error) {
			return inst.LocateChart(ref, cli.New())
		})
		if err != nil {
			return "", errors.Wrapf(err, "failed to pull oci chart %s from repository %q", chartName, hfRepo.Name)
		}
		return cp, nil
	}

	key := chartFetchKey("http", hfRepo.URL, chartName, strings.TrimSpace(inst.Version), hfRepo.Username, hfRepo.Password)
	cp, err := h.fetchChart(key, func() (string, error) {
		return findAndDownloadRepoChart(hfRepo, chartName, inst.Version, cli.New())
	})
	if err != nil {
		return "", errors.Wrapf(err, "failed to pull chart %s from repository %q (%s)", chartName, hfRepo.Name, hfRepo.URL)
	}
	return cp, nil
}

// fetchChart は同じ key の chart 取得が同時に走っている場合、それを待って結果を共有します。
// fn は helm の repository cache へ chart を書き出し、そのパスを返す関数です。
// 待っている側も取得した側と同じパスを受け取ります (helm は temp file + rename で
// 書き出すため、後から別の取得で上書きされても読み途中のファイルは壊れません)。
func (h *Helmfile) fetchChart(key string, fn func() (string, error)) (string, error) {
	v, err, _ := h.chartFetches.Do(key, func() (any, error) {
		return fn()
	})
	if err != nil {
		return "", err
	}
	return v.(string), nil
}

// chartFetchKey は fetchChart の key を組み立てます。取得結果を決める要素
// (取得方式・参照先・chart 名・version・認証情報) をすべて含め、認証の異なる
// 呼び出しが同じ取得に相乗りしないようにします。key はメモリ上でのみ使います。
func chartFetchKey(parts ...string) string {
	return strings.Join(parts, "\x00")
}

// findAndDownloadRepoChart は HTTP(S) repository の index.yaml から chartName の
// tarball URL を解決し、settings.RepositoryCache 配下へ download します。
// helm.sh/helm/v3/pkg/action.ChartPathOptions.LocateChart の HTTP(S) 分岐と
// 同等の処理ですが、同関数が行うカレントディレクトリの os.Stat チェック
// (repository 宣言よりローカル同名ファイルを優先する挙動) は意図的に行いません。
func findAndDownloadRepoChart(hfRepo helmfileRepository, chartName, version string, settings *cli.EnvSettings) (string, error) {
	chartURL, err := repo.FindChartInAuthRepoURL(hfRepo.URL, hfRepo.Username, hfRepo.Password, chartName, strings.TrimSpace(version), "", "", "", getter.All(settings))
	if err != nil {
		return "", err
	}

	if err := os.MkdirAll(settings.RepositoryCache, 0o755); err != nil {
		return "", errors.WithStack(err)
	}

	dl := downloader.ChartDownloader{
		Out:              io.Discard,
		Getters:          getter.All(settings),
		Options:          []getter.Option{getter.WithBasicAuth(hfRepo.Username, hfRepo.Password)},
		RepositoryConfig: settings.RepositoryConfig,
		RepositoryCache:  settings.RepositoryCache,
	}

	dest, _, err := dl.DownloadTo(chartURL, strings.TrimSpace(version), settings.RepositoryCache)
	if err != nil {
		return "", err
	}

	abs, err := filepath.Abs(dest)
	if err != nil {
		return "", errors.WithStack(err)
	}
	return abs, nil
}

// releaseNeedsOCI は release の chart が OCI registry 経由の pull を要するかを返します。
// chart: oci://... の直接参照、または OCI repository の `<alias>/<chart>` 参照が該当します。
func releaseNeedsOCI(rel *helmfileRelease, repos map[string]helmfileRepository) bool {
	if registry.IsOCI(rel.Chart) {
		return true
	}
	if alias, _, ok := splitRepoAlias(rel.Chart); ok {
		if repo, found := repos[alias]; found && repositoryIsOCI(repo) {
			return true
		}
	}
	return false
}

// splitRepoAlias は chart 参照が `<alias>/<chart>` 形式かを判定し、alias と chart 名を
// 返します。oci:// などのスキーム付き参照、絶対パス、"." 始まりの明示的なローカルパス、
// および chart 名に "/" を含む深いローカルパスは対象外とします (ok=false)。
func splitRepoAlias(chartRef string) (alias, chart string, ok bool) {
	if strings.Contains(chartRef, "://") || filepath.IsAbs(chartRef) || strings.HasPrefix(chartRef, ".") {
		return "", "", false
	}
	alias, chart, found := strings.Cut(chartRef, "/")
	if !found || alias == "" || chart == "" || strings.Contains(chart, "/") {
		return "", "", false
	}
	return alias, chart, true
}

// repositoryIsOCI は repository が OCI registry かを返します。
func repositoryIsOCI(repo helmfileRepository) bool {
	return repo.OCI || registry.IsOCI(repo.URL)
}

// ociChartRef は repository の url と chart 名から oci:// 参照を組み立てます。
// url が oci:// で始まらない場合 (oci: true 指定時) も oci:// を前置します。
func ociChartRef(repoURL, chartName string) string {
	base := strings.TrimSuffix(repoURL, "/")
	base = strings.TrimPrefix(base, "oci://")
	return "oci://" + base + "/" + chartName
}

// helmfileTemplateFuncs は helmfile render 用の sprig FuncMap を返します。
// env / expandenv は除外します。ORAS 経由で取得したリモートアーティファクト内の
// helmfile もこの経路で render されるため、悪意ある（または改竄された）テンプレートが
// `{{ env "AWS_SECRET_ACCESS_KEY" }}` のように実行者の環境変数を窃取して
// マニフェストへ焼き込むのを防ぐ。環境変数を参照したい場合は helmfile vars の
// `from: env` を明示的に使うこと。
//
// sprig 自体には toYaml/fromYaml/toJson/fromJson が含まれていない。本家 helmfile や
// helm chart テンプレートはこれらを追加で提供しており、一部の helmfile.yaml.gotmpl は
// `{{ .StateValues.xxx | toYaml | indent N }}` のようにリスト/マップ値を埋め込むために
// これらの関数へ依存している。互換性のため helm.sh/helm/v3/pkg/engine の funcMap と
// 同じ実装を追加する。
func helmfileTemplateFuncs() template.FuncMap {
	funcs := sprig.TxtFuncMap()
	delete(funcs, "env")
	delete(funcs, "expandenv")

	funcs["toYaml"] = toYAML
	funcs["fromYaml"] = fromYAML
	funcs["toJson"] = toJSON
	funcs["fromJson"] = fromJSON

	return funcs
}

// toYAML は v を YAML表現の文字列に変換します。helm chart テンプレートの toYaml と
// 同様、marshal に失敗した場合は空文字列を返します (テンプレート内で扱いやすくするため)。
func toYAML(v any) string {
	data, err := yaml.Marshal(v)
	if err != nil {
		return ""
	}
	return strings.TrimSuffix(string(data), "\n")
}

// fromYAML は YAML文字列を map にデコードします。失敗した場合は "Error" キーに
// エラーメッセージを詰めて返します (helm chart テンプレートの fromYaml と同じ挙動)。
func fromYAML(str string) map[string]any {
	m := map[string]any{}
	if err := yaml.Unmarshal([]byte(str), &m); err != nil {
		m["Error"] = err.Error()
	}
	return m
}

// toJSON は v を JSON表現の文字列に変換します。
func toJSON(v any) string {
	data, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(data)
}

// fromJSON は JSON文字列を map にデコードします。失敗した場合は "Error" キーに
// エラーメッセージを詰めて返します。
func fromJSON(str string) map[string]any {
	m := map[string]any{}
	if err := json.Unmarshal([]byte(str), &m); err != nil {
		m["Error"] = err.Error()
	}
	return m
}

// renderHelmfileTemplate は helmfile.yaml 本体を Go テンプレート + sprig で render します。
// helmfile 互換のため .StateValues と .Values の双方から vars を参照できるようにします。
// environment は {{ .Environment.Name }} に注入される。空文字なら helmfile の
// 慣習に合わせて "default" になる。
//
// missingkey=error を指定しているため、未定義の vars (typo 等) を参照すると
// "<no value>" やゼロ値で描画されずにエラーになる。任意の値は
// {{ get .Values "foo" | default "x" }} や {{ if hasKey .Values "foo" }} で扱う。
func renderHelmfileTemplate(path string, raw []byte, vars map[string]any, environment string) ([]byte, error) {
	tmpl, err := template.New(filepath.Base(path)).
		Funcs(helmfileTemplateFuncs()).
		Option("missingkey=error").
		Parse(string(raw))
	if err != nil {
		return nil, errors.WithStack(err)
	}

	if environment == "" {
		environment = "default"
	}
	data := map[string]any{
		"StateValues": vars,
		"Values":      vars,
		"Environment": map[string]any{"Name": environment},
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return nil, errors.WithStack(err)
	}
	return buf.Bytes(), nil
}

// loadValueEntry は helmfile release の values[] の 1 エントリを map に変換します。
// 文字列ならファイルパスとして読み込み、map ならそのまま採用します。
// vars / environment は string 経路で参照する values ファイルが .gotmpl だった場合の
// Go テンプレート render (.StateValues / .Values / .Environment) に使われます。
// artifactRoot が空でなければファイルパスをその配下に制限します (resolveArtifactPath)。
func loadValueEntry(artifactRoot, baseDir string, entry any, vars map[string]any, environment string) (map[string]any, error) {
	switch v := entry.(type) {
	case string:
		return loadValueFile(artifactRoot, baseDir, v, vars, environment)
	case map[string]any:
		return v, nil
	case nil:
		return map[string]any{}, nil
	default:
		return nil, errors.Errorf("unsupported values entry type %T", entry)
	}
}

// loadValueFile は value ファイルを読み込み map に変換します。
// 拡張子が .gotmpl の場合は helmfile 互換のため renderHelmfileTemplate で
// Go テンプレート (.StateValues / .Values / .Environment / sprig) を評価してから
// YAML として unmarshal します。それ以外は従来通り生の YAML として parse します。
// artifactRoot が空でなければ path をその配下に制限します (resolveArtifactPath)。
func loadValueFile(artifactRoot, baseDir, path string, vars map[string]any, environment string) (map[string]any, error) {
	p, err := resolveArtifactPath(artifactRoot, baseDir, path)
	if err != nil {
		return nil, errors.Wrapf(err, "invalid value file path %q", path)
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to read value file %s", p)
	}
	if strings.HasSuffix(p, ".gotmpl") {
		rendered, err := renderHelmfileTemplate(p, data, vars, environment)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to render value file template %s", p)
		}
		data = rendered
	}
	out := map[string]any{}
	if err := yaml.Unmarshal(data, &out); err != nil {
		return nil, errors.Wrapf(err, "failed to parse value file %s", p)
	}
	if out == nil {
		out = map[string]any{}
	}
	return out, nil
}

// mergeMaps は b を a に深くマージします。衝突時は b が優先されます
// (helm CLI の cli/values.mergeMaps と同一セマンティクス)。
func mergeMaps(a, b map[string]any) map[string]any {
	out := make(map[string]any, len(a))
	maps.Copy(out, a)
	for k, v := range b {
		if vMap, ok := v.(map[string]any); ok {
			if existing, ok := out[k]; ok {
				if existingMap, ok := existing.(map[string]any); ok {
					out[k] = mergeMaps(existingMap, vMap)
					continue
				}
			}
		}
		out[k] = v
	}
	return out
}
