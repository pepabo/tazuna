package oras

import (
	"context"
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"oras.land/oras-go/v2/registry/remote/auth"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/varsource"
)

// stubStore は credentials.Store を満たすテスト用 fake です。
type stubStore struct {
	creds map[string]auth.Credential
	err   error
}

func (s *stubStore) Get(_ context.Context, server string) (auth.Credential, error) {
	if s.err != nil {
		return auth.EmptyCredential, s.err
	}
	if c, ok := s.creds[server]; ok {
		return c, nil
	}
	return auth.EmptyCredential, nil
}

func (s *stubStore) Put(_ context.Context, _ string, _ auth.Credential) error {
	return nil
}

func (s *stubStore) Delete(_ context.Context, _ string) error {
	return nil
}

func strPtr(s string) *string { return &s }

func envRef(name string) *v1.HelmFileVar {
	return &v1.HelmFileVar{From: v1.HelmFileVarFromEnv, Env: strPtr(name)}
}

// countingResolver は ResolveSecret の呼び出し回数を数える SecretResolver です。
type countingResolver struct {
	inner SecretResolver
	calls int
}

func (c *countingResolver) ResolveSecret(ctx context.Context, name string, v v1.HelmFileVar) (string, error) {
	c.calls++
	return c.inner.ResolveSecret(ctx, name, v)
}

func TestCredentialResolver_OverridePriority(t *testing.T) {
	t.Setenv("TAZUNA_TEST_ORAS_USER", "env-user")
	t.Setenv("TAZUNA_TEST_ORAS_TOKEN", "env-token")

	store := &stubStore{
		creds: map[string]auth.Credential{
			"example.com": {Username: "from-store", Password: "store-pass"},
		},
	}
	r := NewCredentialResolverWithStore(store).WithSecretResolver(varsource.Resolver{})
	ctx := context.Background()

	t.Run("override wins when username and passwordFrom are set", func(t *testing.T) {
		got, err := r.Resolve(ctx, "example.com", &v1.ORASAuth{
			Username:     "alice",
			PasswordFrom: envRef("TAZUNA_TEST_ORAS_TOKEN"),
		})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if got.Username != "alice" || got.Password != "env-token" {
			t.Errorf("got %+v, want alice/env-token", got)
		}
	})

	t.Run("usernameFrom and passwordFrom are resolved", func(t *testing.T) {
		got, err := r.Resolve(ctx, "example.com", &v1.ORASAuth{
			UsernameFrom: envRef("TAZUNA_TEST_ORAS_USER"),
			PasswordFrom: envRef("TAZUNA_TEST_ORAS_TOKEN"),
		})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if got.Username != "env-user" || got.Password != "env-token" {
			t.Errorf("got %+v, want env-user/env-token", got)
		}
	})

	t.Run("override wins when only passwordFrom is set", func(t *testing.T) {
		got, err := r.Resolve(ctx, "example.com", &v1.ORASAuth{PasswordFrom: envRef("TAZUNA_TEST_ORAS_TOKEN")})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if got.Username != "" || got.Password != "env-token" {
			t.Errorf("got %+v, want only password set", got)
		}
	})

	t.Run("empty override falls back to store", func(t *testing.T) {
		got, err := r.Resolve(ctx, "example.com", &v1.ORASAuth{})
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if got.Username != "from-store" || got.Password != "store-pass" {
			t.Errorf("got %+v, want from-store/store-pass", got)
		}
	})

	t.Run("nil override goes to store", func(t *testing.T) {
		got, err := r.Resolve(ctx, "example.com", nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if got.Username != "from-store" {
			t.Errorf("got %+v", got)
		}
	})
}

func TestCredentialResolver_RejectsInsecureOverride(t *testing.T) {
	t.Setenv("TAZUNA_TEST_ORAS_TOKEN", "env-token")
	static := "s3cret"

	cases := []struct {
		name     string
		override *v1.ORASAuth
		resolver SecretResolver
		wantSub  string
	}{
		{
			name:     "plain text password",
			override: &v1.ORASAuth{Username: "alice", Password: "s3cret"},
			resolver: varsource.Resolver{},
			wantSub:  "plain text password",
		},
		{
			name:     "plain text password only",
			override: &v1.ORASAuth{Password: "s3cret"},
			resolver: varsource.Resolver{},
			wantSub:  "plain text password",
		},
		{
			name:     "passwordFrom static",
			override: &v1.ORASAuth{PasswordFrom: &v1.HelmFileVar{From: v1.HelmFileVarFromStatic, Static: &static}},
			resolver: varsource.Resolver{},
			wantSub:  "must use from: env, op or tfstate",
		},
		{
			name:     "username and usernameFrom",
			override: &v1.ORASAuth{Username: "alice", UsernameFrom: envRef("TAZUNA_TEST_ORAS_TOKEN")},
			resolver: varsource.Resolver{},
			wantSub:  "mutually exclusive",
		},
		{
			name:     "env not set",
			override: &v1.ORASAuth{PasswordFrom: envRef("TAZUNA_TEST_ORAS_UNSET")},
			resolver: varsource.Resolver{},
			wantSub:  "TAZUNA_TEST_ORAS_UNSET is not set",
		},
		{
			name:     "no secret resolver",
			override: &v1.ORASAuth{PasswordFrom: envRef("TAZUNA_TEST_ORAS_TOKEN")},
			resolver: nil,
			wantSub:  "no secret resolver",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store := &stubStore{creds: map[string]auth.Credential{"example.com": {Username: "from-store", Password: "store-pass"}}}
			r := NewCredentialResolverWithStore(store)
			if tc.resolver != nil {
				r.WithSecretResolver(tc.resolver)
			}
			got, err := r.Resolve(context.Background(), "example.com", tc.override)
			if err == nil {
				t.Fatalf("expected error, got %+v", got)
			}
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("error %q does not contain %q", err, tc.wantSub)
			}
			if strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "env-token") {
				t.Errorf("error leaks secret value: %q", err)
			}
			if got != auth.EmptyCredential {
				t.Errorf("got %+v, want EmptyCredential", got)
			}
		})
	}
}

