package manager

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/pepabo/tazuna/api/v1"
	"helm.sh/helm/v3/pkg/chart"
	"helm.sh/helm/v3/pkg/chartutil"
	"helm.sh/helm/v3/pkg/repo"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"
)

// TestHelmfile_FetchChart_DedupesConcurrentCalls は、同じ key の chart 取得が同時に
// 走ったとき 1 回にまとまり、別の key は別々に取得されることを検証する。
func TestHelmfile_FetchChart_DedupesConcurrentCalls(t *testing.T) {
	h := NewHelmfile(nil, nil)

	var calls atomic.Int32
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	fn := func(path string) func() (string, error) {
		return func() (string, error) {
			calls.Add(1)
			select {
			case started <- struct{}{}:
			default:
			}
			<-release
			return path, nil
		}
	}

	const n = 8
	keyA := chartFetchKey("http", "https://example.com/charts", "a", "1.0.0", "", "")
	keyB := chartFetchKey("http", "https://example.com/charts", "b", "1.0.0", "", "")

	results := make([]string, n)
	var wg sync.WaitGroup
	for i := range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p, err := h.fetchChart(keyA, fn("/cache/a.tgz"))
			if err != nil {
				t.Errorf("fetchChart: %v", err)
			}
			results[i] = p
		}()
	}
	// 最初の取得が始まってから、残りの呼び出しが Do に入るまで少し待つ。
	<-started
	time.Sleep(50 * time.Millisecond)

	// 別 key は A の取得中でも独立して走る。
	var bPath string
	bDone := make(chan struct{})
	go func() {
		defer close(bDone)
		p, err := h.fetchChart(keyB, func() (string, error) {
			calls.Add(1)
			return "/cache/b.tgz", nil
		})
		if err != nil {
			t.Errorf("fetchChart b: %v", err)
		}
		bPath = p
	}()
	<-bDone

	close(release)
	wg.Wait()

	if got := calls.Load(); got != 2 {
		t.Errorf("fetch calls = %d, want 2 (one for key A, one for key B)", got)
	}
	for i, p := range results {
		if p != "/cache/a.tgz" {
			t.Errorf("result %d = %q, want /cache/a.tgz", i, p)
		}
	}
	if bPath != "/cache/b.tgz" {
		t.Errorf("key B result = %q, want /cache/b.tgz", bPath)
	}
}

// TestChartFetchKey_DistinguishesCredentials は、認証情報だけが異なる取得が同じ key に
// ならない (= 別の認証の結果に相乗りしない) ことを検証する。
func TestChartFetchKey_DistinguishesCredentials(t *testing.T) {
	a := chartFetchKey("http", "https://example.com/charts", "c", "1.0.0", "alice", "x")
	b := chartFetchKey("http", "https://example.com/charts", "c", "1.0.0", "bob", "x")
	c := chartFetchKey("http", "https://example.com/charts", "c", "1.0.0", "alice", "y")
	if a == b || a == c || b == c {
		t.Errorf("keys must differ by credentials: %q %q %q", a, b, c)
	}
	// 区切りを含む値で別の組み合わせと衝突しない。
	if chartFetchKey("ab", "c") == chartFetchKey("a", "bc") {
		t.Errorf("keys must not collide across part boundaries")
	}
}

// TestHelmfile_Build_ConcurrentReleasesShareChartDownload は、同じ HTTP repository の
// chart を参照する release を並列 render しても、chart の tarball が同時に何度も
// ダウンロードされないことを検証する (TASKLIST P-3)。
func TestHelmfile_Build_ConcurrentReleasesShareChartDownload(t *testing.T) {
	isolateHelmHome(t)

	tgz := packageTestChart(t, "sharedchart", "0.1.0")
	tgzBytes, err := os.ReadFile(tgz)
	if err != nil {
		t.Fatal(err)
	}

	var tarballRequests atomic.Int32
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	idx := repo.NewIndexFile()
	if err := idx.MustAdd(&chart.Metadata{APIVersion: "v2", Name: "sharedchart", Version: "0.1.0"},
		filepath.Base(tgz), srv.URL, ""); err != nil {
		t.Fatal(err)
	}
	idxBytes, err := yaml.Marshal(idx)
	if err != nil {
		t.Fatal(err)
	}
	mux.HandleFunc("/index.yaml", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(idxBytes)
	})
	mux.HandleFunc("/"+filepath.Base(tgz), func(w http.ResponseWriter, _ *http.Request) {
		tarballRequests.Add(1)
		// 並列 release の取得を重ならせる。
		time.Sleep(100 * time.Millisecond)
		_, _ = w.Write(tgzBytes)
	})

	dir := t.TempDir()
	var hf strings.Builder
	fmt.Fprintf(&hf, "repositories:\n  - name: myrepo\n    url: %s\nreleases:\n", srv.URL)
	for i := range releaseRenderConcurrency {
		fmt.Fprintf(&hf, "  - name: rel%d\n    namespace: default\n    chart: myrepo/sharedchart\n    version: 0.1.0\n", i)
	}
	hfPath := filepath.Join(dir, "helmfile.yaml")
	if err := os.WriteFile(hfPath, []byte(hf.String()), 0o644); err != nil {
		t.Fatal(err)
	}

	m := NewHelmfile(fake.NewFakeClient(), nil)
	out, err := m.Build(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)),
		v1.Manifest{Path: hfPath, Helmfile: &v1.ManifestHelmfile{}})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	for i := range releaseRenderConcurrency {
		if !strings.Contains(out, fmt.Sprintf("name: rel%d-cm", i)) {
			t.Errorf("output does not contain release rel%d:\n%s", i, out)
		}
	}
	if got := tarballRequests.Load(); got != 1 {
		t.Errorf("chart tarball requests = %d, want 1 (concurrent releases must share one download)", got)
	}
}

// isolateHelmHome は helm の cache / config / data を一時ディレクトリに向ける。
func isolateHelmHome(t *testing.T) {
	t.Helper()
	base := t.TempDir()
	t.Setenv("HELM_CACHE_HOME", filepath.Join(base, "cache"))
	t.Setenv("HELM_CONFIG_HOME", filepath.Join(base, "config"))
	t.Setenv("HELM_DATA_HOME", filepath.Join(base, "data"))
	t.Setenv("HELM_REPOSITORY_CACHE", filepath.Join(base, "cache", "repository"))
	t.Setenv("HELM_REPOSITORY_CONFIG", filepath.Join(base, "config", "repositories.yaml"))
}

// packageTestChart は Release 名入りの ConfigMap を 1 つだけ持つ chart を .tgz にして返す。
func packageTestChart(t *testing.T, name, version string) string {
	t.Helper()
	ch := &chart.Chart{
		Metadata: &chart.Metadata{APIVersion: "v2", Name: name, Version: version},
		Templates: []*chart.File{{
			Name: "templates/configmap.yaml",
			Data: []byte("apiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: {{ .Release.Name }}-cm\n  namespace: default\n"),
		}},
	}
	path, err := chartutil.Save(ch, t.TempDir())
	if err != nil {
		t.Fatalf("package chart: %v", err)
	}
	return path
}
