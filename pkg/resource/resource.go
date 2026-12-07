package resource

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"github.com/pepabo/tazuna/pkg/state"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// FieldManager は Server-Side Apply の FieldOwner 名。
// この名前で managedFields に所有権が記録される。
// state drift は、この manager が所有するフィールドだけをライブオブジェクトから取り出して比べる。
const FieldManager = "tazuna"

// IsRecreatedKind は、SSA ではなく内容が変わったときの Delete→Create で適用する
// immutable な種類 (Job / Pod) かどうかを返す。
func IsRecreatedKind(gvk schema.GroupVersionKind) bool {
	return (gvk.Group == "batch" && gvk.Kind == "Job") || (gvk.Group == "" && gvk.Kind == "Pod")
}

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
	logger *slog.Logger,
	obj client.Object,
) error {
	// JobはimmutableなフィールドがありSSAでも衝突するため、変更時のみDelete→Createで対応する。
	// Podもspec内のほとんどのフィールドがimmutableなため同様に対応する。
	if IsRecreatedKind(obj.GetObjectKind().GroupVersionKind()) {
		return recreateImmutableObject(ctx, c, logger, obj)
	}

	_, err := serverSideApply(ctx, c, obj)
	return err
}

// DryRunApply は CreateOrUpdateForObject と同じ Server-Side Apply を dry-run で送り、
// 適用した場合のオブジェクト (デフォルト値や admission webhook の書き換えを含む) を返す。
// クラスタの状態は変更しない。Job / Pod のような再作成で適用する種類には使わないこと
// (immutable なフィールドの変更が dry-run でもエラーになる)。
func DryRunApply(ctx context.Context, c client.Client, obj client.Object) (*unstructured.Unstructured, error) {
	return serverSideApply(ctx, c, obj, client.DryRunAll)
}

// serverSideApply は obj を FieldOwner(FieldManager) + ForceOwnership で Server-Side Apply し、
// API サーバの応答 (適用後のオブジェクト) を返す。
//
// tazuna は任意の CRD を unstructured で扱うため、ApplyConfigurationFromUnstructured で
// 動的に ApplyConfiguration を構築する。managedFields / resourceVersion は SSA では不要
// (含めると衝突の原因になる) なので落としてから適用する。
func serverSideApply(ctx context.Context, c client.Client, obj client.Object, opts ...client.ApplyOption) (*unstructured.Unstructured, error) {
	u, ok := obj.(*unstructured.Unstructured)
	if !ok {
		return nil, errors.Errorf("server-side apply requires *unstructured.Unstructured, got %T", obj)
	}
	applyObj := u.DeepCopy()
	applyObj.SetResourceVersion("")
	applyObj.SetManagedFields(nil)

	applyOpts := append([]client.ApplyOption{client.FieldOwner(FieldManager), client.ForceOwnership}, opts...)
	// Apply は応答を ApplyConfiguration が包む applyObj に書き戻す。
	if err := c.Apply(ctx, client.ApplyConfigurationFromUnstructured(applyObj), applyOpts...); err != nil {
		return nil, errors.WithStack(err)
	}
	return applyObj, nil
}