func TestCredentialResolver_SecretsNotResolvedWithoutOverride(t *testing.T) {
	counter := &countingResolver{inner: varsource.Resolver{}}
	r := NewCredentialResolverWithStore(nil).WithSecretResolver(counter)

	if _, err := r.Resolve(context.Background(), "example.com", nil); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if _, err := r.Resolve(context.Background(), "example.com", &v1.ORASAuth{}); err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if counter.calls != 0 {
		t.Errorf("ResolveSecret called %d times, want 0", counter.calls)
	}
}

func TestCredentialResolver_StoreError(t *testing.T) {
	store := &stubStore{err: errors.New("boom")}
	r := NewCredentialResolverWithStore(store)

	got, err := r.Resolve(context.Background(), "example.com", nil)
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if got != auth.EmptyCredential {
		t.Errorf("got %+v, want EmptyCredential", got)
	}
}

func TestCredentialResolver_DockerConfig(t *testing.T) {
	// 最小限の docker config.json を作成し DOCKER_CONFIG を向ける。
	dir := t.TempDir()
	encoded := base64.StdEncoding.EncodeToString([]byte("alice:s3cret"))
	configJSON := `{
  "auths": {
    "localhost:5000": {
      "auth": "` + encoded + `"
    }
  }
}`
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(configJSON), 0o600); err != nil {
		t.Fatalf("write config.json: %v", err)
	}
	t.Setenv("DOCKER_CONFIG", dir)

	r, err := NewCredentialResolver()
	if err != nil {
		t.Fatalf("NewCredentialResolver: %v", err)
	}

	t.Run("registered registry resolves credential", func(t *testing.T) {
		got, err := r.Resolve(context.Background(), "localhost:5000", nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if got.Username != "alice" || got.Password != "s3cret" {
			t.Errorf("got %+v, want alice/s3cret", got)
		}
	})

	t.Run("unregistered registry falls back to anonymous", func(t *testing.T) {
		got, err := r.Resolve(context.Background(), "registry.example.com", nil)
		if err != nil {
			t.Fatalf("Resolve: %v", err)
		}
		if got != auth.EmptyCredential {
			t.Errorf("got %+v, want EmptyCredential", got)
		}
	})
}

func TestCredentialResolver_NilStore_AnonymousFallback(t *testing.T) {
	r := NewCredentialResolverWithStore(nil)

	got, err := r.Resolve(context.Background(), "any.example.com", nil)
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if got != auth.EmptyCredential {
		t.Errorf("got %+v, want EmptyCredential", got)
	}
}

func TestCredentialResolver_Cache_NotNil(t *testing.T) {
	r := NewCredentialResolverWithStore(nil)
	if r.Cache() == nil {
		t.Error("Cache() returned nil")
	}
}
