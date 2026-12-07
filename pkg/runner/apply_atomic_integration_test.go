//go:build integration

package runner_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/errors"
	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/runner"
	"github.com/pepabo/tazuna/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// stateWriteFailer は有効にしている間、指定した manifest の state ConfigMap への書き込みを失敗させる。
type stateWriteFailer struct {
	enabled atomic.Bool
	// failSave は Create / Update を失敗させる manifest 名。
	failSave string
	// failRestore も true なら、他の manifest の state への書き込み (巻き戻し) も 2 回目以降は失敗させる。
	failRestore bool
	writes      map[string]int
}

func (f *stateWriteFailer) check(obj client.Object) error {
	if !f.enabled.Load() || obj.GetNamespace() != state.TazunaNamespace {
		return nil
	}
	if _, ok := obj.(*corev1.ConfigMap); !ok {
		return nil
	}
	if obj.GetName() == state.ConfigMapName(f.failSave) {
		return errors.New("injected state write failure")
	}
	if f.failRestore {
		if f.writes == nil {
			f.writes = map[string]int{}
		}
		f.writes[obj.GetName()]++
		// 1 回目は Save、2 回目以降は巻き戻し
		if f.writes[obj.GetName()] > 1 {
			return errors.New("injected state restore failure")
		}
	}
	return nil
}

func (f *stateWriteFailer) funcs() interceptor.Funcs {
	return interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if err := f.check(obj); err != nil {
				return err
			}
			return c.Create(ctx, obj, opts...)
		},
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			if err := f.check(obj); err != nil {
				return err
			}
			return c.Update(ctx, obj, opts...)
		},
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if err := f.check(obj); err != nil {
				return err
			}
			return c.Delete(ctx, obj, opts...)
		},
	}
}

// atomicFixture は atomic-a / atomic-b の 2 manifest を書き換え可能なディレクトリに用意する。
func atomicFixture(t *testing.T) (v1.Tazuna, func()) {
	t.Helper()
	tmp := t.TempDir()
	dirA := filepath.Join(tmp, "a")
	dirB := filepath.Join(tmp, "b")
	copyDir(t, "testdata/ok/kustomize", dirA)
	copyDir(t, "testdata/tags/kustomize1", dirB)

	tz := v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{Name: "atomic-a", Type: v1.ManifestTypeKustomize, Path: dirA},
				{Name: "atomic-b", Type: v1.ManifestTypeKustomize, Path: dirB},
			},
		},
	}
	bumpImages := func() {
		for _, dir := range []string{dirA, dirB} {
			p := filepath.Join(dir, "deployment.yaml")
			data, err := os.ReadFile(p)
			require.NoError(t, err)
			replaced := strings.ReplaceAll(string(data), "nginx:1.14.2", "nginx:1.29.0")
			require.NotEqual(t, string(data), replaced)
			require.NoError(t, os.WriteFile(p, []byte(replaced), 0o644))
		}
	}
	return tz, bumpImages
}

// rawStateData は manifest の state ConfigMap の data を返す。存在しなければ nil。
func rawStateData(t *testing.T, c client.Client, manifest string) map[string]string {
	t.Helper()
	cm := &corev1.ConfigMap{}
	err := c.Get(context.Background(), types.NamespacedName{Namespace: state.TazunaNamespace, Name: state.ConfigMapName(manifest)}, cm)
	if apierrors.IsNotFound(err) {
		return nil
	}
	require.NoError(t, err)
	return cm.Data
}

// TestApply_Atomic_RollsBackSavedStateOnSaveFailure は、--atomic の一括保存の途中で
// 失敗したとき、先に保存した manifest の state が実行前の中身に戻ることを確かめる。
func TestApply_Atomic_RollsBackSavedStateOnSaveFailure(t *testing.T) {
	t.Parallel()

	failer := &stateWriteFailer{failSave: "atomic-b"}
	c := newFakeClientBuilder().WithInterceptorFuncs(failer.funcs()).Build()
	tz, bumpImages := atomicFixture(t)

	require.NoError(t, runner.NewTazunaRunner(discardLogger(), c, nil).ApplyToCluster(context.Background(), tz))
	beforeA := rawStateData(t, c, "atomic-a")
	beforeB := rawStateData(t, c, "atomic-b")
	require.NotNil(t, beforeA)
	require.NotNil(t, beforeB)

	bumpImages()
	failer.enabled.Store(true)
	err := runner.NewTazunaRunner(discardLogger(), c, nil,
		runner.WithApplyOptions(runner.ApplyOptions{Sync: true, Atomic: true})).ApplyToCluster(context.Background(), tz)
	failer.enabled.Store(false)

	require.Error(t, err)
	assert.Contains(t, err.Error(), `failed to save state for manifest "atomic-b"`)
	assert.Contains(t, err.Error(), "left as before")
	assert.Equal(t, beforeA, rawStateData(t, c, "atomic-a"), "atomic-a state must be rolled back")
	assert.Equal(t, beforeB, rawStateData(t, c, "atomic-b"), "atomic-b state must be untouched")
}

// TestApply_Atomic_RollsBackNewStateOnSaveFailure は、state が無かった manifest を
// --atomic で保存した後に別の manifest の保存が失敗すると、作った state ConfigMap を消すことを確かめる。
func TestApply_Atomic_RollsBackNewStateOnSaveFailure(t *testing.T) {
	t.Parallel()

	failer := &stateWriteFailer{failSave: "atomic-b"}
	c := newFakeClientBuilder().WithInterceptorFuncs(failer.funcs()).Build()
	tz, _ := atomicFixture(t)

	failer.enabled.Store(true)
	err := runner.NewTazunaRunner(discardLogger(), c, nil,
		runner.WithApplyOptions(runner.ApplyOptions{Sync: true, Atomic: true})).ApplyToCluster(context.Background(), tz)
	failer.enabled.Store(false)

	require.Error(t, err)
	assert.Nil(t, rawStateData(t, c, "atomic-a"), "state ConfigMap created by the atomic save must be removed")
	assert.Nil(t, rawStateData(t, c, "atomic-b"))
}

// TestApply_Atomic_ReportsManifestsNotRolledBack は、巻き戻しにも失敗した manifest の名前が
// エラーに含まれることを確かめる。
func TestApply_Atomic_ReportsManifestsNotRolledBack(t *testing.T) {
	t.Parallel()

	failer := &stateWriteFailer{failSave: "atomic-b", failRestore: true}
	c := newFakeClientBuilder().WithInterceptorFuncs(failer.funcs()).Build()
	tz, bumpImages := atomicFixture(t)

	require.NoError(t, runner.NewTazunaRunner(discardLogger(), c, nil).ApplyToCluster(context.Background(), tz))
	beforeA := rawStateData(t, c, "atomic-a")

	bumpImages()
	failer.enabled.Store(true)
	err := runner.NewTazunaRunner(discardLogger(), c, nil,
		runner.WithApplyOptions(runner.ApplyOptions{Sync: true, Atomic: true})).ApplyToCluster(context.Background(), tz)
	failer.enabled.Store(false)

	require.Error(t, err)
	assert.Contains(t, err.Error(), "could not roll back the state of manifests [atomic-a]")
	assert.NotEqual(t, beforeA, rawStateData(t, c, "atomic-a"), "atomic-a keeps the new state when rollback fails")
}
