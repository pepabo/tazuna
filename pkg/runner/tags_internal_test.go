package runner

import (
	"strings"
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
)

func TestMatchesTags(t *testing.T) {
	t.Parallel()
	m := v1.Manifest{Tags: []string{"web", "batch"}}

	tests := []struct {
		name   string
		filter []string
		want   bool
	}{
		{"empty filter matches all", nil, true},
		{"matching tag", []string{"web"}, true},
		{"one of filter matches (OR)", []string{"nomatch", "batch"}, true},
		{"no match", []string{"db"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			if got := matchesTags(m, tt.filter); got != tt.want {
				t.Errorf("matchesTags(%v) = %v, want %v", tt.filter, got, tt.want)
			}
		})
	}

	t.Run("manifest without tags does not match a filter", func(t *testing.T) {
		t.Parallel()
		if matchesTags(v1.Manifest{}, []string{"web"}) {
			t.Error("expected no match for untagged manifest")
		}
	})
}

func TestCheckTagFilteredDependencies(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		manifests   []v1.Manifest
		filter      []string
		wantErr     bool
		wantContain []string
	}{
		{
			name: "empty filter never errors",
			manifests: []v1.Manifest{
				{Name: "a", Tags: []string{"infra"}},
				{Name: "b", Tags: []string{"app"}, DependsOn: []string{"a"}},
			},
			filter: nil,
		},
		{
			name: "dependency also selected",
			manifests: []v1.Manifest{
				{Name: "a", Tags: []string{"infra"}},
				{Name: "b", Tags: []string{"app"}, DependsOn: []string{"a"}},
			},
			filter: []string{"infra", "app"},
		},
		{
			name: "dependency excluded by tags",
			manifests: []v1.Manifest{
				{Name: "a", Tags: []string{"infra"}},
				{Name: "b", Tags: []string{"app"}, DependsOn: []string{"a"}},
			},
			filter:      []string{"app"},
			wantErr:     true,
			wantContain: []string{`"b" depends on "a"`},
		},
		{
			name: "dependent itself excluded",
			manifests: []v1.Manifest{
				{Name: "a", Tags: []string{"infra"}},
				{Name: "b", Tags: []string{"app"}, DependsOn: []string{"a"}},
			},
			filter: []string{"infra"},
		},
		{
			name: "transitive dependency excluded",
			manifests: []v1.Manifest{
				{Name: "a", Tags: []string{"infra"}},
				{Name: "b", Tags: []string{"mid"}, DependsOn: []string{"a"}},
				{Name: "c", Tags: []string{"app"}, DependsOn: []string{"b"}},
			},
			filter:      []string{"mid", "app"},
			wantErr:     true,
			wantContain: []string{`"b" depends on "a"`},
		},
		{
			name: "all violations are reported",
			manifests: []v1.Manifest{
				{Name: "a", Tags: []string{"infra"}},
				{Name: "x", Tags: []string{"infra"}},
				{Name: "b", Tags: []string{"app"}, DependsOn: []string{"a", "x"}},
			},
			filter:      []string{"app"},
			wantErr:     true,
			wantContain: []string{`"b" depends on "a"`, `"b" depends on "x"`},
		},
		{
			name: "no dependsOn used",
			manifests: []v1.Manifest{
				{Name: "a", Tags: []string{"infra"}},
				{Name: "b", Tags: []string{"app"}},
			},
			filter: []string{"app"},
		},
		{
			name: "unknown reference is left to the validator",
			manifests: []v1.Manifest{
				{Name: "b", Tags: []string{"app"}, DependsOn: []string{"ghost"}},
			},
			filter: []string{"app"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := checkTagFilteredDependencies(tt.manifests, tt.filter)
			if !tt.wantErr {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			for _, s := range tt.wantContain {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("error %q does not contain %q", err.Error(), s)
				}
			}
		})
	}
}
