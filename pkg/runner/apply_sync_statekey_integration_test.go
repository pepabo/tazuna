//go:build integration

package runner_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/runner"
	"github.com/pepabo/tazuna/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// writeStateKeyFixture は namespace を持たない ConfigMap と ClusterRole からなる
// kustomize ディレクトリを作る。どちらも defaultNamespace が注入される。
func writeStateKeyFixture(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(dir, 0o755))
	files := map[string]string{
		"kustomization.yaml": "resources:\n  - configmap.yaml\n  - clusterrole.yaml\n",
		"configmap.yaml": `apiVersion: v1
kind: ConfigMap
metadata:
  name: app-config
data:
  key: value
`,
		"clusterrole.yaml": `apiVersion: rbac.authorization.k8s.io/v1
kind: ClusterRole
metadata:
  name: statekey-admin
rules:
  - apiGroups: [""]
    resources: ["configmaps"]
    verbs: ["get"]
`,
	}
	for name, body := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644))
	}
}

func makeStateKeyTazuna(name, path, defaultNamespace string) v1.Tazuna {
	return v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{
					Name:      name,
					Type:      v1.ManifestTypeKustomize,
					Path:      path,
					Kustomize: &v1.ManifestKustomize{DefaultNamespace: defaultNamespace},
				},
			},
		},
	}
}

// TestApply_SyncPrune_DefaultNamespaceChangeKeepsClusterScoped は T-1 の回帰テスト。
// defaultNamespace を変えても、cluster-scoped リソース (注入 namespace がキーに入っていた)
// が「added + removed」と判定されて --prune で削除されないことを縛る。
// namespaced リソースは実際に移動するので、旧 namespace 側は prune される。
func TestApply_SyncPrune_DefaultNamespaceChangeKeepsClusterScoped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dir := filepath.Join(t.TempDir(), "kustomize")
	writeStateKeyFixture(t, dir)
	c := newFakeClientBuilder().Build()

	r1 := runner.NewTazunaRunner(discardLogger(), c, nil,
		runner.WithApplyOptions(runner.ApplyOptions{Sync: true, Prune: true}))
	require.NoError(t, r1.ApplyToCluster(ctx, makeStateKeyTazuna("statekey", dir, "ns-a")))

	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "statekey-admin"}, &rbacv1.ClusterRole{}))
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns-a", Name: "app-config"}, &corev1.ConfigMap{}))

	store := state.NewConfigMapStateStore(c, nil)
	first, err := store.Get(ctx, "statekey")
	require.NoError(t, err)
	assert.Contains(t, first.Entries, "statekey/rbac.authorization.k8s.io/ClusterRole/statekey-admin",
		"cluster-scoped key must not contain the injected namespace")

	r2 := runner.NewTazunaRunner(discardLogger(), c, nil,
		runner.WithApplyOptions(runner.ApplyOptions{Sync: true, Prune: true}))
	require.NoError(t, r2.ApplyToCluster(ctx, makeStateKeyTazuna("statekey", dir, "ns-b")))

	// ClusterRole は残っている
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "statekey-admin"}, &rbacv1.ClusterRole{}),
		"cluster-scoped resource must survive a defaultNamespace change")
	// ConfigMap は ns-b に作られ、ns-a のものは prune される
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "ns-b", Name: "app-config"}, &corev1.ConfigMap{}))
	err = c.Get(ctx, types.NamespacedName{Namespace: "ns-a", Name: "app-config"}, &corev1.ConfigMap{})
	assert.True(t, apierrors.IsNotFound(err), "old namespaced resource must be pruned, got err=%v", err)

	second, err := store.Get(ctx, "statekey")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"statekey/rbac.authorization.k8s.io/ClusterRole/statekey-admin",
		"statekey//ConfigMap/ns-b/app-config",
	}, keysOf(second.Entries))
}

// TestApply_SyncPrune_MigratesLegacyState は schema version 1 (version と注入 namespace を
// キーに含む) の state を持つクラスタで --sync --prune しても、同じオブジェクトが
// 削除されず、state が現行形式で書き直されることを縛る。
// 旧 apiVersion (v1beta1) で記録されたエントリも同じオブジェクトとして扱われる。
func TestApply_SyncPrune_MigratesLegacyState(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	dir := filepath.Join(t.TempDir(), "kustomize")
	writeStateKeyFixture(t, dir)
	c := newFakeClientBuilder().Build()
	tazuna := makeStateKeyTazuna("legacy", dir, "web")

	// 初回 sync でオブジェクトを作り、現行形式のハッシュを得る
	r1 := runner.NewTazunaRunner(discardLogger(), c, nil,
		runner.WithApplyOptions(runner.ApplyOptions{Sync: true}))
	require.NoError(t, r1.ApplyToCluster(ctx, tazuna))
	store := state.NewConfigMapStateStore(c, nil)
	current, err := store.Get(ctx, "legacy")
	require.NoError(t, err)
	crHash := current.Entries["legacy/rbac.authorization.k8s.io/ClusterRole/statekey-admin"].ContentHash
	require.NotEmpty(t, crHash)

	// state ConfigMap を旧バージョンの tazuna が書いた形に置き換える。
	// ConfigMap のハッシュはわざと古くして modified にし、state の保存を走らせる。
	cm := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: state.TazunaNamespace, Name: state.ConfigMapName("legacy")}, cm))
	cm.Data = map[string]string{
		"_metadata": `{"gitCommitHash":"old","lastSyncedAt":"2026-01-01T00:00:00Z"}`,
		"legacy____v1__ConfigMap__web__app-config":                                     `{"contentHash":"stale"}`,
		"legacy__rbac.authorization.k8s.io__v1__ClusterRole__web__statekey-admin":      `{"contentHash":"` + crHash + `"}`,
		"legacy__rbac.authorization.k8s.io__v1beta1__ClusterRole__web__statekey-admin": `{"contentHash":"` + crHash + `"}`,
	}
	require.NoError(t, c.Update(ctx, cm))

	r2 := runner.NewTazunaRunner(discardLogger(), c, nil,
		runner.WithApplyOptions(runner.ApplyOptions{Sync: true, Prune: true}))
	require.NoError(t, r2.ApplyToCluster(ctx, tazuna))

	// どちらも削除されていない
	require.NoError(t, c.Get(ctx, types.NamespacedName{Name: "statekey-admin"}, &rbacv1.ClusterRole{}),
		"ClusterRole recorded with legacy keys must not be pruned")
	require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "web", Name: "app-config"}, &corev1.ConfigMap{}),
		"ConfigMap recorded with a legacy key must not be pruned")

	// state ConfigMap は現行形式で書き直されている
	require.NoError(t, c.Get(ctx, client.ObjectKey{Namespace: state.TazunaNamespace, Name: state.ConfigMapName("legacy")}, cm))
	assert.Contains(t, cm.Data["_metadata"], `"schemaVersion":2`)
	for k := range cm.Data {
		assert.False(t, strings.Contains(k, "__v1__") || strings.Contains(k, "__v1beta1__"),
			"legacy key must be gone: %s", k)
	}
	after, err := store.Get(ctx, "legacy")
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{
		"legacy/rbac.authorization.k8s.io/ClusterRole/statekey-admin",
		"legacy//ConfigMap/web/app-config",
	}, keysOf(after.Entries))
	assert.NotEqual(t, "stale", after.Entries["legacy//ConfigMap/web/app-config"].ContentHash)
}

func keysOf(m map[string]state.StateEntry) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	return keys
}
