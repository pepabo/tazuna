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
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

const (
	hashKeyTestManifest = "with-secret"
	hashKeySecretKey    = hashKeyTestManifest + "//Secret/default/db"
	hashKeyConfigKey    = hashKeyTestManifest + "//ConfigMap/default/app"
	hashKeyRemovedKey   = hashKeyTestManifest + "//Secret/default/old"
)

const hashKeyTestSecret = `apiVersion: v1
kind: Secret
metadata:
  name: db
  namespace: default
stringData:
  password: "1234"
`

const hashKeyTestConfigMap = `apiVersion: v1
kind: ConfigMap
metadata:
  name: app
  namespace: default
data:
  mode: production
`

// writeSecretKustomize は Secret と ConfigMap を 1 件ずつ持つ kustomize ディレクトリと
// tazuna.yaml を一時ディレクトリに作り、tazuna.yaml のパスを返す。
func writeSecretKustomize(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	kdir := filepath.Join(dir, "kustomize")
	require.NoError(t, os.MkdirAll(kdir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(kdir, "secret.yaml"), []byte(hashKeyTestSecret), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(kdir, "configmap.yaml"), []byte(hashKeyTestConfigMap), 0o644))
	require.NoError(t, os.WriteFile(filepath.Join(kdir, "kustomization.yaml"),
		[]byte("resources:\n  - secret.yaml\n  - configmap.yaml\n"), 0o644))
	path := filepath.Join(dir, "tazuna.yaml")
	require.NoError(t, os.WriteFile(path, []byte("apiVersion: tazuna.pepabo.com/v1\nkind: Tazuna\n"), 0o644))
	return path
}

// secretTazuna は tazunaYAMLPath からの相対パスで kustomize を参照する v1.Tazuna を返す
// (StateDiff / StateDrift 用。ApplyToCluster にはパスを変換した写しを渡す)。
func secretTazuna() v1.Tazuna {
	return v1.Tazuna{Spec: v1.TazunaSpec{Manifests: []v1.Manifest{{
		Name: hashKeyTestManifest,
		Type: v1.ManifestTypeKustomize,
		Path: "kustomize",
	}}}}
}

func applySecretTazuna(t *testing.T, c client.Client, path string, opts ...runner.RunnerOption) {
	t.Helper()
	r := runner.NewTazunaRunner(discardLogger(), c, nil, opts...)
	tz := secretTazuna()
	r.ConvertManifestPathFromCwd(filepath.Dir(path), &tz)
	require.NoError(t, r.ApplyToCluster(context.Background(), tz))
}

func getState(t *testing.T, c client.Client) *state.StateData {
	t.Helper()
	data, err := state.NewConfigMapStateStore(c, nil).Get(context.Background(), hashKeyTestManifest)
	require.NoError(t, err)
	return data
}

func loadHasher(t *testing.T, c client.Client) *state.Hasher {
	t.Helper()
	key, found, err := state.LoadHashKey(context.Background(), c, nil, false)
	require.NoError(t, err)
	require.True(t, found, "apply must create the state hash key Secret")
	h, err := state.NewHasher(key)
	require.NoError(t, err)
	return h
}

func parseObject(t *testing.T, doc string) *unstructured.Unstructured {
	t.Helper()
	u := &unstructured.Unstructured{}
	require.NoError(t, yaml.Unmarshal([]byte(doc), &u.Object))
	return u
}

func isPlainHex(s string) bool {
	if len(s) != 64 {
		return false
	}
	return strings.Trim(s, "0123456789abcdef") == ""
}

// TestApply_SecretHashesAreKeyed は、apply が鍵の Secret を作り、Secret のエントリだけを
// 鍵付きハッシュにすること、Secret 以外は従来の SHA-256 のままであることを確認する。
func TestApply_SecretHashesAreKeyed(t *testing.T) {
	t.Parallel()
	c := newDriftFakeClient()
	path := writeSecretKustomize(t)

	applySecretTazuna(t, c, path)

	h := loadHasher(t, c)
	data := getState(t, c)
	secret := data.Entries[hashKeySecretKey]
	assert.True(t, h.IsCurrent(secret.ContentHash), secret.ContentHash)
	assert.True(t, h.IsCurrent(secret.LiveHash), secret.LiveHash)

	// 無塩の SHA-256 は state に残らない
	plain, err := state.ComputeContentHash(parseObject(t, hashKeyTestSecret))
	require.NoError(t, err)
	assert.NotContains(t, secret.ContentHash, plain)

	config := data.Entries[hashKeyConfigKey]
	wantConfig, err := state.ComputeContentHash(parseObject(t, hashKeyTestConfigMap))
	require.NoError(t, err)
	assert.Equal(t, wantConfig, config.ContentHash)
	assert.True(t, isPlainHex(config.LiveHash), config.LiveHash)
}

