// Package oras - puller.go
//
// registry から OCI artifact を pull し、tar.gz layer を manifest の digest / size で検証してから
// extractor で展開してローカルキャッシュに格納する。
// 展開済みの artifact は digest 単位でキャッシュを共有する。
// digest 指定の reference はキャッシュがあれば registry にアクセスしない。
// tag 指定の reference は可変なので、online では毎回 registry で digest を解決し
// (manifest の resolve のみ)、その digest の展開済みキャッシュがあれば layer は取り直さない。
// tag → digest の記録 (refs/) は --offline のときだけ使う。
//
// 1 つの Puller は 1 回の実行の中で並列 manifest から共有される。同じ digest の取得・展開が
// 同時に走った場合は 1 回にまとめ、NoCache でも同じ digest は 1 つの Puller につき 1 回だけ
// 取り直す (2 回目以降も消して取り直すと、先に pull した manifest が render 中の
// ディレクトリを消してしまうため)。
package oras

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"golang.org/x/sync/singleflight"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/registry"
	"oras.land/oras-go/v2/registry/remote"
	"oras.land/oras-go/v2/registry/remote/auth"

	v1 "github.com/pepabo/tazuna/api/v1"
)

// PullOptions は Pull の挙動を制御するオプションです。
type PullOptions struct {
	// NoCache は true の場合、キャッシュを無視して必ず registry から再取得します。
	// ただし同じ Puller (= 同じ実行) の中では、同じ digest は 1 回だけ取り直し、
	// 以降はその結果を使います。
	NoCache bool
	// Offline は true の場合、registry へのアクセスを禁止し、
	// キャッシュミス時はエラーを返します。
	Offline bool
	// CacheDir は明示的なキャッシュディレクトリを指定します。
	// 空の場合は $XDG_CACHE_HOME/tazuna/oras (未設定なら $HOME/.cache/tazuna/oras) を使用します。
	CacheDir string
}

// PullResult は Pull の成功時の戻り値です。
type PullResult struct {
	// LocalPath は展開先ディレクトリの絶対パスです。
	// 呼び出し側はこのパス配下に対して spec.Target でサブパスを解決します。
	LocalPath string
	// Digest は解決済みの manifest digest (例: "sha256:abc...") です。
	Digest string
}

// Puller は registry から artifact を pull するコンポーネントです。
type Puller interface {
	Pull(ctx context.Context, logger *slog.Logger, spec v1.ManifestORAS, opts PullOptions) (PullResult, error)
}

// RepositoryFactory は spec に対応する pull 対象 store を返します。
// production では remote.Repository を、テストでは memory.Store などを返すことで
// Puller の単体テストを net/registry 非依存にします。
type RepositoryFactory func(ctx context.Context, spec v1.ManifestORAS) (oras.ReadOnlyTarget, error)

// cachingPuller は digest ベースでキャッシュを行う Puller の実装です。
type cachingPuller struct {
	factory RepositoryFactory
	limits  Limits

	// fetches は同じ展開先 (blobDir) への取得・展開の同時実行を 1 回にまとめる。
	fetches singleflight.Group
	// refreshedMu は refreshed を保護する。
	refreshedMu sync.Mutex
	// refreshed は NoCache で取り直し済みの blobDir。この Puller の中では
	// 2 回目以降の NoCache でも消さずにそのまま使う。
	refreshed map[string]struct{}
}

// NewCachingPuller は cachingPuller を返します。
// limits は extractor のデフォルト (1 GiB / 10000 entries) を使用します。
func NewCachingPuller(factory RepositoryFactory) Puller {
	return &cachingPuller{factory: factory, limits: DefaultLimits()}
}

// NewCachingPullerWithLimits はテスト用に展開上限を差し替え可能にした
// cachingPuller を返します。
func NewCachingPullerWithLimits(factory RepositoryFactory, limits Limits) Puller {
	return &cachingPuller{factory: factory, limits: limits}
}

