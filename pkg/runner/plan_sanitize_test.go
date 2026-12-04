package runner

import (
	"reflect"
	"strings"
	"testing"

	"github.com/pepabo/tazuna/pkg/state"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

func TestSanitizeForDiff_NamespaceStripsServerSideFields(t *testing.T) {
	live := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]any{
			"name": "karpenter",
			"labels": map[string]any{
				"kubernetes.io/metadata.name": "karpenter",
			},
		},
		"spec": map[string]any{
			"finalizers": []any{"kubernetes"},
		},
	}}

	got := sanitizeForDiff(live)

	if _, found, _ := unstructured.NestedMap(got.Object, "metadata", "labels"); found {
		t.Errorf("metadata.labels should be removed when only the server-added label was present, got: %v", got.Object)
	}
	if _, found, _ := unstructured.NestedFieldNoCopy(got.Object, "spec"); found {
		t.Errorf("empty spec should be removed after stripping server-added finalizers, got: %v", got.Object)
	}
}

func TestSanitizeForDiff_NamespacePreservesUserLabelsAndOtherFinalizers(t *testing.T) {
	live := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "Namespace",
		"metadata": map[string]any{
			"name": "monitoring",
			"labels": map[string]any{
				"kubernetes.io/metadata.name": "monitoring",
				"team":                        "platform",
			},
		},
		"spec": map[string]any{
			"finalizers": []any{"kubernetes", "example.com/custom"},
		},
	}}

	got := sanitizeForDiff(live)

	labels := got.GetLabels()
	if _, ok := labels["kubernetes.io/metadata.name"]; ok {
		t.Errorf("server-added label should be stripped, got: %v", labels)
	}
	if labels["team"] != "platform" {
		t.Errorf("user labels should be preserved, got: %v", labels)
	}

	finalizers, ok, _ := unstructured.NestedStringSlice(got.Object, "spec", "finalizers")
	if !ok {
		t.Fatalf("finalizers should be preserved when not exactly [kubernetes]")
	}
	if len(finalizers) != 2 {
		t.Errorf("finalizers should be untouched when more than just 'kubernetes' is present, got: %v", finalizers)
	}
}

func TestSanitizeForDiff_NonNamespaceUntouched(t *testing.T) {
	live := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1",
		"kind":       "ConfigMap",
		"metadata": map[string]any{
			"name":      "cm",
			"namespace": "default",
			"labels": map[string]any{
				"kubernetes.io/metadata.name": "keep-me",
			},
		},
	}}

	got := sanitizeForDiff(live)

	labels := got.GetLabels()
	if labels["kubernetes.io/metadata.name"] != "keep-me" {
		t.Errorf("non-Namespace resources must not be touched by the Namespace sanitizer, got: %v", labels)
	}
}

func TestSanitizeForDiff_StripsAppliedContentHashAnnotation(t *testing.T) {
	newJob := func(annotations map[string]any) *unstructured.Unstructured {
		metadata := map[string]any{"name": "migrate", "namespace": "default"}
		if annotations != nil {
			metadata["annotations"] = annotations
		}
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "batch/v1",
			"kind":       "Job",
			"metadata":   metadata,
		}}
	}

	t.Run("removes annotations when only the tazuna annotation was present", func(t *testing.T) {
		got := sanitizeForDiff(newJob(map[string]any{state.AppliedContentHashAnnotation: "abc"}))
		if _, found, _ := unstructured.NestedMap(got.Object, "metadata", "annotations"); found {
			t.Errorf("metadata.annotations should be removed, got: %v", got.Object)
		}
	})

	t.Run("keeps other annotations", func(t *testing.T) {
		got := sanitizeForDiff(newJob(map[string]any{
			state.AppliedContentHashAnnotation: "abc",
			"example.com/keep":                 "yes",
		}))
		annotations, _, _ := unstructured.NestedStringMap(got.Object, "metadata", "annotations")
		if _, ok := annotations[state.AppliedContentHashAnnotation]; ok {
			t.Errorf("tazuna annotation should be removed, got: %v", annotations)
		}
		if annotations["example.com/keep"] != "yes" {
			t.Errorf("other annotations should be kept, got: %v", annotations)
		}
	})
}

