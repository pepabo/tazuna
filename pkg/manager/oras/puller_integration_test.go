//go:build integration

package oras

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/opencontainers/go-digest"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	"oras.land/oras-go/v2"
	"oras.land/oras-go/v2/content/memory"

	v1 "github.com/pepabo/tazuna/api/v1"
)

// pushTarGzArtifact は memory store に tar.gz artifact を push し、
// (manifest digest, layer mediaType) を返す。
func pushTarGzArtifact(t *testing.T, store *memory.Store, tag string, files map[string][]byte) string {
	t.Helper()
	return pushLayerArtifact(t, store, tag, buildLayerTarGz(t, files, gzip.DefaultCompression))
}

// buildLayerTarGz は files を tar.gz に固めたバイト列を返す。
// gzip / tar ともに mtime を設定しないため、同じ入力・同じ level なら出力は決定的になる。
func buildLayerTarGz(t *testing.T, files map[string][]byte, level int) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz, err := gzip.NewWriterLevel(&buf, level)
	if err != nil {
		t.Fatalf("new gzip writer: %v", err)
	}
	tw := tar.NewWriter(gz)
	for name, body := range files {
		hdr := &tar.Header{
			Name:     name,
			Mode:     0o644,
			Size:     int64(len(body)),
			Typeflag: tar.TypeReg,
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatalf("write tar header: %v", err)
		}
		if _, err := tw.Write(body); err != nil {
			t.Fatalf("write tar body: %v", err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatalf("close tar: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("close gzip: %v", err)
	}
	return buf.Bytes()
}

// pushLayerArtifact は layer を 1 つだけ持つ artifact を memory store に push し、
// manifest digest を返す。
func pushLayerArtifact(t *testing.T, store *memory.Store, tag string, tarBytes []byte) string {
	t.Helper()
	ctx := context.Background()

	const layerMediaType = "application/vnd.tazuna.oras.layer.v1+tar+gzip"
	layerDesc := ocispec.Descriptor{
		MediaType: layerMediaType,
		Digest:    digest.FromBytes(tarBytes),
		Size:      int64(len(tarBytes)),
	}
	if err := store.Push(ctx, layerDesc, bytes.NewReader(tarBytes)); err != nil {
		t.Fatalf("push layer: %v", err)
	}

	manifestDesc, err := oras.PackManifest(ctx, store, oras.PackManifestVersion1_1,
		"application/vnd.tazuna.oras.config.v1+json",
		oras.PackManifestOptions{Layers: []ocispec.Descriptor{layerDesc}},
	)
	if err != nil {
		t.Fatalf("pack manifest: %v", err)
	}
	if err := store.Tag(ctx, manifestDesc, tag); err != nil {
		t.Fatalf("tag manifest: %v", err)
	}
	// digest reference でも resolve できるようにしておく。
	if err := store.Tag(ctx, manifestDesc, manifestDesc.Digest.String()); err != nil {
		t.Fatalf("tag by digest: %v", err)
	}
	return manifestDesc.Digest.String()
}

// --- テスト本体 -------------------------------------------------------------

const testRegistry = "registry.test/example"

func newTestPuller(t *testing.T, store *memory.Store) (*spyFactory, Puller) {
	t.Helper()
	spy := &spyFactory{store: store}
	p := NewCachingPullerWithLimits(spy.factory(), DefaultLimits())
	return spy, p
}

type spyFactory struct {
	store   *memory.Store
	calls   int32
	fetches int32
	err     error
}

func (s *spyFactory) factory() RepositoryFactory {
	return func(ctx context.Context, spec v1.ManifestORAS) (oras.ReadOnlyTarget, error) {
		atomic.AddInt32(&s.calls, 1)
		if s.err != nil {
			return nil, s.err
		}
		return &fetchCountingTarget{ReadOnlyTarget: s.store, fetches: &s.fetches}, nil
	}
}

func (s *spyFactory) callCount() int { return int(atomic.LoadInt32(&s.calls)) }

// fetchCount は factory が返した target に対する Fetch (manifest / layer) の回数を返す。
func (s *spyFactory) fetchCount() int { return int(atomic.LoadInt32(&s.fetches)) }

// fetchCountingTarget は Fetch の回数を数える oras.ReadOnlyTarget のラッパ。
// Resolve だけで済んだのか、manifest / layer まで取り直したのかを区別するために使う。
type fetchCountingTarget struct {
	oras.ReadOnlyTarget
	fetches *int32
}

func (t *fetchCountingTarget) Fetch(ctx context.Context, desc ocispec.Descriptor) (io.ReadCloser, error) {
	atomic.AddInt32(t.fetches, 1)
	return t.ReadOnlyTarget.Fetch(ctx, desc)
}

func newFixtureFiles() map[string][]byte {
	return map[string][]byte{
		"kustomization.yaml": readFixture("simple-kustomize/kustomization.yaml"),
		"deployment.yaml":    readFixture("simple-kustomize/deployment.yaml"),
	}
}

func readFixture(rel string) []byte {
	b, err := os.ReadFile(filepath.Join("testdata", "fixtures", rel))
	if err != nil {
		panic(err)
	}
	return b
}

func TestCachingPuller_TagReference(t *testing.T) {
	store := memory.New()
	files := newFixtureFiles()
	pushTarGzArtifact(t, store, "v1", files)

	spy, p := newTestPuller(t, store)
	cacheDir := t.TempDir()

	res, err := p.Pull(context.Background(), nil,
		v1.ManifestORAS{Reference: testRegistry + ":v1"},
		PullOptions{CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if res.LocalPath == "" {
		t.Fatal("LocalPath is empty")
	}
	if !strings.HasPrefix(res.Digest, "sha256:") {
		t.Fatalf("unexpected digest %q", res.Digest)
	}
	if got := mustReadFile(t, filepath.Join(res.LocalPath, "kustomization.yaml")); !bytes.Equal(got, files["kustomization.yaml"]) {
		t.Errorf("kustomization.yaml content mismatch")
	}
	if got := mustReadFile(t, filepath.Join(res.LocalPath, "deployment.yaml")); !bytes.Equal(got, files["deployment.yaml"]) {
		t.Errorf("deployment.yaml content mismatch")
	}
	if spy.callCount() != 1 {
		t.Errorf("factory called %d times, want 1", spy.callCount())
	}
}

func TestCachingPuller_DigestReference(t *testing.T) {
	store := memory.New()
	files := newFixtureFiles()
	dig := pushTarGzArtifact(t, store, "v1", files)

	spy, p := newTestPuller(t, store)
	cacheDir := t.TempDir()

	res, err := p.Pull(context.Background(), nil,
		v1.ManifestORAS{Reference: testRegistry + "@" + dig},
		PullOptions{CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if res.Digest != dig {
		t.Errorf("digest = %q, want %q", res.Digest, dig)
	}
	if spy.callCount() != 1 {
		t.Errorf("factory called %d times, want 1", spy.callCount())
	}
}

func TestCachingPuller_CacheHit(t *testing.T) {
	store := memory.New()
	pushTarGzArtifact(t, store, "v1", newFixtureFiles())

	spy, p := newTestPuller(t, store)
	cacheDir := t.TempDir()
	spec := v1.ManifestORAS{Reference: testRegistry + ":v1"}

	first, err := p.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("first pull: %v", err)
	}
	if spy.callCount() != 1 {
		t.Fatalf("after first pull factory calls = %d, want 1", spy.callCount())
	}
	fetchesAfterFirst := spy.fetchCount()

	// 2回目: tag は可変なので registry で resolve し直す (factory は呼ばれる) が、
	// digest が同じなので展開済みの blob を再利用し、manifest / layer は取り直さない。
	second, err := p.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("second pull: %v", err)
	}
	if spy.callCount() != 2 {
		t.Errorf("after second pull factory calls = %d, want 2 (tag must be re-resolved)", spy.callCount())
	}
	if spy.fetchCount() != fetchesAfterFirst {
		t.Errorf("fetch calls = %d, want %d (blob cache should be reused)", spy.fetchCount(), fetchesAfterFirst)
	}
	if second.LocalPath != first.LocalPath || second.Digest != first.Digest {
		t.Errorf("second pull = %+v, want %+v", second, first)
	}
}

func TestCachingPuller_DigestReferenceCacheHitSkipsRegistry(t *testing.T) {
	store := memory.New()
	dig := pushTarGzArtifact(t, store, "v1", newFixtureFiles())

	spy, p := newTestPuller(t, store)
	cacheDir := t.TempDir()
	spec := v1.ManifestORAS{Reference: testRegistry + "@" + dig}

	if _, err := p.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir}); err != nil {
		t.Fatalf("first pull: %v", err)
	}
	// digest は不変なので、キャッシュがあれば registry にアクセスしない。
	if _, err := p.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir}); err != nil {
		t.Fatalf("second pull: %v", err)
	}
	if spy.callCount() != 1 {
		t.Errorf("factory calls = %d, want 1 (digest cache hit expected)", spy.callCount())
	}
}

