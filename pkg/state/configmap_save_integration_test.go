//go:build integration

package state_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/pepabo/tazuna/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestConfigMapStateStore_Save_TooLarge(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().Build()
	store := state.NewConfigMapStateStore(c, nil)

	entries := make(map[string]state.StateEntry)
	hash := strings.Repeat("a", 64)
	// 1 エントリ ~120 bytes なので 10000 件で 1MiB を超える
	for i := 0; i < 10000; i++ {
		entries[fmt.Sprintf("big/apps/Deployment/default/deployment-%05d", i)] = state.StateEntry{ContentHash: hash}
	}

	err := store.Save(context.Background(), "big", &state.StateData{Entries: entries})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "too large")
	assert.Contains(t, err.Error(), "10000 entries")

	cm := &corev1.ConfigMap{}
	err = c.Get(context.Background(), types.NamespacedName{Namespace: state.TazunaNamespace, Name: state.ConfigMapName("big")}, cm)
	assert.True(t, apierrors.IsNotFound(err), "ConfigMap must not be written, got %v", err)
}

func TestConfigMapStateStore_Save_RetriesOnConflict(t *testing.T) {
	t.Parallel()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: state.TazunaNamespace}}
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: state.ConfigMapName("app"), Namespace: state.TazunaNamespace},
		Data:       map[string]string{"_metadata": `{"schemaVersion":2}`},
	}

	updates := 0
	c := fake.NewClientBuilder().WithObjects(ns, existing).WithInterceptorFuncs(interceptor.Funcs{
		Update: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.UpdateOption) error {
			updates++
			if updates == 1 {
				return apierrors.NewConflict(schema.GroupResource{Resource: "configmaps"}, obj.GetName(), fmt.Errorf("modified concurrently"))
			}
			return c.Update(ctx, obj, opts...)
		},
	}).Build()
	store := state.NewConfigMapStateStore(c, nil)

	data := &state.StateData{Entries: map[string]state.StateEntry{
		"app/apps/Deployment/default/app": {ContentHash: "h"},
	}}
	require.NoError(t, store.Save(context.Background(), "app", data))
	assert.Equal(t, 2, updates, "Save should retry once after a conflict")

	loaded, err := store.Get(context.Background(), "app")
	require.NoError(t, err)
	assert.Equal(t, data.Entries, loaded.Entries)
}

func TestConfigMapStateStore_Save_RetriesWhenCreatedConcurrently(t *testing.T) {
	t.Parallel()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: state.TazunaNamespace}}

	creates := 0
	c := fake.NewClientBuilder().WithObjects(ns).WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*corev1.ConfigMap); ok {
				creates++
				if creates == 1 {
					// 他者が先に作成した状況を再現する
					other := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: obj.GetName(), Namespace: obj.GetNamespace()}}
					if err := c.Create(ctx, other); err != nil {
						return err
					}
					return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "configmaps"}, obj.GetName())
				}
			}
			return c.Create(ctx, obj, opts...)
		},
	}).Build()
	store := state.NewConfigMapStateStore(c, nil)

	data := &state.StateData{Entries: map[string]state.StateEntry{
		"app/apps/Deployment/default/app": {ContentHash: "h"},
	}}
	require.NoError(t, store.Save(context.Background(), "app", data))

	loaded, err := store.Get(context.Background(), "app")
	require.NoError(t, err)
	assert.Equal(t, data.Entries, loaded.Entries)
}

func TestConfigMapStateStore_Delete(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().Build()
	store := state.NewConfigMapStateStore(c, nil)
	ctx := context.Background()

	require.NoError(t, store.Save(ctx, "app", &state.StateData{Entries: map[string]state.StateEntry{
		"app/apps/Deployment/default/web": {ContentHash: "sha256:x"},
	}}))
	require.NoError(t, store.Delete(ctx, "app"))

	err := c.Get(ctx, types.NamespacedName{Namespace: state.TazunaNamespace, Name: state.ConfigMapName("app")}, &corev1.ConfigMap{})
	assert.True(t, apierrors.IsNotFound(err), "ConfigMap should be deleted, got %v", err)

	// 既に無い場合もエラーにしない
	require.NoError(t, store.Delete(ctx, "app"))
}

