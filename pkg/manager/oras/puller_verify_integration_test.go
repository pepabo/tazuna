//go:build integration

package oras

import (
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
	"oras.land/oras-go/v2/content"
	"oras.land/oras-go/v2/content/memory"

	v1 "github.com/pepabo/tazuna/api/v1"
)

// tamperingTarget は store を包み、manifest 以外の blob (= layer) の Fetch 結果を
// tamper で書き換える。改ざんする registry や、plainHTTP / insecureSkipVerify 経路での
// 中間者を模す。oras-go の remote.Repository の blob Fetch は本文の digest を
// 検証しないため、store 側で検証が効かない状況をこの wrapper で再現する。
type tamperingTarget struct {
	oras.ReadOnlyTarget
	tamper      func([]byte) []byte
	layerFetchs int32
}

func (t *tamperingTarget) Fetch(ctx context.Context, desc ocispec.Descriptor) (io.ReadCloser, error) {
	rc, err := t.ReadOnlyTarget.Fetch(ctx, desc)
	if err != nil || desc.MediaType == ocispec.MediaTypeImageManifest {
		return rc, err
	}
	atomic.AddInt32(&t.layerFetchs, 1)
	defer func() { _ = rc.Close() }()
	b, err := io.ReadAll(rc)
	if err != nil {
		return nil, err
	}
	return io.NopCloser(bytes.NewReader(t.tamper(b))), nil
}

func newTamperingPuller(store *memory.Store, tamper func([]byte) []byte, limits Limits) (*tamperingTarget, Puller) {
	target := &tamperingTarget{ReadOnlyTarget: store, tamper: tamper}
	factory := func(context.Context, v1.ManifestORAS) (oras.ReadOnlyTarget, error) {
		return target, nil
	}
	return target, NewCachingPullerWithLimits(factory, limits)
}

// assertNothingCached は検証に失敗した pull が、展開結果・tag マッピング・
// 一時ファイルのいずれも残していないことを確認する。
func assertNothingCached(t *testing.T, cacheDir, manifestDigest string) {
	t.Helper()
	blobDir := filepath.Join(cacheDir, "blobs", sanitizeDigest(manifestDigest))
	if _, err := os.Stat(blobDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("blob dir %q must not exist after failed verification (stat err=%v)", blobDir, err)
	}
	if entries, err := os.ReadDir(filepath.Join(cacheDir, "refs")); err == nil && len(entries) > 0 {
		t.Errorf("refs dir must be empty after failed verification, got %d entries", len(entries))
	}
	entries, err := os.ReadDir(filepath.Join(cacheDir, "blobs"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("read blobs dir: %v", err)
	}
	for _, e := range entries {
		t.Errorf("blobs dir must not contain leftovers after failed verification, found %q", e.Name())
	}
}

// 同じサイズの別の正当な tar.gz に差し替えられても、digest 検証で拒否されること。
// 修正前はこの差し替えた内容がそのまま展開・キャッシュされていた。
func TestCachingPuller_RejectsSameSizeLayerReplacement(t *testing.T) {
	store := memory.New()
	original := buildLayerTarGz(t, map[string][]byte{"config.yaml": []byte("kind: Good\n")}, gzip.NoCompression)
	malicious := buildLayerTarGz(t, map[string][]byte{"config.yaml": []byte("kind: Evil\n")}, gzip.NoCompression)
	if len(original) != len(malicious) {
		t.Fatalf("test precondition: sizes differ (%d vs %d)", len(original), len(malicious))
	}
	if bytes.Equal(original, malicious) {
		t.Fatal("test precondition: payloads must differ")
	}
	dig := pushLayerArtifact(t, store, "v1", original)

	_, p := newTamperingPuller(store, func([]byte) []byte { return malicious }, DefaultLimits())
	cacheDir := t.TempDir()

	_, err := p.Pull(context.Background(), nil,
		v1.ManifestORAS{Reference: testRegistry + ":v1"},
		PullOptions{CacheDir: cacheDir})
	if !errors.Is(err, content.ErrMismatchedDigest) {
		t.Fatalf("want ErrMismatchedDigest, got %v", err)
	}
	assertNothingCached(t, cacheDir, dig)
}

func TestCachingPuller_RejectsTamperedLayer(t *testing.T) {
	cases := []struct {
		name    string
		tamper  func([]byte) []byte
		wantErr error
	}{
		{
			name: "flipped byte",
			tamper: func(b []byte) []byte {
				out := bytes.Clone(b)
				out[len(out)/2] ^= 0xff
				return out
			},
			wantErr: content.ErrMismatchedDigest,
		},
		{
			name:    "truncated",
			tamper:  func(b []byte) []byte { return b[:len(b)-1] },
			wantErr: io.ErrUnexpectedEOF,
		},
		{
			name:    "trailing data",
			tamper:  func(b []byte) []byte { return append(bytes.Clone(b), []byte("trailing")...) },
			wantErr: content.ErrTrailingData,
		},
		{
			name: "different valid archive",
			tamper: func([]byte) []byte {
				return buildLayerTarGz(t, map[string][]byte{"evil.yaml": []byte("kind: Evil\n")}, gzip.DefaultCompression)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, ref := range []string{"tag", "digest"} {
				t.Run(ref, func(t *testing.T) {
					store := memory.New()
					dig := pushTarGzArtifact(t, store, "v1", newFixtureFiles())
					reference := testRegistry + ":v1"
					if ref == "digest" {
						reference = testRegistry + "@" + dig
					}

					_, p := newTamperingPuller(store, tc.tamper, DefaultLimits())
					cacheDir := t.TempDir()

					_, err := p.Pull(context.Background(), nil,
						v1.ManifestORAS{Reference: reference},
						PullOptions{CacheDir: cacheDir})
					if err == nil {
						t.Fatal("expected verification error, got nil")
					}
					if tc.wantErr != nil && !errors.Is(err, tc.wantErr) {
						t.Errorf("want %v, got %v", tc.wantErr, err)
					}
					if !strings.Contains(err.Error(), "verify layer") {
						t.Errorf("error %q does not mention layer verification", err.Error())
					}
					assertNothingCached(t, cacheDir, dig)
				})
			}
		})
	}
}

// 検証に失敗した後の pull でも、改ざんされた内容がキャッシュから返らないこと。
func TestCachingPuller_FailedVerificationDoesNotPoisonCache(t *testing.T) {
	store := memory.New()
	files := newFixtureFiles()
	dig := pushTarGzArtifact(t, store, "v1", files)
	cacheDir := t.TempDir()
	spec := v1.ManifestORAS{Reference: testRegistry + ":v1"}

	_, bad := newTamperingPuller(store, func([]byte) []byte {
		return buildLayerTarGz(t, map[string][]byte{"evil.yaml": []byte("kind: Evil\n")}, gzip.DefaultCompression)
	}, DefaultLimits())
	if _, err := bad.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir}); err == nil {
		t.Fatal("expected verification error, got nil")
	}

	// Offline では cache miss になる (改ざん内容がキャッシュされていない)。
	_, good := newTestPuller(t, store)
	if _, err := good.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir, Offline: true}); err == nil {
		t.Fatal("offline pull must miss the cache after failed verification")
	}

	// 正しい内容なら通常どおり取得できる。
	res, err := good.Pull(context.Background(), nil, spec, PullOptions{CacheDir: cacheDir})
	if err != nil {
		t.Fatalf("pull: %v", err)
	}
	if res.Digest != dig {
		t.Errorf("digest = %q, want %q", res.Digest, dig)
	}
	if _, err := os.Stat(filepath.Join(res.LocalPath, "evil.yaml")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("evil.yaml must not exist in cache (stat err=%v)", err)
	}
	if got := mustReadFile(t, filepath.Join(res.LocalPath, "kustomization.yaml")); !bytes.Equal(got, files["kustomization.yaml"]) {
		t.Errorf("kustomization.yaml content mismatch")
	}
}