// Pull は spec.Reference を digest に解決し、展開済みディレクトリのパスを返します。
//
// digest 指定ならその digest を、tag 指定かつ Offline なら最後に online で解決した
// digest (refs/ の記録) をキャッシュから引きます。tag 指定かつ online なら、
// registry 側でタグが付け替えられていても追従するよう、キャッシュの有無にかかわらず
// registry で resolve し直します。
func (p *cachingPuller) Pull(ctx context.Context, logger *slog.Logger, spec v1.ManifestORAS, opts PullOptions) (PullResult, error) {
	if logger == nil {
		logger = slog.Default()
	}

	cacheDir, err := resolveCacheDir(opts.CacheDir)
	if err != nil {
		return PullResult{}, err
	}
	blobsDir := filepath.Join(cacheDir, "blobs")
	refsDir := filepath.Join(cacheDir, "refs")

	ref, err := registry.ParseReference(spec.Reference)
	if err != nil {
		return PullResult{}, fmt.Errorf("oras pull: parse reference %q: %w", spec.Reference, err)
	}
	if ref.Reference == "" {
		return PullResult{}, fmt.Errorf("oras pull: reference %q has no tag or digest", spec.Reference)
	}

	isDigest := ref.ValidateReferenceAsDigest() == nil
	refKey := sanitizeRef(spec.Reference)

	// digest 指定の場合は即座に digest を確定させる (digest は不変なので
	// キャッシュがあれば registry に問い合わせる必要がない)。
	// tag 指定の場合、refs マッピングを使うのは Offline のときだけにする。
	// online で使うと、registry 側でタグを付け替えても古い内容を返し続けてしまう。
	var resolvedDigest string
	if isDigest {
		resolvedDigest = ref.Reference
	} else if opts.Offline {
		if mapped, ok := readRefMapping(refsDir, refKey); ok {
			resolvedDigest = mapped
		}
	}

	// 事前キャッシュヒットチェック (registry アクセス前)。
	if !opts.NoCache && resolvedDigest != "" {
		blobDir := filepath.Join(blobsDir, sanitizeDigest(resolvedDigest))
		if dirExists(blobDir) {
			logger.Debug("oras pull cache hit",
				"ref", spec.Reference, "digest", resolvedDigest, "path", blobDir)
			return PullResult{LocalPath: blobDir, Digest: resolvedDigest}, nil
		}
	}

	if opts.Offline {
		return PullResult{}, fmt.Errorf("oras pull: offline mode and cache miss for %q", spec.Reference)
	}

	src, err := p.factory(ctx, spec)
	if err != nil {
		return PullResult{}, fmt.Errorf("oras pull: build repository for %q: %w", spec.Reference, err)
	}

	manifestDesc, err := src.Resolve(ctx, ref.Reference)
	if err != nil {
		return PullResult{}, fmt.Errorf("oras pull: resolve %q: %w", spec.Reference, err)
	}
	resolvedDigest = manifestDesc.Digest.String()
	blobDir := filepath.Join(blobsDir, sanitizeDigest(resolvedDigest))
	if !isDigest {
		if prev, ok := readRefMapping(refsDir, refKey); ok && prev != resolvedDigest {
			logger.Info("oras tag now resolves to a different digest",
				"ref", spec.Reference, "previous", prev, "digest", resolvedDigest)
		}
	}

	fetched, err := p.materialize(ctx, src, manifestDesc, blobsDir, blobDir, opts.NoCache)
	if err != nil {
		return PullResult{}, err
	}

	if !isDigest {
		if err := writeRefMapping(refsDir, refKey, resolvedDigest); err != nil {
			return PullResult{}, err
		}
	}

	if fetched {
		logger.Debug("oras pull complete",
			"ref", spec.Reference, "digest", resolvedDigest, "path", blobDir)
	} else {
		// tag → digest 解決後にキャッシュヒットしたケース。
		logger.Debug("oras pull cache hit after resolve",
			"ref", spec.Reference, "digest", resolvedDigest, "path", blobDir)
	}
	return PullResult{LocalPath: blobDir, Digest: resolvedDigest}, nil
}

// materialize は manifestDesc の artifact を blobDir に展開済みの状態にします。
// registry から取得して展開した場合は fetched=true、既存の展開結果を使った場合は false を返します。
//
// 同じ blobDir に対する呼び出しが同時に走った場合は 1 回の取得にまとめ、待っていた側は
// その結果を共有します。noCache のときは、この Puller でまだ取り直していない blobDir に
// 限り削除してから取り直します。取り直し済みの blobDir は、並列に走る別の manifest が
// render に使っている可能性があるため消しません。
func (p *cachingPuller) materialize(ctx context.Context, src oras.ReadOnlyTarget, manifestDesc ocispec.Descriptor, blobsDir, blobDir string, noCache bool) (fetched bool, err error) {
	v, err, _ := p.fetches.Do(blobDir, func() (any, error) {
		if noCache && !p.isRefreshed(blobDir) {
			if err := os.RemoveAll(blobDir); err != nil {
				return false, fmt.Errorf("oras pull: clear cache dir: %w", err)
			}
		} else if dirExists(blobDir) {
			return false, nil
		}
		if err := p.fetchAndExtract(ctx, src, manifestDesc, blobsDir, blobDir); err != nil {
			return false, err
		}
		if noCache {
			p.markRefreshed(blobDir)
		}
		return true, nil
	})
	if err != nil {
		return false, err
	}
	return v.(bool), nil
}

func (p *cachingPuller) isRefreshed(blobDir string) bool {
	p.refreshedMu.Lock()
	defer p.refreshedMu.Unlock()
	_, ok := p.refreshed[blobDir]
	return ok
}

