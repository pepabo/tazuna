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

	assertRenderMatchesApply(t, mgr, c, m, probe,
		types.NamespacedName{Namespace: first.GetNamespace(), Name: first.GetName()})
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
