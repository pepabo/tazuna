package manager

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestSplitRepoAlias(t *testing.T) {
	tests := []struct {
		name      string
		chartRef  string
		wantAlias string
		wantChart string
		wantOK    bool
	}{
		{
			name:      "repo alias form",
			chartRef:  "argo-cd/argo-cd",
			wantAlias: "argo-cd",
			wantChart: "argo-cd",
			wantOK:    true,
		},
		{
			name:      "different chart name",
			chartRef:  "prometheus-community/kube-prometheus-stack",
			wantAlias: "prometheus-community",
			wantChart: "kube-prometheus-stack",
			wantOK:    true,
		},
		{
			name:     "oci scheme is not alias form",
			chartRef: "oci://public.ecr.aws/karpenter/karpenter-crd",
			wantOK:   false,
		},
		{
			name:     "explicit relative local path (dot)",
			chartRef: "./charts/foo",
			wantOK:   false,
		},
		{
			name:     "explicit parent local path (dot dot)",
			chartRef: "../charts/foo",
			wantOK:   false,
		},
		{
			name:     "absolute path",
			chartRef: "/abs/charts/foo",
			wantOK:   false,
		},
		{
			name:     "single segment (bare local chart)",
			chartRef: "mychart",
			wantOK:   false,
		},
		{
			name:     "deep local path is not alias form",
			chartRef: "charts/sub/foo",
			wantOK:   false,
		},
		{
			name:     "trailing slash",
			chartRef: "argo-cd/",
			wantOK:   false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			alias, chart, ok := splitRepoAlias(tt.chartRef)
			if ok != tt.wantOK {
				t.Fatalf("splitRepoAlias(%q) ok = %v, want %v", tt.chartRef, ok, tt.wantOK)
			}
			if !tt.wantOK {
				return
			}
			if alias != tt.wantAlias || chart != tt.wantChart {
				t.Fatalf("splitRepoAlias(%q) = (%q, %q), want (%q, %q)",
					tt.chartRef, alias, chart, tt.wantAlias, tt.wantChart)
			}
		})
	}
}

func TestRepositoryIsOCI(t *testing.T) {
	tests := []struct {
		name string
		repo helmfileRepository
		want bool
	}{
		{
			name: "http url",
			repo: helmfileRepository{URL: "https://argoproj.github.io/argo-helm"},
			want: false,
		},
		{
			name: "oci url",
			repo: helmfileRepository{URL: "oci://public.ecr.aws/karpenter"},
			want: true,
		},
		{
			name: "oci flag with http-like url",
			repo: helmfileRepository{URL: "registry.example.com/charts", OCI: true},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := repositoryIsOCI(tt.repo); got != tt.want {
				t.Fatalf("repositoryIsOCI(%+v) = %v, want %v", tt.repo, got, tt.want)
			}
		})
	}
}

func TestOCIChartRef(t *testing.T) {
	tests := []struct {
		name    string
		repoURL string
		chart   string
		want    string
	}{
		{
			name:    "oci url without trailing slash",
			repoURL: "oci://public.ecr.aws/karpenter",
			chart:   "karpenter-crd",
			want:    "oci://public.ecr.aws/karpenter/karpenter-crd",
		},
		{
			name:    "oci url with trailing slash",
			repoURL: "oci://public.ecr.aws/karpenter/",
			chart:   "karpenter-crd",
			want:    "oci://public.ecr.aws/karpenter/karpenter-crd",
		},
		{
			name:    "url without oci scheme (oci: true)",
			repoURL: "registry.example.com/charts",
			chart:   "mychart",
			want:    "oci://registry.example.com/charts/mychart",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ociChartRef(tt.repoURL, tt.chart); got != tt.want {
				t.Fatalf("ociChartRef(%q, %q) = %q, want %q", tt.repoURL, tt.chart, got, tt.want)
			}
		})
	}
}

