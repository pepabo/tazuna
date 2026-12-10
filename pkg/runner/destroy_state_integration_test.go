//go:build integration

package runner

import (
	"context"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/errors"
	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/manager"
	"github.com/pepabo/tazuna/pkg/resource"
	"github.com/pepabo/tazuna/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta/testrestmapper"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// fakeDestroyManager は manifest 名ごとに決めたオブジェクトを DestroyTargets で返す。
type fakeDestroyManager struct {
	objects map[string][]client.Object
}

func (f *fakeDestroyManager) Apply(_ context.Context, _ *slog.Logger, _ v1.Manifest) ([]client.Object, error) {
	return nil, nil
}

func (f *fakeDestroyManager) Build(_ context.Context, _ *slog.Logger, _ v1.Manifest) (string, error) {
	return "", nil
}

func (f *fakeDestroyManager) Render(_ context.Context, _ *slog.Logger, _ v1.Manifest) ([]client.Object, error) {
	return nil, nil
}

func (f *fakeDestroyManager) DestroyTargets(_ context.Context, _ *slog.Logger, m v1.Manifest) ([]client.Object, error) {
	out := make([]client.Object, 0, len(f.objects[m.Name]))
	for _, obj := range f.objects[m.Name] {
		out = append(out, obj.DeepCopyObject().(client.Object))
	}
	return out, nil
}

func destroyTarget(group, version, kind, namespace, name string) *unstructured.Unstructured {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: group, Version: version, Kind: kind})
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

func testDeployment(name string) *appsv1.Deployment {
	return &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name}}
}

// deleteRecorder は state / ロック以外の Delete 呼び出しを順に記録する。
type deleteRecorder struct {
	mu      sync.Mutex
	deleted []string
}

func (r *deleteRecorder) funcs() interceptor.Funcs {
	return interceptor.Funcs{
		Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.DeleteOption) error {
			if obj.GetNamespace() != state.TazunaNamespace {
				r.mu.Lock()
				r.deleted = append(r.deleted, objectDisplay(obj))
				r.mu.Unlock()
			}
			return c.Delete(ctx, obj, opts...)
		},
	}
}

func (r *deleteRecorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.deleted...)
}

// newDestroyFakeClientBuilder は組み込み型のスコープを知っている RESTMapper 付きの
// fake client builder を返す (runner_test パッケージの newFakeClientBuilder 相当)。
//
// fake client は未知の unstructured の種類 (CR) を client の scheme に登録するため、
// 共有の clientgoscheme.Scheme を使うと並列に走る他のテストと競合する。テストごとに
// scheme を作る。
func newDestroyFakeClientBuilder() *fake.ClientBuilder {
	scheme := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(scheme); err != nil {
		panic(err)
	}
	return fake.NewClientBuilder().
		WithScheme(scheme).
		WithRESTMapper(testrestmapper.TestOnlyStaticRESTMapper(scheme))
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func saveTestState(t *testing.T, c client.Client, manifestName string, keys ...string) {
	t.Helper()
	entries := make(map[string]state.StateEntry, len(keys))
	for _, k := range keys {
		entries[k] = state.StateEntry{ContentHash: "sha256:dummy"}
	}
	require.NoError(t, state.NewConfigMapStateStore(c, nil).Save(context.Background(), manifestName, &state.StateData{Entries: entries}))
}

func getStateConfigMap(c client.Client, manifestName string) error {
	return c.Get(context.Background(), types.NamespacedName{Namespace: state.TazunaNamespace, Name: state.ConfigMapName(manifestName)}, &corev1.ConfigMap{})
}

// TestDestroy_DeletesStateOnlyResourcesAndCleansUpState は、manifest から外したが state に
// 残っているリソースも削除し、終わったら state ConfigMap と Lease を残さないことを検証する。
func TestDestroy_DeletesStateOnlyResourcesAndCleansUpState(t *testing.T) {
	t.Parallel()

	c := newDestroyFakeClientBuilder().WithObjects(testDeployment("current"), testDeployment("removed"), testDeployment("unmanaged")).Build()
	saveTestState(t, c, "app",
		"app/apps/Deployment/default/current",
		"app/apps/Deployment/default/removed",
	)

	mgr := &fakeDestroyManager{objects: map[string][]client.Object{
		"app": {destroyTarget("apps", "v1", "Deployment", "default", "current")},
	}}
	r := NewTazunaRunner(discardLogger(), c, nil, WithManagersOverride(map[string]manager.Manager{string(v1.ManifestTypeKustomize): mgr}))
	tazuna := v1.Tazuna{Spec: v1.TazunaSpec{Manifests: []v1.Manifest{{Name: "app", Type: v1.ManifestTypeKustomize}}}}

	require.NoError(t, r.DestroyResourcesOnCluster(context.Background(), tazuna))

	for _, name := range []string{"current", "removed"} {
		err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &appsv1.Deployment{})
		assert.True(t, apierrors.IsNotFound(err), "%s should be deleted, got %v", name, err)
	}
	assert.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "unmanaged"}, &appsv1.Deployment{}),
		"resources tazuna does not track must remain")

	assert.True(t, apierrors.IsNotFound(getStateConfigMap(c, "app")), "state ConfigMap should be deleted")
	leases := &coordinationv1.LeaseList{}
	require.NoError(t, c.List(context.Background(), leases))
	assert.Empty(t, leases.Items, "lease should be released after destroy")
}

