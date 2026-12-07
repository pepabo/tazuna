//go:build integration

package state_test

import (
	"context"
	"errors"
	"testing"
	"time"

	crerrors "github.com/cockroachdb/errors"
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

func getLease(t *testing.T, c client.Client, manifest string) (*coordinationv1.Lease, error) {
	t.Helper()
	lease := &coordinationv1.Lease{}
	err := c.Get(context.Background(), types.NamespacedName{
		Namespace: state.TazunaNamespace,
		Name:      state.LockLeaseName(manifest),
	}, lease)
	return lease, err
}

func heldLease(manifest, holder string, renewedAt time.Time, seconds int32) *coordinationv1.Lease {
	rt := metav1.NewMicroTime(renewedAt)
	return &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: state.LockLeaseName(manifest), Namespace: state.TazunaNamespace},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       &holder,
			LeaseDurationSeconds: &seconds,
			AcquireTime:          &rt,
			RenewTime:            &rt,
		},
	}
}

func TestLocker_AcquireAndRelease(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().Build()
	l := state.NewLocker(c, nil, state.WithLockHolder("me"))

	lock, ctx, err := l.Acquire(context.Background(), []string{"b", "a", "b", ""})
	require.NoError(t, err)
	require.NoError(t, ctx.Err())

	for _, name := range []string{"a", "b"} {
		lease, err := getLease(t, c, name)
		require.NoError(t, err, "lease for %q should be created", name)
		assert.Equal(t, "me", *lease.Spec.HolderIdentity)
		assert.Equal(t, int32(60), *lease.Spec.LeaseDurationSeconds)
		assert.NotNil(t, lease.Spec.RenewTime)
	}

	require.NoError(t, lock.Release(context.Background()))
	for _, name := range []string{"a", "b"} {
		_, err := getLease(t, c, name)
		assert.True(t, apierrors.IsNotFound(err), "lease for %q should be deleted, got %v", name, err)
	}
	assert.Error(t, ctx.Err(), "context should be cancelled after release")
}

func TestLocker_HeldByOther(t *testing.T) {
	t.Parallel()
	now := time.Now()
	c := fake.NewClientBuilder().WithObjects(heldLease("app", "other", now, 60)).Build()
	l := state.NewLocker(c, nil, state.WithLockHolder("me"))

	_, _, err := l.Acquire(context.Background(), []string{"app"})
	require.Error(t, err)
	var locked *state.LockedError
	require.True(t, errors.As(err, &locked), "error should be LockedError: %v", err)
	assert.Equal(t, "app", locked.Manifest)
	assert.Equal(t, "other", locked.Holder)
	assert.Contains(t, err.Error(), "other")

	lease, err := getLease(t, c, "app")
	require.NoError(t, err)
	assert.Equal(t, "other", *lease.Spec.HolderIdentity, "lease held by other must not be touched")
}

func TestLocker_TakesOverExpiredLease(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().WithObjects(heldLease("app", "other", time.Now().Add(-2*time.Minute), 60)).Build()
	l := state.NewLocker(c, nil, state.WithLockHolder("me"))

	lock, _, err := l.Acquire(context.Background(), []string{"app"})
	require.NoError(t, err)
	defer func() { _ = lock.Release(context.Background()) }()

	lease, err := getLease(t, c, "app")
	require.NoError(t, err)
	assert.Equal(t, "me", *lease.Spec.HolderIdentity)
	assert.WithinDuration(t, time.Now(), lease.Spec.AcquireTime.Time, 10*time.Second, "acquireTime should be reset on takeover")
}

func TestLocker_ReleasesAcquiredOnPartialFailure(t *testing.T) {
	t.Parallel()
	// "a" は取れるが "b" は他者が保持している
	c := fake.NewClientBuilder().WithObjects(heldLease("b", "other", time.Now(), 60)).Build()
	l := state.NewLocker(c, nil, state.WithLockHolder("me"))

	_, _, err := l.Acquire(context.Background(), []string{"a", "b"})
	var locked *state.LockedError
	require.True(t, errors.As(err, &locked), "error should be LockedError: %v", err)
	assert.Equal(t, "b", locked.Manifest)

	_, err = getLease(t, c, "a")
	assert.True(t, apierrors.IsNotFound(err), "lease acquired before the failure should be released, got %v", err)
}

func TestLocker_ReleaseDoesNotDeleteOthersLease(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().Build()
	l := state.NewLocker(c, nil, state.WithLockHolder("me"), state.WithLockDuration(time.Hour))

	lock, _, err := l.Acquire(context.Background(), []string{"app"})
	require.NoError(t, err)

	// 期限切れとみなした他者に奪われた状況を作る
	lease, err := getLease(t, c, "app")
	require.NoError(t, err)
	other := "other"
	lease.Spec.HolderIdentity = &other
	require.NoError(t, c.Update(context.Background(), lease))

	require.NoError(t, lock.Release(context.Background()))
	lease, err = getLease(t, c, "app")
	require.NoError(t, err, "lease taken over by other must remain")
	assert.Equal(t, "other", *lease.Spec.HolderIdentity)
}

func TestLocker_RenewsLease(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().Build()
	l := state.NewLocker(c, nil, state.WithLockHolder("me"), state.WithLockDuration(300*time.Millisecond))

	lock, ctx, err := l.Acquire(context.Background(), []string{"app"})
	require.NoError(t, err)
	defer func() { _ = lock.Release(context.Background()) }()

	first, err := getLease(t, c, "app")
	require.NoError(t, err)
	firstRenew := first.Spec.RenewTime.Time

	require.Eventually(t, func() bool {
		lease, err := getLease(t, c, "app")
		return err == nil && lease.Spec.RenewTime.After(firstRenew)
	}, 3*time.Second, 20*time.Millisecond, "renewTime should advance")
	assert.NoError(t, ctx.Err(), "context should stay alive while the lock is renewed")
}

func TestLocker_CancelsContextWhenLockIsLost(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().Build()
	l := state.NewLocker(c, nil, state.WithLockHolder("me"), state.WithLockDuration(300*time.Millisecond))

	lock, ctx, err := l.Acquire(context.Background(), []string{"app"})
	require.NoError(t, err)
	defer func() { _ = lock.Release(context.Background()) }()

	lease, err := getLease(t, c, "app")
	require.NoError(t, err)
	other := "other"
	lease.Spec.HolderIdentity = &other
	require.NoError(t, c.Update(context.Background(), lease))

	select {
	case <-ctx.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("context should be cancelled after the lock is taken over")
	}
	assert.ErrorIs(t, context.Cause(ctx), state.ErrLockLost)
	// runner は cockroachdb/errors で判定するので、そちらからも辿れること
	assert.True(t, crerrors.Is(crerrors.Wrap(context.Cause(ctx), "wrapped"), state.ErrLockLost))

	// ロックを失った context では state を保存しない
	store := state.NewConfigMapStateStore(c, nil)
	err = store.Save(ctx, "app", &state.StateData{Entries: map[string]state.StateEntry{}})
	assert.ErrorIs(t, err, state.ErrLockLost)
}

func TestLocker_NoManifests(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().Build()
	l := state.NewLocker(c, nil)

	lock, ctx, err := l.Acquire(context.Background(), nil)
	require.NoError(t, err)
	require.NoError(t, ctx.Err())
	require.NoError(t, lock.Release(context.Background()))

	leases := &coordinationv1.LeaseList{}
	require.NoError(t, c.List(context.Background(), leases))
	assert.Empty(t, leases.Items)
}