func TestPruneToShape(t *testing.T) {
	live := map[string]any{
		"metadata": map[string]any{
			"name":   "migrate",
			"labels": map[string]any{"job-name": "migrate"},
		},
		"spec": map[string]any{
			"backoffLimit": int64(6),
			"template": map[string]any{"spec": map[string]any{
				"restartPolicy": "Never",
				"dnsPolicy":     "ClusterFirst",
				"containers": []any{map[string]any{
					"name":                   "migrate",
					"image":                  "migrate:v1",
					"terminationMessagePath": "/dev/termination-log",
				}},
				"args": []any{"a", "b"},
			}},
		},
	}
	shape := map[string]any{
		"metadata": map[string]any{"name": "migrate"},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"restartPolicy": "Always",
			"containers": []any{map[string]any{
				"name":  "migrate",
				"image": "migrate:v2",
				"ports": []any{map[string]any{"containerPort": int64(80)}},
			}},
			"args": []any{"a"},
		}}},
	}

	want := map[string]any{
		"metadata": map[string]any{"name": "migrate"},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"restartPolicy": "Never",
			"containers": []any{map[string]any{
				"name":  "migrate",
				"image": "migrate:v1",
			}},
			// 要素数が違うリストは比べるためにそのまま残す
			"args": []any{"a", "b"},
		}}},
	}
	if got := pruneToShape(live, shape); !reflect.DeepEqual(want, got) {
		t.Fatalf("pruneToShape() = %#v, want %#v", got, want)
	}
}

func TestMaskSecretValuesForDiff(t *testing.T) {
	newSecret := func(annotations map[string]any, data, stringData map[string]any) *unstructured.Unstructured {
		metadata := map[string]any{"name": "creds", "namespace": "default"}
		if annotations != nil {
			metadata["annotations"] = annotations
		}
		obj := map[string]any{"apiVersion": "v1", "kind": "Secret", "metadata": metadata, "type": "Opaque"}
		if data != nil {
			obj["data"] = data
		}
		if stringData != nil {
			obj["stringData"] = stringData
		}
		return &unstructured.Unstructured{Object: obj}
	}

	before := newSecret(
		map[string]any{
			lastAppliedConfigAnnotation: `{"data":{"password":"b2xk"}}`,
			"example.com/keep":          "yes",
		},
		map[string]any{
			"same":    "c2FtZQ==",
			"changed": "b2xk",
			"removed": "Z29uZQ==",
		},
		nil,
	)
	after := newSecret(
		map[string]any{
			lastAppliedConfigAnnotation: `{"data":{"password":"bmV3"}}`,
			"example.com/keep":          "yes",
		},
		map[string]any{
			"same":    "c2FtZQ==",
			"changed": "bmV3",
			"added":   "YWRkZWQ=",
		},
		map[string]any{"plain": "s3cr3t"},
	)

	maskSecretValuesForDiff(before, after)

	wantBefore := newSecret(
		map[string]any{
			lastAppliedConfigAnnotation: sensitiveValuePlaceholder,
			"example.com/keep":          "yes",
		},
		map[string]any{
			"same":    sensitiveValuePlaceholder,
			"changed": sensitiveValuePlaceholder,
			"removed": sensitiveValuePlaceholder,
		},
		nil,
	)
	wantAfter := newSecret(
		map[string]any{
			lastAppliedConfigAnnotation: changedSensitiveValuePlaceholder,
			"example.com/keep":          "yes",
		},
		map[string]any{
			"same":    sensitiveValuePlaceholder,
			"changed": changedSensitiveValuePlaceholder,
			"added":   sensitiveValuePlaceholder,
		},
		map[string]any{"plain": sensitiveValuePlaceholder},
	)
	if !reflect.DeepEqual(wantBefore.Object, before.Object) {
		t.Errorf("before = %#v, want %#v", before.Object, wantBefore.Object)
	}
	if !reflect.DeepEqual(wantAfter.Object, after.Object) {
		t.Errorf("after = %#v, want %#v", after.Object, wantAfter.Object)
	}
}