// TestDestroy_ReverseDependencyOrder は、依存元の manifest を依存先より先に削除することを検証する。
func TestDestroy_ReverseDependencyOrder(t *testing.T) {
	t.Parallel()

	rec := &deleteRecorder{}
	c := newDestroyFakeClientBuilder().WithInterceptorFuncs(rec.funcs()).Build()
	mgr := &fakeDestroyManager{objects: map[string][]client.Object{
		"operator": {destroyTarget("apps", "v1", "Deployment", "default", "operator")},
		"app":      {destroyTarget("apps", "v1", "Deployment", "default", "app")},
		"plain":    {destroyTarget("apps", "v1", "Deployment", "default", "plain")},
	}}
	r := NewTazunaRunner(discardLogger(), c, nil, WithManagersOverride(map[string]manager.Manager{string(v1.ManifestTypeKustomize): mgr}))
	tazuna := v1.Tazuna{Spec: v1.TazunaSpec{Manifests: []v1.Manifest{
		{Name: "app", Type: v1.ManifestTypeKustomize, DependsOn: []string{"operator"}},
		{Name: "operator", Type: v1.ManifestTypeKustomize},
		{Name: "plain", Type: v1.ManifestTypeKustomize},
	}}}

	require.NoError(t, r.DestroyResourcesOnCluster(context.Background(), tazuna))
	assert.Equal(t, []string{
		"Deployment default/app",
		"Deployment default/plain",
		"Deployment default/operator",
	}, rec.list())
}

// TestDestroy_KindOrderWithinManifest は、manifest 内を CR → workload → CRD → Namespace の
// 順で削除し、種類ごと無くなっている CR (CRD 未登録) もエラーにしないことを検証する。
func TestDestroy_KindOrderWithinManifest(t *testing.T) {
	t.Parallel()

	rec := &deleteRecorder{}
	c := newDestroyFakeClientBuilder().WithInterceptorFuncs(rec.funcs()).Build()
	mgr := &fakeDestroyManager{objects: map[string][]client.Object{
		"app": {
			destroyTarget("", "v1", "Namespace", "", "app"),
			destroyTarget("apiextensions.k8s.io", "v1", "CustomResourceDefinition", "", "widgets.example.com"),
			destroyTarget("apps", "v1", "Deployment", "app", "controller"),
			destroyTarget("example.com", "v1", "Widget", "app", "w1"),
		},
	}}
	r := NewTazunaRunner(discardLogger(), c, nil, WithManagersOverride(map[string]manager.Manager{string(v1.ManifestTypeKustomize): mgr}))
	tazuna := v1.Tazuna{Spec: v1.TazunaSpec{Manifests: []v1.Manifest{{Name: "app", Type: v1.ManifestTypeKustomize}}}}

	require.NoError(t, r.DestroyResourcesOnCluster(context.Background(), tazuna))
	assert.Equal(t, []string{
		"Widget app/w1",
		"Deployment app/controller",
		"CustomResourceDefinition widgets.example.com",
		"Namespace app",
	}, rec.list())
}

// TestDestroy_LockedByOther は、他の apply がロックを持っていると何も削除しないことを検証する。
func TestDestroy_LockedByOther(t *testing.T) {
	t.Parallel()

	c := newDestroyFakeClientBuilder().WithObjects(testDeployment("a"), leaseHeldBy("b", "other-apply")).Build()
	mgr := &fakeDestroyManager{objects: map[string][]client.Object{
		"a": {destroyTarget("apps", "v1", "Deployment", "default", "a")},
	}}
	r := NewTazunaRunner(discardLogger(), c, nil, WithManagersOverride(map[string]manager.Manager{string(v1.ManifestTypeKustomize): mgr}))
	tazuna := v1.Tazuna{Spec: v1.TazunaSpec{Manifests: []v1.Manifest{
		{Name: "a", Type: v1.ManifestTypeKustomize},
		{Name: "b", Type: v1.ManifestTypeKustomize},
	}}}

	err := r.DestroyResourcesOnCluster(context.Background(), tazuna)
	var locked *state.LockedError
	require.True(t, errors.As(err, &locked), "error should be LockedError: %v", err)
	assert.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "a"}, &appsv1.Deployment{}),
		"nothing should be deleted while another apply holds the lock")
}

