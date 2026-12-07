//go:build integration

package state_test

import (
	"bytes"
	"context"
	"testing"

	"github.com/pepabo/tazuna/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func hashKeySecret(key []byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: state.TazunaNamespace, Name: state.HashKeySecretName},
		Data:       map[string][]byte{"key": key},
	}
}

func TestLoadHashKey_CreatesWhenMissing(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()

	key, found, err := state.LoadHashKey(ctx, c, nil, true)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Len(t, key, state.HashKeyBytes)
	assert.NotEqual(t, make([]byte, state.HashKeyBytes), key)

	// namespace と Secret ができていて、読み直すと同じ鍵が返る
	require.NoError(t, c.Get(ctx, client.ObjectKey{Name: state.TazunaNamespace}, &corev1.Namespace{}))
	again, found, err := state.LoadHashKey(ctx, c, nil, true)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, key, again)
}

func TestLoadHashKey_ReadOnlyDoesNotCreate(t *testing.T) {
	ctx := context.Background()
	c := fake.NewClientBuilder().Build()

	key, found, err := state.LoadHashKey(ctx, c, nil, false)
	require.NoError(t, err)
	assert.False(t, found)
	assert.Nil(t, key)
	err = c.Get(ctx, client.ObjectKey{Namespace: state.TazunaNamespace, Name: state.HashKeySecretName}, &corev1.Secret{})
	assert.True(t, apierrors.IsNotFound(err), "read-only load must not create the Secret: %v", err)
}

func TestLoadHashKey_ReadsExisting(t *testing.T) {
	want := bytes.Repeat([]byte{7}, state.HashKeyBytes)
	c := fake.NewClientBuilder().WithObjects(hashKeySecret(want)).Build()
	for _, create := range []bool{true, false} {
		key, found, err := state.LoadHashKey(context.Background(), c, nil, create)
		require.NoError(t, err)
		assert.True(t, found)
		assert.Equal(t, want, key)
	}
}

func TestLoadHashKey_RejectsShortKey(t *testing.T) {
	c := fake.NewClientBuilder().WithObjects(hashKeySecret([]byte("short"))).Build()
	_, _, err := state.LoadHashKey(context.Background(), c, nil, true)
	assert.Error(t, err)
}

// TestLoadHashKey_CreateRace は、作成が別の apply との競合で AlreadyExists になったとき、
// 勝った側の鍵を読み直して使うことを確認する。
func TestLoadHashKey_CreateRace(t *testing.T) {
	ctx := context.Background()
	winner := bytes.Repeat([]byte{9}, state.HashKeyBytes)
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Create: func(ctx context.Context, cl client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if s, ok := obj.(*corev1.Secret); ok && s.Name == state.HashKeySecretName {
				// 別の apply が先に作った
				if err := cl.Create(ctx, hashKeySecret(winner)); err != nil {
					return err
				}
				return apierrors.NewAlreadyExists(schema.GroupResource{Resource: "secrets"}, s.Name)
			}
			return cl.Create(ctx, obj, opts...)
		},
	}).Build()

	key, found, err := state.LoadHashKey(ctx, c, nil, true)
	require.NoError(t, err)
	assert.True(t, found)
	assert.Equal(t, winner, key)
}

func TestLoadHashKey_GetErrorIsReturned(t *testing.T) {
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, cl client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			if _, ok := obj.(*corev1.Secret); ok {
				return apierrors.NewForbidden(schema.GroupResource{Resource: "secrets"}, key.Name, nil)
			}
			return cl.Get(ctx, key, obj, opts...)
		},
	}).Build()
	_, _, err := state.LoadHashKey(context.Background(), c, nil, true)
	require.Error(t, err)
	assert.True(t, apierrors.IsForbidden(err))
}
