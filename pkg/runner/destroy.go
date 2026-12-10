package runner

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/cockroachdb/errors"
	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/internal/spanutil"
	"github.com/pepabo/tazuna/pkg/manager"
	"github.com/pepabo/tazuna/pkg/resource"
	"github.com/pepabo/tazuna/pkg/state"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"helm.sh/helm/v3/pkg/releaseutil"
	"k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func (t *TazunaRunner) Destroy(
	ctx context.Context,
	tazuna v1.Tazuna,
	tazunaYAMLPath string,
) error {
	// includesフィールドがあるマニフェストを展開する
	if err := t.expandIncludes(ctx, &tazuna, tazunaYAMLPath); err != nil {
		return errors.WithStack(err)
	}

	// include展開後にもvalidationを実行し、include先ファイルのtypo等を検知する
	if err := validateExpandedSpec(&tazuna, tazunaYAMLPath); err != nil {
		return err
	}

	// manifest nameのバリデーション警告（移行期間のためエラーにはしない）
	t.warnManifestNameValidation(ctx, tazuna)

	// tazuna.yamlはマニフェストパスがtazuna.yamlからの相対パスで渡されているので、
	// それをcwdからのパスに変換する
	baseDir := filepath.Dir(tazunaYAMLPath)
	t.ConvertManifestPathFromCwd(baseDir, &tazuna)
	t.providersBaseDir = baseDir

	if err := t.DestroyResourcesOnCluster(ctx, tazuna); err != nil {
		return errors.WithStack(err)
	}

	return nil

}

// DestroyResourcesOnCluster は tazuna.yaml が管理するリソースをクラスタから削除する。
//
//   - manifest は apply と逆の順 (dependsOn の依存元 → 依存先、dependsOn が無ければ
//     宣言の逆順) に 1 つずつ処理する。依存先の controller (operator 等) を先に消すと、
//     依存元の CR の finalizer が処理されずに削除が詰まるため。
//   - manifest ごとの削除対象は、render 結果と state に記録されたリソースの和集合。
//     apply --sync (--prune なし) で manifest から外して state に残っているものも消す。
//   - manifest 内は Kind ごとに helm の UninstallOrder の順でまとめて削除し、
//     グループごとに消えきるのを待ってから次へ進む。UninstallOrder に無い Kind
//     (CR など) は最初に消す。
//   - manifest のリソースがすべて消えたら state ConfigMap を削除する。
//
// state を書き換えるため、apply と同じ state ロックを最初に取り、最後まで保持する。
func (t *TazunaRunner) DestroyResourcesOnCluster(
	ctx context.Context,
	tazuna v1.Tazuna,
) (retErr error) {
	ctx, span := otel.Tracer(runnerTracerName).Start(ctx, "tazuna.DestroyResourcesOnCluster",
		trace.WithAttributes(
			attribute.Int("manifests.count", len(tazuna.Spec.Manifests)),
		))
	defer func() {
		spanutil.RecordError(span, retErr)
		span.End()
	}()

	ordered, err := destroyOrder(tazuna.Spec.Manifests)
	if err != nil {
		return err
	}

	var managers map[string]manager.Manager
	if t.managersOverride != nil {
		managers = t.managersOverride
	} else {
		m, err := setupManagers(t.k8sClient, t.opClient, t.orasPullOpts, tazuna.Spec.Providers, t.providersBaseDir, t.environment, t.restConfig, t.allowCapabilitiesFallback, t.discoveryCacheRoot, t.tfstateResolver)
		if err != nil {
			return errors.Wrap(err, "failed to setup managers")
		}
		managers = m
	}

	// 同じ manifest への apply と同時に走って state を書き戻されないよう、apply と同じ
	// ロックを取る。ロックを失うと lockCtx が cancel され、以降の削除と state 削除は行わない。
	lock, lockCtx, err := state.NewLocker(t.k8sClient, t.logger).Acquire(ctx, lockTargetManifestNames(tazuna.Spec.Manifests, t.tags))
	if err != nil {
		return errors.Wrap(err, "failed to lock state")
	}
	defer func() {
		lostCause := context.Cause(lockCtx)
		if err := lock.Release(context.WithoutCancel(ctx)); err != nil {
			t.logger.WarnContext(ctx, "failed to release state lock", slog.String("error", err.Error()))
		}
		if retErr != nil && errors.Is(lostCause, state.ErrLockLost) {
			retErr = errors.WithSecondaryError(errors.Wrap(lostCause, "destroy aborted"), retErr)
		}
	}()
	ctx = lockCtx

	store := state.NewConfigMapStateStore(t.k8sClient, t.logger)

	// 削除を始める前に全 manifest の削除対象を集め、削除保護の付いたリソースが 1 件でも
	// あれば何も消さずに終える。manifest ごとに確かめると、保護に当たるまでに処理した
	// manifest だけが消えた中途半端な状態になるため。
	var targets []manifestDestroyTargets
	var allObjects []client.Object
	for _, m := range ordered {
		// タグフィルタリングのチェック
		if !matchesTags(m, t.tags) {
			t.logger.InfoContext(ctx, "skip manifest due to tags filter", slog.String("manifest-tags", strings.Join(m.Tags, ",")), slog.String("filter-tags", strings.Join(t.tags, ",")))
			continue
		}

		mgr, ok := managers[string(m.Type)]
		if !ok {
			return fmt.Errorf("unsupported type: %s", m.Type)
		}
		groups, err := t.collectDestroyTargets(ctx, m, mgr, store)
		if err != nil {
			return wrapDestroyManifestErr(err, m)
		}
		targets = append(targets, manifestDestroyTargets{manifest: m, groups: groups})
		for _, group := range groups {
			allObjects = append(allObjects, group...)
		}
	}

	if err := resource.CheckDeletionProtection(ctx, t.k8sClient, allObjects); err != nil {
		return errors.Wrap(err, "destroy aborted; no resources were deleted")
	}

	for _, target := range targets {
		if err := t.deleteManifestTargets(ctx, target, store); err != nil {
			return wrapDestroyManifestErr(err, target.manifest)
		}
	}

	return nil
}

