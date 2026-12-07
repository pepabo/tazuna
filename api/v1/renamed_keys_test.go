package v1

import (
	"strings"
	"testing"

	"sigs.k8s.io/yaml"
)

func TestCheckRenamedTazunaKeys(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		src     string
		wantErr []string
	}{
		{
			name: "new keys only",
			src: `spec:
  contextMatches: ["^prod-.*$"]
  contextMatchMode: and
  serverMatches: ["^https://prod\\.example\\.com$"]
  clusterUID: 0d6f7a5c-0000-0000-0000-000000000000
  environments:
    staging:
      contextMatches: ["^staging-.*$"]
  manifests: []
`,
		},
		{
			name: "old keys at root",
			src: `spec:
  context_matches: ["^prod-.*$"]
  context_match_mode: and
  server_matches: ["^https://prod\\.example\\.com$"]
  cluster_uid: 0d6f7a5c-0000-0000-0000-000000000000
  manifests: []
`,
			wantErr: []string{
				"spec.cluster_uid has been renamed to clusterUID",
				"spec.context_match_mode has been renamed to contextMatchMode",
				"spec.context_matches has been renamed to contextMatches",
				"spec.server_matches has been renamed to serverMatches",
			},
		},
		{
			name: "old keys in environments",
			src: `spec:
  environments:
    prod:
      cluster_uid: abc
    staging:
      context_matches: ["^staging-.*$"]
  manifests: []
`,
			wantErr: []string{
				`spec.environments["prod"].cluster_uid has been renamed to clusterUID`,
				`spec.environments["staging"].context_matches has been renamed to contextMatches`,
			},
		},
		{
			name: "no spec",
			src:  "apiVersion: tazuna.pepabo.com/v1\n",
		},
		{
			name: "invalid yaml is left to the strict parser",
			src:  "spec: [\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := CheckRenamedTazunaKeys([]byte(tt.src))
			assertRenamedKeysError(t, err, tt.wantErr)
		})
	}
}

func TestCheckRenamedHintKeys(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		src     string
		wantErr []string
	}{
		{
			name: "new keys only",
			src: `vars:
  apiKey:
    type: string
    requiredWith: [secretKey]
  fallback:
    type: string
    requiredWithout: [primary]
`,
		},
		{
			name: "old keys",
			src: `vars:
  apiKey:
    type: string
    required_with: [secretKey]
  fallback:
    type: string
    required_without: [primary]
`,
			wantErr: []string{
				`vars["apiKey"].required_with has been renamed to requiredWith`,
				`vars["fallback"].required_without has been renamed to requiredWithout`,
			},
		},
		{
			name: "invalid yaml is left to the parser",
			src:  "vars: [\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := CheckRenamedHintKeys([]byte(tt.src))
			assertRenamedKeysError(t, err, tt.wantErr)
		})
	}
}

func assertRenamedKeysError(t *testing.T, err error, want []string) {
	t.Helper()
	if len(want) == 0 {
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		return
	}
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", want)
	}
	// 見つかった旧キーはすべて、決まった順で列挙される。
	wantMsg := "renamed fields are no longer accepted: " + strings.Join(want, "; ")
	if err.Error() != wantMsg {
		t.Errorf("error = %q, want %q", err.Error(), wantMsg)
	}
}

// TestTazunaSpec_OmitEmptyTests は tests を省略した Tazuna を YAML に書き出したとき、
// spec と manifest の双方で `tests: null` が出ないことを確認します (check --fix の往復など)。
func TestTazunaSpec_OmitEmptyTests(t *testing.T) {
	t.Parallel()
	src := Tazuna{Spec: TazunaSpec{Manifests: []Manifest{{Name: "app", Path: "./app", Type: ManifestTypeKustomize}}}}
	b, err := yaml.Marshal(src)
	if err != nil {
		t.Fatalf("yaml.Marshal: %v", err)
	}
	if strings.Contains(string(b), "tests") {
		t.Errorf("expected tests to be omitted, got:\n%s", string(b))
	}
}
