package resource

import (
	"context"
	"log/slog"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/pepabo/tazuna/pkg/state"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// fieldManager は Server-Side Apply の FieldOwner 名。
// この名前で managedFields に所有権が記録される。
const fieldManager = "tazuna"

// CreateOrUpdateForObject はリソースを Server-Side Apply (SSA) で適用する。
//
// 以前は Get してから ResourceVersion を引き継いだ full overwrite Update を行っていたが、
// それではコントローラやデフォルティングが設定したフィールドまで踏み潰してしまう。
// SSA + FieldOwner("tazuna") に切り替えることで、tazuna が宣言したフィールドのみを所有し、
// 他者が管理するフィールドを保持できる。ForceOwnership により、過去に別マネージャ
// (kubectl など) が所有していたフィールドも tazuna が引き取る (bootstrap 用途として妥当)。
//
// JobやPodなどspecの大半がimmutableなリソースはSSAでも衝突するため、
// 内容に変更があるときだけDelete→Createで対応する (recreateImmutableObject 参照)。
func CreateOrUpdateForObject(
	ctx context.Context,
	c client.Client,
	obj client.Object,
) error {
	gvk := obj.GetObjectKind().GroupVersionKind()

	// JobはimmutableなフィールドがありSSAでも衝突するため、変更時のみDelete→Createで対応する。
	// Podもspec内のほとんどのフィールドがimmutableなため同様に対応する。
	if (gvk.Group == "batch" && gvk.Kind == "Job") || (gvk.Group == "" && gvk.Kind == "Pod") {
		return recreateImmutableObject(ctx, c, obj)
	}

	// SSA は desired を直接 Apply する。tazuna は任意の CRD を unstructured で扱うため、
	// ApplyConfigurationFromUnstructured で動的に ApplyConfiguration を構築する。
	// managedFields / resourceVersion は SSA では不要 (含めると衝突の原因になる) なので
	// 落としてから適用する。
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return errors.Errorf("server-side apply requires *unstructured.Unstructured, got %T", obj)
	}
	applyObj := u.DeepCopy()
	applyObj.SetResourceVersion("")
	applyObj.SetManagedFields(nil)

	if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(applyObj), client.FieldOwner(fieldManager), client.ForceOwnership); err != nil {
		return errors.WithStack(err)
	}
	return nil
}

// recreateImmutableObject は immutable なリソース (Job/Pod) を Delete→Create で再適用する。
//
// 内容が変わっていないのに毎回作り直すと apply のたびに Job が再実行されてしまうため、
// 適用時の ContentHash を state.AppliedContentHashAnnotation としてオブジェクト自身に記録し、
// ライブのアノテーションと desired のハッシュが一致する場合は何もしない。
// アノテーションが無い (旧バージョンの tazuna や他ツールが作った) 場合は変更ありとみなす。
//
// 削除時は propagationPolicy=Background を明示する。batch/v1 Job は API の既定が
// orphan のため、指定しないと旧 Job の Pod が孤児として残る。
func recreateImmutableObject(ctx context.Context, c client.Client, obj client.Object) error {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return errors.Errorf("recreating immutable object requires *unstructured.Unstructured, got %T", obj)
	}
	gvk := u.GroupVersionKind()

	hash, err := state.ComputeContentHash(u)
	if err != nil {
		return errors.Wrapf(err, "failed to compute content hash for %s %s/%s", gvk.Kind, u.GetNamespace(), u.GetName())
	}
	// 呼び出し元の obj は state の計算や Ready 待ちにも使われるので、写しにだけ付与する。
	desired := u.DeepCopy()
	desired.SetResourceVersion("")
	desired.SetManagedFields(nil)
	annotations := desired.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[state.AppliedContentHashAnnotation] = hash
	desired.SetAnnotations(annotations)

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(gvk)
	key := types.NamespacedName{
		Namespace: u.GetNamespace(),
		Name:      u.GetName(),
	}

	err = c.Get(ctx, key, live)
	if apierrors.IsNotFound(err) {
		return errors.WithStack(c.Create(ctx, desired))
	}
	if err != nil {
		// apierrors.IsNotFound() 以外のget errorを返すためerrを返す
		return errors.WithStack(err)
	}

	logAttrs := []any{
		slog.String("namespace", u.GetNamespace()),
		slog.String("name", u.GetName()),
		slog.String("kind", gvk.Kind),
	}
	if live.GetAnnotations()[state.AppliedContentHashAnnotation] == hash {
		slog.InfoContext(ctx, "immutable resource is unchanged, skipping recreate", logAttrs...)
		return nil
	}

	if err := c.Delete(ctx, live, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
		return errors.WithStack(err)
	}
	slog.InfoContext(ctx, "immutable resource changed, waiting for deletion to complete before recreate", logAttrs...)
	if err := WaitForDeletion(ctx, c, live); err != nil {
		return errors.WithStack(err)
	}
	return errors.WithStack(c.Create(ctx, desired))
}

// deletionTimeout は WaitForDeletion の上限タイムアウト。
// finalizer が詰まったリソースがあっても apply が無期限にハングしないようにする。
const deletionTimeout = 5 * time.Minute

// WaitForDeletion はリソースが削除されるまでポーリングして待機する。
// 上限タイムアウト (5 分) を超えるとエラーを返す。
func WaitForDeletion(ctx context.Context, c client.Client, obj client.Object) error {
	return waitForDeletion(ctx, c, obj, deletionTimeout)
}

func waitForDeletion(ctx context.Context, c client.Client, obj client.Object, timeout time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	key := types.NamespacedName{
		Namespace: obj.GetNamespace(),
		Name:      obj.GetName(),
	}
	dummy := &unstructured.Unstructured{}
	dummy.SetGroupVersionKind(obj.GetObjectKind().GroupVersionKind())

	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return errors.Wrapf(ctx.Err(), "giving up waiting for deletion of %s/%s (a stuck finalizer may be blocking it)",
				obj.GetNamespace(), obj.GetName())
		case <-ticker.C:
			err := c.Get(ctx, key, dummy)
			if apierrors.IsNotFound(err) {
				return nil
			}
			if err != nil {
				return errors.WithStack(err)
			}
			slog.InfoContext(ctx, "resource still exists, waiting for deletion",
				slog.String("namespace", obj.GetNamespace()),
				slog.String("name", obj.GetName()))
		}
	}
}

// DeleteObject はリソースを削除する。NotFoundの場合は無視する。
func DeleteObject(ctx context.Context, c client.Client, obj client.Object) error {
	if err := c.Delete(ctx, obj); err != nil {
		if client.IgnoreNotFound(err) != nil {
			return errors.WithStack(err)
		}
	}
	return nil
}