func TestReleaseNeedsOCI(t *testing.T) {
	repos := map[string]helmfileRepository{
		"argo-cd":   {Name: "argo-cd", URL: "https://argoproj.github.io/argo-helm"},
		"karpenter": {Name: "karpenter", URL: "oci://public.ecr.aws/karpenter"},
	}

	tests := []struct {
		name string
		rel  helmfileRelease
		want bool
	}{
		{
			name: "direct oci chart",
			rel:  helmfileRelease{Chart: "oci://public.ecr.aws/karpenter/karpenter-crd"},
			want: true,
		},
		{
			name: "http repo alias",
			rel:  helmfileRelease{Chart: "argo-cd/argo-cd"},
			want: false,
		},
		{
			name: "oci repo alias",
			rel:  helmfileRelease{Chart: "karpenter/karpenter-crd"},
			want: true,
		},
		{
			name: "undeclared alias (treated as local path)",
			rel:  helmfileRelease{Chart: "unknown/chart"},
			want: false,
		},
		{
			name: "bare local chart",
			rel:  helmfileRelease{Chart: "mychart"},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := releaseNeedsOCI(&tt.rel, repos); got != tt.want {
				t.Fatalf("releaseNeedsOCI(%q) = %v, want %v", tt.rel.Chart, got, tt.want)
			}
		})
	}
}

func TestLoadValueFile_GotmplRendered(t *testing.T) {
	dir := t.TempDir()

	// helmfile 実運用と同様、先頭にコメント + 空行を挟んでから go template action を書く。
	// このパターンは素の YAML parse だと '{' から始まる flow mapping と誤認され失敗する
	// (README で扱っている kube-prometheus-stack の再現ケース)。
	content := `# comment header
# another comment line

{{- $thanosEnabled := eq .StateValues.env "staging" }}
fullnameOverride: kube-prometheus-stack
env: {{ .StateValues.env | quote }}
thanosEnabled: {{ $thanosEnabled }}
`
	path := filepath.Join(dir, "values.yaml.gotmpl")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	vars := map[string]any{"env": "staging"}
	got, err := loadValueFile("", dir, "values.yaml.gotmpl", vars, "default")
	if err != nil {
		t.Fatalf("loadValueFile: %v", err)
	}

	want := map[string]any{
		"fullnameOverride": "kube-prometheus-stack",
		"env":              "staging",
		"thanosEnabled":    true,
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("loadValueFile mismatch:\n got=%#v\nwant=%#v", got, want)
	}
}

