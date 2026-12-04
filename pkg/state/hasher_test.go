package state_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"

	"github.com/pepabo/tazuna/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func testHasher(t *testing.T, b byte) *state.Hasher {
	t.Helper()
	h, err := state.NewHasher(bytes.Repeat([]byte{b}, state.HashKeyBytes))
	require.NoError(t, err)
	return h
}

func newSecretObject(password string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": "db", "namespace": "default"},
		"stringData": map[string]any{"password": password},
	}}
}

func TestNewHasher_RejectsShortKey(t *testing.T) {
	_, err := state.NewHasher(make([]byte, state.HashKeyBytes-1))
	assert.Error(t, err)
}

func TestHasher_ContentHash_SecretIsKeyed(t *testing.T) {
	h := testHasher(t, 1)
	obj := newSecretObject("1234")

	got, err := h.ContentHash(obj)
	require.NoError(t, err)
	assert.True(t, strings.HasPrefix(got, "hmac-sha256:"), got)
	assert.True(t, h.IsCurrent(got))

	// 無塩の SHA-256 (旧形式) とは一致せず、それを含みもしない
	plain, err := state.ComputeContentHash(obj)
	require.NoError(t, err)
	assert.NotEqual(t, plain, got)
	assert.NotContains(t, got, plain)

	// 値を総当たりしても、鍵なしでは照合できない: 正規化したバイト列の SHA-256 とも一致しない
	raw, err := json.Marshal(obj.Object)
	require.NoError(t, err)
	sum := sha256.Sum256(raw)
	assert.NotContains(t, got, hex.EncodeToString(sum[:]))

	// 決定的で、値が変われば変わる
	again, err := h.ContentHash(newSecretObject("1234"))
	require.NoError(t, err)
	assert.Equal(t, got, again)
	changed, err := h.ContentHash(newSecretObject("1235"))
	require.NoError(t, err)
	assert.NotEqual(t, got, changed)
}

func TestHasher_ContentHash_DifferentKeys(t *testing.T) {
	h1, h2 := testHasher(t, 1), testHasher(t, 2)
	obj := newSecretObject("1234")

	a, err := h1.ContentHash(obj)
	require.NoError(t, err)
	b, err := h2.ContentHash(obj)
	require.NoError(t, err)
	assert.NotEqual(t, a, b)
	assert.False(t, h2.IsCurrent(a))
	assert.False(t, h1.IsCurrent(b))
}

func TestHasher_NonSecretIsUnchanged(t *testing.T) {
	h := testHasher(t, 1)
	for _, obj := range []*unstructured.Unstructured{
		{Object: map[string]any{
			"apiVersion": "v1", "kind": "ConfigMap",
			"metadata": map[string]any{"name": "c"}, "data": map[string]any{"k": "v"},
		}},
		// group 付きの Secret (CRD) は対象外
		{Object: map[string]any{
			"apiVersion": "example.com/v1", "kind": "Secret",
			"metadata": map[string]any{"name": "s"}, "spec": map[string]any{"k": "v"},
		}},
	} {
		got, err := h.ContentHash(obj)
		require.NoError(t, err)
		want, err := state.ComputeContentHash(obj)
		require.NoError(t, err)
		assert.Equal(t, want, got)

		gotLive, err := h.ManagedFieldsHash(obj, "tazuna")
		require.NoError(t, err)
		wantLive, err := state.ComputeManagedFieldsHash(obj, "tazuna")
		require.NoError(t, err)
		assert.Equal(t, wantLive, gotLive)
	}
}

func TestHasher_ManagedFieldsHash_SecretIsKeyed(t *testing.T) {
	h := testHasher(t, 1)
	obj := newSecretObject("1234")
	got, err := h.ManagedFieldsHash(obj, "tazuna")
	require.NoError(t, err)
	assert.True(t, h.IsCurrent(got))
	plain, err := state.ComputeManagedFieldsHash(obj, "tazuna")
	require.NoError(t, err)
	assert.NotEqual(t, plain, got)
}

func TestHasher_IsCurrent(t *testing.T) {
	h := testHasher(t, 1)
	assert.False(t, h.IsCurrent(""))
	assert.False(t, h.IsCurrent(strings.Repeat("a", 64)))
	assert.False(t, h.IsCurrent("hmac-sha256:"))
}

func TestHasher_ScrubForeignSecretHashes(t *testing.T) {
	h := testHasher(t, 1)
	other := testHasher(t, 2)
	current, err := h.ContentHash(newSecretObject("x"))
	require.NoError(t, err)
	foreign, err := other.ContentHash(newSecretObject("x"))
	require.NoError(t, err)
	legacy := strings.Repeat("a", 64)

	entries := map[string]state.StateEntry{
		"m//Secret/default/current":   {ContentHash: current, LiveHash: current},
		"m//Secret/default/legacy":    {ContentHash: legacy, LiveHash: legacy},
		"m//Secret/default/foreign":   {ContentHash: foreign, LiveHash: ""},
		"m//ConfigMap/default/config": {ContentHash: legacy, LiveHash: legacy},
		"not-a-state-key":             {ContentHash: legacy},
	}
	h.ScrubForeignSecretHashes(entries)

	assert.Equal(t, state.StateEntry{ContentHash: current, LiveHash: current}, entries["m//Secret/default/current"])
	assert.Equal(t, state.StateEntry{}, entries["m//Secret/default/legacy"])
	assert.Equal(t, state.StateEntry{}, entries["m//Secret/default/foreign"])
	// Secret 以外は触らない
	assert.Equal(t, state.StateEntry{ContentHash: legacy, LiveHash: legacy}, entries["m//ConfigMap/default/config"])
	assert.Equal(t, state.StateEntry{ContentHash: legacy}, entries["not-a-state-key"])
	assert.Len(t, entries, 5)
}

func TestIsSecretStateKey(t *testing.T) {
	assert.True(t, state.IsSecretStateKey("m//Secret/default/db"))
	assert.False(t, state.IsSecretStateKey("m/example.com/Secret/default/db"))
	assert.False(t, state.IsSecretStateKey("m//ConfigMap/default/db"))
	assert.False(t, state.IsSecretStateKey("garbage"))
}
