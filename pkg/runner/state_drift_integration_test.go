//go:build integration

package runner_test

import (
	"bytes"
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
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// makeDriftTazuna は drift テスト用に kustomize ディレクトリパスを参照する単一 manifest の
// v1.Tazuna を組み立てる。
func makeDriftTazuna(name, kustomizePath string) v1.Tazuna {
	return v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{
					Name: name,
					Type: v1.ManifestTypeKustomize,
					Path: kustomizePath,
				},
			},
		},
	}
}

// newDriftFakeClient は managedFields を返す fake client を作る。
// state drift は managedFields から tazuna が所有するフィールドを取り出して比べるため。
func newDriftFakeClient() client.Client {
	return newFakeClientBuilder().WithReturnManagedFields().Build()
}

// applyForDrift は kustomize manifest を通常の apply で適用する。
// state の LiveHash (drift の基準) は apply の実経路で記録させる。
func applyForDrift(t *testing.T, c client.Client, manifestName string) v1.Tazuna {
	t.Helper()
	tazuna := makeDriftTazuna(manifestName, "testdata/ok/kustomize")
	r := runner.NewTazunaRunner(discardLogger(), c, nil)
	require.NoError(t, r.ApplyToCluster(context.Background(), tazuna))
	return tazuna
}

func runStateDrift(t *testing.T, c client.Client, tazuna v1.Tazuna) (bool, string) {
	t.Helper()
	r := runner.NewTazunaRunner(discardLogger(), c, nil)
	var buf bytes.Buffer
	hasDrift, err := r.StateDrift(context.Background(), tazuna,
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)
	return hasDrift, buf.String()
}

func getDeployment(t *testing.T, c client.Client) *appsv1.Deployment {
	t.Helper()
	dep := &appsv1.Deployment{}
	require.NoError(t, c.Get(context.Background(),
		types.NamespacedName{Namespace: "default", Name: "nginx-deployment"}, dep))
	return dep
}

// TestStateDrift_NoDrift は apply 直後に drift を実行した場合に
// "No drift detected." が出力されることを縛る。
func TestStateDrift_NoDrift(t *testing.T) {
	t.Parallel()

	c := newDriftFakeClient()
	tazuna := applyForDrift(t, c, "kustomize")

	stored, err := state.NewConfigMapStateStore(c, nil).Get(context.Background(), "kustomize")
	require.NoError(t, err)
	require.Len(t, stored.Entries, 2)
	for key, entry := range stored.Entries {
		assert.NotEmpty(t, entry.LiveHash, "apply must record the live drift baseline for %s", key)
	}

	hasDrift, out := runStateDrift(t, c, tazuna)
	assert.False(t, hasDrift)
	assert.Contains(t, out, "No drift detected.")
	assert.NotContains(t, out, "live-drifted")
	assert.NotContains(t, out, "live-missing")
}

// TestStateDrift_NoDriftWhenOtherManagersAddFields は、サーバのデフォルト値やコントローラが
// 足すフィールド (tazuna が所有していないフィールド) が drift にならないことを縛る。
// 以前は描画結果のハッシュとライブ全体のハッシュを比べていたため、これだけで live-drifted になっていた。
func TestStateDrift_NoDriftWhenOtherManagersAddFields(t *testing.T) {
	t.Parallel()

	c := newDriftFakeClient()
	tazuna := applyForDrift(t, c, "kustomize")

	dep := getDeployment(t, c)
	annotations := dep.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations["deployment.kubernetes.io/revision"] = "1"
	dep.SetAnnotations(annotations)
	progressDeadline := int32(600)
	dep.Spec.ProgressDeadlineSeconds = &progressDeadline
	dep.Spec.Template.Spec.Containers[0].TerminationMessagePath = "/dev/termination-log"
	require.NoError(t, c.Update(context.Background(), dep, client.FieldOwner("kube-controller-manager")))

	hasDrift, out := runStateDrift(t, c, tazuna)
	assert.False(t, hasDrift, out)
	assert.Contains(t, out, "No drift detected.")
}