// manifestDestroyTargets は 1 manifest 分の削除対象を、削除する順のグループに分けたもの。
type manifestDestroyTargets struct {
	manifest v1.Manifest
	groups   [][]client.Object
}

func wrapDestroyManifestErr(err error, m v1.Manifest) error {
	if m.Name != "" {
		return errors.Wrapf(err, "failed to destroy manifest %q", m.Name)
	}
	return errors.Wrapf(err, "failed to destroy manifest %s", m.Path)
}

// collectDestroyTargets は 1 manifest 分の削除対象 (render 結果と state にだけ残っているもの)
// を集め、Kind ごとに削除する順のグループに分けて返す。クラスタは変更しない。
func (t *TazunaRunner) collectDestroyTargets(ctx context.Context, m v1.Manifest, mgr manager.Manager, store state.StateStore) ([][]client.Object, error) {
	t.logger.InfoContext(ctx, "destroy with manager", slog.String("type", string(m.Type)), slog.String("manifest", m.Path), slog.String("name", m.Name))

	rendered, err := mgr.DestroyTargets(ctx, t.logger, m)
	if err != nil {
		return nil, errors.WithStack(err)
	}

	// render 結果を state key で識別する。cluster-scoped の注入 namespace もここで落ちる。
	scoper := newKeyScoper(t.restMapper(), t.logger, rendered)
	renderedKeys := make(map[string]bool, len(rendered))
	for _, obj := range rendered {
		key, err := scoper.stateKeyFor(ctx, m.Name, obj)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to build state key for %s", objectDisplay(obj))
		}
		renderedKeys[key.String()] = true
	}

	// state にだけ残っているリソース (manifest から外したが prune していないもの) も消す。
	// name の無い manifest は state を持たない。
	var stateOnly []client.Object
	if m.Name != "" {
		stateData, err := store.Get(ctx, m.Name)
		if err != nil {
			return nil, errors.Wrap(err, "failed to get state")
		}
		if err := scoper.normalizeStoredEntries(stateData); err != nil {
			return nil, errors.Wrap(err, "failed to normalize state keys")
		}
		keys := make([]string, 0, len(stateData.Entries))
		for key := range stateData.Entries {
			if !renderedKeys[key] {
				keys = append(keys, key)
			}
		}
		sort.Strings(keys)
		for _, key := range keys {
			obj, err := resolveObjectFromStateKey(t.restMapper(), key)
			if errors.Is(err, errResourceTypeGone) {
				// CRD ごと削除された等で種類自体が無い = オブジェクトも存在しない
				t.logger.WarnContext(ctx, "resource type no longer exists; skipping",
					slog.String("manifest", m.Name),
					slog.String("resource", formatDiffResourceKey(key)),
					slog.String("error", err.Error()))
				continue
			}
			if err != nil {
				return nil, errors.Wrapf(err, "failed to build object from state key %s", key)
			}
			t.logger.InfoContext(ctx, "resource is only in state; deleting it as well",
				slog.String("manifest", m.Name),
				slog.String("resource", formatDiffResourceKey(key)))
			stateOnly = append(stateOnly, obj)
		}
	}

	return planDestroyGroups(rendered, stateOnly), nil
}

