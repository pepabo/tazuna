package resource

import (
	"context"
	"testing"
	"time"

	"github.com/pepabo/tazuna/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func newTestConfigMapObject(namespace, name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("v1")
	obj.SetKind("ConfigMap")
	obj.SetNamespace(namespace)
	obj.SetName(name)
	return obj
}

func TestWaitForDeletion_AlreadyDeleted(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().Build()

	err := WaitForDeletion(context.Background(), c, newTestConfigMapObject("default", "gone"))
	assert.NoError(t, err)
}

func TestWaitForDeletion_TimesOutOnStuckResource(t *testing.T) {
	t.Parallel()
	// 削除されないリソース (finalizer が詰まった状態のシミュレーション) に対して
	// 無期限にハングせずタイムアウトエラーを返すことを確認する。
	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "stuck"},
	}
	c := fake.NewClientBuilder().WithObjects(cm).Build()

	start := time.Now()
	err := waitForDeletion(context.Background(), c, newTestConfigMapObject("default", "stuck"), 2*time.Second)
	assert.Error(t, err)
	assert.Contains(t, err.Error(), "giving up waiting for deletion")
	assert.Less(t, time.Since(start), 10*time.Second)
}

func newImmutableTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := corev1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	if err := batchv1.AddToScheme(s); err != nil {
		t.Fatal(err)
	}
	return s
}

func newTestJobObject(image string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("batch/v1")
	obj.SetKind("Job")
	obj.SetNamespace("default")
	obj.SetName("migrate")
	_ = unstructured.SetNestedSlice(obj.Object, []any{
		map[string]any{"name": "migrate", "image": image},
	}, "spec", "template", "spec", "containers")
	_ = unstructured.SetNestedField(obj.Object, "Never", "spec", "template", "spec", "restartPolicy")
	return obj
}

func newTestPodObject(image string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion("v1")
	obj.SetKind("Pod")
	obj.SetNamespace("default")
	obj.SetName("oneshot")
	_ = unstructured.SetNestedSlice(obj.Object, []any{
		map[string]any{"name": "oneshot", "image": image},
	}, "spec", "containers")
	return obj
}

// deleteRecorder は fake client の Delete 呼び出しと渡された DeleteOptions を記録する。
type deleteRecorder struct {
	calls []client.DeleteOptions
}

func (r *deleteRecorder) funcs() interceptor.Funcs {
	return interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			o := client.DeleteOptions{}
			o.ApplyOptions(opts)
			r.calls = append(r.calls, o)
			return c.Delete(ctx, obj, opts...)
		},
	}
}

func getLive(t *testing.T, c client.Client, obj *unstructured.Unstructured) *unstructured.Unstructured {
	t.Helper()
	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(obj.GroupVersionKind())
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(obj), live); err != nil {
		t.Fatalf("failed to get live object: %v", err)
	}
	return live
}

func TestCreateOrUpdateForObject_JobCreatedWithContentHash(t *testing.T) {
	t.Parallel()
	c := fake.NewClientBuilder().WithScheme(newImmutableTestScheme(t)).Build()
	desired := newTestJobObject("migrate:v1")

	require.NoError(t, CreateOrUpdateForObject(context.Background(), c, desired))

	wantHash, err := state.ComputeContentHash(desired)
	require.NoError(t, err)
	live := getLive(t, c, desired)
	assert.Equal(t, wantHash, live.GetAnnotations()[state.AppliedContentHashAnnotation])
	// 呼び出し元のオブジェクトにはアノテーションを付けない
	assert.NotContains(t, desired.GetAnnotations(), state.AppliedContentHashAnnotation)
}