// 可変タグを registry 側で付け替えたら、--no-cache なしでも新しい内容を取得する (O-3)。
func TestCachingPuller_TagMovedIsRefetched(t *testing.T) {
	store := memory.New()
	oldDigest := pushTarGzArtifact(t, store, "v1", map[string][]byte{"file.txt": []byte("old")})

	_, p := newTestPuller(t, store)
	cacheDir := t.TempDir()
	spec := v1.ManifestORAS{Reference: testRegistry + ":v1"}

	first, err := p.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("first pull: %v", err)
	}
	if first.Digest != oldDigest {
		t.Fatalf("first digest = %q, want %q", first.Digest, oldDigest)
	}

	newDigest := pushTarGzArtifact(t, store, "v1", map[string][]byte{"file.txt": []byte("new")})
	if newDigest == oldDigest {
		t.Fatal("test setup: new artifact has the same digest")
	}

	second, err := p.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("second pull: %v", err)
	}
	if second.Digest != newDigest {
		t.Errorf("second digest = %q, want %q (moved tag must be re-resolved)", second.Digest, newDigest)
	}
	if got := mustReadFile(t, filepath.Join(second.LocalPath, "file.txt")); string(got) != "new" {
		t.Errorf("file.txt = %q, want %q", got, "new")
	}

	// offline では最後に online で解決した digest (新しい方) を使う。
	offline, err := p.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir, Offline: true})
	if err != nil {
		t.Fatalf("offline pull: %v", err)
	}
	if offline.Digest != newDigest {
		t.Errorf("offline digest = %q, want %q", offline.Digest, newDigest)
	}
}