func TestConfigMapStateStore_Delete_RefusesCanceledContext(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().Build()
	store := state.NewConfigMapStateStore(c, nil)

	require.NoError(t, store.Save(context.Background(), "app", &state.StateData{Entries: map[string]state.StateEntry{}}))

	ctx, cancel := context.WithCancelCause(context.Background())
	cancel(state.ErrLockLost)
	err := store.Delete(ctx, "app")
	require.Error(t, err)
	assert.ErrorIs(t, err, state.ErrLockLost)

	assert.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: state.TazunaNamespace, Name: state.ConfigMapName("app")}, &corev1.ConfigMap{}),
		"ConfigMap must not be deleted after the lock is lost")
}

func TestConfigMapStateStore_SnapshotRestore_Existing(t *testing.T) {
	t.Parallel()
	ns := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: state.TazunaNamespace}}
	// 旧形式のキー (schemaVersion なし) を含む data でも、加工せずに戻ることを確かめる
	original := map[string]string{
		"_metadata":                          `{"gitCommitHash":"abc","lastSyncedAt":"2026-01-01T00:00:00Z"}`,
		"app.apps.v1.Deployment.default.web": `{"contentHash":"sha256:old"}`,
	}
	existing := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Name: state.ConfigMapName("app"), Namespace: state.TazunaNamespace},
		Data:       original,
	}
	c := fake.NewClientBuilder().WithObjects(ns, existing).Build()
	store := state.NewConfigMapStateStore(c, nil)
	ctx := context.Background()
	key := types.NamespacedName{Namespace: state.TazunaNamespace, Name: state.ConfigMapName("app")}

	snap, err := store.Snapshot(ctx, "app")
	require.NoError(t, err)
	assert.Equal(t, "app", snap.ManifestName())

	require.NoError(t, store.Save(ctx, "app", &state.StateData{Entries: map[string]state.StateEntry{
		"app/apps/Deployment/default/web": {ContentHash: "sha256:new"},
	}}))
	cm := &corev1.ConfigMap{}
	require.NoError(t, c.Get(ctx, key, cm))
	require.NotEqual(t, original, cm.Data)

	require.NoError(t, store.Restore(ctx, snap))
	require.NoError(t, c.Get(ctx, key, cm))
	assert.Equal(t, original, cm.Data)

	// 何度戻しても同じ
	require.NoError(t, store.Restore(ctx, snap))
	require.NoError(t, c.Get(ctx, key, cm))
	assert.Equal(t, original, cm.Data)
}

func TestConfigMapStateStore_SnapshotRestore_Missing(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().Build()
	store := state.NewConfigMapStateStore(c, nil)
	ctx := context.Background()

	snap, err := store.Snapshot(ctx, "app")
	require.NoError(t, err)

	require.NoError(t, store.Save(ctx, "app", &state.StateData{Entries: map[string]state.StateEntry{
		"app/apps/Deployment/default/web": {ContentHash: "sha256:new"},
	}}))
	require.NoError(t, store.Restore(ctx, snap))

	err = c.Get(ctx, types.NamespacedName{Namespace: state.TazunaNamespace, Name: state.ConfigMapName("app")}, &corev1.ConfigMap{})
	assert.True(t, apierrors.IsNotFound(err), "ConfigMap created after the snapshot must be deleted, got %v", err)

	// 既に無い場合もエラーにしない
	require.NoError(t, store.Restore(ctx, snap))
}

func TestConfigMapStateStore_Restore_RefusesCanceledContext(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().Build()
	store := state.NewConfigMapStateStore(c, nil)
	ctx := context.Background()

	snap, err := store.Snapshot(ctx, "app")
	require.NoError(t, err)
	require.NoError(t, store.Save(ctx, "app", &state.StateData{Entries: map[string]state.StateEntry{}}))

	canceled, cancel := context.WithCancelCause(ctx)
	cancel(state.ErrLockLost)
	err = store.Restore(canceled, snap)
	require.Error(t, err)
	assert.ErrorIs(t, err, state.ErrLockLost)

	assert.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: state.TazunaNamespace, Name: state.ConfigMapName("app")}, &corev1.ConfigMap{}),
		"ConfigMap must not be touched after the lock is lost")
}