// TestDestroy_StuckFinalizerKeepsState は、finalizer で消えきらないリソースがあると
// タイムアウトでエラーになり、state を残すことを検証する。
func TestDestroy_StuckFinalizerKeepsState(t *testing.T) {
	t.Parallel()

	stuck := testDeployment("stuck")
	stuck.Finalizers = []string{"example.com/never"}
	c := newDestroyFakeClientBuilder().WithObjects(stuck).Build()
	saveTestState(t, c, "app", "app/apps/Deployment/default/stuck")

	mgr := &fakeDestroyManager{objects: map[string][]client.Object{
		"app": {destroyTarget("apps", "v1", "Deployment", "default", "stuck")},
	}}
	r := NewTazunaRunner(discardLogger(), c, nil,
		WithManagersOverride(map[string]manager.Manager{string(v1.ManifestTypeKustomize): mgr}),
		WithDestroyWaitTimeout(1500*time.Millisecond))
	tazuna := v1.Tazuna{Spec: v1.TazunaSpec{Manifests: []v1.Manifest{{Name: "app", Type: v1.ManifestTypeKustomize}}}}

	err := r.DestroyResourcesOnCluster(context.Background(), tazuna)
	require.Error(t, err)
	assert.ErrorContains(t, err, "Deployment default/stuck")
	assert.NoError(t, getStateConfigMap(c, "app"), "state must be kept while the resource still exists")
}

// TestDestroy_UnnamedManifestHasNoState は、name の無い manifest も render 結果を削除できる
// (state を読まない・消さない) ことを検証する。
func TestDestroy_UnnamedManifestHasNoState(t *testing.T) {
	t.Parallel()

	c := newDestroyFakeClientBuilder().WithObjects(testDeployment("x")).Build()
	mgr := &fakeDestroyManager{objects: map[string][]client.Object{
		"": {destroyTarget("apps", "v1", "Deployment", "default", "x")},
	}}
	r := NewTazunaRunner(discardLogger(), c, nil, WithManagersOverride(map[string]manager.Manager{string(v1.ManifestTypeKustomize): mgr}))
	tazuna := v1.Tazuna{Spec: v1.TazunaSpec{Manifests: []v1.Manifest{{Type: v1.ManifestTypeKustomize}}}}

	require.NoError(t, r.DestroyResourcesOnCluster(context.Background(), tazuna))
	err := c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: "x"}, &appsv1.Deployment{})
	assert.True(t, apierrors.IsNotFound(err), "got %v", err)
}

// TestDestroy_RefusesProtectedResource は、削除対象のどれかのライブに削除保護の
// アノテーションが付いていると、後で処理する manifest のものであっても何も削除せずに
// エラーになり、state も残すことを検証する。
func TestDestroy_RefusesProtectedResource(t *testing.T) {
	t.Parallel()

	protected := testDeployment("operator-removed")
	protected.SetAnnotations(map[string]string{resource.PreventDeletionAnnotation: "true"})
	rec := &deleteRecorder{}
	c := newDestroyFakeClientBuilder().
		WithObjects(testDeployment("app"), testDeployment("operator"), protected).
		WithInterceptorFuncs(rec.funcs()).
		Build()
	saveTestState(t, c, "app", "app/apps/Deployment/default/app")
	// state にだけ残っているリソースも保護の確認対象になる
	saveTestState(t, c, "operator",
		"operator/apps/Deployment/default/operator",
		"operator/apps/Deployment/default/operator-removed",
	)

	mgr := &fakeDestroyManager{objects: map[string][]client.Object{
		"operator": {destroyTarget("apps", "v1", "Deployment", "default", "operator")},
		"app":      {destroyTarget("apps", "v1", "Deployment", "default", "app")},
	}}
	r := NewTazunaRunner(discardLogger(), c, nil, WithManagersOverride(map[string]manager.Manager{string(v1.ManifestTypeKustomize): mgr}))
	// 削除順は app → operator。保護に当たるのは後の operator 側。
	tazuna := v1.Tazuna{Spec: v1.TazunaSpec{Manifests: []v1.Manifest{
		{Name: "operator", Type: v1.ManifestTypeKustomize},
		{Name: "app", Type: v1.ManifestTypeKustomize, DependsOn: []string{"operator"}},
	}}}

	err := r.DestroyResourcesOnCluster(context.Background(), tazuna)
	require.Error(t, err)
	assert.True(t, errors.Is(err, resource.ErrDeletionProtected), "got %v", err)
	assert.Contains(t, err.Error(), "Deployment default/operator-removed")
	assert.Contains(t, err.Error(), "no resources were deleted")

	assert.Empty(t, rec.list(), "nothing must be deleted")
	for _, name := range []string{"app", "operator", "operator-removed"} {
		assert.NoError(t, c.Get(context.Background(), types.NamespacedName{Namespace: "default", Name: name}, &appsv1.Deployment{}), "%s must remain", name)
	}
	assert.NoError(t, getStateConfigMap(c, "app"))
	assert.NoError(t, getStateConfigMap(c, "operator"))
	leases := &coordinationv1.LeaseList{}
	require.NoError(t, c.List(context.Background(), leases))
	assert.Empty(t, leases.Items, "lease should be released after a refused destroy")
}