// offline では registry に問い合わせないため、付け替え後でも最後に解決した digest を返す。
func TestCachingPuller_OfflineUsesLastResolvedDigestAfterTagMoved(t *testing.T) {
	store := memory.New()
	oldDigest := pushTarGzArtifact(t, store, "v1", map[string][]byte{"file.txt": []byte("old")})

	spy, p := newTestPuller(t, store)
	cacheDir := t.TempDir()
	spec := v1.ManifestORAS{Reference: testRegistry + ":v1"}

	if _, err := p.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir}); err != nil {
		t.Fatalf("warmup pull: %v", err)
	}
	pushTarGzArtifact(t, store, "v1", map[string][]byte{"file.txt": []byte("new")})
	calls := spy.callCount()

	res, err := p.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir, Offline: true})
	if err != nil {
		t.Fatalf("offline pull: %v", err)
	}
	if res.Digest != oldDigest {
		t.Errorf("offline digest = %q, want %q", res.Digest, oldDigest)
	}
	if spy.callCount() != calls {
		t.Errorf("factory called during offline pull")
	}
}

func TestCachingPuller_NoCacheBypassesCache(t *testing.T) {
	store := memory.New()
	pushTarGzArtifact(t, store, "v1", newFixtureFiles())

	spy, p := newTestPuller(t, store)
	cacheDir := t.TempDir()
	spec := v1.ManifestORAS{Reference: testRegistry + ":v1"}

	if _, err := p.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir}); err != nil {
		t.Fatalf("first pull: %v", err)
	}
	if _, err := p.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir, NoCache: true}); err != nil {
		t.Fatalf("second pull: %v", err)
	}
	if spy.callCount() != 2 {
		t.Errorf("factory calls = %d, want 2", spy.callCount())
	}
}

