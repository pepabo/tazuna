package cmd

import (
	"testing"

	"github.com/pepabo/tazuna/pkg/runner"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestApplyOptionsFromFlags(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		args    []string
		want    runner.ApplyOptions
		wantErr string
	}{
		{
			name: "defaults",
			args: nil,
			want: runner.ApplyOptions{Parallelism: 10},
		},
		{
			name: "sync prune with max-prune",
			args: []string{"--sync", "--prune", "--max-prune", "3"},
			want: runner.ApplyOptions{Sync: true, Prune: true, MaxPrune: 3, Parallelism: 10},
		},
		{
			name: "max-prune 0 means unlimited",
			args: []string{"--sync", "--prune", "--max-prune", "0"},
			want: runner.ApplyOptions{Sync: true, Prune: true, Parallelism: 10},
		},
		{
			name:    "max-prune without prune",
			args:    []string{"--sync", "--max-prune", "3"},
			wantErr: "--max-prune requires --prune",
		},
		{
			name:    "max-prune 0 without prune is still rejected",
			args:    []string{"--sync", "--max-prune", "0"},
			wantErr: "--max-prune requires --prune",
		},
		{
			name:    "negative max-prune",
			args:    []string{"--sync", "--prune", "--max-prune", "-1"},
			wantErr: "--max-prune must not be negative",
		},
		{
			name:    "prune without sync",
			args:    []string{"--prune"},
			wantErr: "--prune requires --sync",
		},
		{
			name:    "atomic without sync",
			args:    []string{"--atomic"},
			wantErr: "--atomic requires --sync",
		},
		{
			name:    "parallelism below 1",
			args:    []string{"--parallelism", "0"},
			wantErr: "--parallelism must be at least 1",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			c := &cobra.Command{Use: "test"}
			addApplyFlags(c)
			require.NoError(t, c.ParseFlags(tc.args))

			got, err := applyOptionsFromFlags(c)
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
