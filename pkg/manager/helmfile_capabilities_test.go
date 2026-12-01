package manager_test

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/manager"
	"github.com/stretchr/testify/assert"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// newFakeDiscoveryServer は discovery client が叩く最小限のエンドポイントを返す
// API server を立てる。core v1 に加えて CRD 相当の example.com/v1 を公開する。
func newFakeDiscoveryServer(t *testing.T) *httptest.Server {
	t.Helper()
	return newFakeDiscoveryServerWithFailures(t, nil)
}

// newFakeDiscoveryServerWithFailures は newFakeDiscoveryServer と同じエンドポイントを
// 公開しつつ、failures に指定したパスだけ指定のステータスコードで失敗させる。
func newFakeDiscoveryServerWithFailures(t *testing.T, failures map[string]int) *httptest.Server {
	t.Helper()
	responses := map[string]any{
		"/version": map[string]any{
			"major":      "1",
			"minor":      "30",
			"gitVersion": "v1.30.0",
		},
		"/api": map[string]any{
			"kind":     "APIVersions",
			"versions": []string{"v1"},
		},
		"/api/v1": map[string]any{
			"kind":         "APIResourceList",
			"groupVersion": "v1",
			"resources":    []any{},
		},
		"/apis": map[string]any{
			"kind": "APIGroupList",
			"groups": []any{
				map[string]any{
					"name": "example.com",
					"versions": []any{
						map[string]any{"groupVersion": "example.com/v1", "version": "v1"},
					},
					"preferredVersion": map[string]any{"groupVersion": "example.com/v1", "version": "v1"},
				},
			},
		},
		"/apis/example.com/v1": map[string]any{
			"kind":         "APIResourceList",
			"groupVersion": "example.com/v1",
			"resources": []any{
				map[string]any{"name": "widgets", "namespaced": true, "kind": "Widget", "verbs": []string{"get", "list"}},
			},
		},
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code, ok := failures[r.URL.Path]; ok {
			http.Error(w, "injected failure", code)
			return
		}
		body, ok := responses[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// TestHelmfile_Build_ClusterCapabilities は restConfig が設定されているとき、
// cluster から discover した APIVersions が kubeVersion の明示有無に関係なく
// .Capabilities.APIVersions に注入されることを確認する。kubeVersion を明示すると
// CRD の有無で分岐する chart のリソース (ServiceMonitor 等) が黙って render
// されなくなっていた問題の回帰テスト。
func TestHelmfile_Build_ClusterCapabilities(t *testing.T) {
	srv := newFakeDiscoveryServer(t)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	t.Run("without kubeVersion uses discovered KubeVersion and APIVersions", func(t *testing.T) {
		m := manager.NewHelmfile(fake.NewFakeClient(), nil).WithRESTConfig(&rest.Config{Host: srv.URL})
		manifest := v1.Manifest{
			Path:     "testdata/helmfile-capabilities/helmfile.yaml",
			Helmfile: &v1.ManifestHelmfile{},
		}

		out, err := m.Build(context.Background(), logger, manifest)
		assert.NoError(t, err)
		assert.Contains(t, out, `kube-version: "v1.30.0"`)
		assert.Contains(t, out, `has-example-api: "true"`)
	})

	t.Run("with kubeVersion prefers it and still uses discovered APIVersions", func(t *testing.T) {
		m := manager.NewHelmfile(fake.NewFakeClient(), nil).WithRESTConfig(&rest.Config{Host: srv.URL})
		manifest := v1.Manifest{
			Path:     "testdata/helmfile-capabilities/helmfile.yaml",
			Helmfile: &v1.ManifestHelmfile{KubeVersion: "1.29.0"},
		}

		out, err := m.Build(context.Background(), logger, manifest)
		assert.NoError(t, err)
		assert.Contains(t, out, `kube-version: "v1.29.0"`)
		assert.Contains(t, out, `has-example-api: "true"`)
	})

	t.Run("without restConfig falls back to DefaultCapabilities", func(t *testing.T) {
		m := manager.NewHelmfile(fake.NewFakeClient(), nil)
		manifest := v1.Manifest{
			Path:     "testdata/helmfile-capabilities/helmfile.yaml",
			Helmfile: &v1.ManifestHelmfile{KubeVersion: "1.29.0"},
		}

		out, err := m.Build(context.Background(), logger, manifest)
		assert.NoError(t, err)
		assert.Contains(t, out, `kube-version: "v1.29.0"`)
		assert.Contains(t, out, `has-example-api: "false"`)
	})
}

// TestHelmfile_Build_DiscoveryFailure は restConfig が設定されているのに discovery に
// 失敗した場合、黙って helm の DefaultCapabilities にフォールバックせずエラーにする
// ことを確認する。一時的な API 障害時に普段と異なるマニフェストが apply / plan に
// 使われるのを防ぐための回帰テスト。
func TestHelmfile_Build_DiscoveryFailure(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	manifest := v1.Manifest{
		Path:     "testdata/helmfile-capabilities/helmfile.yaml",
		Helmfile: &v1.ManifestHelmfile{},
	}

	t.Run("server version failure is an error by default", func(t *testing.T) {
		srv := newFakeDiscoveryServerWithFailures(t, map[string]int{"/version": http.StatusInternalServerError})
		m := manager.NewHelmfile(fake.NewFakeClient(), nil).WithRESTConfig(&rest.Config{Host: srv.URL})

		_, err := m.Build(context.Background(), logger, manifest)
		assert.ErrorContains(t, err, "failed to discover cluster capabilities")
	})

	t.Run("api group list failure is an error by default", func(t *testing.T) {
		srv := newFakeDiscoveryServerWithFailures(t, map[string]int{"/apis": http.StatusInternalServerError})
		m := manager.NewHelmfile(fake.NewFakeClient(), nil).WithRESTConfig(&rest.Config{Host: srv.URL})

		_, err := m.Build(context.Background(), logger, manifest)
		assert.ErrorContains(t, err, "failed to discover cluster capabilities")
	})

	t.Run("fallback allowed renders with DefaultCapabilities", func(t *testing.T) {
		srv := newFakeDiscoveryServerWithFailures(t, map[string]int{"/version": http.StatusInternalServerError})
		m := manager.NewHelmfile(fake.NewFakeClient(), nil).
			WithRESTConfig(&rest.Config{Host: srv.URL}).
			WithCapabilitiesFallback(true)

		out, err := m.Build(context.Background(), logger, manifest)
		assert.NoError(t, err)
		assert.Contains(t, out, `has-example-api: "false"`)
	})

	t.Run("partial group discovery failure uses the discovered subset", func(t *testing.T) {
		srv := newFakeDiscoveryServerWithFailures(t, map[string]int{"/apis/example.com/v1": http.StatusServiceUnavailable})
		m := manager.NewHelmfile(fake.NewFakeClient(), nil).WithRESTConfig(&rest.Config{Host: srv.URL})

		out, err := m.Build(context.Background(), logger, manifest)
		assert.NoError(t, err)
		assert.Contains(t, out, `kube-version: "v1.30.0"`)
		// GroupVersion 自体は /apis から取れているので APIVersions に含まれる。
		assert.Contains(t, out, `has-example-api: "true"`)
	})
}
