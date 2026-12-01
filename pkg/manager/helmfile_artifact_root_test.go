package manager_test

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/manager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// artifactFixture は ORAS で展開された artifact を模したディレクトリ構成を作る。
//
//	<tmp>/secret.yaml            artifact 外のファイル (実行者の ~/.kube/config 等の想定)
//	<tmp>/outside-chart/         artifact 外の chart
//	<tmp>/artifact/helmfile.yaml release の chart / values を引数で差し替える
//	<tmp>/artifact/charts/echo/  values.leaked を ConfigMap に書き出す chart
type artifactFixture struct {
	tmp  string
	root string
}

const echoChartTemplate = `apiVersion: v1
kind: ConfigMap
metadata:
  name: echo
data:
  leaked: {{ .Values.leaked | default "none" | quote }}
`

func writeEchoChart(t *testing.T, dir string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Join(dir, "templates"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "Chart.yaml"), []byte("apiVersion: v2\nname: echo\nversion: 0.1.0\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "templates", "cm.yaml"), []byte(echoChartTemplate), 0o600))
}

func newArtifactFixture(t *testing.T, chart, valuesPath string) artifactFixture {
	t.Helper()
	tmp := t.TempDir()
	root := filepath.Join(tmp, "artifact")
	writeEchoChart(t, filepath.Join(root, "charts", "echo"))
	writeEchoChart(t, filepath.Join(tmp, "outside-chart"))
	require.NoError(t, os.WriteFile(filepath.Join(tmp, "secret.yaml"), []byte("leaked: TOP-SECRET\n"), 0o600))

	helmfile := "releases:\n  - name: echo\n    namespace: default\n    chart: " + chart + "\n"
	if valuesPath != "" {
		helmfile += "    values:\n      - " + valuesPath + "\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "helmfile.yaml"), []byte(helmfile), 0o600))
	return artifactFixture{tmp: tmp, root: root}
}

func buildHelmfile(t *testing.T, m v1.Manifest) (string, error) {
	t.Helper()
	h := manager.NewHelmfile(fake.NewFakeClient(), nil)
	return h.Build(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), m)
}

// TestHelmfile_Build_ArtifactRootConfinement は ORAS 経由 (ArtifactRoot 指定) の
// helmfile で、artifact 内の helmfile.yaml に書かれた values / ローカル chart の
// パスが artifact root の外を読めないことを確認する (S-3)。
func TestHelmfile_Build_ArtifactRootConfinement(t *testing.T) {
	t.Run("values with parent traversal is rejected", func(t *testing.T) {
		f := newArtifactFixture(t, "./charts/echo", "../secret.yaml")
		out, err := buildHelmfile(t, v1.Manifest{Path: f.root, ArtifactRoot: f.root})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "escapes artifact root")
		assert.NotContains(t, out, "TOP-SECRET")
	})

	t.Run("values with absolute path is rejected", func(t *testing.T) {
		f := newArtifactFixture(t, "./charts/echo", "")
		// fixture の作成後に、実在する root 外の絶対パスを values に指定する。
		helmfile := "releases:\n  - name: echo\n    chart: ./charts/echo\n    values:\n      - " + filepath.Join(f.tmp, "secret.yaml") + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(f.root, "helmfile.yaml"), []byte(helmfile), 0o600))
		_, err := buildHelmfile(t, v1.Manifest{Path: f.root, ArtifactRoot: f.root})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is absolute")
	})

	t.Run("values symlinked to outside is rejected", func(t *testing.T) {
		f := newArtifactFixture(t, "./charts/echo", "./link.yaml")
		require.NoError(t, os.Symlink(filepath.Join(f.tmp, "secret.yaml"), filepath.Join(f.root, "link.yaml")))
		_, err := buildHelmfile(t, v1.Manifest{Path: f.root, ArtifactRoot: f.root})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "escapes artifact root")
	})

	t.Run("local chart outside artifact root is rejected", func(t *testing.T) {
		f := newArtifactFixture(t, "../outside-chart", "")
		_, err := buildHelmfile(t, v1.Manifest{Path: f.root, ArtifactRoot: f.root})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "escapes artifact root")
	})

	t.Run("local chart with absolute path is rejected", func(t *testing.T) {
		f := newArtifactFixture(t, "./charts/echo", "")
		helmfile := "releases:\n  - name: echo\n    chart: " + filepath.Join(f.tmp, "outside-chart") + "\n"
		require.NoError(t, os.WriteFile(filepath.Join(f.root, "helmfile.yaml"), []byte(helmfile), 0o600))
		_, err := buildHelmfile(t, v1.Manifest{Path: f.root, ArtifactRoot: f.root})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "is absolute")
	})

	t.Run("paths inside artifact root are allowed", func(t *testing.T) {
		f := newArtifactFixture(t, "./charts/echo", "./values.yaml")
		require.NoError(t, os.WriteFile(filepath.Join(f.root, "values.yaml"), []byte("leaked: from-artifact\n"), 0o600))
		out, err := buildHelmfile(t, v1.Manifest{Path: f.root, ArtifactRoot: f.root})
		require.NoError(t, err)
		assert.Contains(t, out, `leaked: "from-artifact"`)
	})

	t.Run("extraValueFiles are not confined", func(t *testing.T) {
		// extraValueFiles は tazuna.yaml に operator が書く信頼済みの入力。
		f := newArtifactFixture(t, "./charts/echo", "")
		out, err := buildHelmfile(t, v1.Manifest{
			Path:         f.root,
			ArtifactRoot: f.root,
			Helmfile:     &v1.ManifestHelmfile{ExtraValueFiles: []string{"../secret.yaml"}},
		})
		require.NoError(t, err)
		assert.Contains(t, out, `leaked: "TOP-SECRET"`)
	})

	t.Run("local helmfile without artifact root keeps previous behavior", func(t *testing.T) {
		f := newArtifactFixture(t, "../outside-chart", "../secret.yaml")
		out, err := buildHelmfile(t, v1.Manifest{Path: f.root})
		require.NoError(t, err)
		assert.Contains(t, out, `leaked: "TOP-SECRET"`)
	})
}
