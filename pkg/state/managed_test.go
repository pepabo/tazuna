package state

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// tazunaFieldsV1 は、tazuna が replicas / ラベル / nginx コンテナの image と ports を
// 所有している Deployment の FieldsV1。
const tazunaFieldsV1 = `{
  "f:metadata": {"f:labels": {"f:app": {}}},
  "f:spec": {
    "f:replicas": {},
    "f:template": {"f:spec": {"f:containers": {
      "k:{\"name\":\"nginx\"}": {
        ".": {},
        "f:image": {},
        "f:name": {},
        "f:ports": {"k:{\"containerPort\":80,\"protocol\":\"TCP\"}": {".": {}, "f:containerPort": {}}}
      }
    }}}
  }
}`

func newManagedTestDeployment(t *testing.T, entries ...metav1.ManagedFieldsEntry) *unstructured.Unstructured {
	t.Helper()
	obj := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "apps/v1",
		"kind":       "Deployment",
		"metadata": map[string]any{
			"name":      "nginx",
			"namespace": "default",
			"labels":    map[string]any{"app": "nginx"},
		},
		"spec": map[string]any{
			"replicas":                int64(3),
			"progressDeadlineSeconds": int64(600),
			"template": map[string]any{"spec": map[string]any{"containers": []any{
				map[string]any{
					"name":                   "nginx",
					"image":                  "nginx:1.27",
					"terminationMessagePath": "/dev/termination-log",
					"ports": []any{
						map[string]any{"containerPort": int64(80), "protocol": "TCP"},
					},
				},
			}}},
		},
		"status": map[string]any{"replicas": int64(3)},
	}}
	if len(entries) == 0 {
		entries = []metav1.ManagedFieldsEntry{tazunaEntry(tazunaFieldsV1)}
	}
	obj.SetManagedFields(entries)
	return obj
}

func tazunaEntry(fieldsV1 string) metav1.ManagedFieldsEntry {
	return metav1.ManagedFieldsEntry{
		Manager:    "tazuna",
		Operation:  metav1.ManagedFieldsOperationApply,
		APIVersion: "apps/v1",
		FieldsType: "FieldsV1",
		FieldsV1:   &metav1.FieldsV1{Raw: []byte(fieldsV1)},
	}
}

func mustManagedHash(t *testing.T, obj *unstructured.Unstructured) string {
	t.Helper()
	hash, err := ComputeManagedFieldsHash(obj, "tazuna")
	require.NoError(t, err)
	return hash
}

// containerOf は obj の最初のコンテナを返す。unstructured.NestedSlice はコピーを返すので、
// 書き換えが obj に反映されるよう直接たどる。
func containerOf(obj *unstructured.Unstructured) map[string]any {
	podSpec := obj.Object["spec"].(map[string]any)["template"].(map[string]any)["spec"].(map[string]any)
	return podSpec["containers"].([]any)[0].(map[string]any)
}

func TestComputeManagedFieldsHash_IgnoresFieldsNotOwned(t *testing.T) {
	t.Parallel()
	base := mustManagedHash(t, newManagedTestDeployment(t))

	cases := map[string]func(obj *unstructured.Unstructured){
		"default value": func(obj *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(obj.Object, int64(300), "spec", "progressDeadlineSeconds")
		},
		"default value inside an owned list element": func(obj *unstructured.Unstructured) {
			containerOf(obj)["terminationMessagePath"] = "/tmp/log"
			containerOf(obj)["imagePullPolicy"] = "IfNotPresent"
		},
		"annotation by a controller": func(obj *unstructured.Unstructured) {
			obj.SetAnnotations(map[string]string{"deployment.kubernetes.io/revision": "2"})
		},
		"status": func(obj *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(obj.Object, int64(1), "status", "replicas")
		},
		"server-managed metadata": func(obj *unstructured.Unstructured) {
			obj.SetResourceVersion("42")
			obj.SetGeneration(7)
		},
		"another container": func(obj *unstructured.Unstructured) {
			containers, _, _ := unstructured.NestedSlice(obj.Object, "spec", "template", "spec", "containers")
			containers = append(containers, map[string]any{"name": "sidecar", "image": "envoy"})
			_ = unstructured.SetNestedSlice(obj.Object, containers, "spec", "template", "spec", "containers")
		},
		"entries of other managers": func(obj *unstructured.Unstructured) {
			obj.SetManagedFields(append(obj.GetManagedFields(), metav1.ManagedFieldsEntry{
				Manager:   "kube-controller-manager",
				Operation: metav1.ManagedFieldsOperationUpdate,
				FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:progressDeadlineSeconds":{}}}`)},
			}))
		},
		"status subresource entry of tazuna": func(obj *unstructured.Unstructured) {
			obj.SetManagedFields(append(obj.GetManagedFields(), metav1.ManagedFieldsEntry{
				Manager:     "tazuna",
				Operation:   metav1.ManagedFieldsOperationUpdate,
				Subresource: "status",
				FieldsV1:    &metav1.FieldsV1{Raw: []byte(`{"f:status":{"f:replicas":{}}}`)},
			}))
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			obj := newManagedTestDeployment(t)
			mutate(obj)
			assert.Equal(t, base, mustManagedHash(t, obj))
		})
	}
}