func TestCachingPuller_OfflineMissError(t *testing.T) {
	store := memory.New()
	pushTarGzArtifact(t, store, "v1", newFixtureFiles())

	spy, p := newTestPuller(t, store)
	cacheDir := t.TempDir()

	_, err := p.Pull(context.Background(), nil,
		v1.ManifestORAS{Reference: testRegistry + ":v1"},
		PullOptions{CacheDir: cacheDir, Offline: true})
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "offline") {
		t.Errorf("error %q does not mention offline", err.Error())
	}
	if spy.callCount() != 0 {
		t.Errorf("factory called %d times in offline+miss path, want 0", spy.callCount())
	}
}

func TestCachingPuller_OfflineHitWithTag(t *testing.T) {
	store := memory.New()
	pushTarGzArtifact(t, store, "v1", newFixtureFiles())

	spy, p := newTestPuller(t, store)
	cacheDir := t.TempDir()
	spec := v1.ManifestORAS{Reference: testRegistry + ":v1"}

	// 事前に1回 online で pull してキャッシュと ref マッピングを作る。
	if _, err := p.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir}); err != nil {
		t.Fatalf("warmup pull: %v", err)
	}
	warmupCalls := spy.callCount()

	res, err := p.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir, Offline: true})
	if err != nil {
		t.Fatalf("offline pull after warmup: %v", err)
	}
	if !strings.HasPrefix(res.Digest, "sha256:") {
		t.Errorf("unexpected digest %q", res.Digest)
	}
	if spy.callCount() != warmupCalls {
		t.Errorf("factory called %d times during offline hit, want %d (no additional calls)",
			spy.callCount(), warmupCalls)
	}
}

func TestCachingPuller_ExtractorErrorPropagates(t *testing.T) {
	store := memory.New()
	// `..` を含む不正な entry を含むtar.gzを push する。
	pushTarGzArtifact(t, store, "v1", map[string][]byte{
		"../evil.txt": []byte("escaped!"),
	})

	_, p := newTestPuller(t, store)
	cacheDir := t.TempDir()

	_, err := p.Pull(context.Background(), nil,
		v1.ManifestORAS{Reference: testRegistry + ":v1"},
		PullOptions{CacheDir: cacheDir})
	if err == nil {
		t.Fatal("expected extractor error, got nil")
	}
	if !strings.Contains(err.Error(), "extract") {
		t.Errorf("error %q does not mention extract", err.Error())
	}
}

func TestCachingPuller_ResolveErrorPropagates(t *testing.T) {
	store := memory.New() // 空 store
	_, p := newTestPuller(t, store)
	cacheDir := t.TempDir()

	_, err := p.Pull(context.Background(), nil,
		v1.ManifestORAS{Reference: testRegistry + ":nonexistent"},
		PullOptions{CacheDir: cacheDir})
	if err == nil {
		t.Fatal("expected resolve error, got nil")
	}
	if !strings.Contains(err.Error(), "resolve") {
		t.Errorf("error %q does not mention resolve", err.Error())
	}
}

func TestCachingPuller_FactoryError(t *testing.T) {
	store := memory.New()
	pushTarGzArtifact(t, store, "v1", newFixtureFiles())

	spy := &spyFactory{store: store, err: errors.New("boom")}
	p := NewCachingPuller(spy.factory())
	cacheDir := t.TempDir()

	_, err := p.Pull(context.Background(), nil,
		v1.ManifestORAS{Reference: testRegistry + ":v1"},
		PullOptions{CacheDir: cacheDir})
	if err == nil {
		t.Fatal("expected factory error, got nil")
	}
	if !strings.Contains(err.Error(), "boom") {
		t.Errorf("error %q does not contain factory message", err.Error())
	}
}

func TestResolveCacheDir(t *testing.T) {
	tests := []struct {
		name     string
		override string
		env      map[string]string
		want     string // contains substring
	}{
		{
			name:     "explicit override",
			override: t.TempDir(),
			want:     "", // sentinel: equal to override
		},
		{
			name: "XDG_CACHE_HOME",
			env:  map[string]string{"XDG_CACHE_HOME": "/tmp/xdg-cache"},
			want: filepath.Join("/tmp/xdg-cache", "tazuna", "oras"),
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			got, err := resolveCacheDir(tt.override)
			if err != nil {
				t.Fatalf("resolveCacheDir: %v", err)
			}
			if tt.override != "" {
				if got != tt.override {
					t.Errorf("got %q, want %q", got, tt.override)
				}
				return
			}
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

// --- 共通ヘルパー -------------------------------------------------------------

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return b
}
