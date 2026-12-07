package manager_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/manager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// etagDiscoveryServer は ETag を返し、If-None-Match が一致すれば 304 を返す fake API server。
// kube-apiserver の discovery と同じく、内容が変われば ETag も変わる。
// withExampleAPI で example.com/v1 (CRD 相当) の有無を途中で切り替えられる。
type etagDiscoveryServer struct {
	*httptest.Server

	mu             sync.Mutex
	withExampleAPI bool
	full           int // 200 で本文を返した回数
	notModified    int // 304 を返した回数
	conditional    int // If-None-Match 付きで来た回数
}

func newETagDiscoveryServer(t *testing.T, withExampleAPI bool) *etagDiscoveryServer {
	t.Helper()
	s := &etagDiscoveryServer{withExampleAPI: withExampleAPI}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *etagDiscoveryServer) setExampleAPI(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.withExampleAPI = v
}

func (s *etagDiscoveryServer) counts() (full, notModified, conditional int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.full, s.notModified, s.conditional
}

func (s *etagDiscoveryServer) resetCounts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.full, s.notModified, s.conditional = 0, 0, 0
}

func (s *etagDiscoveryServer) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()

	groups := []any{}
	if s.withExampleAPI {
		groups = append(groups, map[string]any{
			"name": "example.com",
			"versions": []any{
				map[string]any{"groupVersion": "example.com/v1", "version": "v1"},
			},
			"preferredVersion": map[string]any{"groupVersion": "example.com/v1", "version": "v1"},
		})
	}
	responses := map[string]any{
		"/version": map[string]any{"major": "1", "minor": "30", "gitVersion": "v1.30.0"},
		"/api":     map[string]any{"kind": "APIVersions", "versions": []string{"v1"}},
		"/api/v1":  map[string]any{"kind": "APIResourceList", "groupVersion": "v1", "resources": []any{}},
		"/apis":    map[string]any{"kind": "APIGroupList", "groups": groups},
	}
	if s.withExampleAPI {
		responses["/apis/example.com/v1"] = map[string]any{
			"kind":         "APIResourceList",
			"groupVersion": "example.com/v1",
			"resources": []any{
				map[string]any{"name": "widgets", "namespaced": true, "kind": "Widget", "verbs": []string{"get", "list"}},
			},
		}
	}

	body, ok := responses[r.URL.Path]
	if !ok {
		http.NotFound(w, r)
		return
	}
	b, err := json.Marshal(body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	sum := sha256.Sum256(b)
	etag := `"` + hex.EncodeToString(sum[:]) + `"`

	if inm := r.Header.Get("If-None-Match"); inm != "" {
		s.conditional++
		if inm == etag {
			s.notModified++
			w.Header().Set("ETag", etag)
			w.WriteHeader(http.StatusNotModified)
			return
		}
	}
	s.full++
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("ETag", etag)
	_, _ = w.Write(b)
}

func buildCapabilities(t *testing.T, srv *etagDiscoveryServer, cacheRoot string) string {
	t.Helper()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	// 実行ごとに新しい Helmfile (= 新しいプロセス相当) を作り、プロセス内の sync.Once を効かせない。
	m := manager.NewHelmfile(fake.NewFakeClient(), nil).
		WithRESTConfig(&rest.Config{Host: srv.URL}).
		WithDiscoveryCacheRoot(cacheRoot)
	out, err := m.Build(context.Background(), logger, v1.Manifest{
		Path:     "testdata/helmfile-capabilities/helmfile.yaml",
		Helmfile: &v1.ManifestHelmfile{},
	})
	require.NoError(t, err)
	return out
}

// TestHelmfile_DiscoveryCache_RevalidatesWithETag は、discovery のディスクキャッシュが
// 2 回目以降の実行で ETag による再検証 (304) を使い、結果が変わらないことを確認する。
func TestHelmfile_DiscoveryCache_RevalidatesWithETag(t *testing.T) {
	srv := newETagDiscoveryServer(t, true)
	cacheRoot := t.TempDir()

	first := buildCapabilities(t, srv, cacheRoot)
	assert.Contains(t, first, `has-example-api: "true"`)
	_, notModified, conditional := srv.counts()
	assert.Zero(t, conditional, "first run has no cache, so it must not send If-None-Match")
	assert.Zero(t, notModified)

	// キャッシュがディスクに置かれている。
	_, err := os.Stat(filepath.Join(cacheRoot, "http"))
	assert.NoError(t, err, "http cache dir should be created")
	_, err = os.Stat(filepath.Join(cacheRoot, "discovery"))
	assert.NoError(t, err, "discovery cache dir should be created")

	srv.resetCounts()
	second := buildCapabilities(t, srv, cacheRoot)
	assert.Equal(t, first, second)
	full, notModified, conditional := srv.counts()
	// /version, /api, /api/v1, /apis, /apis/example.com/v1 のすべてが ETag で再検証され、
	// 内容が変わっていないので 304 になる (/version も同じ HTTP キャッシュを通る)。
	assert.Equal(t, 5, conditional, "every request should be revalidated with If-None-Match")
	assert.Equal(t, 5, notModified, "every request should be answered with 304")
	assert.Zero(t, full, "nothing should be fetched in full when the cluster has not changed")
}

