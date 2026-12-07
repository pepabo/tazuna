package cliutil_test

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/cmd/internal/cliutil"
	"github.com/pepabo/tazuna/pkg/kubecontext"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestParseLogLevel(t *testing.T) {
	t.Parallel()
	cases := map[string]slog.Level{
		"debug":   slog.LevelDebug,
		"DEBUG":   slog.LevelDebug,
		"warn":    slog.LevelWarn,
		"error":   slog.LevelError,
		"info":    slog.LevelInfo,
		"":        slog.LevelInfo,
		"unknown": slog.LevelInfo,
	}
	for in, want := range cases {
		t.Run(in, func(t *testing.T) {
			t.Parallel()
			if got := cliutil.ParseLogLevel(in); got != want {
				t.Errorf("ParseLogLevel(%q) = %v, want %v", in, got, want)
			}
		})
	}
}

func TestLoadTazunaYAML(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "tazuna.yaml")
	yaml := `apiVersion: tazuna.pepabo.com/v1
kind: Tazuna
spec:
  manifests: []
`
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatalf("write tmp file: %v", err)
	}

	got, _, err := cliutil.LoadTazunaYAML(context.Background(), path, "", nil)
	if err != nil {
		t.Fatalf("LoadTazunaYAML returned error: %v", err)
	}
	if got == nil {
		t.Fatal("LoadTazunaYAML returned nil Tazuna")
	}
	if got.APIVersion != "tazuna.pepabo.com/v1" || got.Kind != "Tazuna" {
		t.Errorf("decoded Tazuna mismatch: %+v", got)
	}
}

func TestLoadTazunaYAML_MissingFile(t *testing.T) {
	t.Parallel()
	if _, _, err := cliutil.LoadTazunaYAML(context.Background(), filepath.Join(t.TempDir(), "does-not-exist.yaml"), "", nil); err == nil {
		t.Fatal("expected error for missing file, got nil")
	}
}

// TestLoadTazunaYAML_TemplateEnvironment は tazuna.yaml が Go template として描画され、
// {{ .Environment }} が -e の値で置換されることを確認します。
func TestLoadTazunaYAML_TemplateEnvironment(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "tazuna.yaml")
	yaml := `apiVersion: tazuna.pepabo.com/v1
kind: Tazuna
spec:
  contextMatches:
    - ^{{ .Environment }}-.*$
  manifests: []
`
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatalf("write tmp file: %v", err)
	}

	got, _, err := cliutil.LoadTazunaYAML(context.Background(), path, "staging", nil)
	if err != nil {
		t.Fatalf("LoadTazunaYAML returned error: %v", err)
	}
	if len(got.Spec.ContextMatches) != 1 || got.Spec.ContextMatches[0] != "^staging-.*$" {
		t.Errorf("contextMatches = %v, want [^staging-.*$]", got.Spec.ContextMatches)
	}
}

// TestLoadTazunaYAML_RenamedKeys は camelCase に改名した旧キー (context_matches など) を
// 書いた tazuna.yaml が、unknown field ではなく改名先を示すエラーになることを確認します。
func TestLoadTazunaYAML_RenamedKeys(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "tazuna.yaml")
	src := `spec:
  context_matches:
    - ^prod-.*$
  manifests: []
`
	if err := os.WriteFile(path, []byte(src), 0o644); err != nil {
		t.Fatalf("write tmp file: %v", err)
	}

	_, _, err := cliutil.LoadTazunaYAML(context.Background(), path, "", nil)
	if err == nil {
		t.Fatal("expected error for renamed key, got nil")
	}
	if !strings.Contains(err.Error(), "spec.context_matches has been renamed to contextMatches") {
		t.Errorf("error = %v, want it to mention the renamed key", err)
	}
}

