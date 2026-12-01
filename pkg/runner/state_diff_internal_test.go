package runner

import (
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
)

// TestGetDefaultNamespace は sync / plan / state diff が namespace を補完する際に使う
// defaultNamespace が、通常 apply (委譲先 manager) と同じ値になることを検証する。
// ORAS の delegate 設定を見ないと、state key と適用先 namespace が通常 apply と食い違う。
func TestGetDefaultNamespace(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		m    v1.Manifest
		want string
	}{
		{
			name: "kustomize",
			m: v1.Manifest{
				Type:      v1.ManifestTypeKustomize,
				Kustomize: &v1.ManifestKustomize{DefaultNamespace: "kust-ns"},
			},
			want: "kust-ns",
		},
		{
			name: "helmfile",
			m: v1.Manifest{
				Type:     v1.ManifestTypeHelmfile,
				Helmfile: &v1.ManifestHelmfile{DefaultNamespace: "helm-ns"},
			},
			want: "helm-ns",
		},
		{
			name: "oras with helmfile delegate",
			m: v1.Manifest{
				Type: v1.ManifestTypeORAS,
				ORAS: &v1.ManifestORAS{
					Delegate: v1.ORASDelegate{
						Type:     v1.ORASDelegateTypeHelmfile,
						Helmfile: &v1.ManifestHelmfile{DefaultNamespace: "oras-helm-ns"},
					},
				},
			},
			want: "oras-helm-ns",
		},
		{
			name: "oras with kustomize delegate",
			m: v1.Manifest{
				Type: v1.ManifestTypeORAS,
				ORAS: &v1.ManifestORAS{
					Delegate: v1.ORASDelegate{
						Type:      v1.ORASDelegateTypeKustomize,
						Kustomize: &v1.ManifestKustomize{DefaultNamespace: "oras-kust-ns"},
					},
				},
			},
			want: "oras-kust-ns",
		},
		{
			name: "oras delegate type mismatches configured delegate",
			m: v1.Manifest{
				Type: v1.ManifestTypeORAS,
				ORAS: &v1.ManifestORAS{
					Delegate: v1.ORASDelegate{
						Type:     v1.ORASDelegateTypeKustomize,
						Helmfile: &v1.ManifestHelmfile{DefaultNamespace: "unused"},
					},
				},
			},
			want: "",
		},
		{
			name: "oras without delegate config",
			m: v1.Manifest{
				Type: v1.ManifestTypeORAS,
				ORAS: &v1.ManifestORAS{
					Delegate: v1.ORASDelegate{Type: v1.ORASDelegateTypeHelmfile},
				},
			},
			want: "",
		},
		{
			name: "oras without spec",
			m:    v1.Manifest{Type: v1.ManifestTypeORAS},
			want: "",
		},
		{
			name: "genesissecret",
			m:    v1.Manifest{Type: v1.ManifestTypeGenesisSecret},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := getDefaultNamespace(tt.m); got != tt.want {
				t.Errorf("getDefaultNamespace() = %q, want %q", got, tt.want)
			}
		})
	}
}
