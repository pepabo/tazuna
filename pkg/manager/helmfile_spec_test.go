package manager

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
	"sigs.k8s.io/yaml"
)

// TestParseHelmfileSpec は helmfile.yaml が strict にパースされ、サブセット外のキー・
// 重複キー・複数ドキュメント・必須フィールドの欠落がエラーになることを検証する。
func TestParseHelmfileSpec(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		want    helmfileSpec
		wantErr []string
	}{
		{
			name: "supported subset",
			body: `repositories:
  - name: argo
    url: https://argoproj.github.io/argo-helm
    username: bot
    password: secret
  - name: ecr
    url: public.ecr.aws/karpenter
    oci: true
releases:
  - name: app
    namespace: default
    chart: argo/argo-cd
    version: 1.0.0
    values:
      - ./values.yaml
      - replicas: 2
      -
`,
			want: helmfileSpec{
				Repositories: []helmfileRepository{
					{Name: "argo", URL: "https://argoproj.github.io/argo-helm", Username: "bot", Password: "secret"},
					{Name: "ecr", URL: "public.ecr.aws/karpenter", OCI: true},
				},
				Releases: []helmfileRelease{{
					Name: "app", Namespace: "default", Chart: "argo/argo-cd", Version: "1.0.0",
					Values: []any{"./values.yaml", map[string]any{"replicas": float64(2)}, nil},
				}},
			},
		},
		{
			name: "empty document",
			body: "",
		},
		{
			name: "leading document separator and comments only",
			body: "# comment\n---\nreleases:\n  - name: app\n    chart: ./chart\n---\n# trailing comment\n",
			want: helmfileSpec{Releases: []helmfileRelease{{Name: "app", Chart: "./chart"}}},
		},
		{
			name:    "typo at root",
			body:    "relases:\n  - name: app\n    chart: ./chart\n",
			wantErr: []string{"unknown helmfile keys: relases"},
		},
		{
			name:    "typo in release",
			body:    "releases:\n  - name: app\n    namspace: default\n    chart: ./chart\n",
			wantErr: []string{"unknown helmfile keys: releases[0].namspace"},
		},
		{
			name:    "typo in repository",
			body:    "repositories:\n  - name: r\n    uri: https://example.com\n",
			wantErr: []string{"unknown helmfile keys: repositories[0].uri"},
		},
		{
			name:    "duplicate key",
			body:    "releases:\n  - name: app\n    chart: ./a\n    chart: ./b\n",
			wantErr: []string{`"chart" already set`},
		},
		{
			name: "unsupported helmfile features",
			body: `environments:
  default: {}
repositories:
  - name: r
    url: https://example.com
    caFile: ca.pem
releases:
  - name: a
    chart: ./chart
    set:
      - name: foo
        value: bar
    wait: true
  - name: b
    chart: ./chart
    needs: [a]
    lables: {}
`,
			wantErr: []string{
				"helmfile keys not supported by tazuna: ",
				"environments (",
				"repositories[0].caFile",
				"releases[0].set (write the values inline under values)",
				"releases[0].wait (use manifests[].helmfile.wait)",
				"releases[1].needs (order manifests with dependsOn in tazuna.yaml)",
				"; unknown helmfile keys: releases[1].lables",
			},
		},
		{
			name:    "multiple documents",
			body:    "releases:\n  - name: a\n    chart: ./a\n---\nreleases:\n  - name: b\n    chart: ./b\n",
			wantErr: []string{"helmfile must be a single YAML document"},
		},
		{
			name:    "broken second document",
			body:    "releases:\n  - name: a\n    chart: ./a\n---\nreleases: [\n",
			wantErr: []string{"helmfile must be a single YAML document"},
		},
		{
			name:    "release without name",
			body:    "releases:\n  - chart: ./chart\n",
			wantErr: []string{"releases[0]: name is required"},
		},
		{
			name:    "release without chart",
			body:    "releases:\n  - name: app\n",
			wantErr: []string{`release "app" has no chart`},
		},
		{
			name:    "repository without name",
			body:    "repositories:\n  - url: https://example.com\n",
			wantErr: []string{"repositories[0]: name is required"},
		},
		{
			name:    "repository without url",
			body:    "repositories:\n  - name: r\n",
			wantErr: []string{`repository "r": url is required`},
		},
		{
			name:    "duplicate repository name",
			body:    "repositories:\n  - name: r\n    url: https://a.example.com\n  - name: r\n    url: https://b.example.com\n",
			wantErr: []string{`repository "r" is declared more than once`},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := parseHelmfileSpec("helmfile.yaml", []byte(tc.body))
			if len(tc.wantErr) == 0 {
				if err != nil {
					t.Fatalf("parseHelmfileSpec: %v", err)
				}
				if !reflect.DeepEqual(got, tc.want) {
					t.Errorf("got %#v, want %#v", got, tc.want)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), "helmfile.yaml") {
				t.Errorf("error does not mention the helmfile path: %v", err)
			}
			for _, want := range tc.wantErr {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not contain %q", err.Error(), want)
				}
			}
		})
	}
}

// TestSigsYAMLDropsLaterDocuments は sigs.k8s.io/yaml が 2 つ目以降のドキュメントを
// 黙って捨てることを確認する。checkSingleHelmfileDocument が必要な理由の前提。
func TestSigsYAMLDropsLaterDocuments(t *testing.T) {
	var spec helmfileSpec
	if err := yaml.UnmarshalStrict([]byte("releases:\n  - name: a\n---\nreleases:\n  - name: b\n"), &spec); err != nil {
		t.Fatalf("UnmarshalStrict: %v", err)
	}
	if len(spec.Releases) != 1 || spec.Releases[0].Name != "a" {
		t.Fatalf("unexpected releases: %#v", spec.Releases)
	}
}

// TestUnsupportedHelmfileKeysAreNotSupportedKeys は未対応キーの一覧に、helmfileSpec が
// 受け付けるキーが紛れ込んでいないことを検証する。
func TestUnsupportedHelmfileKeysAreNotSupportedKeys(t *testing.T) {
	for _, tc := range []struct {
		typ         reflect.Type
		unsupported map[string]string
	}{
		{reflect.TypeOf(helmfileSpec{}), unsupportedHelmfileKeys.root},
		{reflect.TypeOf(helmfileRepository{}), unsupportedHelmfileKeys.repository},
		{reflect.TypeOf(helmfileRelease{}), unsupportedHelmfileKeys.release},
	} {
		for i := range tc.typ.NumField() {
			key, _, _ := strings.Cut(tc.typ.Field(i).Tag.Get("json"), ",")
			if _, ok := tc.unsupported[key]; ok {
				t.Errorf("%s.%s is supported but listed as unsupported", tc.typ.Name(), key)
			}
		}
	}
}

// TestHelmfile_RejectsUnsupportedKeys は Build と ListReleases が、chart を取得・render する前に
// サブセット外のキーをエラーにすることを検証する。
func TestHelmfile_RejectsUnsupportedKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "helmfile.yaml")
	body := "releases:\n  - name: app\n    chart: ./does-not-exist\n    installed: false\n"
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	m := v1.Manifest{Name: "test", Type: v1.ManifestTypeHelmfile, Path: path}
	h := NewHelmfile(nil, nil)

	_, err := h.Build(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), m)
	if err == nil || !strings.Contains(err.Error(), "releases[0].installed") {
		t.Errorf("Build: unexpected error: %v", err)
	}
	_, err = h.ListReleases(context.Background(), m)
	if err == nil || !strings.Contains(err.Error(), "releases[0].installed") {
		t.Errorf("ListReleases: unexpected error: %v", err)
	}
}