// TestHelmfile_DiscoveryCache_ReflectsClusterChanges は、キャッシュがあっても TTL 0 で毎回
// 再検証するので、前回の実行後に追加された API (CRD など) が次の render に反映されることを確認する。
// キャッシュを信じて古い Capabilities で chart の分岐を誤らないための回帰テスト。
func TestHelmfile_DiscoveryCache_ReflectsClusterChanges(t *testing.T) {
	srv := newETagDiscoveryServer(t, false)
	cacheRoot := t.TempDir()

	before := buildCapabilities(t, srv, cacheRoot)
	assert.Contains(t, before, `has-example-api: "false"`)

	srv.setExampleAPI(true)
	after := buildCapabilities(t, srv, cacheRoot)
	assert.Contains(t, after, `has-example-api: "true"`)

	srv.setExampleAPI(false)
	removed := buildCapabilities(t, srv, cacheRoot)
	assert.Contains(t, removed, `has-example-api: "false"`)
}

// TestHelmfile_DiscoveryCache_Disabled は、キャッシュのルートが空 (--no-cache) のとき
// 条件付きリクエストを送らず、毎回本文を取得することを確認する。
func TestHelmfile_DiscoveryCache_Disabled(t *testing.T) {
	srv := newETagDiscoveryServer(t, true)

	for range 2 {
		out := buildCapabilities(t, srv, "")
		assert.Contains(t, out, `has-example-api: "true"`)
	}
	_, notModified, conditional := srv.counts()
	assert.Zero(t, conditional)
	assert.Zero(t, notModified)
}

// TestHelmfile_DiscoveryCache_UnwritableRoot は、キャッシュのルートに書き込めなくても
// discovery を続行し、キャッシュなしと同じ結果で render できることを確認する。
func TestHelmfile_DiscoveryCache_UnwritableRoot(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	srv := newETagDiscoveryServer(t, true)
	parent := t.TempDir()
	require.NoError(t, os.Chmod(parent, 0o500))
	t.Cleanup(func() { _ = os.Chmod(parent, 0o700) })
	cacheRoot := filepath.Join(parent, "tazuna")

	for range 2 {
		out := buildCapabilities(t, srv, cacheRoot)
		assert.Contains(t, out, `kube-version: "v1.30.0"`)
		assert.Contains(t, out, `has-example-api: "true"`)
	}
	_, err := os.Stat(cacheRoot)
	assert.True(t, os.IsNotExist(err), "cache root should not have been created")
}

// TestHelmfile_DiscoveryCache_IgnoresFilesFromPreviousRuns は、discovery の結果のファイルが
// 改ざんされ、mtime が未来になっていても (時計のずれや mtime を保ったキャッシュの復元でも
// 同じことが起きる)、それを使わずに API server へ問い合わせることを確認する。
// client-go は mtime + TTL でファイルの新しさを判定するため、TTL 0 だけでは防げない。
func TestHelmfile_DiscoveryCache_IgnoresFilesFromPreviousRuns(t *testing.T) {
	srv := newETagDiscoveryServer(t, false)
	cacheRoot := t.TempDir()

	before := buildCapabilities(t, srv, cacheRoot)
	require.Contains(t, before, `has-example-api: "false"`)

	// servergroups.json に cluster に存在しない example.com/v1 を書き足し、
	// その GroupVersion のリソース一覧も置いて、すべての mtime を未来にする。
	var groupsFile string
	require.NoError(t, filepath.WalkDir(filepath.Join(cacheRoot, "discovery"), func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && d.Name() == "servergroups.json" {
			groupsFile = path
		}
		return err
	}))
	require.NotEmpty(t, groupsFile, "servergroups.json should have been written")
	hostDir := filepath.Dir(groupsFile)

	raw, err := os.ReadFile(groupsFile)
	require.NoError(t, err)
	var groups map[string]any
	require.NoError(t, json.Unmarshal(raw, &groups))
	exampleGroup := map[string]any{
		"name":             "example.com",
		"versions":         []any{map[string]any{"groupVersion": "example.com/v1", "version": "v1"}},
		"preferredVersion": map[string]any{"groupVersion": "example.com/v1", "version": "v1"},
	}
	existing, _ := groups["groups"].([]any)
	groups["groups"] = append(existing, exampleGroup)
	tampered, err := json.Marshal(groups)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(groupsFile, tampered, 0o600))

	resDir := filepath.Join(hostDir, "example.com", "v1")
	require.NoError(t, os.MkdirAll(resDir, 0o750))
	resources, err := json.Marshal(map[string]any{
		"kind": "APIResourceList", "apiVersion": "v1", "groupVersion": "example.com/v1",
		"resources": []any{map[string]any{"name": "widgets", "namespaced": true, "kind": "Widget", "verbs": []string{"get"}}},
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(resDir, "serverresources.json"), resources, 0o600))

	future := time.Now().Add(24 * time.Hour)
	require.NoError(t, filepath.WalkDir(hostDir, func(path string, _ os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		return os.Chtimes(path, future, future)
	}))

	srv.resetCounts()
	after := buildCapabilities(t, srv, cacheRoot)
	assert.Contains(t, after, `has-example-api: "false"`, "tampered discovery files must not be used")
	_, _, conditional := srv.counts()
	assert.Positive(t, conditional, "the API server should still be asked")
}