// NeedsRecreate は Job / Pod のような再作成で適用する種類について、ライブの
// AppliedContentHashAnnotation と desired の ContentHash を比べ、作り直しが必要かを返す。
// アノテーションが無い (旧バージョンの tazuna や他ツールが作った) 場合は変更ありとみなす。
func NeedsRecreate(live, desired *unstructured.Unstructured) (bool, error) {
	hash, err := state.ComputeContentHash(desired)
	if err != nil {
		return false, errors.Wrapf(err, "failed to compute content hash for %s %s/%s",
			desired.GetKind(), desired.GetNamespace(), desired.GetName())
	}
	return live.GetAnnotations()[state.AppliedContentHashAnnotation] != hash, nil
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
func recreateImmutableObject(ctx context.Context, c client.Client, logger *slog.Logger, obj client.Object) error {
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

	// Create にも FieldOwner を付け、managedFields に tazuna の所有として記録させる
	// (state drift は tazuna が所有するフィールドを比べるため)。
	err = c.Get(ctx, key, live)
	if apierrors.IsNotFound(err) {
		return errors.WithStack(c.Create(ctx, desired, client.FieldOwner(FieldManager)))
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
	recreate, err := NeedsRecreate(live, u)
	if err != nil {
		return err
	}
	if !recreate {
		logger.InfoContext(ctx, "immutable resource is unchanged, skipping recreate", logAttrs...)
		return nil
	}

	if err := c.Delete(ctx, live, client.PropagationPolicy(metav1.DeletePropagationBackground)); err != nil && !apierrors.IsNotFound(err) {
		return errors.WithStack(err)
	}
	logger.InfoContext(ctx, "immutable resource changed, waiting for deletion to complete before recreate", logAttrs...)
	if err := WaitForDeletion(ctx, c, logger, live); err != nil {
		return errors.WithStack(err)
	}
	return errors.WithStack(c.Create(ctx, desired, client.FieldOwner(FieldManager)))
}

// deletionTimeout は WaitForDeletion の上限タイムアウト。
// finalizer が詰まったリソースがあっても apply が無期限にハングしないようにする。
const deletionTimeout = 5 * time.Minute

// WaitForDeletion はリソースが削除されるまでポーリングして待機する。
// 上限タイムアウト (5 分) を超えるとエラーを返す。
func WaitForDeletion(ctx context.Context, c client.Client, logger *slog.Logger, obj client.Object) error {
	return waitForDeletion(ctx, c, logger, obj, deletionTimeout)
}

func waitForDeletion(ctx context.Context, c client.Client, logger *slog.Logger, obj client.Object, timeout time.Duration) error {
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
			logger.InfoContext(ctx, "resource still exists, waiting for deletion",
				slog.String("namespace", obj.GetNamespace()),
				slog.String("name", obj.GetName()))
		}
	}
}

// WaitForDeletionAll は objs がすべて消えるまで待つ。最初の確認はすぐに行い、
// 残っていれば 1 秒ごとに確認し直す。種類ごとクラスタに無いもの (CRD ごと消えた CR など)
// は消えたものとして扱う。timeout を過ぎても残っていれば、残っているオブジェクトを
// 挙げてエラーを返す。
func WaitForDeletionAll(ctx context.Context, c client.Client, logger *slog.Logger, objs []client.Object, timeout time.Duration) error {
	if timeout <= 0 {
		timeout = deletionTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	remaining := objs
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		next := remaining[:0:0]
		for _, obj := range remaining {
			gone, err := isDeleted(ctx, c, obj)
			if err != nil {
				if ctx.Err() != nil {
					// タイムアウト。確認できなかったものは残っている扱いにする
					next = append(next, obj)
					continue
				}
				return err
			}
			if !gone {
				next = append(next, obj)
			}
		}
		remaining = next
		if len(remaining) == 0 {
			return nil
		}
		if ctx.Err() == nil && logger != nil {
			for _, obj := range remaining {
				logger.InfoContext(ctx, "resource still exists, waiting for deletion",
					slog.String("kind", obj.GetObjectKind().GroupVersionKind().Kind),
					slog.String("namespace", obj.GetNamespace()),
					slog.String("name", obj.GetName()))
			}
		}

		select {
		case <-ctx.Done():
			names := make([]string, 0, len(remaining))
			for _, obj := range remaining {
				names = append(names, describeObject(obj))
			}
			return errors.Wrapf(ctx.Err(), "giving up waiting for deletion of %s (a stuck finalizer may be blocking it)",
				strings.Join(names, ", "))
		case <-ticker.C:
		}
	}
}

// isDeleted は obj がクラスタから消えているかを返す。種類ごと無い場合も消えているとみなす。
func isDeleted(ctx context.Context, c client.Client, obj client.Object) (bool, error) {
	probe := &unstructured.Unstructured{}
	probe.SetGroupVersionKind(obj.GetObjectKind().GroupVersionKind())
	err := c.Get(ctx, types.NamespacedName{Namespace: obj.GetNamespace(), Name: obj.GetName()}, probe)
	switch {
	case err == nil:
		return false, nil
	case apierrors.IsNotFound(err), meta.IsNoMatchError(err):
		return true, nil
	default:
		return false, errors.Wrapf(err, "failed to get %s", describeObject(obj))
	}
}

// describeObject はログ・エラー用に Kind namespace/name を返す。
func describeObject(obj client.Object) string {
	kind := obj.GetObjectKind().GroupVersionKind().Kind
	if obj.GetNamespace() == "" {
		return kind + " " + obj.GetName()
	}
	return kind + " " + obj.GetNamespace() + "/" + obj.GetName()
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