func (p *cachingPuller) markRefreshed(blobDir string) {
	p.refreshedMu.Lock()
	defer p.refreshedMu.Unlock()
	if p.refreshed == nil {
		p.refreshed = make(map[string]struct{})
	}
	p.refreshed[blobDir] = struct{}{}
}

// fetchAndExtract は manifest と layer を取得・検証し、blobDir に展開します。
// 展開は blobsDir 配下の一時ディレクトリで行い、最後に rename で blobDir に置きます。
func (p *cachingPuller) fetchAndExtract(ctx context.Context, src oras.ReadOnlyTarget, manifestDesc ocispec.Descriptor, blobsDir, blobDir string) error {
	manifestRC, err := src.Fetch(ctx, manifestDesc)
	if err != nil {
		return fmt.Errorf("oras pull: fetch manifest: %w", err)
	}
	// リモートレジストリの場合、Close しないと HTTP response body がリークする
	manifestBytes, err := content.ReadAll(manifestRC, manifestDesc)
	closeErr := manifestRC.Close()
	if err != nil {
		return fmt.Errorf("oras pull: read manifest: %w", err)
	}
	if closeErr != nil {
		return fmt.Errorf("oras pull: close manifest reader: %w", closeErr)
	}

	var manifest ocispec.Manifest
	if err := json.Unmarshal(manifestBytes, &manifest); err != nil {
		return fmt.Errorf("oras pull: parse manifest: %w", err)
	}
	if len(manifest.Layers) != 1 {
		return fmt.Errorf("oras pull: expected exactly 1 layer, got %d", len(manifest.Layers))
	}

	layerDesc := manifest.Layers[0]
	if err := p.checkLayerDescriptor(layerDesc); err != nil {
		return err
	}

	if err := os.MkdirAll(blobsDir, 0o755); err != nil {
		return fmt.Errorf("oras pull: mkdir blobs: %w", err)
	}

	// layer は一時ファイルに落としながら digest / size を検証し、
	// 検証を通ったものだけを展開する。未検証のバイト列を tar / gzip の
	// パーサに通さないため、また tar reader が stream の末尾まで読まずに
	// 終わっても検証漏れが起きないようにするため、展開と検証を分けている。
	layerPath, err := fetchVerifiedLayer(ctx, src, layerDesc, blobsDir)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(layerPath) }()

	tmpDir, err := os.MkdirTemp(blobsDir, "extract-*")
	if err != nil {
		return fmt.Errorf("oras pull: mkdir tmp: %w", err)
	}
	cleanup := func() { _ = os.RemoveAll(tmpDir) }

	if err := extractLayerFile(layerPath, tmpDir, p.limits); err != nil {
		cleanup()
		return err
	}

	if err := os.Rename(tmpDir, blobDir); err != nil {
		// 別プロセスが先に展開を完了している (or NoCache 削除後の race) ケースを許容。
		if dirExists(blobDir) {
			cleanup()
		} else {
			cleanup()
			return fmt.Errorf("oras pull: finalize cache dir: %w", err)
		}
	}
	return nil
}

// checkLayerDescriptor は layer を取得する前に、manifest が宣言する size を検査します。
// size は manifest の作成者が自由に書けるため、上限を設けないと
// 巨大な size を宣言した layer でディスクを埋められます。
// 圧縮後の layer が展開後の上限を超えることは通常ないため、
// 展開後の合計サイズ上限をそのまま使います。
func (p *cachingPuller) checkLayerDescriptor(desc ocispec.Descriptor) error {
	if desc.Size < 0 {
		return fmt.Errorf("oras pull: layer %s has invalid size %d", desc.Digest, desc.Size)
	}
	if desc.Size > p.limits.MaxTotalBytes {
		return fmt.Errorf("oras pull: layer %s size %d exceeds limit %d bytes",
			desc.Digest, desc.Size, p.limits.MaxTotalBytes)
	}
	return nil
}