func TestMaskSecretValuesForDiff_UnchangedLastAppliedIsMaskedEqually(t *testing.T) {
	newSecret := func() *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata": map[string]any{
				"name":        "creds",
				"namespace":   "default",
				"annotations": map[string]any{lastAppliedConfigAnnotation: `{"data":{"password":"cGFzcw=="}}`},
			},
			"data": map[string]any{"password": "cGFzcw=="},
		}}
	}
	before, after := newSecret(), newSecret()

	maskSecretValuesForDiff(before, after)

	if !reflect.DeepEqual(before.Object, after.Object) {
		t.Errorf("identical secrets must stay identical after masking: before = %#v, after = %#v", before.Object, after.Object)
	}
	if got := before.GetAnnotations()[lastAppliedConfigAnnotation]; got != sensitiveValuePlaceholder {
		t.Errorf("last-applied-configuration should be masked, got %q", got)
	}
}

func TestMaskSecretValuesForDiff_NonSecretUntouched(t *testing.T) {
	newConfigMap := func(v string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "ConfigMap",
			"metadata": map[string]any{
				"name":        "cm",
				"namespace":   "default",
				"annotations": map[string]any{lastAppliedConfigAnnotation: `{"data":{"k":"` + v + `"}}`},
			},
			"data": map[string]any{"k": v},
		}}
	}
	before, after := newConfigMap("old"), newConfigMap("new")

	maskSecretValuesForDiff(before, after)

	if !reflect.DeepEqual(newConfigMap("old").Object, before.Object) {
		t.Errorf("ConfigMap before must not be masked, got %#v", before.Object)
	}
	if !reflect.DeepEqual(newConfigMap("new").Object, after.Object) {
		t.Errorf("ConfigMap after must not be masked, got %#v", after.Object)
	}
}

// TestPlanDiff_SecretDoesNotLeakValues は、planDiff の出力に Secret の値が一切出ず、
// 入力オブジェクトも書き換えないことを縛る。unified diff は変更行の前後 3 行を文脈として出すので、
// 変わっていないキーの値も伏せる必要がある。
func TestPlanDiff_SecretDoesNotLeakValues(t *testing.T) {
	newSecret := func(changed string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "v1",
			"kind":       "Secret",
			"metadata":   map[string]any{"name": "creds", "namespace": "default", "resourceVersion": "1"},
			"data": map[string]any{
				"a-unchanged": "dW5jaGFuZ2VkLWE=",
				"b-changed":   changed,
				"c-unchanged": "dW5jaGFuZ2VkLWM=",
			},
		}}
	}
	live, applied := newSecret("b2xkLXZhbHVl"), newSecret("bmV3LXZhbHVl")

	diff := planDiff(live, applied, false)

	for _, secret := range []string{"dW5jaGFuZ2VkLWE=", "b2xkLXZhbHVl", "bmV3LXZhbHVl", "dW5jaGFuZ2VkLWM="} {
		if strings.Contains(diff, secret) {
			t.Errorf("diff must not contain secret value %q:\n%s", secret, diff)
		}
	}
	if !strings.Contains(diff, `-  "b-changed": "(sensitive value)"`) || !strings.Contains(diff, `+  "b-changed": "(sensitive value, changed)"`) {
		t.Errorf("diff should show the changed key with placeholders:\n%s", diff)
	}
	if got, _, _ := unstructured.NestedString(live.Object, "data", "b-changed"); got != "b2xkLXZhbHVl" {
		t.Errorf("planDiff must not modify its input, live data.b-changed = %q", got)
	}
	if got, _, _ := unstructured.NestedString(applied.Object, "data", "b-changed"); got != "bmV3LXZhbHVl" {
		t.Errorf("planDiff must not modify its input, applied data.b-changed = %q", got)
	}
}