func TestComputeManagedFieldsHash_DetectsChangesToOwnedFields(t *testing.T) {
	t.Parallel()
	base := mustManagedHash(t, newManagedTestDeployment(t))

	cases := map[string]func(obj *unstructured.Unstructured){
		"scalar field": func(obj *unstructured.Unstructured) {
			_ = unstructured.SetNestedField(obj.Object, int64(9), "spec", "replicas")
		},
		"label": func(obj *unstructured.Unstructured) {
			obj.SetLabels(map[string]string{"app": "other"})
		},
		"field in a keyed list element": func(obj *unstructured.Unstructured) {
			containerOf(obj)["image"] = "nginx:latest"
		},
		"owned field removed": func(obj *unstructured.Unstructured) {
			unstructured.RemoveNestedField(obj.Object, "spec", "replicas")
		},
		"keyed list element removed": func(obj *unstructured.Unstructured) {
			_ = unstructured.SetNestedSlice(obj.Object, []any{}, "spec", "template", "spec", "containers")
		},
		"key of a nested list element changed": func(obj *unstructured.Unstructured) {
			containerOf(obj)["ports"] = []any{map[string]any{"containerPort": int64(8080), "protocol": "TCP"}}
		},
		"ownership moved to another manager": func(obj *unstructured.Unstructured) {
			obj.SetManagedFields([]metav1.ManagedFieldsEntry{
				tazunaEntry(`{"f:metadata":{"f:labels":{"f:app":{}}}}`),
				{
					Manager:   "kubectl-edit",
					Operation: metav1.ManagedFieldsOperationUpdate,
					FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:spec":{"f:replicas":{}}}`)},
				},
			})
		},
		"no entry of tazuna": func(obj *unstructured.Unstructured) {
			obj.SetManagedFields(nil)
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			obj := newManagedTestDeployment(t)
			mutate(obj)
			assert.NotEqual(t, base, mustManagedHash(t, obj))
		})
	}
}

func TestComputeManagedFieldsHash_UnionsApplyAndUpdateEntries(t *testing.T) {
	t.Parallel()
	// Job / Pod は Create (Update) で作られる。Apply と Update のエントリは合わせて扱う。
	split := newManagedTestDeployment(t,
		tazunaEntry(`{"f:spec":{"f:replicas":{}}}`),
		metav1.ManagedFieldsEntry{
			Manager:   "tazuna",
			Operation: metav1.ManagedFieldsOperationUpdate,
			FieldsV1:  &metav1.FieldsV1{Raw: []byte(`{"f:metadata":{"f:labels":{"f:app":{}}}}`)},
		},
	)
	merged := newManagedTestDeployment(t,
		tazunaEntry(`{"f:metadata":{"f:labels":{"f:app":{}}},"f:spec":{"f:replicas":{}}}`))
	assert.Equal(t, mustManagedHash(t, merged), mustManagedHash(t, split))
}

func TestComputeManagedFieldsHash_SetAndIndexElements(t *testing.T) {
	t.Parallel()
	newObj := func(finalizers []any, args []any) *unstructured.Unstructured {
		obj := &unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{"name": "x", "finalizers": finalizers},
			"spec":     map[string]any{"args": args},
		}}
		obj.SetManagedFields([]metav1.ManagedFieldsEntry{tazunaEntry(
			`{"f:metadata":{"f:finalizers":{"v:\"example.com/a\"":{}}},"f:spec":{"f:args":{"i:1":{}}}}`)})
		return obj
	}
	base := mustManagedHash(t, newObj([]any{"example.com/a", "other/b"}, []any{"x", "y"}))

	// 所有していない set の値の変更や、所有していない index の変更は無視する
	assert.Equal(t, base, mustManagedHash(t, newObj([]any{"other/c", "example.com/a"}, []any{"z", "y"})))
	// 所有している set の値が消える / 所有している index の値が変わると変わる
	assert.NotEqual(t, base, mustManagedHash(t, newObj([]any{"other/b"}, []any{"x", "y"})))
	assert.NotEqual(t, base, mustManagedHash(t, newObj([]any{"example.com/a"}, []any{"x", "w"})))
	assert.NotEqual(t, base, mustManagedHash(t, newObj([]any{"example.com/a"}, []any{"x"})))
}

func TestComputeManagedFieldsHash_InvalidFieldsV1(t *testing.T) {
	t.Parallel()
	obj := newManagedTestDeployment(t, tazunaEntry(`{"k:notjson":{}}`))
	_, err := ComputeManagedFieldsHash(obj, "tazuna")
	assert.Error(t, err)
}
