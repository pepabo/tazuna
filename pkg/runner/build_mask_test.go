package runner

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/pepabo/tazuna/pkg/manifest"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestMaskSecretsInBuildOutput_MasksDataStringDataAndLastApplied(t *testing.T) {
	in := `apiVersion: v1
kind: Secret
metadata:
  name: db
  namespace: default
  annotations:
    team: platform
    kubectl.kubernetes.io/last-applied-configuration: '{"data":{"password":"cGFzcw=="}}'
data:
  password: cGFzcw==
stringData:
  token: s3cr3t
type: Opaque
`
	out, masked, err := maskSecretsInBuildOutput(in)
	require.NoError(t, err)
	assert.True(t, masked)
	for _, secret := range []string{"cGFzcw==", "s3cr3t"} {
		assert.NotContains(t, out, secret)
	}

	objs, err := manifest.ConvertManifestsToObjects([]byte(out), "")
	require.NoError(t, err)
	require.Len(t, objs, 1)
	u := objs[0].(*unstructured.Unstructured)
	placeholder := map[string]any{"masked": "(sensitive value)"}
	assert.Equal(t, map[string]any{"password": placeholder}, u.Object["data"])
	assert.Equal(t, map[string]any{"token": placeholder}, u.Object["stringData"])
	annotations := u.Object["metadata"].(map[string]any)["annotations"].(map[string]any)
	assert.Equal(t, placeholder, annotations[lastAppliedConfigAnnotation])
	// 値以外はそのまま残る
	assert.Equal(t, "platform", annotations["team"])
	assert.Equal(t, "db", u.GetName())
	assert.Equal(t, "Opaque", u.Object["type"])
}

// TestMaskSecretsInBuildOutput_MaskedSecretCannotBeDecoded は、伏せた Secret が
// corev1.Secret としてデコードできない (= kubectl apply に流しても拒否される) ことを確認する。
// 文字列の placeholder だと stringData がそのまま受け付けられ、実際の Secret を上書きしてしまう。
func TestMaskSecretsInBuildOutput_MaskedSecretCannotBeDecoded(t *testing.T) {
	for name, in := range map[string]string{
		"stringData": "apiVersion: v1\nkind: Secret\nmetadata:\n  name: a\nstringData:\n  k: v\n",
		"data":       "apiVersion: v1\nkind: Secret\nmetadata:\n  name: a\ndata:\n  k: dg==\n",
		"last-applied": "apiVersion: v1\nkind: Secret\nmetadata:\n  name: a\n  annotations:\n" +
			"    kubectl.kubernetes.io/last-applied-configuration: x\n",
	} {
		t.Run(name, func(t *testing.T) {
			// 伏せる前はデコードできる
			require.NoError(t, decodeSecret(t, in))

			out, masked, err := maskSecretsInBuildOutput(in)
			require.NoError(t, err)
			require.True(t, masked)
			assert.Error(t, decodeSecret(t, out))
		})
	}
}

func decodeSecret(t *testing.T, doc string) error {
	t.Helper()
	objs, err := manifest.ConvertManifestsToObjects([]byte(doc), "")
	require.NoError(t, err)
	require.Len(t, objs, 1)
	b, err := json.Marshal(objs[0].(*unstructured.Unstructured).Object)
	require.NoError(t, err)
	var s corev1.Secret
	return json.Unmarshal(b, &s)
}

func TestMaskSecretsInBuildOutput_NoSecretReturnsInputAsIs(t *testing.T) {
	in := `---
# Source: app/templates/configmap.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: network
data:
  b: "2"
  a: "1"
---
# comment only
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: web}
`
	out, masked, err := maskSecretsInBuildOutput(in)
	require.NoError(t, err)
	assert.False(t, masked)
	assert.Equal(t, in, out)
}

func TestMaskSecretsInBuildOutput_KeepsNonSecretDocumentsVerbatim(t *testing.T) {
	configMap := `# Source: app/templates/configmap.yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: network
data:
  b: "2"
  a: "1"
`
	in := "---\n" + configMap + "---\napiVersion: v1\nkind: Secret\nmetadata:\n  name: db\nstringData:\n  k: s3cr3t\n---\n# comment only\n"
	out, masked, err := maskSecretsInBuildOutput(in)
	require.NoError(t, err)
	assert.True(t, masked)
	assert.NotContains(t, out, "s3cr3t")

	docs := strings.Split(out, "---\n")
	require.Len(t, docs, 3)
	// ConfigMap はコメントもキーの並びもそのまま
	assert.Equal(t, configMap, docs[0])
	assert.Contains(t, docs[1], "kind: Secret")
	assert.Equal(t, "# comment only", docs[2])

	objs, err := manifest.ConvertManifestsToObjects([]byte(out), "")
	require.NoError(t, err)
	assert.Len(t, objs, 2)
}

func TestMaskSecretsInBuildOutput_MasksSecretsInList(t *testing.T) {
	in := `apiVersion: v1
kind: List
items:
- apiVersion: v1
  kind: Secret
  metadata:
    name: a
  stringData:
    k: s3cr3t
- apiVersion: v1
  kind: ConfigMap
  metadata:
    name: b
  data:
    k: visible
`
	out, masked, err := maskSecretsInBuildOutput(in)
	require.NoError(t, err)
	assert.True(t, masked)
	assert.NotContains(t, out, "s3cr3t")
	assert.Contains(t, out, "visible")
}

func TestMaskSecretsInBuildOutput_IgnoresNonCoreSecretKind(t *testing.T) {
	// group 付きの Secret (例えば CRD) は対象外
	in := "apiVersion: example.com/v1\nkind: Secret\nmetadata:\n  name: a\nstringData:\n  k: v\n"
	out, masked, err := maskSecretsInBuildOutput(in)
	require.NoError(t, err)
	assert.False(t, masked)
	assert.Equal(t, in, out)
}

func TestMaskSecretsInBuildOutput_InvalidDocumentIsError(t *testing.T) {
	_, _, err := maskSecretsInBuildOutput("apiVersion: v1\nkind: Secret\nmetadata: [\n")
	assert.Error(t, err)
}

func TestMaskSecretsInBuildOutput_Empty(t *testing.T) {
	out, masked, err := maskSecretsInBuildOutput("")
	require.NoError(t, err)
	assert.False(t, masked)
	assert.Equal(t, "", out)
}
