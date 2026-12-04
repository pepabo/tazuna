package kubecontext

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/cockroachdb/errors"
	"k8s.io/client-go/rest"
)

const testKubeconfig = `apiVersion: v1
kind: Config
current-context: prod-cluster
clusters:
- name: prod
  cluster:
    server: https://prod.example.com:6443
- name: staging
  cluster:
    server: https://staging.example.com:6443
contexts:
- name: prod-cluster
  context:
    cluster: prod
    user: me
- name: staging-cluster
  context:
    cluster: staging
    user: me
users:
- name: me
  user:
    token: dummy
`

func writeKubeconfig(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func inClusterFor(host string) func() (*rest.Config, error) {
	return func() (*rest.Config, error) { return &rest.Config{Host: host}, nil }
}

func noInCluster() (*rest.Config, error) { return nil, errors.New("not in cluster") }

// context 名と接続先 URL が、同じ kubeconfig の current-context から取られる。
func TestLoadConfig_FromKubeconfig(t *testing.T) {
	t.Setenv("KUBECONFIG", writeKubeconfig(t, testKubeconfig))

	// KUBECONFIG が設定されていれば、in-cluster config が使えても kubeconfig を使う。
	cfg, target, err := loadConfig(inClusterFor("https://10.96.0.1:443"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := Target{ContextName: "prod-cluster", Server: "https://prod.example.com:6443"}
	if target != want {
		t.Errorf("target = %+v, want %+v", target, want)
	}
	if cfg.Host != target.Server {
		t.Errorf("rest config host = %q, want %q", cfg.Host, target.Server)
	}
	if cfg.BearerToken != "dummy" {
		t.Errorf("bearer token = %q, want dummy", cfg.BearerToken)
	}
	if cfg.QPS != -1 {
		t.Errorf("QPS = %v, want -1", cfg.QPS)
	}
}

// KUBECONFIG が未設定で in-cluster config が使えれば、~/.kube/config があっても
// in-cluster を使い、コンテキスト名は持たない (controller-runtime と同じ優先順位)。
func TestLoadConfig_PrefersInClusterWithoutKUBECONFIG(t *testing.T) {
	t.Setenv("KUBECONFIG", "")

	cfg, target, err := loadConfig(inClusterFor("https://10.96.0.1:443"))
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := Target{InCluster: true, Server: "https://10.96.0.1:443"}
	if target != want {
		t.Errorf("target = %+v, want %+v", target, want)
	}
	if cfg.QPS != -1 {
		t.Errorf("QPS = %v, want -1", cfg.QPS)
	}
}

func TestLoadConfig_NoCurrentContextIsError(t *testing.T) {
	t.Setenv("KUBECONFIG", writeKubeconfig(t, "apiVersion: v1\nkind: Config\n"))
	if _, _, err := loadConfig(noInCluster); err == nil {
		t.Fatal("expected error for kubeconfig without current-context")
	}
}