func TestResolveClusterGuard(t *testing.T) {
	t.Parallel()

	spec := v1.TazunaSpec{
		ContextMatches:   []string{"^root-.*$"},
		ContextMatchMode: v1.ContextMatchModeAND,
		ServerMatches:    []string{"https://root\\.example\\.com"},
		ClusterUID:       "root-uid",
		Environments: map[string]v1.EnvironmentSpec{
			"prod": {
				ContextMatches:   []string{"^prod-.*$"},
				ContextMatchMode: v1.ContextMatchModeOR,
				ServerMatches:    []string{"https://prod\\.example\\.com"},
				ClusterUID:       "prod-uid",
			},
			"staging": {
				// contextMatchMode を省略 → root の mode を継承する。
				// serverMatches / clusterUID を省略 → 継承せず空になる。
				ContextMatches: []string{"^staging-.*$"},
			},
		},
	}

	tests := []struct {
		name        string
		environment string
		want        kubecontext.Guard
		expectErr   bool
	}{
		{
			name:        "empty environment uses root",
			environment: "",
			want: kubecontext.Guard{
				ContextMatches:   []string{"^root-.*$"},
				ContextMatchMode: v1.ContextMatchModeAND,
				ServerMatches:    []string{"https://root\\.example\\.com"},
				ClusterUID:       "root-uid",
			},
		},
		{
			name:        "named environment overrides root",
			environment: "prod",
			want: kubecontext.Guard{
				ContextMatches:   []string{"^prod-.*$"},
				ContextMatchMode: v1.ContextMatchModeOR,
				ServerMatches:    []string{"https://prod\\.example\\.com"},
				ClusterUID:       "prod-uid",
			},
		},
		{
			name:        "environment inherits only root mode when empty",
			environment: "staging",
			want: kubecontext.Guard{
				ContextMatches:   []string{"^staging-.*$"},
				ContextMatchMode: v1.ContextMatchModeAND,
			},
		},
		{
			name:        "unknown environment is an error",
			environment: "does-not-exist",
			expectErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := cliutil.ResolveClusterGuard(spec, tt.environment)
			if tt.expectErr {
				if err == nil {
					t.Fatal("expected error but got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("guard = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestGuardCluster(t *testing.T) {
	t.Parallel()

	reader := fake.NewClientBuilder().WithObjects(&corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID("prod-uid")},
	}).Build()
	target := kubecontext.Target{ContextName: "prod-cluster", Server: "https://prod.example.com"}

	spec := v1.TazunaSpec{
		Environments: map[string]v1.EnvironmentSpec{
			"prod":    {ContextMatches: []string{"^prod-.*$"}, ServerMatches: []string{"https://prod\\.example\\.com"}, ClusterUID: "prod-uid"},
			"staging": {ClusterUID: "staging-uid"},
		},
	}

	tests := []struct {
		name        string
		spec        v1.TazunaSpec
		environment string
		reader      client.Reader
		errContains string
	}{
		{name: "no guard does nothing even without a client", spec: v1.TazunaSpec{}},
		{name: "all guards satisfied", spec: spec, environment: "prod", reader: reader},
		{name: "cluster uid mismatch", spec: spec, environment: "staging", reader: reader, errContains: "does not match clusterUID"},
		{name: "unknown environment", spec: spec, environment: "dev", reader: reader, errContains: "is not declared"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := cliutil.GuardCluster(context.Background(), tt.spec, tt.environment, target, tt.reader)
			if tt.errContains == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tt.errContains) {
				t.Fatalf("error = %v, want containing %q", err, tt.errContains)
			}
		})
	}
}

func TestCheckMinimumSupportedVersion(t *testing.T) {
	t.Parallel()

	newTazuna := func(min string) *v1.Tazuna {
		return &v1.Tazuna{Spec: v1.TazunaSpec{MinimumSupportedTazunaVersion: min}}
	}

	cases := []struct {
		name    string
		min     string
		current string
		wantErr bool
	}{
		{name: "unset min is always ok", min: "", current: "1.0.0", wantErr: false},
		{name: "current greater than min", min: "1.2.0", current: "1.3.0", wantErr: false},
		{name: "current equal to min", min: "1.2.0", current: "1.2.0", wantErr: false},
		{name: "current less than min", min: "1.2.0", current: "1.1.9", wantErr: true},
		{name: "leading v is accepted on both", min: "v1.2.0", current: "v1.2.0", wantErr: false},
		{name: "leading v on current below min", min: "1.2.0", current: "v1.1.0", wantErr: true},
		{name: "dev current skips the gate", min: "9.9.9", current: "dev", wantErr: false},
		{name: "non-semver current skips the gate", min: "1.2.0", current: "garbage", wantErr: false},
		{name: "invalid min is a config error", min: "not-a-version", current: "1.0.0", wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := cliutil.CheckMinimumSupportedVersion(newTazuna(tc.min), tc.current)
			if tc.wantErr && err == nil {
				t.Fatalf("CheckMinimumSupportedVersion(min=%q, current=%q) = nil, want error", tc.min, tc.current)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("CheckMinimumSupportedVersion(min=%q, current=%q) = %v, want nil", tc.min, tc.current, err)
			}
		})
	}
}

func TestCheckMinimumSupportedVersion_NilTazuna(t *testing.T) {
	t.Parallel()
	if err := cliutil.CheckMinimumSupportedVersion(nil, "1.0.0"); err == nil {
		t.Fatal("expected error for nil tazuna, got nil")
	}
}

// TestLoadTazunaYAML_MinimumVersionGate は、LoadTazunaYAML がデフォルトの
// 実行バージョン("dev")ではゲートを通過することを確認します。SetCurrentVersion で
// 具体的なバージョンを注入すると比較が有効になることもあわせて確認します。
func TestLoadTazunaYAML_MinimumVersionGate(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tazuna.yaml")
	yaml := `apiVersion: tazuna.pepabo.com/v1
kind: Tazuna
spec:
  minimumSupportedTazunaVersion: "9.9.9"
  manifests: []
`
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatalf("write tmp file: %v", err)
	}

	// デフォルト("dev")ではゲートをスキップするのでエラーにならない。
	if _, _, err := cliutil.LoadTazunaYAML(context.Background(), path, "", nil); err != nil {
		t.Fatalf("LoadTazunaYAML with dev version returned error: %v", err)
	}

	// 実行バージョンを下回る値にすると LoadTazunaYAML がエラーになる。
	cliutil.SetCurrentVersion("1.0.0")
	t.Cleanup(func() { cliutil.SetCurrentVersion("dev") })
	if _, _, err := cliutil.LoadTazunaYAML(context.Background(), path, "", nil); err == nil {
		t.Fatal("expected error when running version is below minimum, got nil")
	}
}