// TestStateDrift_LiveDrifted は tazuna が所有するフィールドを他の manager が書き換えた場合、
// drift で live-drifted として検出されることを縛る。
func TestStateDrift_LiveDrifted(t *testing.T) {
	t.Parallel()

	c := newDriftFakeClient()
	tazuna := applyForDrift(t, c, "kustomize")

	// ライブの Deployment を直接書き換える (手動 kubectl edit 相当)
	dep := getDeployment(t, c)
	replicas := int32(9)
	dep.Spec.Replicas = &replicas
	require.NoError(t, c.Update(context.Background(), dep, client.FieldOwner("kubectl-edit")))

	hasDrift, out := runStateDrift(t, c, tazuna)
	assert.True(t, hasDrift)
	assert.Contains(t, out, "Manifest: kustomize")
	assert.Contains(t, out, string(runner.DriftTypeDrifted))
	assert.Contains(t, out, "nginx-deployment")
	assert.NotContains(t, out, "Service")
	assert.NotContains(t, out, "No drift detected.")
}

// TestStateDrift_LiveMissing はライブリソースを直接 Delete した場合、
// drift で live-missing として検出されることを縛る。
func TestStateDrift_LiveMissing(t *testing.T) {
	t.Parallel()

	c := newDriftFakeClient()
	tazuna := applyForDrift(t, c, "kustomize")

	// ライブの Service を直接削除する (手動 kubectl delete 相当)
	svc := &corev1.Service{}
	require.NoError(t, c.Get(context.Background(),
		types.NamespacedName{Namespace: "default", Name: "nginx"}, svc))
	require.NoError(t, c.Delete(context.Background(), svc))

	hasDrift, out := runStateDrift(t, c, tazuna)
	assert.True(t, hasDrift)
	assert.Contains(t, out, "Manifest: kustomize")
	assert.Contains(t, out, string(runner.DriftTypeMissing))
	assert.Contains(t, out, "Service")
	assert.NotContains(t, out, "No drift detected.")
}

// TestStateDrift_NoBaselineIsNotDrift は、LiveHash を持たない (この判定方法より前の
// tazuna が保存した) state では live-drifted を出さず、live-missing だけを検出することを縛る。
func TestStateDrift_NoBaselineIsNotDrift(t *testing.T) {
	t.Parallel()

	c := newDriftFakeClient()
	tazuna := applyForDrift(t, c, "kustomize")

	store := state.NewConfigMapStateStore(c, nil)
	stored, err := store.Get(context.Background(), "kustomize")
	require.NoError(t, err)
	for key, entry := range stored.Entries {
		entry.LiveHash = ""
		stored.Entries[key] = entry
	}
	require.NoError(t, store.Save(context.Background(), "kustomize", stored))

	dep := getDeployment(t, c)
	replicas := int32(9)
	dep.Spec.Replicas = &replicas
	require.NoError(t, c.Update(context.Background(), dep, client.FieldOwner("kubectl-edit")))

	hasDrift, out := runStateDrift(t, c, tazuna)
	assert.False(t, hasDrift, out)
	assert.Contains(t, out, "No drift detected.")

	svc := &corev1.Service{}
	require.NoError(t, c.Get(context.Background(),
		types.NamespacedName{Namespace: "default", Name: "nginx"}, svc))
	require.NoError(t, c.Delete(context.Background(), svc))

	hasDrift, out = runStateDrift(t, c, tazuna)
	assert.True(t, hasDrift)
	assert.Contains(t, out, string(runner.DriftTypeMissing))
	assert.Contains(t, out, "(no baseline)")
	assert.NotContains(t, out, string(runner.DriftTypeDrifted))
}

// TestStateDrift_ReapplyResetsBaseline は、drift した状態で apply し直すと
// tazuna が所有を取り戻し、drift が解消されることを縛る。
func TestStateDrift_ReapplyResetsBaseline(t *testing.T) {
	t.Parallel()

	c := newDriftFakeClient()
	tazuna := applyForDrift(t, c, "kustomize")

	dep := getDeployment(t, c)
	replicas := int32(9)
	dep.Spec.Replicas = &replicas
	require.NoError(t, c.Update(context.Background(), dep, client.FieldOwner("kubectl-edit")))

	hasDrift, _ := runStateDrift(t, c, tazuna)
	require.True(t, hasDrift)

	applyForDrift(t, c, "kustomize")
	hasDrift, out := runStateDrift(t, c, tazuna)
	assert.False(t, hasDrift, out)
	assert.Equal(t, int32(3), *getDeployment(t, c).Spec.Replicas)
}

