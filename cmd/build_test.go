package cmd

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestBuildCmd_WorksWithoutKubeconfig は kubeconfig のない環境 (CI 等) でも
// tazuna build が実行できることを確認する。build はクラスタを変更しないため
// kubeconfig は必須ではない。
func TestBuildCmd_WorksWithoutKubeconfig(t *testing.T) {
	// kubeconfig を確実に見つからなくする
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing-kubeconfig"))
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")

	dir := t.TempDir()
	kustomizeDir := filepath.Join(dir, "kustomize")
	if err := os.MkdirAll(kustomizeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kustomizeDir, "configmap.yaml"), []byte(`apiVersion: v1
kind: ConfigMap
metadata:
  name: build-test
  namespace: default
data:
  key: value
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(kustomizeDir, "kustomization.yaml"), []byte(`resources:
  - configmap.yaml
`), 0o644); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(dir, "tazuna.yaml")
	if err := os.WriteFile(path, []byte(`apiVersion: tazuna.pepabo.com/v1
kind: Tazuna
spec:
  manifests:
  - name: kustomize-app
    type: kustomize
    path: ./kustomize
`), 0o644); err != nil {
		t.Fatal(err)
	}

	resetCheckFlags(t)
	buildCmd.SetOut(io.Discard)
	buildCmd.SetErr(io.Discard)
	if err := buildCmd.ParseFlags([]string{"-f", path}); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	buildCmd.SetContext(context.Background())
	if err := buildCmd.RunE(buildCmd, []string{}); err != nil {
		t.Fatalf("build without kubeconfig returned error: %v", err)
	}
}

// runBuildCapturingStdout は buildCmd を args で実行し、標準出力を返す。
func runBuildCapturingStdout(t *testing.T, args []string) string {
	t.Helper()
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "missing-kubeconfig"))
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	t.Setenv("KUBERNETES_SERVICE_PORT", "")

	resetCheckFlags(t)
	t.Cleanup(func() { _ = buildCmd.Flags().Set("show-secrets", "false") })
	buildCmd.SetOut(io.Discard)
	buildCmd.SetErr(io.Discard)
	if err := buildCmd.ParseFlags(args); err != nil {
		t.Fatalf("ParseFlags: %v", err)
	}
	buildCmd.SetContext(context.Background())

	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	runErr := buildCmd.RunE(buildCmd, []string{})
	os.Stdout = orig
	_ = w.Close()
	out, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	if runErr != nil {
		t.Fatalf("build returned error: %v", runErr)
	}
	return string(out)
}

// TestBuildCmd_MasksSecretsUnlessShowSecrets は build がデフォルトで Secret の値を伏せ、
// --show-secrets を付けたときだけ平文で出すことを確認する。
func TestBuildCmd_MasksSecretsUnlessShowSecrets(t *testing.T) {
	path := filepath.Join("..", "pkg", "runner", "testdata", "tfstate", "tazuna.yaml")

	masked := runBuildCapturingStdout(t, []string{"-f", path})
	if strings.Contains(masked, "s3cr3t") {
		t.Errorf("build without --show-secrets printed a Secret value:\n%s", masked)
	}
	if !strings.Contains(masked, "masked: (sensitive value)") {
		t.Errorf("build without --show-secrets did not print the placeholder:\n%s", masked)
	}

	plain := runBuildCapturingStdout(t, []string{"-f", path, "--show-secrets"})
	if !strings.Contains(plain, "PASSWORD: s3cr3t") {
		t.Errorf("build --show-secrets did not print the Secret value:\n%s", plain)
	}
}