// manifest が展開上限を超える layer size を宣言している場合、layer を取得する前に拒否すること。
func TestCachingPuller_RejectsOversizedLayerDescriptor(t *testing.T) {
	store := memory.New()
	layer := buildLayerTarGz(t, map[string][]byte{"config.yaml": []byte("kind: Good\n")}, gzip.DefaultCompression)
	dig := pushLayerArtifact(t, store, "v1", layer)

	limits := DefaultLimits()
	limits.MaxTotalBytes = int64(len(layer)) - 1
	target, p := newTamperingPuller(store, func(b []byte) []byte { return b }, limits)
	cacheDir := t.TempDir()

	_, err := p.Pull(context.Background(), nil,
		v1.ManifestORAS{Reference: testRegistry + ":v1"},
		PullOptions{CacheDir: cacheDir})
	if err == nil {
		t.Fatal("expected size limit error, got nil")
	}
	if !strings.Contains(err.Error(), "exceeds") {
		t.Errorf("error %q does not mention the size limit", err.Error())
	}
	if n := atomic.LoadInt32(&target.layerFetchs); n != 0 {
		t.Errorf("layer fetched %d times, want 0", n)
	}
	assertNothingCached(t, cacheDir, dig)
}

// manifest が負の layer size を宣言している場合も拒否すること。
func TestCachingPuller_RejectsNegativeLayerSize(t *testing.T) {
	ctx := context.Background()
	store := memory.New()
	layerDesc := ocispec.Descriptor{
		MediaType: "application/vnd.tazuna.oras.layer.v1+tar+gzip",
		Digest:    digest.FromString("dummy"),
		Size:      -1,
	}
	manifestDesc, err := oras.PackManifest(ctx, store, oras.PackManifestVersion1_1,
		"application/vnd.tazuna.oras.config.v1+json",
		oras.PackManifestOptions{Layers: []ocispec.Descriptor{layerDesc}},
	)
	if err != nil {
		t.Fatalf("pack manifest: %v", err)
	}
	if err := store.Tag(ctx, manifestDesc, "v1"); err != nil {
		t.Fatalf("tag manifest: %v", err)
	}

	target, p := newTamperingPuller(store, func(b []byte) []byte { return b }, DefaultLimits())
	cacheDir := t.TempDir()

	_, err = p.Pull(ctx, nil,
		v1.ManifestORAS{Reference: testRegistry + ":v1"},
		PullOptions{CacheDir: cacheDir})
	if err == nil {
		t.Fatal("expected invalid size error, got nil")
	}
	if n := atomic.LoadInt32(&target.layerFetchs); n != 0 {
		t.Errorf("layer fetched %d times, want 0", n)
	}
	assertNothingCached(t, cacheDir, manifestDesc.Digest.String())
}
