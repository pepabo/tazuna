package varsource

import (
	"context"
	"strings"
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/op"
)

func strPtr(s string) *string { return &s }

type fakeLookuper map[string]any

func (f fakeLookuper) Lookup(_ context.Context, source, address string) (any, error) {
	return f[source+"/"+address], nil
}

func newResolver() Resolver {
	opClient := op.NewFakeClient()
	opClient.Vaults["vault"] = []op.Item{{
		ID:     "item",
		Fields: []op.ItemField{{ID: "fid", Label: "password", Value: "op-secret"}},
	}}
	return Resolver{
		Op: opClient,
		TFStates: fakeLookuper{
			"infra/output.token": "tf-secret",
			"infra/output.list":  []any{"a"},
		},
	}
}

func TestResolveSecret(t *testing.T) {
	t.Setenv("TAZUNA_TEST_VARSOURCE", "env-secret")
	r := newResolver()

	ok := []struct {
		name string
		ref  v1.HelmFileVar
		want string
	}{
		{"env", v1.HelmFileVar{From: v1.HelmFileVarFromEnv, Env: strPtr("TAZUNA_TEST_VARSOURCE")}, "env-secret"},
		{"op label", v1.HelmFileVar{From: v1.HelmFileVarFromOp, Op: &v1.OnePasswordVaultSelector{Key: "label", Vault: "vault", Item: "item", Field: "password"}}, "op-secret"},
		{"op id", v1.HelmFileVar{From: v1.HelmFileVarFromOp, Op: &v1.OnePasswordVaultSelector{Key: "id", Vault: "vault", Item: "item", Field: "fid"}}, "op-secret"},
		{"tfstate", v1.HelmFileVar{From: v1.HelmFileVarFromTFState, TFState: &v1.TFStateRef{Source: "infra", Address: "output.token"}}, "tf-secret"},
	}
	for _, tc := range ok {
		t.Run(tc.name, func(t *testing.T) {
			got, err := r.ResolveSecret(context.Background(), "ref", tc.ref)
			if err != nil {
				t.Fatalf("ResolveSecret: %v", err)
			}
			if got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}

	ng := []struct {
		name    string
		ref     v1.HelmFileVar
		wantSub string
	}{
		{"static", v1.HelmFileVar{From: v1.HelmFileVarFromStatic, Static: strPtr("plain")}, "must use from: env, op or tfstate"},
		{"empty from", v1.HelmFileVar{}, "must use from: env, op or tfstate"},
		{"unknown from", v1.HelmFileVar{From: "vault"}, "must use from: env, op or tfstate"},
		{"tfstate non-string", v1.HelmFileVar{From: v1.HelmFileVarFromTFState, TFState: &v1.TFStateRef{Source: "infra", Address: "output.list"}}, "must resolve to a string"},
		{"env unset", v1.HelmFileVar{From: v1.HelmFileVarFromEnv, Env: strPtr("TAZUNA_TEST_VARSOURCE_UNSET")}, "is not set"},
		{"op field missing", v1.HelmFileVar{From: v1.HelmFileVarFromOp, Op: &v1.OnePasswordVaultSelector{Key: "label", Vault: "vault", Item: "item", Field: "nope"}}, "not found"},
	}
	for _, tc := range ng {
		t.Run(tc.name, func(t *testing.T) {
			_, err := r.ResolveSecret(context.Background(), "ref", tc.ref)
			if err == nil {
				t.Fatal("expected error")
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("error %q does not contain %q", err, tc.wantSub)
			}
		})
	}
}

func TestResolveSecret_NoClients(t *testing.T) {
	r := Resolver{}
	if _, err := r.ResolveSecret(context.Background(), "ref", v1.HelmFileVar{From: v1.HelmFileVarFromOp, Op: &v1.OnePasswordVaultSelector{Key: "label", Vault: "v", Item: "i", Field: "f"}}); err == nil {
		t.Error("expected error for op without client")
	}
	if _, err := r.ResolveSecret(context.Background(), "ref", v1.HelmFileVar{From: v1.HelmFileVarFromTFState, TFState: &v1.TFStateRef{Source: "s", Address: "output.x"}}); err == nil {
		t.Error("expected error for tfstate without resolver")
	}
}

func TestResolve_Static(t *testing.T) {
	r := Resolver{}
	got, err := r.Resolve(context.Background(), "v", v1.HelmFileVar{From: v1.HelmFileVarFromStatic, StaticSlice: []string{"a", "b"}})
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if s, ok := got.([]string); !ok || len(s) != 2 {
		t.Errorf("got %#v", got)
	}
	if _, err := r.Resolve(context.Background(), "v", v1.HelmFileVar{From: v1.HelmFileVarFromStatic}); err == nil {
		t.Error("expected error for static without value")
	}
}

func TestIsSecretSource(t *testing.T) {
	for from, want := range map[string]bool{"env": true, "op": true, "tfstate": true, "static": false, "": false, "x": false} {
		if got := IsSecretSource(from); got != want {
			t.Errorf("IsSecretSource(%q) = %v, want %v", from, got, want)
		}
	}
}
