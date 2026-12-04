package resource

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func TestIsResourceReady_NotFound(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()

	tests := []struct {
		name string
		obj  *unstructured.Unstructured
		want bool
	}{
		{
			// ttlSecondsAfterFinished で完了後に消えた Job は完了扱いにする
			name: "missing Job is treated as completed",
			obj:  newObject("batch/v1", "Job", 0, nil, nil),
			want: true,
		},
		{
			name: "missing Deployment is not ready",
			obj:  newObject("apps/v1", "Deployment", 0, nil, nil),
			want: false,
		},
		{
			name: "missing ConfigMap is not ready",
			obj:  newObject("v1", "ConfigMap", 0, nil, nil),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := isResourceReady(context.Background(), c, logger, tt.obj)
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIsResourceReady_FailedJobReturnsError(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	job := newObject("batch/v1", "Job", 0, nil, map[string]any{
		"conditions": conditions(map[string]any{"type": "Failed", "status": "True", "reason": "DeadlineExceeded"}),
	})
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(job.DeepCopy()).Build()

	_, err := isResourceReady(context.Background(), c, logger, job)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "DeadlineExceeded")
}