// TestLoadTazunaYAML_TFStateTemplate は 2 パス描画で spec.tfstates を読み取り、
// 同じファイル内の {{ tfstate }} / {{ tfstateJSON }} が解決されることを確認します。
func TestLoadTazunaYAML_TFStateTemplate(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	state := `{"version":4,"serial":1,"outputs":{
  "namespace":{"value":"platform"},
  "tags":{"value":["a","b"]},
  "env_name":{"value":"staging"}
}}`
	if err := os.WriteFile(filepath.Join(dir, "infra.tfstate"), []byte(state), 0o600); err != nil {
		t.Fatalf("write tfstate: %v", err)
	}
	src := `apiVersion: tazuna.pepabo.com/v1
kind: Tazuna
spec:
  tfstates:
    - name: infra
      backend:
        type: local
        local:
          path: ./{{ .Environment }}.tfstate
  manifests:
    - name: app
      type: kustomize
      path: ./app
      kustomize:
        defaultNamespace: {{ tfstate "infra" "output.namespace" }}
      tags: {{ tfstateJSON "infra" "output.tags" }}
`
	path := filepath.Join(dir, "tazuna.yaml")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write tazuna.yaml: %v", err)
	}

	got, resolver, err := cliutil.LoadTazunaYAML(context.Background(), path, "infra", nil)
	if err != nil {
		t.Fatalf("LoadTazunaYAML returned error: %v", err)
	}
	if resolver == nil || !resolver.Has("infra") {
		t.Fatalf("resolver must contain source infra")
	}
	m := got.Spec.Manifests[0]
	if m.Kustomize == nil || m.Kustomize.DefaultNamespace != "platform" {
		t.Errorf("defaultNamespace = %+v, want platform", m.Kustomize)
	}
	if len(m.Tags) != 2 || m.Tags[0] != "a" || m.Tags[1] != "b" {
		t.Errorf("tags = %v, want [a b]", m.Tags)
	}
	// spec.tfstates の local path も {{ .Environment }} で描画されている
	if p := got.Spec.TFStates[0].Backend.Local.Path; p != "./infra.tfstate" {
		t.Errorf("tfstates[0].backend.local.path = %q", p)
	}
}