// TestStateDrift_NoStateNoOp は state ConfigMap が空の manifest が drift 検知の対象外であり、
// "No drift detected." が出力されることを縛る。
func TestStateDrift_NoStateNoOp(t *testing.T) {
	t.Parallel()

	c := newDriftFakeClient()
	r := runner.NewTazunaRunner(discardLogger(), c, nil)

	// apply を一切実行しないので state ConfigMap は空のまま
	tazuna := makeDriftTazuna("no-state-manifest", "testdata/ok/kustomize")

	var buf bytes.Buffer
	hasDrift, err := r.StateDrift(context.Background(), tazuna,
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)
	assert.False(t, hasDrift)

	out := buf.String()
	assert.Contains(t, out, "No drift detected.")
	assert.NotContains(t, out, "Manifest: no-state-manifest")
}

// TestStateDrift_SkipGenesisSecret は GenesisSecret manifest がスキップされることを縛る。
// GenesisSecret は always-sync 扱いであり drift という概念を持たない。
func TestStateDrift_SkipGenesisSecret(t *testing.T) {
	t.Parallel()

	c := newDriftFakeClient()
	r := runner.NewTazunaRunner(discardLogger(), c, nil)

	// 先に GenesisSecret を apply して state を保存しておく。
	// その後 drift を実行しても GenesisSecret は drift 対象外であることを確認する。
	tazuna := v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{
					Name: "genesis-secret-manifest",
					Type: v1.ManifestTypeGenesisSecret,
					Path: "testdata/include/secret.yaml",
				},
			},
		},
	}
	require.NoError(t, r.ApplyToCluster(context.Background(), tazuna))

	var buf bytes.Buffer
	hasDrift, err := r.StateDrift(context.Background(), tazuna,
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)
	assert.False(t, hasDrift)

	out := buf.String()
	assert.Contains(t, out, "No drift detected.")
	assert.NotContains(t, out, "Manifest: genesis-secret-manifest")
	assert.NotContains(t, out, "live-drifted")
	assert.NotContains(t, out, "live-missing")
}

// TestStateDrift_SyncKeepsBaselineOfSkippedResources は、--sync の apply で適用しなかった
// リソースの基準 (LiveHash) を取り直さないことを縛る。取り直すと、手で変えた内容が
// 基準に吸収されて drift が見えなくなる。適用したリソースの基準は取り直す。
func TestStateDrift_SyncKeepsBaselineOfSkippedResources(t *testing.T) {
	t.Parallel()

	kustomizeDir := filepath.Join(t.TempDir(), "kustomize")
	copyDir(t, "testdata/ok/kustomize", kustomizeDir)
	tazuna := makeDriftTazuna("kustomize", kustomizeDir)

	c := newDriftFakeClient()
	r1 := runner.NewTazunaRunner(discardLogger(), c, nil)
	require.NoError(t, r1.ApplyToCluster(context.Background(), tazuna))

	store := state.NewConfigMapStateStore(c, nil)
	before, err := store.Get(context.Background(), "kustomize")
	require.NoError(t, err)

	// Deployment を手で書き換える (drift)
	dep := getDeployment(t, c)
	replicas := int32(9)
	dep.Spec.Replicas = &replicas
	require.NoError(t, c.Update(context.Background(), dep, client.FieldOwner("kubectl-edit")))

	// Service だけ manifest を変えて --sync で apply する。Deployment は適用されない。
	svcPath := filepath.Join(kustomizeDir, "service.yaml")
	svc, err := os.ReadFile(svcPath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(svcPath, []byte(strings.ReplaceAll(string(svc), "port: 80", "port: 8080")), 0o600))

	r2 := runner.NewTazunaRunner(discardLogger(), c, nil,
		runner.WithApplyOptions(runner.ApplyOptions{Sync: true}))
	require.NoError(t, r2.ApplyToCluster(context.Background(), tazuna))

	after, err := store.Get(context.Background(), "kustomize")
	require.NoError(t, err)
	for key, entry := range after.Entries {
		if strings.Contains(key, "Deployment") {
			assert.Equal(t, before.Entries[key].LiveHash, entry.LiveHash, "baseline of a skipped resource must be kept")
		} else {
			assert.NotEqual(t, before.Entries[key].LiveHash, entry.LiveHash, "baseline of an applied resource must be updated")
		}
	}

	hasDrift, out := runStateDrift(t, c, tazuna)
	assert.True(t, hasDrift)
	assert.Contains(t, out, "nginx-deployment")
	assert.NotContains(t, out, "Service")
}
