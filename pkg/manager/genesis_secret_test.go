package manager_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/genesissecret"
	"github.com/pepabo/tazuna/pkg/manager"
	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type fakeUnitSecretProvider struct {
	m map[string]string
}

func (f *fakeUnitSecretProvider) Fetch(_ context.Context, _ v1.GenesisSecretGenerate) (map[string]string, error) {
	return f.m, nil
}

var _ genesissecret.SecretProvider = &fakeUnitSecretProvider{}

// TestGenesisSecret_Build_MultipleOutputs は Build が outputs[0] だけでなく
// 全 kubernetesSecret outputs を render することを確認する。--sync モードは
// Render (Build と同じ YAML 経由) の結果を直接適用するため、2 個目以降の output が失われると
// 通常 apply と適用結果が変わってしまう。
func TestGenesisSecret_Build_MultipleOutputs(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "genesis_secret.yaml")
	err := os.WriteFile(path, []byte(`
spec:
  secrets:
    - uri: op://example.1password.com/vault/item
      items:
        password:
          mapTo: PASSWORD
  outputs:
    - stdout: {}
    - kubernetesSecret:
        namespace: default
        name: first-secret
    - kubernetesSecret:
        namespace: other
        name: second-secret
`), 0o644)
	assert.NoError(t, err)

	registry := genesissecret.NewProviderRegistry()
	err = registry.Register(v1.DefaultOnePasswordProviderName, &fakeUnitSecretProvider{
		m: map[string]string{"PASSWORD": "s3cret"},
	})
	assert.NoError(t, err)

	client := fake.NewFakeClient()
	g := manager.NewGenesisSecret(client, registry).WithStdout(io.Discard)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	out, err := g.Build(context.Background(), logger, v1.Manifest{Path: path})
	assert.NoError(t, err)
	assert.Contains(t, out, "first-secret")
	assert.Contains(t, out, "second-secret")

	// multi-document YAML として両方のドキュメントが含まれること
	assert.Equal(t, 2, strings.Count(out, "kind: Secret"))

	// Apply でも両方の Secret が作成されること (Build との整合性)
	_, err = g.Apply(context.Background(), logger, v1.Manifest{Path: path})
	assert.NoError(t, err)
	for _, key := range []types.NamespacedName{
		{Namespace: "default", Name: "first-secret"},
		{Namespace: "other", Name: "second-secret"},
	} {
		secret := corev1.Secret{}
		assert.NoError(t, client.Get(context.Background(), key, &secret), "secret %s should exist", key)
		assert.Equal(t, "s3cret", string(secret.Data["PASSWORD"]))
	}
}

// TestGenesisSecret_Apply_StaticMergedWithProvider は spec.static が Provider
// から取得した items とマージされ、かつキーが衝突した場合は static が優先される
// ことを確認する。
func TestGenesisSecret_Apply_StaticMergedWithProvider(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "genesis_secret.yaml")
	err := os.WriteFile(path, []byte(`
spec:
  secrets:
    - uri: op://example.1password.com/vault/item
      items:
        private key:
          mapTo: sshPrivateKey
        type:
          mapTo: type
  static:
    url: git@example.com:example/example.git
    type: git
  outputs:
    - kubernetesSecret:
        namespace: argocd
        name: repo-secret
`), 0o644)
	assert.NoError(t, err)

	registry := genesissecret.NewProviderRegistry()
	err = registry.Register(v1.DefaultOnePasswordProviderName, &fakeUnitSecretProvider{
		m: map[string]string{"sshPrivateKey": "-----BEGIN...", "type": "from-provider"},
	})
	assert.NoError(t, err)

	client := fake.NewFakeClient()
	g := manager.NewGenesisSecret(client, registry).WithStdout(io.Discard)
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))

	_, err = g.Apply(context.Background(), logger, v1.Manifest{Path: path})
	assert.NoError(t, err)

	secret := corev1.Secret{}
	assert.NoError(t, client.Get(context.Background(), types.NamespacedName{Namespace: "argocd", Name: "repo-secret"}, &secret))
	assert.Equal(t, "-----BEGIN...", string(secret.Data["sshPrivateKey"]))
	assert.Equal(t, "git@example.com:example/example.git", string(secret.Data["url"]))
	// static の値が provider から取得した同名キーより優先される
	assert.Equal(t, "git", string(secret.Data["type"]))
}