func TestLoadTazunaYAML_TFStateErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		src     string
		wantErr string
	}{
		{
			name:    "undeclared source",
			src:     "spec:\n  manifests: []\n  contextMatches: ['{{ tfstate \"nope\" \"output.x\" }}']\n",
			wantErr: `tfstate source "nope" is not declared`,
		},
		{
			name:    "invalid tfstates",
			src:     "spec:\n  tfstates:\n    - name: a\n      backend:\n        type: gcs\n  manifests: []\n",
			wantErr: `unsupported tfstate backend type "gcs"`,
		},
		{
			name:    "missing state file",
			src:     "spec:\n  tfstates:\n    - name: a\n      backend:\n        type: local\n        local:\n          path: ./missing.tfstate\n  manifests: []\n  contextMatches: ['{{ tfstate \"a\" \"output.x\" }}']\n",
			wantErr: "failed to read tfstate file",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "tazuna.yaml")
			if err := os.WriteFile(path, []byte(tt.src), 0o600); err != nil {
				t.Fatalf("write: %v", err)
			}
			_, _, err := cliutil.LoadTazunaYAML(context.Background(), path, "", nil)
			if err == nil {
				t.Fatalf("expected error containing %q", tt.wantErr)
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

// TestLoadTazunaYAML_NoTFStateAccessWithoutTemplate は template 関数を使わない限り
// backend に一切アクセスしないことを確認します (存在しない path でも成功する)。
func TestLoadTazunaYAML_NoTFStateAccessWithoutTemplate(t *testing.T) {
	t.Parallel()
	src := "spec:\n  tfstates:\n    - name: a\n      backend:\n        type: local\n        local:\n          path: ./missing.tfstate\n  manifests: []\n"
	path := filepath.Join(t.TempDir(), "tazuna.yaml")
	if err := os.WriteFile(path, []byte(src), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	if _, _, err := cliutil.LoadTazunaYAML(context.Background(), path, "", nil); err != nil {
		t.Fatalf("LoadTazunaYAML returned error: %v", err)
	}
}

// TestLoadTazunaYAML_Strict は tazuna.yaml の未知フィールド (typo) や重複キーが
// 黙って無視されずにエラーになることを確認します。
func TestLoadTazunaYAML_Strict(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		yaml    string
		wantErr string
	}{
		{
			name: "typo in spec field",
			yaml: `apiVersion: tazuna.pepabo.com/v1
kind: Tazuna
spec:
  context_matchs:
    - "^prod$"
  manifests: []
`,
			wantErr: `unknown field "context_matchs"`,
		},
		{
			name: "typo in manifest field",
			yaml: `spec:
  manifests:
    - name: nginx
      type: kustomize
      pth: ./kustomize/nginx
`,
			wantErr: `unknown field "pth"`,
		},
		{
			name: "duplicate key",
			yaml: `spec:
  manifests: []
  manifests: []
`,
			wantErr: `"manifests" already set`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			path := filepath.Join(t.TempDir(), "tazuna.yaml")
			if err := os.WriteFile(path, []byte(tt.yaml), 0o644); err != nil {
				t.Fatalf("write tmp file: %v", err)
			}
			_, _, err := cliutil.LoadTazunaYAML(context.Background(), path, "", nil)
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error %q does not contain %q", err.Error(), tt.wantErr)
			}
		})
	}
}

// TestLoadTazunaYAML_MinimumVersionCheckedBeforeStrict は、新しい tazuna 向けの
// (今の tazuna にとって未知の) フィールドを含む tazuna.yaml を読んだとき、
// unknown field ではなく minimumSupportedTazunaVersion のエラーが先に返ることを確認します。
func TestLoadTazunaYAML_MinimumVersionCheckedBeforeStrict(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tazuna.yaml")
	yaml := `spec:
  minimumSupportedTazunaVersion: "9.9.9"
  someFutureField: true
  manifests: []
`
	if err := os.WriteFile(path, []byte(yaml), 0o644); err != nil {
		t.Fatalf("write tmp file: %v", err)
	}

	cliutil.SetCurrentVersion("1.0.0")
	t.Cleanup(func() { cliutil.SetCurrentVersion("dev") })
	_, _, err := cliutil.LoadTazunaYAML(context.Background(), path, "", nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if strings.Contains(err.Error(), "unknown field") || !strings.Contains(err.Error(), "9.9.9") {
		t.Fatalf("expected minimum version error, got %q", err.Error())
	}
}
