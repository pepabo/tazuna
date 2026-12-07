package validator_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/validator"
)

func orasManifestWithAuth(a *v1.ORASAuth) *v1.ManifestORAS {
	return &v1.ManifestORAS{
		Reference: "ghcr.io/example/foo:v1",
		Auth:      a,
		Delegate:  v1.ORASDelegate{Type: v1.ORASDelegateTypeKustomize},
	}
}

func TestValidateManifestORAS_Auth(t *testing.T) {
	t.Parallel()

	env := "REGISTRY_TOKEN"
	static := "s3cret"
	envRef := &v1.HelmFileVar{From: v1.HelmFileVarFromEnv, Env: &env}

	ok := map[string]*v1.ORASAuth{
		"no auth":                       nil,
		"empty auth":                    {},
		"username and passwordFrom":     {Username: "ci-bot", PasswordFrom: envRef},
		"usernameFrom and passwordFrom": {UsernameFrom: envRef, PasswordFrom: envRef},
		"passwordFrom op": {PasswordFrom: &v1.HelmFileVar{From: v1.HelmFileVarFromOp, Op: &v1.OnePasswordVaultSelector{
			Key: v1.HelmFileVarOpKeyLabel, Vault: "v", Item: "i", Field: "password",
		}}},
		"passwordFrom tfstate": {PasswordFrom: &v1.HelmFileVar{From: v1.HelmFileVarFromTFState, TFState: &v1.TFStateRef{Source: "s", Address: "output.token"}}},
	}
	for name, a := range ok {
		t.Run("ok/"+name, func(t *testing.T) {
			t.Parallel()
			require.NoError(t, validator.ValidateManifestORAS(orasManifestWithAuth(a)))
		})
	}

	ng := []struct {
		name    string
		auth    *v1.ORASAuth
		wantSub string
	}{
		{"plain password", &v1.ORASAuth{Username: "ci-bot", Password: "s3cret"}, "oras.auth.password must not be written in plain text"},
		{"plain password with passwordFrom", &v1.ORASAuth{Password: "s3cret", PasswordFrom: envRef}, "oras.auth.password must not be written in plain text"},
		{"username and usernameFrom", &v1.ORASAuth{Username: "ci-bot", UsernameFrom: envRef}, "mutually exclusive"},
		{"passwordFrom static", &v1.ORASAuth{PasswordFrom: &v1.HelmFileVar{From: v1.HelmFileVarFromStatic, Static: &static}}, `oras.auth.passwordFrom must use from: env, op or tfstate (got "static")`},
		{"usernameFrom static", &v1.ORASAuth{UsernameFrom: &v1.HelmFileVar{From: v1.HelmFileVarFromStatic, Static: &static}}, `oras.auth.usernameFrom must use from: env, op or tfstate (got "static")`},
		{"passwordFrom without from", &v1.ORASAuth{PasswordFrom: &v1.HelmFileVar{Env: &env}}, `oras.auth.passwordFrom must use from: env, op or tfstate (got "")`},
		{"passwordFrom env without env", &v1.ORASAuth{PasswordFrom: &v1.HelmFileVar{From: v1.HelmFileVarFromEnv}}, "has From env but no env field"},
		{"passwordFrom op incomplete", &v1.ORASAuth{PasswordFrom: &v1.HelmFileVar{From: v1.HelmFileVarFromOp, Op: &v1.OnePasswordVaultSelector{Vault: "v"}}}, "oras.auth.passwordFrom"},
		{"passwordFrom tfstate without address", &v1.ORASAuth{PasswordFrom: &v1.HelmFileVar{From: v1.HelmFileVarFromTFState, TFState: &v1.TFStateRef{Source: "s"}}}, "tfstate.address is required"},
	}
	for _, tc := range ng {
		t.Run("ng/"+tc.name, func(t *testing.T) {
			t.Parallel()
			err := validator.ValidateManifestORAS(orasManifestWithAuth(tc.auth))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantSub)
			assert.NotContains(t, err.Error(), "s3cret")
		})
	}
}

func TestValidateTazunaSpec_ORASAuthTFStateReferences(t *testing.T) {
	t.Parallel()

	manifest := func(source string) v1.Manifest {
		return v1.Manifest{Name: "bundle", Type: v1.ManifestTypeORAS, ORAS: orasManifestWithAuth(&v1.ORASAuth{
			PasswordFrom: &v1.HelmFileVar{From: v1.HelmFileVarFromTFState, TFState: &v1.TFStateRef{Source: source, Address: "output.token"}},
		})}
	}

	t.Run("ok", func(t *testing.T) {
		t.Parallel()
		spec := v1.TazunaSpec{TFStates: []v1.TFStateSource{s3Source("registry")}, Manifests: []v1.Manifest{manifest("registry")}}
		require.NoError(t, validator.ValidateTazunaSpec(&spec, ""))
	})

	t.Run("undeclared source", func(t *testing.T) {
		t.Parallel()
		spec := v1.TazunaSpec{TFStates: []v1.TFStateSource{s3Source("registry")}, Manifests: []v1.Manifest{manifest("other")}}
		err := validator.ValidateTazunaSpec(&spec, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), `oras.auth.passwordFrom refers to tfstate source "other" which is not declared in spec.tfstates`)
	})

	t.Run("plain password rejected through spec validation", func(t *testing.T) {
		t.Parallel()
		spec := v1.TazunaSpec{Manifests: []v1.Manifest{{Name: "bundle", Type: v1.ManifestTypeORAS, ORAS: orasManifestWithAuth(&v1.ORASAuth{Password: "s3cret"})}}}
		err := validator.ValidateTazunaSpec(&spec, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "oras.auth.password must not be written in plain text")
	})
}
