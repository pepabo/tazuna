package manager_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/genesissecret"
	"github.com/pepabo/tazuna/pkg/manager"
	"github.com/pepabo/tazuna/pkg/manifest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func discardRenderLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// unstructuredContents は比較用にオブジェクトの中身を取り出す。
// Render / Apply は state hash 計算のため *unstructured.Unstructured を返す約束なので、
// それ以外が混ざっていたらテストを落とす。
func unstructuredContents(t *testing.T, objects []client.Object) []map[string]any {
	t.Helper()
	out := make([]map[string]any, 0, len(objects))
	for _, obj := range objects {
		u, ok := obj.(*unstructured.Unstructured)
		require.True(t, ok, "object must be *unstructured.Unstructured, got %T", obj)
		out = append(out, u.Object)
	}
	return out
}

// assertRenderMatchesApply は Render がクラスタを変更せず、Apply の戻り値と同じ
// オブジェクト群を返すことを確かめる。plan / state diff / apply --sync は Render の
// 結果から state key を作るので、ここが食い違うと通常 apply とキーがずれる。
func assertRenderMatchesApply(t *testing.T, mgr manager.Manager, c client.Client, m v1.Manifest, probe client.Object, probeKey types.NamespacedName) []client.Object {
	t.Helper()
	ctx := context.Background()

	rendered, err := mgr.Render(ctx, discardRenderLogger(), m)
	require.NoError(t, err)
	require.NotEmpty(t, rendered)

	// Render はクラスタに何も書かない
	err = c.Get(ctx, probeKey, probe)
	assert.True(t, apierrors.IsNotFound(err), "Render must not modify the cluster, got err=%v", err)

	applied, err := mgr.Apply(ctx, discardRenderLogger(), m)
	require.NoError(t, err)
	assert.Equal(t, unstructuredContents(t, rendered), unstructuredContents(t, applied))

	require.NoError(t, c.Get(ctx, probeKey, probe), "Apply must create the rendered object")
	return rendered
}

// assertBuildMatchesRender は Build の YAML を manifest の default namespace で
// オブジェクト化したものが Render の戻り値と一致することを確かめる (Manager.Build の契約)。
// ここが食い違うと、`tazuna build` で確認した内容と apply / plan が扱う内容がずれる。
func assertBuildMatchesRender(t *testing.T, mgr manager.Manager, m v1.Manifest, defaultNamespace string) {
	t.Helper()
	ctx := context.Background()

	built, err := mgr.Build(ctx, discardRenderLogger(), m)
	require.NoError(t, err)
	fromBuild, err := manifest.ConvertManifestsToObjects([]byte(built), defaultNamespace)
	require.NoError(t, err)
	require.NotEmpty(t, fromBuild)

	rendered, err := mgr.Render(ctx, discardRenderLogger(), m)
	require.NoError(t, err)
	assert.Equal(t, unstructuredContents(t, fromBuild), unstructuredContents(t, rendered))
}

func TestKustomize_RenderMatchesApply(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	files := map[string]string{
		"kustomization.yaml": "resources:\n  - configmap.yaml\n",
		"configmap.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: render-config
data:
  key: value
`,
	}
	for name, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
	}

	c := fake.NewFakeClient()
	m := v1.Manifest{
		Path:      dir,
		Kustomize: &v1.ManifestKustomize{DefaultNamespace: "render-ns"},
	}
	assertBuildMatchesRender(t, manager.NewKustomize(c), m, "render-ns")
	rendered := assertRenderMatchesApply(t, manager.NewKustomize(c), c, m,
		&corev1.ConfigMap{}, types.NamespacedName{Namespace: "render-ns", Name: "render-config"})

	// default namespace の補完は manager が行う
	require.Len(t, rendered, 1)
	assert.Equal(t, "render-ns", rendered[0].GetNamespace())
}

func TestHelmfile_RenderMatchesApply(t *testing.T) {
	t.Parallel()

	c := fake.NewFakeClient()
	m := v1.Manifest{Path: "testdata/helmfile/helmfile.yaml"}
	mgr := manager.NewHelmfile(c, nil)

	ctx := context.Background()
	rendered, err := mgr.Render(ctx, discardRenderLogger(), m)
	require.NoError(t, err)
	require.NotEmpty(t, rendered)
	first := rendered[0]
	probe := &unstructured.Unstructured{}
	probe.SetGroupVersionKind(first.GetObjectKind().GroupVersionKind())

	assertBuildMatchesRender(t, mgr, m, v1.DefaultHelmfile().DefaultNamespace)
	assertRenderMatchesApply(t, mgr, c, m, probe,
		types.NamespacedName{Namespace: first.GetNamespace(), Name: first.GetName()})
}

// Build は namespace を補完せず、CRD を先頭に並べ替えもしない生の描画結果を返すが、
// オブジェクト化すれば Render と一致する。
func TestKustomize_BuildMatchesRender_MixedDocuments(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	files := map[string]string{
		"kustomization.yaml": "resources:\n  - resources.yaml\n",
		"resources.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: no-namespace
data:
  key: value
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: explicit-namespace
  namespace: other-ns
data:
  key: value
---
apiVersion: apiextensions.k8s.io/v1
kind: CustomResourceDefinition
metadata:
  name: widgets.example.com
spec:
  group: example.com
  names:
    kind: Widget
    plural: widgets
  scope: Namespaced
  versions:
    - name: v1
      served: true
      storage: true
      schema:
        openAPIV3Schema:
          type: object
`,
	}
	for name, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
	}

	m := v1.Manifest{
		Path:      dir,
		Kustomize: &v1.ManifestKustomize{DefaultNamespace: "render-ns"},
	}
	mgr := manager.NewKustomize(fake.NewFakeClient())
	assertBuildMatchesRender(t, mgr, m, "render-ns")

	built, err := mgr.Build(context.Background(), discardRenderLogger(), m)
	require.NoError(t, err)
	assert.NotContains(t, built, "render-ns", "Build must not inject the default namespace into the YAML")
}