// TestGenesisSecret_Build_StdoutOnly は stdout 出力のみの場合に Build が
// 空文字を返す (state entries が 0 になる) ことを確認する。
func TestGenesisSecret_Build_StdoutOnly(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "genesis_secret.yaml")
	err := os.WriteFile(path, []byte(`
spec:
  secrets:
    - uri: op://example.1password.com/vault/item
      items:
        password:
          mapTo: PASSWORD
  outputs:
    - stdout: {}
`), 0o644)
	assert.NoError(t, err)

	registry := genesissecret.NewProviderRegistry()
	err = registry.Register(v1.DefaultOnePasswordProviderName, &fakeUnitSecretProvider{
		m: map[string]string{"PASSWORD": "s3cret"},
	})
	assert.NoError(t, err)

	g := manager.NewGenesisSecret(fake.NewFakeClient(), registry).WithStdout(io.Discard)
	out, err := g.Build(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), v1.Manifest{Path: path})
	assert.NoError(t, err)
	assert.Empty(t, out)
}

// TestGenesisSecret_Apply_RemovesDeletedKeys は GenesisSecret から消したキーが
// Apply 後の Secret からも消えることを確認する。StringData だけを設定すると
// 既存の data にマージされ、消したキーが残り続けてしまう。
func TestGenesisSecret_Apply_RemovesDeletedKeys(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "genesis_secret.yaml")
	err := os.WriteFile(path, []byte(`
spec:
  secrets:
    - uri: op://example.1password.com/vault/item
      items:
        password:
          mapTo: PASSWORD
  outputs:
    - kubernetesSecret:
        namespace: default
        name: app-secret
`), 0o644)
	assert.NoError(t, err)

	registry := genesissecret.NewProviderRegistry()
	err = registry.Register(v1.DefaultOnePasswordProviderName, &fakeUnitSecretProvider{
		m: map[string]string{"PASSWORD": "new"},
	})
	assert.NoError(t, err)

	// 以前の Apply で書かれた Secret。OLD_KEY は GenesisSecret から消したキー。
	existing := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "app-secret"},
		Data: map[string][]byte{
			"PASSWORD": []byte("old"),
			"OLD_KEY":  []byte("stale"),
		},
	}
	client := fake.NewClientBuilder().WithObjects(existing).Build()
	g := manager.NewGenesisSecret(client, registry).WithStdout(io.Discard)

	_, err = g.Apply(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), v1.Manifest{Path: path})
	assert.NoError(t, err)

	secret := corev1.Secret{}
	assert.NoError(t, client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "app-secret"}, &secret))
	assert.Equal(t, map[string][]byte{"PASSWORD": []byte("new")}, secret.Data)
	assert.Empty(t, secret.StringData)
}

