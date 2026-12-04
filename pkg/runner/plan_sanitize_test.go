package runner

import (
	"reflect"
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