// TestApplySync_MigratesLegacySecretHashes は、鍵を入れる前の tazuna が保存した無塩の
// Secret のハッシュが、apply --sync で一度だけ再適用されて鍵付きに書き換わり、
// manifest から消えた Secret の無塩ハッシュも消えることを確認する。
func TestApplySync_MigratesLegacySecretHashes(t *testing.T) {
	t.Parallel()
	c := newDriftFakeClient()
	path := writeSecretKustomize(t)
	ctx := context.Background()

	// 旧形式の state を置く (Secret も ConfigMap も無塩の SHA-256)
	legacySecret, err := state.ComputeContentHash(parseObject(t, hashKeyTestSecret))
	require.NoError(t, err)
	legacyConfig, err := state.ComputeContentHash(parseObject(t, hashKeyTestConfigMap))
	require.NoError(t, err)
	require.NoError(t, state.NewConfigMapStateStore(c, nil).Save(ctx, hashKeyTestManifest, &state.StateData{
		Entries: map[string]state.StateEntry{
			hashKeySecretKey:  {ContentHash: legacySecret, LiveHash: legacySecret},
			hashKeyConfigKey:  {ContentHash: legacyConfig},
			hashKeyRemovedKey: {ContentHash: legacySecret, LiveHash: legacySecret},
		},
	}))

	// state diff (鍵なし): Secret だけが modified、鍵の Secret は作らない
	r := runner.NewTazunaRunner(discardLogger(), c, nil)
	var buf bytes.Buffer
	hasDiff, err := r.StateDiff(ctx, secretTazuna(), path, &buf)
	require.NoError(t, err)
	assert.True(t, hasDiff)
	assert.Contains(t, buf.String(), "Secret/default/db")
	assert.NotContains(t, buf.String(), "ConfigMap/default/app")
	err = c.Get(ctx, types.NamespacedName{Namespace: state.TazunaNamespace, Name: state.HashKeySecretName}, &corev1.Secret{})
	assert.True(t, apierrors.IsNotFound(err), "state diff must not create the hash key: %v", err)

	applySecretTazuna(t, c, path, runner.WithApplyOptions(runner.ApplyOptions{Sync: true}))

	h := loadHasher(t, c)
	data := getState(t, c)
	assert.True(t, h.IsCurrent(data.Entries[hashKeySecretKey].ContentHash))
	assert.True(t, h.IsCurrent(data.Entries[hashKeySecretKey].LiveHash))
	// ConfigMap は再適用されないのでそのまま
	assert.Equal(t, state.StateEntry{ContentHash: legacyConfig}, data.Entries[hashKeyConfigKey])
	// manifest から消えた Secret はエントリを残し (prune 用)、無塩ハッシュは消す
	removed, ok := data.Entries[hashKeyRemovedKey]
	require.True(t, ok)
	assert.Equal(t, state.StateEntry{}, removed)

	// 書き換えた後は差分なし (removed だけが残る)
	buf.Reset()
	_, err = runner.NewTazunaRunner(discardLogger(), c, nil).StateDiff(ctx, secretTazuna(), path, &buf)
	require.NoError(t, err)
	assert.NotContains(t, buf.String(), "Secret/default/db")
}

// TestStateDrift_SecretKeyedHash は、Secret の値を手で変えると drift になり、
// 旧形式の (鍵なしの) LiveHash は drift と誤検知しないことを確認する。
func TestStateDrift_SecretKeyedHash(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("no drift right after apply", func(t *testing.T) {
		t.Parallel()
		c := newDriftFakeClient()
		path := writeSecretKustomize(t)
		applySecretTazuna(t, c, path)

		hasDrift, out := runStateDrift(t, c, secretTazuna())
		assert.False(t, hasDrift, out)
	})

	t.Run("changed value is drift", func(t *testing.T) {
		t.Parallel()
		c := newDriftFakeClient()
		path := writeSecretKustomize(t)
		applySecretTazuna(t, c, path)

		secret := &corev1.Secret{}
		require.NoError(t, c.Get(ctx, types.NamespacedName{Namespace: "default", Name: "db"}, secret))
		// fake client は stringData を data に変換しないので、tazuna が所有する stringData を書き換える
		secret.StringData = map[string]string{"password": "changed"}
		require.NoError(t, c.Update(ctx, secret))

		hasDrift, out := runStateDrift(t, c, secretTazuna())
		assert.True(t, hasDrift, out)
		assert.Contains(t, out, "Secret/default/db")
		assert.NotContains(t, out, "changed")
	})

	t.Run("legacy unkeyed baseline is not drift", func(t *testing.T) {
		t.Parallel()
		c := newDriftFakeClient()
		path := writeSecretKustomize(t)
		applySecretTazuna(t, c, path)

		// 鍵を入れる前の tazuna が保存した LiveHash (無塩の SHA-256) に置き換える
		store := state.NewConfigMapStateStore(c, nil)
		data := getState(t, c)
		entry := data.Entries[hashKeySecretKey]
		entry.LiveHash = strings.Repeat("a", 64)
		data.Entries[hashKeySecretKey] = entry
		require.NoError(t, store.Save(ctx, hashKeyTestManifest, data))

		hasDrift, out := runStateDrift(t, c, secretTazuna())
		assert.False(t, hasDrift, out)
	})

	t.Run("hash key recreated is not drift", func(t *testing.T) {
		t.Parallel()
		c := newDriftFakeClient()
		path := writeSecretKustomize(t)
		applySecretTazuna(t, c, path)

		// 鍵の Secret を消す: drift は一時鍵で比べるが、誤検知しない
		require.NoError(t, c.Delete(ctx, &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: state.TazunaNamespace, Name: state.HashKeySecretName},
		}))
		hasDrift, out := runStateDrift(t, c, secretTazuna())
		assert.False(t, hasDrift, out)
	})
}
