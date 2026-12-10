//go:build integration

package runner_test

import (
	"bytes"
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/manager"
	"github.com/pepabo/tazuna/pkg/runner"
	"github.com/pepabo/tazuna/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// renderOnlyManager は namespace の補完を manager の中だけで行う manager。
// Apply / Render は namespace を補完したオブジェクトを返すが、Build は補完前の
// YAML を返す。runner が Build の出力から自前でオブジェクト化すると、
// 通常 apply と state key が食い違うことを検出するために使う。
type renderOnlyManager struct {
	c         client.Client
	namespace string
}

const renderOnlyConfigMapYAML = `apiVersion: v1
kind: ConfigMap
metadata:
  name: render-only
data:
  key: value
`

func (f *renderOnlyManager) objects() []client.Object {
	u := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata":   map[string]any{"name": "render-only", "namespace": f.namespace},
		"data":       map[string]any{"key": "value"},
	}}
	return []client.Object{u}
}

func (f *renderOnlyManager) Apply(ctx context.Context, _ *slog.Logger, _ v1.Manifest) ([]client.Object, error) {
	objs := f.objects()
	for _, obj := range objs {
		if err := f.c.Create(ctx, obj.DeepCopyObject().(client.Object)); err != nil {
			return nil, err
		}
	}
	return objs, nil
}

func (f *renderOnlyManager) Render(_ context.Context, _ *slog.Logger, _ v1.Manifest) ([]client.Object, error) {
	return f.objects(), nil
}

func (f *renderOnlyManager) DestroyTargets(_ context.Context, _ *slog.Logger, _ v1.Manifest) ([]client.Object, error) {
	return f.objects(), nil
}

func (f *renderOnlyManager) Build(_ context.Context, _ *slog.Logger, _ v1.Manifest) (string, error) {
	return renderOnlyConfigMapYAML, nil
}

// TestApply_SyncUsesManagerRender は M-1 の回帰テスト。
// --sync / plan は manager の Render が返すオブジェクトをそのまま使い、runner 側で
// Build の出力をオブジェクト化し直したり default namespace を推測したりしないことを縛る。
// ORAS のように manifest の設定から namespace を推測しにくい type でも、通常 apply の
// 直後の --sync --prune が差分なしになり、何も削除しない。
func TestApply_SyncUsesManagerRender(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	c := newFakeClientBuilder().Build()
	mgr := &renderOnlyManager{c: c, namespace: "delegated-ns"}
	managers := map[string]manager.Manager{string(v1.ManifestTypeORAS): mgr}
	tazuna := v1.Tazuna{Spec: v1.TazunaSpec{Manifests: []v1.Manifest{{
		Name: "render-path",
		Type: v1.ManifestTypeORAS,
		// delegate の設定からは namespace を推測できない (manager の中でだけ決まる)
		ORAS: &v1.ManifestORAS{
			Reference: "example.com/render-path:v1",
			Delegate:  v1.ORASDelegate{Type: v1.ORASDelegateTypeKustomize},
		},
	}}}}

	// 通常 apply で state を作る
	r1 := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithManagersOverride(managers))
	require.NoError(t, r1.ApplyToCluster(ctx, tazuna))

	store := state.NewConfigMapStateStore(c, nil)
	first, err := store.Get(ctx, "render-path")
	require.NoError(t, err)
	assert.Equal(t, []string{"render-path//ConfigMap/delegated-ns/render-only"}, keysOf(first.Entries))

	// --sync --prune は同じキーを作るので、差分なしで何も消さない
	r2 := runner.NewTazunaRunner(discardLogger(), c, nil,
		runner.WithManagersOverride(managers),
		runner.WithApplyOptions(runner.ApplyOptions{Sync: true, Prune: true}))
	require.NoError(t, r2.ApplyToCluster(ctx, tazuna))

	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "delegated-ns", Name: "render-only"}, &corev1.ConfigMap{}),
		"resource applied by a normal apply must not be pruned by --sync")
	second, err := store.Get(ctx, "render-path")
	require.NoError(t, err)
	assert.Equal(t, first.Entries, second.Entries)

	// plan も Render の結果 (namespace 補完済み) で既存リソースと突き合わせる
	r3 := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithManagersOverride(managers))
	var buf bytes.Buffer
	_, err = r3.Plan(ctx, tazuna, filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)
	assert.NotContains(t, buf.String(), "ConfigMap/default/render-only")
	assert.Contains(t, buf.String(), "No changes detected.")
}
