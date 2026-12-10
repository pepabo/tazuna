package resource

import (
	"context"
	"strconv"
	"strings"

	"github.com/cockroachdb/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PreventDeletionAnnotation が付いたリソースは、apply --sync --prune と destroy で削除しない。
// 値は strconv.ParseBool で解釈し、false 系の値のときだけ保護を外す
// (true 系や解釈できない値は、取り違えで消さないよう保護として扱う)。
const PreventDeletionAnnotation = "tazuna.pepabo.com/prevent-deletion"

// ErrDeletionProtected は削除しようとしたリソースに PreventDeletionAnnotation が付いていたことを表す。
var ErrDeletionProtected = errors.New("deletion-protected resources")

// IsDeletionProtected は obj に削除保護のアノテーションが付いているかを返す。
func IsDeletionProtected(obj client.Object) bool {
	v, ok := obj.GetAnnotations()[PreventDeletionAnnotation]
	if !ok {
		return false
	}
	protected, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return true
	}
	return protected
}

// FindProtected は objs のうち、クラスタ上のオブジェクトに削除保護のアノテーションが
// 付いているものを返す。判定はライブのオブジェクトで行う (prune の対象は manifest から
// 消えているため、描画結果では判定できない)。クラスタに無いもの・種類ごと無いものは飛ばす。
func FindProtected(ctx context.Context, c client.Client, objs []client.Object) ([]client.Object, error) {
	var protected []client.Object
	for _, obj := range objs {
		live := &unstructured.Unstructured{}
		live.SetGroupVersionKind(obj.GetObjectKind().GroupVersionKind())
		err := c.Get(ctx, types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}, live)
		switch {
		case err == nil:
		case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
			continue
		default:
			return nil, errors.Wrapf(err, "failed to get %s", describeObject(obj))
		}
		if IsDeletionProtected(live) {
			protected = append(protected, live)
		}
	}
	return protected, nil
}

// CheckDeletionProtection は objs に削除保護されたライブのオブジェクトがあれば、
// それらを列挙した ErrDeletionProtected のエラーを返す。
func CheckDeletionProtection(ctx context.Context, c client.Client, objs []client.Object) error {
	protected, err := FindProtected(ctx, c, objs)
	if err != nil {
		return err
	}
	if len(protected) == 0 {
		return nil
	}
	names := make([]string, 0, len(protected))
	for _, obj := range protected {
		names = append(names, describeObject(obj))
	}
	return errors.Mark(
		errors.Newf("refusing to delete %d resource(s) annotated with %s: %s; remove the annotation from the live object first",
			len(protected), PreventDeletionAnnotation, strings.Join(names, ", ")),
		ErrDeletionProtected)
}
