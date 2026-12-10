package resource

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func newObject(apiVersion, kind string, generation int64, spec, status map[string]any) *unstructured.Unstructured {
	metadata := map[string]any{"name": "test", "namespace": "default"}
	if generation > 0 {
		metadata["generation"] = generation
	}
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": apiVersion,
		"kind":       kind,
		"metadata":   metadata,
	}}
	if spec != nil {
		obj.Object["spec"] = spec
	}
	if status != nil {
		obj.Object["status"] = status
	}
	return obj
}

func conditions(conds ...map[string]any) []any {
	out := make([]any, 0, len(conds))
	for _, c := range conds {
		out = append(out, c)
	}
	return out
}

func TestIsDeploymentReady(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		generation int64
		spec       map[string]any
		status     map[string]any
		want       bool
	}{
		{
			name: "explicit zero replicas with no pods is ready",
			spec: map[string]any{"replicas": int64(0)},
			want: true,
		},
		{
			name: "explicit zero replicas with old pods still terminating is not ready",
			spec: map[string]any{"replicas": int64(0)},
			status: map[string]any{
				"replicas":          int64(2),
				"readyReplicas":     int64(2),
				"availableReplicas": int64(2),
			},
			want: false,
		},
		{
			name: "missing spec.replicas (default 1) with no status is not ready",
			// spec.replicas 欠落はデフォルト 1 なので、status が伴わない限り
			// ready ではない (欠落を 0 と同一視しない)
			spec: map[string]any{},
			want: false,
		},
		{
			name: "missing spec.replicas with ready status is ready",
			spec: map[string]any{},
			status: map[string]any{
				"replicas":          int64(1),
				"updatedReplicas":   int64(1),
				"readyReplicas":     int64(1),
				"availableReplicas": int64(1),
			},
			want: true,
		},
		{
			name: "replicas not yet ready",
			spec: map[string]any{"replicas": int64(2)},
			status: map[string]any{
				"replicas":          int64(2),
				"updatedReplicas":   int64(2),
				"readyReplicas":     int64(1),
				"availableReplicas": int64(1),
			},
			want: false,
		},
		{
			name:       "stale status (observedGeneration behind) is not ready",
			generation: 2,
			spec:       map[string]any{"replicas": int64(1)},
			status: map[string]any{
				"observedGeneration": int64(1),
				"replicas":           int64(1),
				"updatedReplicas":    int64(1),
				"readyReplicas":      int64(1),
				"availableReplicas":  int64(1),
			},
			want: false,
		},
		{
			name:       "observed latest generation and fully rolled out is ready",
			generation: 2,
			spec:       map[string]any{"replicas": int64(1)},
			status: map[string]any{
				"observedGeneration": int64(2),
				"replicas":           int64(1),
				"updatedReplicas":    int64(1),
				"readyReplicas":      int64(1),
				"availableReplicas":  int64(1),
			},
			want: true,
		},
		{
			name: "not all replicas updated is not ready",
			spec: map[string]any{"replicas": int64(2)},
			status: map[string]any{
				"replicas":          int64(2),
				"updatedReplicas":   int64(1),
				"readyReplicas":     int64(2),
				"availableReplicas": int64(2),
			},
			want: false,
		},
		{
			name: "old replicas still present (surge) is not ready",
			spec: map[string]any{"replicas": int64(2)},
			status: map[string]any{
				"replicas":          int64(3),
				"updatedReplicas":   int64(2),
				"readyReplicas":     int64(3),
				"availableReplicas": int64(3),
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := IsDeploymentReady(newObject("apps/v1", "Deployment", tt.generation, tt.spec, tt.status))
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIsStatefulSetReady(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		generation int64
		spec       map[string]any
		status     map[string]any
		want       bool
	}{
		{
			name: "explicit zero replicas is ready",
			spec: map[string]any{"replicas": int64(0)},
			want: true,
		},
		{
			name: "missing spec.replicas with no status is not ready",
			spec: map[string]any{},
			want: false,
		},
		{
			name: "missing spec.replicas with ready status is ready",
			spec: map[string]any{},
			status: map[string]any{
				"replicas":        int64(1),
				"readyReplicas":   int64(1),
				"updatedReplicas": int64(1),
				"currentRevision": "rev-1",
				"updateRevision":  "rev-1",
			},
			want: true,
		},
		{
			name:       "stale status (observedGeneration behind) is not ready",
			generation: 3,
			spec:       map[string]any{"replicas": int64(1)},
			status: map[string]any{
				"observedGeneration": int64(2),
				"replicas":           int64(1),
				"readyReplicas":      int64(1),
				"updatedReplicas":    int64(1),
			},
			want: false,
		},
		{
			name: "rolling update in progress (revision mismatch) is not ready",
			spec: map[string]any{"replicas": int64(2)},
			status: map[string]any{
				"replicas":        int64(2),
				"readyReplicas":   int64(2),
				"updatedReplicas": int64(2),
				"currentRevision": "rev-1",
				"updateRevision":  "rev-2",
			},
			want: false,
		},
		{
			name: "not all replicas updated is not ready",
			spec: map[string]any{"replicas": int64(3)},
			status: map[string]any{
				"replicas":        int64(3),
				"readyReplicas":   int64(3),
				"updatedReplicas": int64(1),
			},
			want: false,
		},
		{
			name: "partition reached is ready",
			spec: map[string]any{
				"replicas": int64(3),
				"updateStrategy": map[string]any{
					"type":          "RollingUpdate",
					"rollingUpdate": map[string]any{"partition": int64(2)},
				},
			},
			status: map[string]any{
				"replicas":        int64(3),
				"readyReplicas":   int64(3),
				"updatedReplicas": int64(1),
				"currentRevision": "rev-1",
				"updateRevision":  "rev-2",
			},
			want: true,
		},
		{
			name: "partition not yet reached is not ready",
			spec: map[string]any{
				"replicas": int64(3),
				"updateStrategy": map[string]any{
					"type":          "RollingUpdate",
					"rollingUpdate": map[string]any{"partition": int64(1)},
				},
			},
			status: map[string]any{
				"replicas":        int64(3),
				"readyReplicas":   int64(3),
				"updatedReplicas": int64(1),
			},
			want: false,
		},
		{
			name: "OnDelete does not wait for update",
			spec: map[string]any{
				"replicas":       int64(2),
				"updateStrategy": map[string]any{"type": "OnDelete"},
			},
			status: map[string]any{
				"replicas":        int64(2),
				"readyReplicas":   int64(2),
				"updatedReplicas": int64(0),
				"currentRevision": "rev-1",
				"updateRevision":  "rev-2",
			},
			want: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := IsStatefulSetReady(newObject("apps/v1", "StatefulSet", tt.generation, tt.spec, tt.status))
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIsDaemonSetReady(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		generation int64
		spec       map[string]any
		status     map[string]any
		want       bool
	}{
		{
			name: "no target nodes is ready",
			status: map[string]any{
				"desiredNumberScheduled": int64(0),
				"numberReady":            int64(0),
			},
			want: true,
		},
		{
			name: "all pods ready, available and updated is ready",
			status: map[string]any{
				"desiredNumberScheduled": int64(3),
				"numberReady":            int64(3),
				"numberAvailable":        int64(3),
				"updatedNumberScheduled": int64(3),
			},
			want: true,
		},
		{
			name: "pods not ready",
			status: map[string]any{
				"desiredNumberScheduled": int64(3),
				"numberReady":            int64(2),
				"numberAvailable":        int64(2),
				"updatedNumberScheduled": int64(3),
			},
			want: false,
		},
		{
			name: "pods not yet updated",
			status: map[string]any{
				"desiredNumberScheduled": int64(3),
				"numberReady":            int64(3),
				"numberAvailable":        int64(3),
				"updatedNumberScheduled": int64(1),
			},
			want: false,
		},
		{
			name: "OnDelete does not wait for update",
			spec: map[string]any{"updateStrategy": map[string]any{"type": "OnDelete"}},
			status: map[string]any{
				"desiredNumberScheduled": int64(3),
				"numberReady":            int64(3),
				"numberAvailable":        int64(3),
				"updatedNumberScheduled": int64(0),
			},
			want: true,
		},
		{
			name:       "stale status (observedGeneration behind) is not ready",
			generation: 2,
			status: map[string]any{
				"observedGeneration":     int64(1),
				"desiredNumberScheduled": int64(0),
			},
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := IsDaemonSetReady(newObject("apps/v1", "DaemonSet", tt.generation, tt.spec, tt.status))
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIsJobReady(t *testing.T) {
	t.Parallel()

	t.Run("complete job is ready", func(t *testing.T) {
		t.Parallel()
		got, err := IsJobReady(newObject("batch/v1", "Job", 0, nil, map[string]any{
			"conditions": conditions(map[string]any{"type": "Complete", "status": "True"}),
		}))
		require.NoError(t, err)
		assert.True(t, got)
	})

	t.Run("running job is not ready", func(t *testing.T) {
		t.Parallel()
		got, err := IsJobReady(newObject("batch/v1", "Job", 0, nil, map[string]any{"active": int64(1)}))
		require.NoError(t, err)
		assert.False(t, got)
	})

	t.Run("failed job returns error", func(t *testing.T) {
		t.Parallel()
		got, err := IsJobReady(newObject("batch/v1", "Job", 0, nil, map[string]any{
			"conditions": conditions(map[string]any{
				"type":    "Failed",
				"status":  "True",
				"reason":  "BackoffLimitExceeded",
				"message": "Job has reached the specified backoff limit",
			}),
		}))
		require.Error(t, err)
		assert.Contains(t, err.Error(), "BackoffLimitExceeded")
		assert.False(t, got)
	})
}

func TestIsCRDReady(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		status map[string]any
		want   bool
	}{
		{
			name: "established is ready",
			status: map[string]any{"conditions": conditions(
				map[string]any{"type": "NamesAccepted", "status": "True"},
				map[string]any{"type": "Established", "status": "True"},
			)},
			want: true,
		},
		{
			name:   "not established is not ready",
			status: map[string]any{"conditions": conditions(map[string]any{"type": "Established", "status": "False"})},
			want:   false,
		},
		{
			name: "no conditions is not ready",
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := IsCRDReady(newObject("apiextensions.k8s.io/v1", "CustomResourceDefinition", 0, nil, tt.status))
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIsPVCReady(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		status  map[string]any
		want    bool
		wantErr string
	}{
		{name: "bound is ready", status: map[string]any{"phase": "Bound"}, want: true},
		{name: "pending is not ready", status: map[string]any{"phase": "Pending"}, want: false},
		{name: "no status is not ready", want: false},
		{name: "lost returns error", status: map[string]any{"phase": "Lost"}, wantErr: "is lost"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := IsPVCReady(newObject("v1", "PersistentVolumeClaim", 0, nil, tt.status))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Contains(t, err.Error(), "default/test")
				assert.False(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIsGenericReady(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		generation int64
		status     map[string]any
		want       bool
		wantErr    string
	}{
		{name: "no status is ready", generation: 1, want: true},
		{name: "status without conditions is ready", status: map[string]any{"phase": "Active"}, want: true},
		{
			name:   "ready true is ready",
			status: map[string]any{"conditions": conditions(map[string]any{"type": "Ready", "status": "True"})},
			want:   true,
		},
		{
			name:   "ready false is not ready",
			status: map[string]any{"conditions": conditions(map[string]any{"type": "Ready", "status": "False"})},
			want:   false,
		},
		{
			name:   "ready unknown is not ready",
			status: map[string]any{"conditions": conditions(map[string]any{"type": "Ready", "status": "Unknown"})},
			want:   false,
		},
		{
			name:   "unrelated conditions only is ready",
			status: map[string]any{"conditions": conditions(map[string]any{"type": "Synced", "status": "False"})},
			want:   true,
		},
		{
			name: "reconciling true is not ready even if ready true",
			status: map[string]any{"conditions": conditions(
				map[string]any{"type": "Ready", "status": "True"},
				map[string]any{"type": "Reconciling", "status": "True"},
			)},
			want: false,
		},
		{
			name: "reconciling false falls through to ready",
			status: map[string]any{"conditions": conditions(
				map[string]any{"type": "Reconciling", "status": "False"},
				map[string]any{"type": "Ready", "status": "True"},
			)},
			want: true,
		},
		{
			name: "stalled true returns error",
			status: map[string]any{"conditions": conditions(map[string]any{
				"type": "Stalled", "status": "True", "reason": "InvalidSpec", "message": "spec.foo is invalid",
			})},
			wantErr: "InvalidSpec",
		},
		{
			name:       "stale observedGeneration is not ready",
			generation: 2,
			status: map[string]any{
				"observedGeneration": int64(1),
				"conditions":         conditions(map[string]any{"type": "Ready", "status": "True"}),
			},
			want: false,
		},
		{
			name:       "stale observedGeneration wins over stalled",
			generation: 2,
			status: map[string]any{
				"observedGeneration": int64(1),
				"conditions":         conditions(map[string]any{"type": "Stalled", "status": "True"}),
			},
			want: false,
		},
		{
			name:       "current observedGeneration with ready true is ready",
			generation: 2,
			status: map[string]any{
				"observedGeneration": int64(2),
				"conditions":         conditions(map[string]any{"type": "Ready", "status": "True"}),
			},
			want: true,
		},
		{
			name:       "missing observedGeneration is not checked",
			generation: 3,
			status:     map[string]any{"conditions": conditions(map[string]any{"type": "Ready", "status": "True"})},
			want:       true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := IsGenericReady(newObject("example.com/v1", "Widget", tt.generation, nil, tt.status))
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				assert.Contains(t, err.Error(), "Widget default/test")
				assert.False(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}

func TestIsReady_DispatchesByGroupKind(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		obj  *unstructured.Unstructured
		want bool
	}{
		{
			name: "apps Deployment without status is not ready",
			obj:  newObject("apps/v1", "Deployment", 0, map[string]any{}, nil),
			want: false,
		},
		{
			name: "custom resource named Deployment in another group is ready",
			obj:  newObject("example.com/v1", "Deployment", 0, map[string]any{}, nil),
			want: true,
		},
		{
			name: "batch Job without status is not ready",
			obj:  newObject("batch/v1", "Job", 0, nil, nil),
			want: false,
		},
		{
			name: "CRD without status is not ready",
			obj:  newObject("apiextensions.k8s.io/v1", "CustomResourceDefinition", 0, nil, nil),
			want: false,
		},
		{
			name: "ConfigMap is ready",
			obj:  newObject("v1", "ConfigMap", 0, nil, nil),
			want: true,
		},
		{
			name: "core PersistentVolumeClaim without status is not ready",
			obj:  newObject("v1", "PersistentVolumeClaim", 0, nil, nil),
			want: false,
		},
		{
			name: "custom resource named PersistentVolumeClaim in another group uses generic check",
			obj:  newObject("example.com/v1", "PersistentVolumeClaim", 0, nil, nil),
			want: true,
		},
		{
			name: "custom resource with ready false is not ready",
			obj: newObject("cert-manager.io/v1", "Certificate", 0, nil, map[string]any{
				"conditions": conditions(map[string]any{"type": "Ready", "status": "False"}),
			}),
			want: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			got, err := IsReady(tt.obj)
			assert.NoError(t, err)
			assert.Equal(t, tt.want, got)
		})
	}
}