func TestCreateOrUpdateForObject_JobUnchangedIsNotRecreated(t *testing.T) {
	t.Parallel()
	rec := &deleteRecorder{}
	c := fake.NewClientBuilder().WithScheme(newImmutableTestScheme(t)).WithInterceptorFuncs(rec.funcs()).Build()
	ctx := context.Background()

	require.NoError(t, CreateOrUpdateForObject(ctx, c, newTestJobObject("migrate:v1")))
	before := getLive(t, c, newTestJobObject("migrate:v1"))

	require.NoError(t, CreateOrUpdateForObject(ctx, c, newTestJobObject("migrate:v1")))
	after := getLive(t, c, newTestJobObject("migrate:v1"))

	assert.Empty(t, rec.calls, "unchanged Job must not be deleted")
	assert.Equal(t, before.GetUID(), after.GetUID())
	assert.Equal(t, before.GetResourceVersion(), after.GetResourceVersion())
}

func TestCreateOrUpdateForObject_JobChangedIsRecreatedWithBackgroundPropagation(t *testing.T) {
	t.Parallel()
	rec := &deleteRecorder{}
	c := fake.NewClientBuilder().WithScheme(newImmutableTestScheme(t)).WithInterceptorFuncs(rec.funcs()).Build()
	ctx := context.Background()

	require.NoError(t, CreateOrUpdateForObject(ctx, c, newTestJobObject("migrate:v1")))

	desired := newTestJobObject("migrate:v2")
	require.NoError(t, CreateOrUpdateForObject(ctx, c, desired))
	after := getLive(t, c, desired)

	require.Len(t, rec.calls, 1)
	require.NotNil(t, rec.calls[0].PropagationPolicy)
	assert.Equal(t, metav1.DeletePropagationBackground, *rec.calls[0].PropagationPolicy)

	wantHash, err := state.ComputeContentHash(desired)
	require.NoError(t, err)
	assert.Equal(t, wantHash, after.GetAnnotations()[state.AppliedContentHashAnnotation])
	containers, _, _ := unstructured.NestedSlice(after.Object, "spec", "template", "spec", "containers")
	require.Len(t, containers, 1)
	assert.Equal(t, "migrate:v2", containers[0].(map[string]any)["image"])
}

func TestCreateOrUpdateForObject_JobWithoutAnnotationIsRecreated(t *testing.T) {
	t.Parallel()
	// 旧バージョンの tazuna や他ツールが作った (アノテーションが無い) Job は変更ありとみなす。
	existing := &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "migrate", UID: "old-uid"},
		Spec: batchv1.JobSpec{Template: corev1.PodTemplateSpec{Spec: corev1.PodSpec{
			RestartPolicy: corev1.RestartPolicyNever,
			Containers:    []corev1.Container{{Name: "migrate", Image: "migrate:v1"}},
		}}},
	}
	rec := &deleteRecorder{}
	c := fake.NewClientBuilder().WithScheme(newImmutableTestScheme(t)).WithObjects(existing).WithInterceptorFuncs(rec.funcs()).Build()

	desired := newTestJobObject("migrate:v1")
	require.NoError(t, CreateOrUpdateForObject(context.Background(), c, desired))

	require.Len(t, rec.calls, 1)
	live := getLive(t, c, desired)
	assert.NotEqual(t, "old-uid", string(live.GetUID()))
	assert.NotEmpty(t, live.GetAnnotations()[state.AppliedContentHashAnnotation])
}

func TestCreateOrUpdateForObject_PodUnchangedIsNotRecreated(t *testing.T) {
	t.Parallel()
	rec := &deleteRecorder{}
	c := fake.NewClientBuilder().WithScheme(newImmutableTestScheme(t)).WithInterceptorFuncs(rec.funcs()).Build()
	ctx := context.Background()

	require.NoError(t, CreateOrUpdateForObject(ctx, c, newTestPodObject("busybox:1")))
	require.NoError(t, CreateOrUpdateForObject(ctx, c, newTestPodObject("busybox:1")))
	assert.Empty(t, rec.calls, "unchanged Pod must not be deleted")

	require.NoError(t, CreateOrUpdateForObject(ctx, c, newTestPodObject("busybox:2")))
	assert.Len(t, rec.calls, 1, "changed Pod must be recreated")
}
