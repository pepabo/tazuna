package runner

import (
	"context"
	"testing"

	"github.com/cockroachdb/errors"
	"github.com/pepabo/tazuna/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func testRESTMapper() meta.RESTMapper {
	m := meta.NewDefaultRESTMapper([]schema.GroupVersion{
		{Group: "apps", Version: "v1"},
		{Group: "", Version: "v1"},
		{Group: "rbac.authorization.k8s.io", Version: "v1"},
		{Group: "networking.k8s.io", Version: "v1"},
	})
	m.Add(schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, meta.RESTScopeNamespace)
	m.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "ConfigMap"}, meta.RESTScopeNamespace)
	m.Add(schema.GroupVersionKind{Group: "", Version: "v1", Kind: "Namespace"}, meta.RESTScopeRoot)
	m.Add(schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"}, meta.RESTScopeRoot)
	m.Add(schema.GroupVersionKind{Group: "networking.k8s.io", Version: "v1", Kind: "Ingress"}, meta.RESTScopeNamespace)
	return m
}

func newObj(apiVersion, kind, namespace, name string) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetAPIVersion(apiVersion)
	obj.SetKind(kind)
	obj.SetNamespace(namespace)
	obj.SetName(name)
	return obj
}

func newCRD(group, kind, scope string) *unstructured.Unstructured {
	obj := newObj("apiextensions.k8s.io/v1", "CustomResourceDefinition", "default", "crd")
	_ = unstructured.SetNestedField(obj.Object, group, "spec", "group")
	_ = unstructured.SetNestedField(obj.Object, kind, "spec", "names", "kind")
	_ = unstructured.SetNestedField(obj.Object, scope, "spec", "scope")
	return obj
}

func TestKeyScoper_StateKeyFor(t *testing.T) {
	t.Parallel()

	crdCluster := newCRD("example.com", "ClusterWidget", "Cluster")
	crdNamespaced := newCRD("example.com", "Widget", "Namespaced")
	objects := []client.Object{crdCluster, crdNamespaced}
	scoper := newKeyScoper(testRESTMapper(), nil, objects)

	tests := []struct {
		name string
		obj  *unstructured.Unstructured
		want string
	}{
		{
			name: "namespaced from mapper",
			obj:  newObj("apps/v1", "Deployment", "web", "frontend"),
			want: "m/apps/Deployment/web/frontend",
		},
		{
			name: "cluster-scoped from mapper drops injected namespace",
			obj:  newObj("rbac.authorization.k8s.io/v1", "ClusterRole", "web", "admin"),
			want: "m/rbac.authorization.k8s.io/ClusterRole/admin",
		},
		{
			name: "version not served by mapper still resolves scope by GroupKind",
			obj:  newObj("networking.k8s.io/v1beta1", "Ingress", "web", "frontend"),
			want: "m/networking.k8s.io/Ingress/web/frontend",
		},
		{
			name: "cluster-scoped CR from CRD in same manifest",
			obj:  newObj("example.com/v1", "ClusterWidget", "web", "w"),
			want: "m/example.com/ClusterWidget/w",
		},
		{
			name: "namespaced CR from CRD in same manifest",
			obj:  newObj("example.com/v1", "Widget", "web", "w"),
			want: "m/example.com/Widget/web/w",
		},
		{
			name: "unknown kind falls back to metadata.namespace",
			obj:  newObj("unknown.example.com/v1", "Thing", "web", "t"),
			want: "m/unknown.example.com/Thing/web/t",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			key, err := scoper.stateKeyFor(context.Background(), "m", tt.obj)
			require.NoError(t, err)
			assert.Equal(t, tt.want, key.String())
			// cluster-scoped と判定できた obj からは注入 namespace が取り除かれる
			assert.Equal(t, key.Namespace, tt.obj.GetNamespace())
		})
	}
}

