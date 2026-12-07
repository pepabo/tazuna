package manager

import (
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/op"
)

// TestHelmfile_RepositoryPassword は repositories[].password が env / op / tfstate の
// helmfile var 経由でのみ受け付けられ、平文 (直書き / static var / hint デフォルト) は
// render 前にエラーになることを検証する。release を持たない helmfile なので chart の
// 取得は行わない。
func TestHelmfile_RepositoryPassword(t *testing.T) {
	t.Setenv("TAZUNA_TEST_REPO_PASSWORD", "env-secret")
	static := "static-secret"
	envName := "TAZUNA_TEST_REPO_PASSWORD"

	opClient := op.NewFakeClient()
	opClient.Vaults["vault"] = []op.Item{{
		ID:     "item",
		Fields: []op.ItemField{{Label: "password", Value: "op-secret"}},
	}}

	cases := []struct {
		name     string
		password string
		vars     map[string]v1.HelmFileVar
		hint     string
		wantErr  bool
	}{
		{
			name:     "no password",
			password: "",
		},
		{
			name:     "from env var",
			password: "{{ .Values.repoPassword }}",
			vars:     map[string]v1.HelmFileVar{"repoPassword": {From: v1.HelmFileVarFromEnv, Env: &envName}},
		},
		{
			name:     "from op var",
			password: "{{ .Values.repoPassword }}",
			vars: map[string]v1.HelmFileVar{"repoPassword": {From: v1.HelmFileVarFromOp, Op: &v1.OnePasswordVaultSelector{
				Key: v1.HelmFileVarOpKeyLabel, Vault: "vault", Item: "item", Field: "password",
			}}},
		},
		{
			name:     "plain text",
			password: "plain-secret",
			wantErr:  true,
		},
		{
			name:     "plain text even if an env var exists",
			password: "plain-secret",
			vars:     map[string]v1.HelmFileVar{"repoPassword": {From: v1.HelmFileVarFromEnv, Env: &envName}},
			wantErr:  true,
		},
		{
			name:     "from static var",
			password: "{{ .Values.repoPassword }}",
			vars:     map[string]v1.HelmFileVar{"repoPassword": {From: v1.HelmFileVarFromStatic, Static: &static}},
			wantErr:  true,
		},
		{
			name:     "from hint default",
			password: "{{ .Values.repoPassword }}",
			hint:     "vars:\n  repoPassword:\n    type: string\n    default: hint-secret\n",
			wantErr:  true,
		},
		{
			name:     "modified env var",
			password: "{{ .Values.repoPassword }}-suffix",
			vars:     map[string]v1.HelmFileVar{"repoPassword": {From: v1.HelmFileVarFromEnv, Env: &envName}},
			wantErr:  true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			body := "repositories:\n  - name: private\n    url: https://charts.example.com\n    username: bot\n"
			if tc.password != "" {
				body += "    password: \"" + tc.password + "\"\n"
			}
			body += "releases: []\n"
			if err := os.WriteFile(filepath.Join(dir, "helmfile.yaml.gotmpl"), []byte(body), 0o644); err != nil {
				t.Fatal(err)
			}
			if tc.hint != "" {
				if err := os.WriteFile(filepath.Join(dir, "tazuna.hint.yaml"), []byte(tc.hint), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			cfg := v1.DefaultHelmfile()
			if tc.vars != nil {
				cfg.Vars = tc.vars
			}
			m := v1.Manifest{Name: "test", Type: v1.ManifestTypeHelmfile, Path: filepath.Join(dir, "helmfile.yaml.gotmpl"), Helmfile: cfg}

			_, err := NewHelmfile(nil, opClient).Build(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), m)
			if !tc.wantErr {
				if err != nil {
					t.Fatalf("Build: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), `repository "private": password must not be written in plain text`) {
				t.Errorf("unexpected error: %v", err)
			}
			for _, secret := range []string{"plain-secret", "static-secret", "hint-secret", "env-secret"} {
				if strings.Contains(err.Error(), secret) {
					t.Errorf("error leaks secret %q: %v", secret, err)
				}
			}
		})
	}
}
