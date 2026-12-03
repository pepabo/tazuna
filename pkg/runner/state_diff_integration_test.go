//go:build integration

package runner_test

import (
	"bytes"
	"context"
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestStateDiff_NoStateReportsAdded は state が無い manifest を diff すると、
// 描画したリソースが added として出力され、差分ありを返すことを縛る。
func TestStateDiff_NoStateReportsAdded(t *testing.T) {
	t.Parallel()

	c := newFakeClientBuilder().Build()
	r := runner.NewTazunaRunner(discardLogger(), c, nil)
	tazuna := makeDriftTazuna("kustomize", "testdata/ok/kustomize")

	var buf bytes.Buffer
	hasDiff, err := r.StateDiff(context.Background(), tazuna,
		"tazuna.yaml", &buf)
	require.NoError(t, err)
	assert.True(t, hasDiff)

	out := buf.String()
	assert.Contains(t, out, "Manifest: kustomize")
	assert.Contains(t, out, "added")
	assert.NotContains(t, out, "No changes detected.")
}

// TestStateDiff_AfterApplyNoChanges は apply 直後に diff すると差分なしを返し、
// "No changes detected." が出力されることを縛る。
func TestStateDiff_AfterApplyNoChanges(t *testing.T) {
	t.Parallel()

	c := newFakeClientBuilder().Build()
	r := runner.NewTazunaRunner(discardLogger(), c, nil)
	tazuna := makeDriftTazuna("kustomize", "testdata/ok/kustomize")
	require.NoError(t, r.ApplyToCluster(context.Background(), tazuna))

	var buf bytes.Buffer
	hasDiff, err := r.StateDiff(context.Background(), tazuna,
		"tazuna.yaml", &buf)
	require.NoError(t, err)
	assert.False(t, hasDiff)
	assert.Contains(t, buf.String(), "No changes detected.")
}

// TestStateDiff_GenesisSecretAlwaysSync は GenesisSecret が apply 済みでも
// always-sync として出力され、差分ありを返すことを縛る。
func TestStateDiff_GenesisSecretAlwaysSync(t *testing.T) {
	t.Parallel()

	c := newFakeClientBuilder().Build()
	r := runner.NewTazunaRunner(discardLogger(), c, nil)
	tazuna := v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{
					Name: "genesis-secret-manifest",
					Type: v1.ManifestTypeGenesisSecret,
					Path: "testdata/include/secret.yaml",
				},
			},
		},
	}
	require.NoError(t, r.ApplyToCluster(context.Background(), tazuna))

	var buf bytes.Buffer
	hasDiff, err := r.StateDiff(context.Background(), tazuna,
		"tazuna.yaml", &buf)
	require.NoError(t, err)
	assert.True(t, hasDiff)
	assert.Contains(t, buf.String(), "always-sync")
}
