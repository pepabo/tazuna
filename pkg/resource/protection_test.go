package resource

import (
	"context"
	"testing"

	"github.com/cockroachdb/errors"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestIsDeletionProtected(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name        string
		annotations map[string]string
		want        bool
	}{
		{name: "no annotation", annotations: nil, want: false},
		{name: "other annotation", annotations: map[string]string{"foo": "true"}, want: false},
		{name: "true", annotations: map[string]string{PreventDeletionAnnotation: "true"}, want: true},
		{name: "True", annotations: map[string]string{PreventDeletionAnnotation: "True"}, want: true},
		{name: "1", annotations: map[string]string{PreventDeletionAnnotation: "1"}, want: true},
		{name: "surrounding spaces", annotations: map[string]string{PreventDeletionAnnotation: " true "}, want: true},
		{name: "false", annotations: map[string]string{PreventDeletionAnnotation: "false"}, want: false},
		{name: "0", annotations: map[string]string{PreventDeletionAnnotation: "0"}, want: false},
		// 解釈できない値は取り違えで消さないよう保護扱いにする
		{name: "unparsable value", annotations: map[string]string{PreventDeletionAnnotation: "yes"}, want: true},
		{name: "empty value", annotations: map[string]string{PreventDeletionAnnotation: ""}, want: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cm := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "cm", Annotations: tc.annotations}}
			assert.Equal(t, tc.want, IsDeletionProtected(cm))
		})
	}
}

// ref は削除対象として渡す、名前と種類だけを持つオブジェクト (state key から作るものと同じ形)。
func ref(gvk schema.GroupVersionKind, namespace, name string) client.Object {
	u := &unstructured.Unstructured{}
	u.SetGroupVersionKind(gvk)
	u.SetNamespace(namespace)
	u.SetName(name)
	return u
}

var configMapGVK = corev1.SchemeGroupVersion.WithKind("ConfigMap")

func TestFindProtected_UsesLiveAnnotations(t *testing.T) {
	t.Parallel()

	protected := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default", Name: "protected",
		Annotations: map[string]string{PreventDeletionAnnotation: "true"},
	}}
	unprotected := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{
		Namespace: "default", Name: "unprotected",
		Annotations: map[string]string{PreventDeletionAnnotation: "false"},
	}}
	c := fake.NewClientBuilder().WithObjects(protected, unprotected).Build()

	// 渡すオブジェクトにはアノテーションが無くても、ライブ側で判定する。
	got, err := FindProtected(context.Background(), c, []client.Object{
		ref(configMapGVK, "default", "protected"),
		ref(configMapGVK, "default", "unprotected"),
		ref(configMapGVK, "default", "missing"),
	})
	require.NoError(t, err)
	require.Len(t, got, 1)
	assert.Equal(t, "protected", got[0].GetName())

	err = CheckDeletionProtection(context.Background(), c, []client.Object{
		ref(configMapGVK, "default", "protected"),
		ref(configMapGVK, "default", "unprotected"),
	})
	require.Error(t, err)
	assert.True(t, errors.Is(err, ErrDeletionProtected))
	assert.Contains(t, err.Error(), "ConfigMap default/protected")
	assert.NotContains(t, err.Error(), "unprotected")
}

func TestFindProtected_LiveAnnotationWinsOverDesired(t *testing.T) {
	t.Parallel()

	live := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "cm"}}
	c := fake.NewClientBuilder().WithObjects(live).Build()

	// 描画結果にだけ付いていて、まだ適用されていないアノテーションでは保護しない。
	desired := ref(configMapGVK, "default", "cm")
	desired.SetAnnotations(map[string]string{PreventDeletionAnnotation: "true"})

	require.NoError(t, CheckDeletionProtection(context.Background(), c, []client.Object{desired}))
}

func TestFindProtected_SkipsUnknownKind(t *testing.T) {
	t.Parallel()

	gvk := schema.GroupVersionKind{Group: "example.com", Version: "v1", Kind: "Widget"}
	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return &meta.NoKindMatchError{GroupKind: gvk.GroupKind(), SearchedVersions: []string{gvk.Version}}
		},
	}).Build()

	got, err := FindProtected(context.Background(), c, []client.Object{ref(gvk, "default", "w")})
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestFindProtected_PropagatesGetError(t *testing.T) {
	t.Parallel()

	c := fake.NewClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
			return errors.New("boom")
		},
	}).Build()

	// 確かめられないものは消さない (エラーで止める)。
	_, err := FindProtected(context.Background(), c, []client.Object{ref(configMapGVK, "default", "cm")})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "ConfigMap default/cm")
}