// deleteManifestTargets は collectDestroyTargets で集めた 1 manifest 分のリソースを
// グループごとに削除して消えきるのを待ち、すべて消えたら state を削除する。
func (t *TazunaRunner) deleteManifestTargets(ctx context.Context, target manifestDestroyTargets, store state.StateStore) error {
	m := target.manifest
	for _, group := range target.groups {
		for _, obj := range group {
			t.logger.DebugContext(ctx, "trying to delete an object", slog.String("resource", objectDisplay(obj)))
			if err := deleteForDestroy(ctx, t.k8sClient, obj); err != nil {
				return errors.Wrapf(err, "failed to delete %s", objectDisplay(obj))
			}
		}
		if err := resource.WaitForDeletionAll(ctx, t.k8sClient, t.logger, group, t.destroyWaitTimeout); err != nil {
			return err
		}
	}

	if m.Name != "" {
		if err := store.Delete(ctx, m.Name); err != nil {
			return err
		}
	}
	return nil
}

// deleteForDestroy は obj を削除する。既に無いもの・種類ごと無いもの (CRD を先に
// 消された CR など) は消えたものとして扱う。
func deleteForDestroy(ctx context.Context, c client.Client, obj client.Object) error {
	err := resource.DeleteObject(ctx, c, obj)
	if err != nil && meta.IsNoMatchError(err) {
		return nil
	}
	return err
}

// destroyOrder は manifests を削除する順に並べて返す。apply の層 (ResolveDependencyOrder)
// を逆にたどり、層の中も宣言の逆順にする。dependsOn が無ければ単に宣言の逆順になる。
//
// tags フィルタの前に全 manifest で依存関係を解決する (除外した manifest への dependsOn を
// 未知の参照として弾かないため)。
func destroyOrder(manifests []v1.Manifest) ([]v1.Manifest, error) {
	layers, err := ResolveDependencyOrder(manifests)
	if err != nil {
		return nil, errors.Wrap(err, "failed to resolve manifest dependency order")
	}
	ordered := make([]v1.Manifest, 0, len(manifests))
	for i := len(layers) - 1; i >= 0; i-- {
		for j := len(layers[i]) - 1; j >= 0; j-- {
			ordered = append(ordered, layers[i][j])
		}
	}
	return ordered, nil
}

// uninstallRank は Kind ごとの削除順位を返す。小さいほど先に消す。
// helm の UninstallOrder に無い Kind (CR など) は、それを処理する controller や
// CRD より先に消すため最優先 (-1) にする。
var uninstallRank = func() map[string]int {
	r := make(map[string]int, len(releaseutil.UninstallOrder))
	for i, kind := range releaseutil.UninstallOrder {
		r[kind] = i
	}
	return r
}()

func kindRank(obj client.Object) int {
	if r, ok := uninstallRank[obj.GetObjectKind().GroupVersionKind().Kind]; ok {
		return r
	}
	return -1
}

// planDestroyGroups は削除対象を、同時に削除して消えきるのを待つグループの列に分ける。
// グループは Kind の削除順位ごとで、順位の小さいものから並ぶ。
// グループ内は render 結果を逆順 (後で作ったものから) に、そのあとに state にだけ
// あったものを渡された順に並べる。
func planDestroyGroups(rendered, stateOnly []client.Object) [][]client.Object {
	all := make([]client.Object, 0, len(rendered)+len(stateOnly))
	for i := len(rendered) - 1; i >= 0; i-- {
		all = append(all, rendered[i])
	}
	all = append(all, stateOnly...)
	slices.SortStableFunc(all, func(a, b client.Object) int {
		return kindRank(a) - kindRank(b)
	})

	var groups [][]client.Object
	for i, obj := range all {
		if i == 0 || kindRank(all[i-1]) != kindRank(obj) {
			groups = append(groups, nil)
		}
		groups[len(groups)-1] = append(groups[len(groups)-1], obj)
	}
	return groups
}

// objectDisplay はログ・エラー用に Kind namespace/name を返す。
func objectDisplay(obj client.Object) string {
	kind := obj.GetObjectKind().GroupVersionKind().Kind
	if obj.GetNamespace() == "" {
		return kind + " " + obj.GetName()
	}
	return kind + " " + obj.GetNamespace() + "/" + obj.GetName()
}