func TestGenesisSecret_RenderMatchesApply(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "genesis_secret.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
spec:
  secrets:
    - uri: op://example.1password.com/vault/item
      items:
        password:
          mapTo: PASSWORD
  static:
    USER: admin
  outputs:
    - kubernetesSecret:
        namespace: render-ns
        name: render-secret
`), 0o644))

	registry := genesissecret.NewProviderRegistry()
	require.NoError(t, registry.Register(v1.DefaultOnePasswordProviderName, &fakeUnitSecretProvider{
		m: map[string]string{"PASSWORD": "s3cret"},
	}))

	c := fake.NewFakeClient()
	g := manager.NewGenesisSecret(c, registry).WithStdout(io.Discard)
	assertBuildMatchesRender(t, g, v1.Manifest{Path: path}, "")
	assertRenderMatchesApply(t, g, c, v1.Manifest{Path: path},
		&corev1.Secret{}, types.NamespacedName{Namespace: "render-ns", Name: "render-secret"})
}

func TestGenesisSecret_Render_NoOutputs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "genesis_secret.yaml")
	require.NoError(t, os.WriteFile(path, []byte(`
spec:
  static:
    USER: admin
`), 0o644))

	registry := genesissecret.NewProviderRegistry()
	require.NoError(t, registry.Register(v1.DefaultOnePasswordProviderName, &fakeUnitSecretProvider{}))

	g := manager.NewGenesisSecret(fake.NewFakeClient(), registry).WithStdout(io.Discard)
	_, err := g.Render(context.Background(), discardRenderLogger(), v1.Manifest{Path: path})
	assert.ErrorContains(t, err, "no outputs defined")
}

// namespace を書かないテンプレートでも、Build の YAML を DefaultNamespace で
// オブジェクト化したものが Render / Apply と一致する (namespace 補完の経路も同じ)。
func TestHelmfile_BuildMatchesRender_DefaultNamespace(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	files := map[string]string{
		"helmfile.yaml": `releases:
  - name: nsless
    chart: ./chart
`,
		"chart/Chart.yaml": `apiVersion: v2
name: nsless
version: 0.1.0
`,
		"chart/templates/configmap.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: nsless-config
data:
  key: value
`,
	}
	for name, body := range files {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o644))
	}

	c := fake.NewFakeClient()
	helmfileCfg := v1.DefaultHelmfile()
	helmfileCfg.DefaultNamespace = "render-ns"
	m := v1.Manifest{Path: filepath.Join(dir, "helmfile.yaml"), Helmfile: helmfileCfg}
	mgr := manager.NewHelmfile(c, nil)

	assertBuildMatchesRender(t, mgr, m, "render-ns")
	rendered := assertRenderMatchesApply(t, mgr, c, m,
		&corev1.ConfigMap{}, types.NamespacedName{Namespace: "render-ns", Name: "nsless-config"})
	require.Len(t, rendered, 1)
	assert.Equal(t, "render-ns", rendered[0].GetNamespace())

	built, err := mgr.Build(context.Background(), discardRenderLogger(), m)
	require.NoError(t, err)
	assert.NotContains(t, built, "render-ns", "Build must not inject the default namespace into the YAML")
}