// defaultNamespace を変えても cluster-scoped リソースのキーは変わらない (T-1)。
func TestKeyScoper_StableAcrossDefaultNamespace(t *testing.T) {
	t.Parallel()

	scoper := newKeyScoper(testRESTMapper(), nil, nil)
	a, err := scoper.stateKeyFor(context.Background(), "m", newObj("rbac.authorization.k8s.io/v1", "ClusterRole", "ns-a", "admin"))
	require.NoError(t, err)
	b, err := scoper.stateKeyFor(context.Background(), "m", newObj("rbac.authorization.k8s.io/v1", "ClusterRole", "ns-b", "admin"))
	require.NoError(t, err)
	assert.Equal(t, a, b)
}

type failingMapper struct{ meta.RESTMapper }

func (failingMapper) RESTMapping(schema.GroupKind, ...string) (*meta.RESTMapping, error) {
	return nil, errors.New("connection refused")
}

func TestKeyScoper_MapperErrorIsReturned(t *testing.T) {
	t.Parallel()

	scoper := newKeyScoper(failingMapper{}, nil, nil)
	_, err := scoper.stateKeyFor(context.Background(), "m", newObj("apps/v1", "Deployment", "web", "frontend"))
	assert.Error(t, err)
}

func TestKeyScoper_NormalizeStoredEntries(t *testing.T) {
	t.Parallel()

	scoper := newKeyScoper(testRESTMapper(), nil, nil)
	data := &state.StateData{Entries: map[string]state.StateEntry{
		"m/apps/Deployment/web/frontend":                    {ContentHash: "h1"},
		"m/rbac.authorization.k8s.io/ClusterRole/web/admin": {ContentHash: "h2"},
		"m//Namespace/web":                                  {ContentHash: "h3"},
		"m/gone.example.com/Thing/web/t":                    {ContentHash: "h4"},
		"broken":                                            {ContentHash: "h5"},
	}}
	require.NoError(t, scoper.normalizeStoredEntries(data))

	want := map[string]state.StateEntry{
		"m/apps/Deployment/web/frontend":                {ContentHash: "h1"},
		"m/rbac.authorization.k8s.io/ClusterRole/admin": {ContentHash: "h2"},
		"m//Namespace/web":                              {ContentHash: "h3"},
		"m/gone.example.com/Thing/web/t":                {ContentHash: "h4"},
		"broken":                                        {ContentHash: "h5"},
	}
	assert.Equal(t, want, data.Entries)

	// 冪等
	require.NoError(t, scoper.normalizeStoredEntries(data))
	assert.Equal(t, want, data.Entries)
}

func TestResolveObjectFromStateKey(t *testing.T) {
	t.Parallel()

	mapper := testRESTMapper()

	obj, err := resolveObjectFromStateKey(mapper, "m/apps/Deployment/web/frontend")
	require.NoError(t, err)
	assert.Equal(t, schema.GroupVersionKind{Group: "apps", Version: "v1", Kind: "Deployment"}, obj.GroupVersionKind())
	assert.Equal(t, "web", obj.GetNamespace())
	assert.Equal(t, "frontend", obj.GetName())

	obj, err = resolveObjectFromStateKey(mapper, "m//ConfigMap/kube-system/coredns")
	require.NoError(t, err)
	assert.Equal(t, schema.GroupVersionKind{Version: "v1", Kind: "ConfigMap"}, obj.GroupVersionKind())
	assert.Equal(t, "kube-system", obj.GetNamespace())

	obj, err = resolveObjectFromStateKey(mapper, "m/rbac.authorization.k8s.io/ClusterRole/admin")
	require.NoError(t, err)
	assert.Equal(t, schema.GroupVersionKind{Group: "rbac.authorization.k8s.io", Version: "v1", Kind: "ClusterRole"}, obj.GroupVersionKind())
	assert.Equal(t, "", obj.GetNamespace())

	_, err = resolveObjectFromStateKey(mapper, "m/gone.example.com/Thing/web/t")
	assert.True(t, errors.Is(err, errResourceTypeGone), "got %v", err)

	_, err = resolveObjectFromStateKey(failingMapper{}, "m/apps/Deployment/web/frontend")
	require.Error(t, err)
	assert.False(t, errors.Is(err, errResourceTypeGone))

	_, err = resolveObjectFromStateKey(mapper, "invalid-key")
	assert.Error(t, err)
}
