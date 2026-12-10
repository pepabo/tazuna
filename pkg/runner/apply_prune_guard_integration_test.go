//go:build integration

package runner_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cockroachdb/errors"
	"github.com/pepabo/tazuna/pkg/resource"
	"github.com/pepabo/tazuna/pkg/runner"
	"github.com/pepabo/tazuna/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const pruneGuardConfigMaps = `apiVersion: v1
kind: ConfigMap
metadata:
  name: extra-a
  namespace: default
data:
  k: a
---
apiVersion: v1
kind: ConfigMap
metadata:
  name: extra-b
  namespace: default
data:
  k: b
`

// setupPruneGuardFixture は Deployment / Service / ConfigMap 2 つを持つ kustomize を
// 通常 apply し、manifest 名とディレクトリを返す。
func setupPruneGuardFixture(t *testing.T, c client.Client, name string) string {
	t.Helper()
	kustomizeDir := filepath.Join(t.TempDir(), "kustomize")
	copyDir(t, "testdata/ok/kustomize", kustomizeDir)
	require.NoError(t, os.WriteFile(filepath.Join(kustomizeDir, "configmaps.yaml"), []byte(pruneGuardConfigMaps), 0o644))
	writeKustomization(t, kustomizeDir, "deployment.yaml", "service.yaml", "configmaps.yaml")

	r := runner.NewTazunaRunner(discardLogger(), c, nil)
	require.NoError(t, r.ApplyToCluster(context.Background(), makeSyncTazuna(name, kustomizeDir)))
	return kustomizeDir
}

func writeKustomization(t *testing.T, dir string, resources ...string) {
	t.Helper()
	content := "resources:\n"
	for _, r := range resources {
		content += "  - " + r + "\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(dir, "kustomization.yaml"), []byte(content), 0o644))
}

// bumpDeploymentImage は Deployment の image を書き換え、同じ manifest に apply すべき変更を作る。
func bumpDeploymentImage(t *testing.T, dir string) {
	t.Helper()
	path := filepath.Join(dir, "deployment.yaml")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(data), "nginx:1.14.2", "nginx:1.27.0", 1)), 0o644))
}

func deploymentImage(t *testing.T, c client.Client) string {
	t.Helper()
	dep := &appsv1.Deployment{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "nginx-deployment"}, dep))
	return dep.Spec.Template.Spec.Containers[0].Image
}

func exists(t *testing.T, c client.Client, obj client.Object, name string) bool {
	t.Helper()
	err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, obj)
	if apierrors.IsNotFound(err) {
		return false
	}
	require.NoError(t, err)
	return true
}

func syncPrune(c client.Client, maxPrune int) *runner.TazunaRunner {
	return runner.NewTazunaRunner(discardLogger(), c, nil,
		runner.WithApplyOptions(runner.ApplyOptions{Sync: true, Prune: true, MaxPrune: maxPrune}))
}

// TestApply_SyncPrune_RefusesProtectedResource は、ライブに削除保護のアノテーションが付いた
// リソースが prune 対象になると、その manifest は apply も prune も state 保存もせずに
// エラーになることを縛る。
func TestApply_SyncPrune_RefusesProtectedResource(t *testing.T) {
	t.Parallel()

	c := newFakeClientBuilder().Build()
	dir := setupPruneGuardFixture(t, c, "prune-protected")
	store := state.NewConfigMapStateStore(c, nil)
	before, err := store.Get(context.Background(), "prune-protected")
	require.NoError(t, err)

	// ライブの Service にだけ保護を付ける (manifest 側には書かない)
	svc := &corev1.Service{}
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "nginx"}, svc))
	svc.SetAnnotations(map[string]string{resource.PreventDeletionAnnotation: "true"})
	require.NoError(t, c.Update(context.Background(), svc))

	// Service と ConfigMap を外し、Deployment も変更する
	writeKustomization(t, dir, "deployment.yaml")
	bumpDeploymentImage(t, dir)

	err = syncPrune(c, 0).ApplyToCluster(context.Background(), makeSyncTazuna("prune-protected", dir))
	require.Error(t, err)
	assert.True(t, errors.Is(err, resource.ErrDeletionProtected), "got %v", err)
	assert.Contains(t, err.Error(), "Service default/nginx")

	assert.True(t, exists(t, c, &corev1.Service{}, "nginx"), "protected Service must not be pruned")
	assert.True(t, exists(t, c, &corev1.ConfigMap{}, "extra-a"), "unprotected resources of the same manifest must not be pruned either")
	assert.Equal(t, "nginx:1.14.2", deploymentImage(t, c), "changes of the same manifest must not be applied")
	after, err := store.Get(context.Background(), "prune-protected")
	require.NoError(t, err)
	assert.Equal(t, before.Entries, after.Entries, "state must be left untouched")

	// 保護を外せば prune できる
	require.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "nginx"}, svc))
	svc.SetAnnotations(map[string]string{resource.PreventDeletionAnnotation: "false"})
	require.NoError(t, c.Update(context.Background(), svc))
	require.NoError(t, syncPrune(c, 0).ApplyToCluster(context.Background(), makeSyncTazuna("prune-protected", dir)))
	assert.False(t, exists(t, c, &corev1.Service{}, "nginx"))
	assert.False(t, exists(t, c, &corev1.ConfigMap{}, "extra-a"))
	assert.Equal(t, "nginx:1.27.0", deploymentImage(t, c))
}

// TestApply_SyncPrune_MaxPrune は、prune 件数が --max-prune を超える manifest は何も変更せず
// エラーになり、上限ちょうどなら prune できることを縛る。
func TestApply_SyncPrune_MaxPrune(t *testing.T) {
	t.Parallel()

	c := newFakeClientBuilder().Build()
	dir := setupPruneGuardFixture(t, c, "prune-max")
	store := state.NewConfigMapStateStore(c, nil)
	before, err := store.Get(context.Background(), "prune-max")
	require.NoError(t, err)

	// Service と ConfigMap 2 つ = 3 件の prune
	writeKustomization(t, dir, "deployment.yaml")
	bumpDeploymentImage(t, dir)

	err = syncPrune(c, 2).ApplyToCluster(context.Background(), makeSyncTazuna("prune-max", dir))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "would prune 3 resources, exceeding --max-prune 2")
	assert.True(t, exists(t, c, &corev1.Service{}, "nginx"))
	assert.True(t, exists(t, c, &corev1.ConfigMap{}, "extra-a"))
	assert.True(t, exists(t, c, &corev1.ConfigMap{}, "extra-b"))
	assert.Equal(t, "nginx:1.14.2", deploymentImage(t, c))
	after, err := store.Get(context.Background(), "prune-max")
	require.NoError(t, err)
	assert.Equal(t, before.Entries, after.Entries)

	require.NoError(t, syncPrune(c, 3).ApplyToCluster(context.Background(), makeSyncTazuna("prune-max", dir)))
	assert.False(t, exists(t, c, &corev1.Service{}, "nginx"))
	assert.False(t, exists(t, c, &corev1.ConfigMap{}, "extra-a"))
	assert.False(t, exists(t, c, &corev1.ConfigMap{}, "extra-b"))
	assert.Equal(t, "nginx:1.27.0", deploymentImage(t, c))
}

// TestApply_MaxPruneOptionValidation は Runner 層でも MaxPrune の誤った指定を弾くことを縛る。
func TestApply_MaxPruneOptionValidation(t *testing.T) {
	t.Parallel()

	for name, opts := range map[string]runner.ApplyOptions{
		"without prune": {Sync: true, MaxPrune: 1},
		"negative":      {Sync: true, Prune: true, MaxPrune: -1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := runner.NewTazunaRunner(discardLogger(), newFakeClientBuilder().Build(), nil, runner.WithApplyOptions(opts))
			err := r.Apply(context.Background(), makeSyncTazuna("invalid", "testdata/ok/kustomize"), "testdata/ok/tazuna.yaml")
			assert.ErrorContains(t, err, "max prune")
		})
	}
}