func TestLoadValueFile_PlainYamlNotRendered(t *testing.T) {
	dir := t.TempDir()

	// 非 .gotmpl の values は go template として解釈してはならない。
	// {{ }} を含むリテラル文字列 (例: helm chart 側で最終解釈する式) をそのまま保持する。
	content := `image:
  tag: "{{ .Chart.AppVersion }}"
`
	path := filepath.Join(dir, "values.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	got, err := loadValueFile("", dir, "values.yaml", map[string]any{"env": "staging"}, "default")
	if err != nil {
		t.Fatalf("loadValueFile: %v", err)
	}

	image, ok := got["image"].(map[string]any)
	if !ok {
		t.Fatalf("image key missing or wrong type: %#v", got["image"])
	}
	if image["tag"] != "{{ .Chart.AppVersion }}" {
		t.Fatalf("plain yaml was templated: got tag=%v", image["tag"])
	}
}

// TestResolveArtifactPath は ORAS 経由の helmfile で、artifact 由来のパスが
// artifact root 配下に閉じ込められることを確認する (S-3)。
func TestResolveArtifactPath(t *testing.T) {
	tmp := t.TempDir()
	root := filepath.Join(tmp, "artifact")
	baseDir := filepath.Join(root, "app")
	mustMkdir := func(p string) {
		t.Helper()
		if err := os.MkdirAll(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	mustWrite := func(p string) {
		t.Helper()
		if err := os.WriteFile(p, []byte("k: v\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mustSymlink := func(target, link string) {
		t.Helper()
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	mustMkdir(baseDir)
	mustWrite(filepath.Join(baseDir, "values.yaml"))
	mustWrite(filepath.Join(root, "shared.yaml"))
	mustWrite(filepath.Join(tmp, "secret.yaml"))
	// root 内を指す symlink と、root 外を指す symlink (キャッシュ改竄の想定)。
	mustSymlink(filepath.Join(root, "shared.yaml"), filepath.Join(baseDir, "inside-link.yaml"))
	mustSymlink(filepath.Join(tmp, "secret.yaml"), filepath.Join(baseDir, "outside-link.yaml"))
	mustSymlink(tmp, filepath.Join(baseDir, "outside-dir"))

	tests := []struct {
		name    string
		root    string
		path    string
		want    string
		wantErr string
	}{
		{name: "no root: relative is joined", root: "", path: "values.yaml", want: filepath.Join(baseDir, "values.yaml")},
		{name: "no root: parent traversal is allowed", root: "", path: "../../secret.yaml", want: filepath.Join(tmp, "secret.yaml")},
		{name: "no root: absolute is kept", root: "", path: "/etc/hosts", want: "/etc/hosts"},
		{name: "root: relative inside", root: root, path: "values.yaml", want: filepath.Join(baseDir, "values.yaml")},
		{name: "root: parent within root", root: root, path: "../shared.yaml", want: filepath.Join(root, "shared.yaml")},
		{name: "root: symlink inside root", root: root, path: "inside-link.yaml", want: filepath.Join(baseDir, "inside-link.yaml")},
		{name: "root: parent traversal escapes", root: root, path: "../../secret.yaml", wantErr: "escapes artifact root"},
		{name: "root: absolute path rejected", root: root, path: filepath.Join(tmp, "secret.yaml"), wantErr: "is absolute"},
		{name: "root: symlink to outside file", root: root, path: "outside-link.yaml", wantErr: "escapes artifact root"},
		{name: "root: path through symlinked dir to outside", root: root, path: "outside-dir/secret.yaml", wantErr: "escapes artifact root"},
		{name: "root: nonexistent path", root: root, path: "missing.yaml", wantErr: "failed to resolve path"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := resolveArtifactPath(tt.root, baseDir, tt.path)
			if tt.wantErr != "" {
				if err == nil {
					t.Fatalf("resolveArtifactPath() = %q, want error containing %q", got, tt.wantErr)
				}
				if !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("resolveArtifactPath() error = %v, want containing %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveArtifactPath() unexpected error: %v", err)
			}
			if got != tt.want {
				t.Errorf("resolveArtifactPath() = %q, want %q", got, tt.want)
			}
		})
	}
}

// TestRenderHelmfileTemplate_MissingKey は helmfile.yaml テンプレートで未定義の
// vars (typo 等) を参照したとき、"<no value>" やゼロ値で描画されずにエラーになることと、
// get / hasKey による任意値の参照は引き続き使えることを確認します。
func TestRenderHelmfileTemplate_MissingKey(t *testing.T) {
	vars := map[string]any{"env": "staging"}

	tests := []struct {
		name    string
		tmpl    string
		want    string
		wantErr bool
	}{
		{name: "defined key", tmpl: `env: {{ .StateValues.env }}`, want: "env: staging"},
		{name: "typo in StateValues", tmpl: `env: {{ .StateValues.evn }}`, wantErr: true},
		{name: "typo in Values", tmpl: `env: {{ .Values.evn }}`, wantErr: true},
		{name: "default on missing key", tmpl: `env: {{ .Values.evn | default "x" }}`, wantErr: true},
		{name: "get with default", tmpl: `env: {{ get .Values "evn" | default "x" }}`, want: "env: x"},
		{name: "hasKey", tmpl: `{{ if hasKey .Values "evn" }}yes{{ else }}no{{ end }}`, want: "no"},
		{name: "environment name", tmpl: `{{ .Environment.Name }}`, want: "default"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := renderHelmfileTemplate("helmfile.yaml", []byte(tt.tmpl), vars, "")
			if tt.wantErr {
				if err == nil {
					t.Fatalf("expected error, got %q", string(got))
				}
				if !strings.Contains(err.Error(), "map has no entry for key") {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("renderHelmfileTemplate: %v", err)
			}
			if string(got) != tt.want {
				t.Fatalf("got %q, want %q", string(got), tt.want)
			}
		})
	}
}

// TestLoadValueFile_GotmplMissingKey は .gotmpl の values ファイルでも未定義の vars
// 参照がエラーになることを確認します。
func TestLoadValueFile_GotmplMissingKey(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "values.yaml.gotmpl")
	if err := os.WriteFile(path, []byte("env: {{ .StateValues.evn | quote }}\n"), 0o600); err != nil {
		t.Fatalf("write fixture: %v", err)
	}

	_, err := loadValueFile("", dir, "values.yaml.gotmpl", map[string]any{"env": "staging"}, "default")
	if err == nil {
		t.Fatal("expected error for undefined key, got nil")
	}
	if !strings.Contains(err.Error(), "map has no entry for key") {
		t.Fatalf("unexpected error: %v", err)
	}
}