// TestGenesisSecret_RejectsUnknownFields は GenesisSecret YAML を strict に
// パースし、未知フィールド (削除した outputs[].kubernetesSecret.context や typo) を
// エラーにすることを確認する。黙って無視すると、current-context 以外に書いた
// つもりの Secret が current-context に書かれてしまう。
func TestGenesisSecret_RejectsUnknownFields(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		yaml string
	}{
		{
			name: "removed context field",
			yaml: `
spec:
  outputs:
    - kubernetesSecret:
        context: prod
        namespace: default
        name: app-secret
`,
		},
		{
			name: "typo in spec",
			yaml: `
spec:
  statc:
    url: https://example.com
  outputs:
    - kubernetesSecret:
        namespace: default
        name: app-secret
`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()

			path := filepath.Join(t.TempDir(), "genesis_secret.yaml")
			assert.NoError(t, os.WriteFile(path, []byte(tt.yaml), 0o644))

			registry := genesissecret.NewProviderRegistry()
			assert.NoError(t, registry.Register(v1.DefaultOnePasswordProviderName, &fakeUnitSecretProvider{}))
			client := fake.NewFakeClient()
			g := manager.NewGenesisSecret(client, registry).WithStdout(io.Discard)
			logger := slog.New(slog.NewTextHandler(io.Discard, nil))
			m := v1.Manifest{Path: path}

			_, err := g.Apply(context.Background(), logger, m)
			assert.ErrorContains(t, err, "unknown field")
			_, err = g.Build(context.Background(), logger, m)
			assert.ErrorContains(t, err, "unknown field")
			_, err = g.DestroyTargets(context.Background(), logger, m)
			assert.ErrorContains(t, err, "unknown field")

			// エラーで止まり、Secret は作られていないこと
			secret := corev1.Secret{}
			err = client.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "app-secret"}, &secret)
			assert.True(t, apierrors.IsNotFound(err))
		})
	}
}

// TestGenesisSecret_AcceptsKubernetesStyleHeader は apiVersion / kind / metadata を
// 書いた GenesisSecret YAML を strict パースでも受け付けることを確認する。
func TestGenesisSecret_AcceptsKubernetesStyleHeader(t *testing.T) {
	t.Parallel()

	registry := genesissecret.NewProviderRegistry()
	assert.NoError(t, registry.Register(v1.DefaultOnePasswordProviderName, &fakeUnitSecretProvider{
		m: map[string]string{"accessKeyID": "x"},
	}))
	g := manager.NewGenesisSecret(fake.NewFakeClient(), registry).WithStdout(io.Discard)

	path := filepath.Join(t.TempDir(), "genesis_secret.yaml")
	assert.NoError(t, os.WriteFile(path, []byte(`
apiVersion: tazuna.pepabo.com/v1
kind: GenesisSecret
metadata:
  name: test-secret
  namespace: default
spec:
  outputs:
    - kubernetesSecret:
        namespace: default
        name: app-secret
`), 0o644))

	_, err := g.Build(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), v1.Manifest{Path: path})
	assert.NoError(t, err)
}

// failingSecretProvider は Fetch が呼ばれたらエラーを返す provider。
type failingSecretProvider struct{}

func (failingSecretProvider) Fetch(_ context.Context, _ v1.GenesisSecretGenerate) (map[string]string, error) {
	return nil, assert.AnError
}

// TestGenesisSecret_DestroyTargets は、provider を呼ばずに (1Password に届かなくても)
// kubernetesSecret 出力の Secret をすべて削除対象として返すことを確認する。
func TestGenesisSecret_DestroyTargets(t *testing.T) {
	t.Parallel()

	path := filepath.Join(t.TempDir(), "genesis_secret.yaml")
	assert.NoError(t, os.WriteFile(path, []byte(`
spec:
  secrets:
    - uri: op://example.1password.com/vault/item
      items:
        password:
          mapTo: PASSWORD
  outputs:
    - stdout: {}
    - kubernetesSecret:
        namespace: default
        name: first-secret
    - kubernetesSecret:
        namespace: other
        name: second-secret
`), 0o644))

	registry := genesissecret.NewProviderRegistry()
	assert.NoError(t, registry.Register(v1.DefaultOnePasswordProviderName, failingSecretProvider{}))
	g := manager.NewGenesisSecret(fake.NewFakeClient(), registry).WithStdout(io.Discard)

	objects, err := g.DestroyTargets(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), v1.Manifest{Path: path})
	assert.NoError(t, err)

	var got []string
	for _, obj := range objects {
		assert.Equal(t, "Secret", obj.GetObjectKind().GroupVersionKind().Kind)
		got = append(got, obj.GetNamespace()+"/"+obj.GetName())
	}
	assert.Equal(t, []string{"default/first-secret", "other/second-secret"}, got)
}
