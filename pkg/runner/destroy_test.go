package runner

import (
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func destroyTestObj(group, kind, name string) client.Object {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(schema.GroupVersionKind{Group: group, Version: "v1", Kind: kind})
	u.SetName(name)
	return u
}

func groupNames(groups [][]client.Object) [][]string {
	out := make([][]string, 0, len(groups))
	for _, g := range groups {
		names := make([]string, 0, len(g))
		for _, obj := range g {
			names = append(names, obj.GetObjectKind().GroupVersionKind().Kind+"/"+obj.GetName())
		}
		out = append(out, names)
	}
	return out
}

func manifestNames(ms []v1.Manifest) []string {
	names := make([]string, 0, len(ms))
	for _, m := range ms {
		names = append(names, m.Name)
	}
	return names
}

// TestPlanDestroyGroups は CR → workload → RBAC → CRD → Namespace の順にグループ化し、
// 同じ Kind の中は render の逆順、state にだけあるものはその後ろに並ぶことを確かめる。
func TestPlanDestroyGroups(t *testing.T) {
	t.Parallel()

	rendered := []client.Object{
		destroyTestObj("", "Namespace", "app"),
		destroyTestObj("apiextensions.k8s.io", "CustomResourceDefinition", "widgets.example.com"),
		destroyTestObj("rbac.authorization.k8s.io", "ClusterRole", "app"),
		destroyTestObj("apps", "Deployment", "first"),
		destroyTestObj("apps", "Deployment", "second"),
		destroyTestObj("example.com", "Widget", "w1"),
		destroyTestObj("", "ConfigMap", "cfg"),
	}
	stateOnly := []client.Object{
		destroyTestObj("apps", "Deployment", "removed"),
		destroyTestObj("example.com", "Gadget", "g1"),
	}

	got := groupNames(planDestroyGroups(rendered, stateOnly))
	assert.Equal(t, [][]string{
		{"Widget/w1", "Gadget/g1"},
		{"Deployment/second", "Deployment/first", "Deployment/removed"},
		{"ClusterRole/app"},
		{"CustomResourceDefinition/widgets.example.com"},
		{"ConfigMap/cfg"},
		{"Namespace/app"},
	}, got)
}

func TestPlanDestroyGroups_Empty(t *testing.T) {
	t.Parallel()
	assert.Empty(t, planDestroyGroups(nil, nil))
}

// TestDestroyOrder_NoDependsOn は dependsOn が無ければ宣言の逆順になることを確かめる。
func TestDestroyOrder_NoDependsOn(t *testing.T) {
	t.Parallel()

	got, err := destroyOrder([]v1.Manifest{{Name: "a"}, {Name: "b"}, {Name: "c"}})
	require.NoError(t, err)
	assert.Equal(t, []string{"c", "b", "a"}, manifestNames(got))
}

// TestDestroyOrder_DependsOn は依存元が依存先より先に来ることを確かめる。
func TestDestroyOrder_DependsOn(t *testing.T) {
	t.Parallel()

	// crds <- operator <- app, crds <- other
	got, err := destroyOrder([]v1.Manifest{
		{Name: "app", DependsOn: []string{"operator"}},
		{Name: "crds"},
		{Name: "operator", DependsOn: []string{"crds"}},
		{Name: "other", DependsOn: []string{"crds"}},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"app", "other", "operator", "crds"}, manifestNames(got))
}

func TestDestroyOrder_Cycle(t *testing.T) {
	t.Parallel()

	_, err := destroyOrder([]v1.Manifest{
		{Name: "a", DependsOn: []string{"b"}},
		{Name: "b", DependsOn: []string{"a"}},
	})
	assert.ErrorContains(t, err, "failed to resolve manifest dependency order")
}
