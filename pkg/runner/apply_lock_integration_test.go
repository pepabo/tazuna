//go:build integration

package runner

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/manager"
	"github.com/pepabo/tazuna/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func leaseHeldBy(manifest, holder string) *coordinationv1.Lease {
	now := metav1.NewMicroTime(time.Now())
	seconds := int32(60)
	return &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: state.LockLeaseName(manifest), Namespace: state.TazunaNamespace},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       &holder,
			LeaseDurationSeconds: &seconds,
			AcquireTime:          &now,
			RenewTime:            &now,
		},
	}
}

func getStateLease(c client.Client, manifest string) (*coordinationv1.Lease, error) {
	lease := &coordinationv1.Lease{}
	err := c.Get(context.Background(), types.NamespacedName{Namespace: state.TazunaNamespace, Name: state.LockLeaseName(manifest)}, lease)
	return lease, err
}

// TestApplyToCluster_LockedByOther は、同じ manifest の state ロックを他の apply が
// 保持しているとき、どの manifest も適用せずに失敗することを検証する。
func TestApplyToCluster_LockedByOther(t *testing.T) {
	t.Parallel()

	for _, opts := range []ApplyOptions{{}, {Sync: true}, {Sync: true, Atomic: true}} {
		var applied int32
		mgr := &fakeDAGManager{onApply: func(string) error {
			atomic.AddInt32(&applied, 1)
			return nil
		}}
		managers := map[string]manager.Manager{string(v1.ManifestTypeKustomize): mgr}

		c := fake.NewClientBuilder().WithObjects(leaseHeldBy("b", "other-apply")).Build()
		r := NewTazunaRunner(discardLoggerForDAG(), c, nil, WithManagersOverride(managers), WithApplyOptions(opts))
		tazuna := v1.Tazuna{Spec: v1.TazunaSpec{Manifests: []v1.Manifest{
			{Name: "a", Type: v1.ManifestTypeKustomize},
			{Name: "b", Type: v1.ManifestTypeKustomize},
		}}}

		err := r.ApplyToCluster(context.Background(), tazuna)
		var locked *state.LockedError
		require.True(t, errors.As(err, &locked), "opts=%+v: error should be LockedError: %v", opts, err)
		assert.Equal(t, "b", locked.Manifest)
		assert.Equal(t, "other-apply", locked.Holder)
		assert.Zero(t, atomic.LoadInt32(&applied), "opts=%+v: no manifest should be applied", opts)

		_, err = getStateLease(c, "a")
		assert.True(t, apierrors.IsNotFound(err), "opts=%+v: lease for a should be released, got %v", opts, err)
		lease, err := getStateLease(c, "b")
		require.NoError(t, err)
		assert.Equal(t, "other-apply", *lease.Spec.HolderIdentity, "opts=%+v: other's lease must remain", opts)
	}
}

// TestApplyToCluster_HoldsLockDuringApply は、apply 中は state ロックを保持し、
// 完了後に解放することを検証する。
func TestApplyToCluster_HoldsLockDuringApply(t *testing.T) {
	t.Parallel()

	c := fake.NewClientBuilder().Build()
	holders := make(map[string]string)
	mgr := &fakeDAGManager{onApply: func(name string) error {
		lease, err := getStateLease(c, name)
		if err != nil {
			return err
		}
		holders[name] = *lease.Spec.HolderIdentity
		return nil
	}}
	managers := map[string]manager.Manager{string(v1.ManifestTypeKustomize): mgr}
	r := NewTazunaRunner(discardLoggerForDAG(), c, nil, WithManagersOverride(managers))
	tazuna := v1.Tazuna{Spec: v1.TazunaSpec{Manifests: []v1.Manifest{
		{Name: "a", Type: v1.ManifestTypeKustomize},
	}}}

	require.NoError(t, r.ApplyToCluster(context.Background(), tazuna))
	assert.NotEmpty(t, holders["a"], "lease should be held while applying")

	leases := &coordinationv1.LeaseList{}
	require.NoError(t, c.List(context.Background(), leases))
	assert.Empty(t, leases.Items, "lease should be released after apply")
}

// TestApplyToCluster_ReleasesLockOnFailure は、apply が失敗してもロックを解放することを検証する。
func TestApplyToCluster_ReleasesLockOnFailure(t *testing.T) {
	t.Parallel()

	c := fake.NewClientBuilder().Build()
	mgr := &fakeDAGManager{onApply: func(string) error { return errors.New("boom") }}
	managers := map[string]manager.Manager{string(v1.ManifestTypeKustomize): mgr}
	r := NewTazunaRunner(discardLoggerForDAG(), c, nil, WithManagersOverride(managers))
	tazuna := v1.Tazuna{Spec: v1.TazunaSpec{Manifests: []v1.Manifest{
		{Name: "a", Type: v1.ManifestTypeKustomize},
	}}}

	require.Error(t, r.ApplyToCluster(context.Background(), tazuna))
	_, err := getStateLease(c, "a")
	assert.True(t, apierrors.IsNotFound(err), "lease should be released after a failed apply, got %v", err)
}

// TestApplyToCluster_DoesNotLockTagFilteredManifests は、--tags で除外される manifest の
// ロックは取らない (他の apply が保持していても妨げない) ことを検証する。
func TestApplyToCluster_DoesNotLockTagFilteredManifests(t *testing.T) {
	t.Parallel()

	var applied int32
	mgr := &fakeDAGManager{onApply: func(string) error {
		atomic.AddInt32(&applied, 1)
		return nil
	}}
	managers := map[string]manager.Manager{string(v1.ManifestTypeKustomize): mgr}
	c := fake.NewClientBuilder().WithObjects(leaseHeldBy("excluded", "other-apply")).Build()
	r := NewTazunaRunner(discardLoggerForDAG(), c, nil, WithManagersOverride(managers), WithTags([]string{"web"}))
	tazuna := v1.Tazuna{Spec: v1.TazunaSpec{Manifests: []v1.Manifest{
		{Name: "included", Type: v1.ManifestTypeKustomize, Tags: []string{"web"}},
		{Name: "excluded", Type: v1.ManifestTypeKustomize, Tags: []string{"db"}},
	}}}

	require.NoError(t, r.ApplyToCluster(context.Background(), tazuna))
	assert.Equal(t, int32(1), atomic.LoadInt32(&applied))
}