// fetchVerifiedLayer は layer を dir 配下の一時ファイルへ書き出し、
// manifest に記載された digest と size で検証してからそのパスを返します。
//
// oras-go の remote.Repository の Fetch は blob 本文の digest を検証しない
// (Content-Length と Docker-Content-Digest ヘッダを見るだけ) ため、
// ここで content.VerifyReader を通して検証します。
// 検証に失敗した場合は一時ファイルを削除してエラーを返します。
func fetchVerifiedLayer(ctx context.Context, src oras.ReadOnlyTarget, desc ocispec.Descriptor, dir string) (path string, err error) {
	tmp, err := os.CreateTemp(dir, "layer-*")
	if err != nil {
		return "", fmt.Errorf("oras pull: create tmp layer file: %w", err)
	}
	defer func() {
		if closeErr := tmp.Close(); closeErr != nil && err == nil {
			err = fmt.Errorf("oras pull: close tmp layer file: %w", closeErr)
		}
		if err != nil {
			_ = os.Remove(tmp.Name())
		}
	}()

	rc, err := src.Fetch(ctx, desc)
	if err != nil {
		return "", fmt.Errorf("oras pull: fetch layer: %w", err)
	}
	defer func() { _ = rc.Close() }()

	vr := content.NewVerifyReader(rc, desc)
	if _, err := io.Copy(tmp, vr); err != nil {
		return "", fmt.Errorf("oras pull: verify layer %s: %w", desc.Digest, err)
	}
	if err := vr.Verify(); err != nil {
		return "", fmt.Errorf("oras pull: verify layer %s: %w", desc.Digest, err)
	}
	return tmp.Name(), nil
}

// extractLayerFile は検証済みの layer ファイルを destDir へ展開します。
func extractLayerFile(layerPath, destDir string, limits Limits) error {
	f, err := os.Open(layerPath)
	if err != nil {
		return fmt.Errorf("oras pull: open verified layer: %w", err)
	}
	defer func() { _ = f.Close() }()
	if err := ExtractWithLimits(f, destDir, limits); err != nil {
		return fmt.Errorf("oras pull: extract layer: %w", err)
	}
	return nil
}

// resolveCacheDir はキャッシュディレクトリの絶対パスを返します。
func resolveCacheDir(override string) (string, error) {
	if override != "" {
		abs, err := filepath.Abs(override)
		if err != nil {
			return "", fmt.Errorf("oras pull: resolve cache dir: %w", err)
		}
		return abs, nil
	}
	if v := os.Getenv("XDG_CACHE_HOME"); v != "" {
		return filepath.Join(v, "tazuna", "oras"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("oras pull: resolve home dir: %w", err)
	}
	return filepath.Join(home, ".cache", "tazuna", "oras"), nil
}

// refSanitizer は reference をフラットなファイル名に変換します。
var refSanitizer = strings.NewReplacer("/", "_", ":", "_", "@", "_")

func sanitizeRef(s string) string {
	return refSanitizer.Replace(s)
}

// sanitizeDigest は "sha256:abc..." 形式の digest を
// ディレクトリ名として安全な "sha256-abc..." に変換します。
func sanitizeDigest(d string) string {
	return strings.ReplaceAll(d, ":", "-")
}

func dirExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && st.IsDir()
}

func writeRefMapping(refsDir, refKey, digest string) error {
	if err := os.MkdirAll(refsDir, 0o755); err != nil {
		return fmt.Errorf("oras pull: mkdir refs: %w", err)
	}
	tmp, err := os.CreateTemp(refsDir, "ref-*")
	if err != nil {
		return fmt.Errorf("oras pull: create tmp ref mapping: %w", err)
	}
	if _, err := tmp.WriteString(digest); err != nil {
		_ = tmp.Close()
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("oras pull: write ref mapping: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("oras pull: close ref mapping: %w", err)
	}
	if err := os.Rename(tmp.Name(), filepath.Join(refsDir, refKey)); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("oras pull: finalize ref mapping: %w", err)
	}
	return nil
}

func readRefMapping(refsDir, refKey string) (string, bool) {
	b, err := os.ReadFile(filepath.Join(refsDir, refKey))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false
		}
		return "", false
	}
	return strings.TrimSpace(string(b)), true
}

// NewRemoteRepositoryFactory は remote.Repository を生成する production 用の
// RepositoryFactory を返します。CredentialResolver を共有することで、
// 複数 manifest にまたがる auth.Cache の再利用が可能になります。
//
// resolver が nil の場合は anonymous アクセスのみ可能です。
func NewRemoteRepositoryFactory(resolver *CredentialResolver) RepositoryFactory {
	return func(ctx context.Context, spec v1.ManifestORAS) (oras.ReadOnlyTarget, error) {
		repo, err := remote.NewRepository(spec.Reference)
		if err != nil {
			return nil, fmt.Errorf("oras: create remote repository for %q: %w", spec.Reference, err)
		}
		repo.PlainHTTP = spec.PlainHTTP

		httpClient := &http.Client{}
		if spec.InsecureSkipVerify {
			httpClient.Transport = &http.Transport{
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true}, //nolint:gosec // 設定で明示的に有効化された場合のみ
			}
		}

		client := &auth.Client{Client: httpClient}
		if resolver != nil {
			client.Cache = resolver.Cache()
			specForClosure := spec
			client.Credential = func(ctx context.Context, hostport string) (auth.Credential, error) {
				return resolver.Resolve(ctx, hostport, specForClosure.Auth)
			}
		}
		repo.Client = client
		return repo, nil
	}
}
