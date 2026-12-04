package kubecontext

import (
	"context"
	"strings"
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestGuardEnabled(t *testing.T) {
	t.Parallel()
	if (Guard{ContextMatchMode: v1.ContextMatchModeAND}).Enabled() {
		t.Error("guard with only a mode must not be enabled")
	}
	for _, g := range []Guard{
		{ContextMatches: []string{"x"}},
		{ServerMatches: []string{"x"}},
		{ClusterUID: "x"},
	} {
		if !g.Enabled() {
			t.Errorf("guard %+v must be enabled", g)
		}
	}
}

func TestValidate(t *testing.T) {
	t.Parallel()

	const uid = "8f2b5c1e-0000-4000-8000-000000000001"
	withKubeSystem := func() client.Reader {
		return fake.NewClientBuilder().WithObjects(&corev1.Namespace{
			ObjectMeta: metav1.ObjectMeta{Name: "kube-system", UID: types.UID(uid)},
		}).Build()
	}
	kubeconfigTarget := Target{ContextName: "prod-cluster", Server: "https://prod.example.com:6443"}
	inClusterTarget := Target{InCluster: true, Server: "https://10.96.0.1:443"}

	tests := []struct {
		name        string
		guard       Guard
		target      Target
		reader      client.Reader
		errContains string
	}{
		{
			name:   "empty guard passes without touching the cluster",
			guard:  Guard{},
			target: kubeconfigTarget,
		},
		{
			name:   "context matches",
			guard:  Guard{ContextMatches: []string{"^prod-.*$"}},
			target: kubeconfigTarget,
		},
		{
			name:        "context does not match",
			guard:       Guard{ContextMatches: []string{"^staging-.*$"}},
			target:      kubeconfigTarget,
			errContains: "does not match any of context_matches patterns",
		},
		{
			name:        "context_matches is rejected for in-cluster config",
			guard:       Guard{ContextMatches: []string{".*"}},
			target:      inClusterTarget,
			errContains: "in-cluster config, which has no context name",
		},
		{
			name:   "server matches one of patterns",
			guard:  Guard{ServerMatches: []string{`https://staging\.example\.com:6443`, `https://prod\.example\.com:6443`}},
			target: kubeconfigTarget,
		},
		{
			name:   "server_matches works with in-cluster config",
			guard:  Guard{ServerMatches: []string{`https://10\.96\.0\.1:443`}},
			target: inClusterTarget,
		},
		{
			name:        "server pattern must match the whole URL",
			guard:       Guard{ServerMatches: []string{`prod\.example\.com`}},
			target:      kubeconfigTarget,
			errContains: `API server "https://prod.example.com:6443" does not match any of server_matches patterns`,
		},
		{
			name:        "server does not match",
			guard:       Guard{ServerMatches: []string{`https://staging\.example\.com:6443`}},
			target:      kubeconfigTarget,
			errContains: "does not match any of server_matches patterns",
		},
		{
			name:   "cluster uid matches",
			guard:  Guard{ClusterUID: uid},
			target: inClusterTarget,
			reader: withKubeSystem(),
		},
		{
			name:        "cluster uid does not match",
			guard:       Guard{ClusterUID: "another-uid"},
			target:      kubeconfigTarget,
			reader:      withKubeSystem(),
			errContains: `cluster UID "` + uid + `" (uid of namespace kube-system) does not match cluster_uid "another-uid"`,
		},
		{
			name:        "cluster uid fails closed when kube-system cannot be read",
			guard:       Guard{ClusterUID: uid},
			target:      kubeconfigTarget,
			reader:      fake.NewClientBuilder().Build(),
			errContains: "failed to get namespace kube-system to verify cluster_uid",
		},
		{
			name:        "cluster uid without a client is an error",
			guard:       Guard{ClusterUID: uid},
			target:      kubeconfigTarget,
			errContains: "no cluster client is available",
		},
		{
			name:        "all guards are checked",
			guard:       Guard{ContextMatches: []string{"^prod-.*$"}, ServerMatches: []string{`https://prod\.example\.com:6443`}, ClusterUID: "another-uid"},
			target:      kubeconfigTarget,
			reader:      withKubeSystem(),
			errContains: "does not match cluster_uid",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := Validate(context.Background(), tt.guard, tt.target, tt.reader)
			if tt.errContains == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tt.errContains)
			}
			if !strings.Contains(err.Error(), tt.errContains) {
				t.Fatalf("error = %q, want containing %q", err.Error(), tt.errContains)
			}
		})
	}
}

// ローカルで判定できる条件に違反していれば、API サーバに問い合わせない。
func TestValidate_LocalChecksRunBeforeClusterUID(t *testing.T) {
	t.Parallel()
	called := false
	reader := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			called = true
			return c.Get(ctx, key, obj, opts...)
		},
	}).Build()

	err := Validate(context.Background(),
		Guard{ServerMatches: []string{`https://staging\.example\.com`}, ClusterUID: "uid"},
		Target{ContextName: "prod", Server: "https://prod.example.com"}, reader)
	if err == nil {
		t.Fatal("expected error")
	}
	if called {
		t.Error("cluster must not be queried when a local check already failed")
	}
}
