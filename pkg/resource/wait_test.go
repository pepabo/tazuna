package resource

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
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

// named は newObject で作ったオブジェクトに名前を付けて返す。
func named(obj *unstructured.Unstructured, name string) *unstructured.Unstructured {
	obj.SetName(name)
	return obj
}

func readyDeployment(name string) *unstructured.Unstructured {
	return named(newObject("apps/v1", "Deployment", 1,
		map[string]any{"replicas": int64(1)},
		map[string]any{"observedGeneration": int64(1), "replicas": int64(1), "updatedReplicas": int64(1), "readyReplicas": int64(1), "availableReplicas": int64(1)},
	), name)
}

func TestWaitForReady_EmptyReturnsImmediately(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).Build()

	require.NoError(t, waitForReady(context.Background(), c, logger, nil, time.Second, time.Hour))
}

// すでに Ready なものは、1 件目から間隔を待たずにまとめて確認し終える。
func TestWaitForReady_AllReadyDoesNotWaitForInterval(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	builder := fake.NewClientBuilder().WithScheme(runtime.NewScheme())
	objects := make([]client.Object, 0, 40)
	for i := range 20 {
		cm := named(newObject("v1", "ConfigMap", 0, nil, nil), fmt.Sprintf("cm-%d", i))
		deploy := readyDeployment(fmt.Sprintf("deploy-%d", i))
		builder = builder.WithObjects(cm.DeepCopy(), deploy.DeepCopy())
		objects = append(objects, cm, deploy)
	}
	c := builder.Build()

	start := time.Now()
	// interval を 1 時間にしても返る = 最初の確認が間隔を待たずに行われ、全件を 1 ラウンドで確認している
	require.NoError(t, waitForReady(context.Background(), c, logger, objects, time.Minute, time.Hour))
	assert.Less(t, time.Since(start), 10*time.Second)
}

func TestWaitForReady_BecomesReadyLater(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	existing := named(newObject("v1", "ConfigMap", 0, nil, nil), "existing")
	later := named(newObject("v1", "ConfigMap", 0, nil, nil), "later")
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(existing.DeepCopy()).Build()

	errCh := make(chan error, 1)
	go func() {
		errCh <- waitForReady(context.Background(), c, logger, []client.Object{existing, later}, 30*time.Second, 10*time.Millisecond)
	}()

	// まだ無いものを待っている間は返らない
	select {
	case err := <-errCh:
		t.Fatalf("waitForReady returned before the resource was created: %v", err)
	case <-time.After(100 * time.Millisecond):
	}

	require.NoError(t, c.Create(context.Background(), later.DeepCopy()))
	select {
	case err := <-errCh:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("waitForReady did not return after the resource was created")
	}
}

// Failed の Job は、他に待っているものがあってもタイムアウトを待たずにエラーにする。
func TestWaitForReady_FailedJobFailsFast(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	job := named(newObject("batch/v1", "Job", 0, nil, map[string]any{
		"conditions": conditions(map[string]any{"type": "Failed", "status": "True", "reason": "BackoffLimitExceeded"}),
	}), "failed-job")
	missing := named(newObject("v1", "ConfigMap", 0, nil, nil), "missing")
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(job.DeepCopy()).Build()

	start := time.Now()
	err := waitForReady(context.Background(), c, logger, []client.Object{missing, job}, time.Minute, 10*time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "BackoffLimitExceeded")
	assert.Contains(t, err.Error(), "default/failed-job")
	assert.Less(t, time.Since(start), 10*time.Second)
}

// Stalled な Custom Resource も、タイムアウトを待たずにエラーにする。
// Ready=False の Custom Resource は Ready になるまで待つ (タイムアウトの対象になる)。
func TestWaitForReady_StalledCustomResourceFailsFast(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	stalled := named(newObject("example.com/v1", "Widget", 0, nil, map[string]any{
		"conditions": conditions(map[string]any{"type": "Stalled", "status": "True", "reason": "InvalidSpec"}),
	}), "stalled")
	pending := named(newObject("example.com/v1", "Widget", 0, nil, map[string]any{
		"conditions": conditions(map[string]any{"type": "Ready", "status": "False"}),
	}), "pending")
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(stalled.DeepCopy(), pending.DeepCopy()).Build()

	start := time.Now()
	err := waitForReady(context.Background(), c, logger, []client.Object{pending, stalled}, time.Minute, 10*time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "InvalidSpec")
	assert.Contains(t, err.Error(), "default/stalled")
	assert.Less(t, time.Since(start), 10*time.Second)
}

// Ready=False の Custom Resource は、Ready になるまで待つ。
func TestWaitForReady_CustomResourceNotReadyTimesOut(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	pending := named(newObject("example.com/v1", "Widget", 0, nil, map[string]any{
		"conditions": conditions(map[string]any{"type": "Ready", "status": "False"}),
	}), "pending")
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(pending.DeepCopy()).Build()

	err := waitForReady(context.Background(), c, logger, []client.Object{pending}, 50*time.Millisecond, 10*time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timeout")
	assert.Contains(t, err.Error(), "default/pending")
}

// タイムアウトしたら、Ready にならなかったものをすべて挙げる。Ready になったものは挙げない。
func TestWaitForReady_TimeoutListsAllRemaining(t *testing.T) {
	t.Parallel()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	ready := named(newObject("v1", "ConfigMap", 0, nil, nil), "ready")
	missingCM := named(newObject("v1", "ConfigMap", 0, nil, nil), "missing")
	notReady := named(newObject("apps/v1", "Deployment", 2,
		map[string]any{"replicas": int64(1)},
		map[string]any{"observedGeneration": int64(1)},
	), "rolling")
	c := fake.NewClientBuilder().WithScheme(runtime.NewScheme()).WithObjects(ready.DeepCopy(), notReady.DeepCopy()).Build()

	err := waitForReady(context.Background(), c, logger, []client.Object{ready, missingCM, notReady}, 200*time.Millisecond, 20*time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "timeout waiting for")
	assert.Contains(t, err.Error(), "ConfigMap default/missing")
	assert.Contains(t, err.Error(), "Deployment default/rolling")
	assert.NotContains(t, err.Error(), "default/ready")
}
