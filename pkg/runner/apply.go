package runner

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/cockroachdb/errors"
	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/internal/spanutil"
	"github.com/pepabo/tazuna/pkg/manager"
	"github.com/pepabo/tazuna/pkg/resource"
	"github.com/pepabo/tazuna/pkg/state"
	"github.com/pepabo/tazuna/pkg/testplugin"
	"github.com/pepabo/tazuna/pkg/tmpl"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/yaml"
)

// runnerTracerName is the OpenTelemetry tracer name used by all TazunaRunner
// top-level spans. Combined with managerTracerName ("tazuna/manager") this
// builds a 3-level trace tree:  tazuna.* (runner) -> Kustomize/Helmfile.* etc.
const runnerTracerName = "tazuna/runner"

func (t *TazunaRunner) Apply(
	ctx context.Context,
	tazuna v1.Tazuna,
	tazunaYAMLPath string,
) (retErr error) {
	ctx, span := otel.Tracer(runnerTracerName).Start(ctx, "tazuna.Apply",
		trace.WithAttributes(
			attribute.String("tazuna.yaml.path", tazunaYAMLPath),
			attribute.Bool("apply.sync", t.applyOpts.Sync),
			attribute.Bool("apply.prune", t.applyOpts.Prune),
			attribute.Int("apply.max_prune", t.applyOpts.MaxPrune),
			attribute.Bool("apply.atomic", t.applyOpts.Atomic),
			attribute.Int("apply.parallelism", t.applyOpts.parallelism()),
			attribute.Int("manifests.count", len(tazuna.Spec.Manifests)),
		))
	defer func() {
		spanutil.RecordError(span, retErr)
		span.End()
	}()

	// --prune は --sync 必須。Runner 層でもガードしておくことで、
	// CLI 以外から呼ばれた場合 (テスト等) の安全策にする。
	if t.applyOpts.Prune && !t.applyOpts.Sync {
		return errors.New("prune requires sync mode")
	}
	if t.applyOpts.Atomic && !t.applyOpts.Sync {
		return errors.New("atomic requires sync mode")
	}
	if t.applyOpts.MaxPrune < 0 {
		return errors.Newf("max prune must not be negative, got %d", t.applyOpts.MaxPrune)
	}
	if t.applyOpts.MaxPrune > 0 && !t.applyOpts.Prune {
		return errors.New("max prune requires prune")
	}

	// includesフィールドがあるマニフェストを展開する
	if err := t.expandIncludes(ctx, &tazuna, tazunaYAMLPath); err != nil {
		return errors.WithStack(err)
	}

	// include展開後にもvalidationを実行し、include先ファイルのtypo等を検知する
	if err := validateExpandedSpec(&tazuna, tazunaYAMLPath); err != nil {
		return err
	}

	// manifest nameのバリデーション。--sync / dependsOn 使用時は不正名が
	// state の上書きや誤 prune・誤った依存解決につながるためエラーに昇格する。
	// それ以外は移行期間のため警告に留める。
	strictNames := t.applyOpts.Sync || anyDependsOn(tazuna.Spec.Manifests)
	if err := t.validateManifestNames(ctx, tazuna, strictNames); err != nil {
		return err
	}

	// tazuna.yamlはマニフェストパスがtazuna.yamlからの相対パスで渡されているので、
	// それをcwdからのパスに変換する
	baseDir := filepath.Dir(tazunaYAMLPath)
	t.ConvertManifestPathFromCwd(baseDir, &tazuna)
	// providersBaseDir は envfile provider の相対 path 解決に使う
	t.providersBaseDir = baseDir

	if err := t.ApplyToCluster(ctx, tazuna); err != nil {
		return errors.WithStack(err)
	}

	return nil

}

func (t *TazunaRunner) ApplyToCluster(
	ctx context.Context,
	tazuna v1.Tazuna,
) (retErr error) {
	ctx, span := otel.Tracer(runnerTracerName).Start(ctx, "tazuna.ApplyToCluster",
		trace.WithAttributes(
			attribute.Int("manifests.count", len(tazuna.Spec.Manifests)),
		))
	defer func() {
		spanutil.RecordError(span, retErr)
		span.End()
	}()

	// --tags で dependsOn の依存先が除外されると、依存先が未完了のまま依存元だけが
	// 実行されてしまう。クラスタに触れる前 (manager の準備より前) に弾く。
	if err := checkTagFilteredDependencies(tazuna.Spec.Manifests, t.tags); err != nil {
		return err
	}

	// switchを書かずに処理を分けるためmapにmanagerを詰める。
	// テストから WithManagersOverride で差し替えられた場合はそちらを優先する。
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
	testPlugins := setupTestPlugins(t.k8sClient)

	// state ConfigMapを書き込むためのstoreを準備する。
	// apply完了後にmanifest単位でstateを保存し、`state list` / `state diff` から
	// 適用済みリソースを追跡できるようにする。
	// state ConfigMapはtazuna namespace配下に作成されるが、namespaceの存在保証は
	// ConfigMapStateStore.Save 側で行うため、ここでは明示的に ensure しない。
	store := state.NewConfigMapStateStore(t.k8sClient, t.logger)
	// providersBaseDir は tazuna.yaml のディレクトリ (Apply の入口で設定済み)。
	// cwd ではなく tazuna.yaml 側のリポジトリの commit hash を記録する。
	gitCommit := getGitCommitHash(ctx, t.providersBaseDir)

	// sync モードでは atomic 時の state を一旦バッファし、全 manifest 処理後に保存する。
	// DAG モードでは同一層内のマニフェストが並列に書き込むため mutex で保護する。
	pendingSaves := make(map[string]*state.StateData)
	var pendingSavesMu sync.Mutex

	// dependsOn によるトポロジカル順序で manifests を層に分割する。
	// dependsOn が一切使われていなければ層数 = manifest 数となり、従来の宣言順
	// 順次実行と完全に同じ挙動になるため後方互換性が保たれる。
	layers, err := ResolveDependencyOrder(tazuna.Spec.Manifests)
	if err != nil {
		return errors.Wrap(err, "failed to resolve manifest dependency order")
	}

	// 同じ manifest への同時 apply (CI と手元など) が state を後勝ちで上書きしないよう、
	// 適用対象の manifest すべての state ロックを最初に取り、最後まで保持する。
	// atomic モードの一括保存もロックの内側で行う。ロックを失うと lockCtx が cancel され、
	// 以降の適用と state 保存は行われない。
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
			retErr = errors.WithSecondaryError(errors.Wrap(lostCause, "apply aborted"), retErr)
		}
	}()
	ctx = lockCtx

	parallelism := t.applyOpts.parallelism()
	for layerIdx, layer := range layers {
		// 各層内のマニフェストを最大 parallelism 件ずつ並列実行する。1 マニフェストしか
		// 入っていない層 (= dependsOn 未使用時の従来挙動) でも同じコードパスを通すことで
		// 挙動をシンプルに保つ。
		//
		// 1 件でも失敗したら gctx を cancel し、同じ層の実行中・未着手のマニフェストを
		// 打ち切る (helmfile の wait 等で長く待つものを待たずに終わらせるため)。
		// 打ち切られたマニフェストは適用済みでも state が未保存になりうるが、次回の
		// apply で取り直されて収束する (state ロック喪失時の cancel と同じ性質)。
		// g.Wait() は最初に失敗したマニフェストのエラーを返すので、巻き添えで
		// cancel された側の context canceled はエラーに混ざらない。
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(parallelism)
		for _, m := range layer {
			// タグが指定されている場合は、tagsに含まれるもののみを適用する
			if !matchesTags(m, t.tags) {
				t.logger.InfoContext(ctx, "skip manifest due to tags filter", slog.String("manifest-tags", strings.Join(m.Tags, ",")), slog.String("filter-tags", strings.Join(t.tags, ",")))
				continue
			}

			g.Go(func() error {
				// 上限待ちの間に別のマニフェストが失敗していたら着手しない。
				if err := gctx.Err(); err != nil {
					return err
				}
				if t.applyOpts.Sync {
					return errors.WithStack(t.SyncManifest(gctx, m, managers, testPlugins, store, gitCommit, pendingSaves, &pendingSavesMu))
				}
				return errors.WithStack(t.ApplyManifest(gctx, m, managers, testPlugins, store, gitCommit))
			})
		}

		if err := g.Wait(); err != nil {
			return errors.Wrapf(err, "layer %d apply failed", layerIdx)
		}
	}

	// atomicモード時はここで一括保存 (途中で失敗したら保存済みの分を元に戻す)
	if t.applyOpts.Sync && t.applyOpts.Atomic {
		if err := t.saveStatesAtomically(ctx, store, pendingSaves); err != nil {
			return err
		}
	}

	// すべてのマニフェスト生成終了後もテストを定義できるようにする
	for _, tc := range tazuna.Spec.Tests {
		t.logger.DebugContext(ctx, "validate cluster with test plugin", slog.String("type", string(tc.Type)))
		plug, ok := testPlugins[string(tc.Type)]
		if !ok {
			return fmt.Errorf("unsupported type: %s", tc.Type)
		}

		if err := testplugin.Start(ctx, t.logger, &tc, plug.Run); err != nil {
			return errors.WithStack(err)
		}
	}

	return nil
}

// saveStatesAtomically は apply --sync --atomic で溜めた state をまとめて保存する。
//
// 保存の前に全 manifest の state ConfigMap の Snapshot を取り (取れなければ何も書かない)、
// 名前順に保存する。途中で保存に失敗したら、それまでに保存した manifest と失敗した manifest
// (Update が通ってから応答だけ失敗した場合に備える) を逆順に Snapshot の時点へ戻す。
// 戻すのは state だけで、クラスタに適用したリソースは戻さない。
//
// 戻せなかった manifest は新しい state のまま残りうるので、その名前をエラーに含める。
// ロックを失って ctx が cancel されている場合は、Save と同じく Restore も書かない
// (別の apply が書いた state を上書きしないため)。
func (t *TazunaRunner) saveStatesAtomically(ctx context.Context, store *state.ConfigMapStateStore, pending map[string]*state.StateData) error {
	names := make([]string, 0, len(pending))
	for name := range pending {
		names = append(names, name)
	}
	sort.Strings(names)

	snapshots := make([]*state.Snapshot, 0, len(names))
	for _, name := range names {
		snap, err := store.Snapshot(ctx, name)
		if err != nil {
			return errors.Wrapf(err, "failed to snapshot state for manifest %q before saving; no state was saved", name)
		}
		snapshots = append(snapshots, snap)
	}

	for i, name := range names {
		saveErr := store.Save(ctx, name, pending[name])
		if saveErr == nil {
			continue
		}

		retErr := errors.Wrapf(saveErr, "failed to save state for manifest %q", name)
		var notRestored []string
		var restoreErr error
		for j := i; j >= 0; j-- {
			if err := store.Restore(ctx, snapshots[j]); err != nil {
				notRestored = append(notRestored, names[j])
				restoreErr = errors.CombineErrors(restoreErr, errors.Wrapf(err, "manifest %q", names[j]))
			}
		}
		if len(notRestored) == 0 {
			t.logger.WarnContext(ctx, "failed to save state in atomic mode; rolled back the state of already saved manifests (applied resources are not rolled back)",
				slog.String("failed-manifest", name),
				slog.String("rolled-back-manifests", strings.Join(names[:i+1], ",")))
			return errors.Wrap(retErr, "state of all manifests was left as before")
		}
		sort.Strings(notRestored)
		t.logger.ErrorContext(ctx, "failed to save state in atomic mode and could not roll back some manifests; they may keep the new state",
			slog.String("failed-manifest", name),
			slog.String("not-rolled-back-manifests", strings.Join(notRestored, ",")))
		return errors.WithSecondaryError(
			errors.Wrapf(retErr, "could not roll back the state of manifests [%s]; they may keep the new state", strings.Join(notRestored, ", ")),
			restoreErr)
	}
	return nil
}

func (t *TazunaRunner) ApplyManifest(
	ctx context.Context,
	m v1.Manifest,
	managers map[string]manager.Manager,
	testPlugins map[string]testplugin.Plugin,
	store state.StateStore,
	gitCommit string,
) error {
	mgr, ok := managers[string(m.Type)]
	if !ok {
		return fmt.Errorf("unsupported type: %s", m.Type)
	}
	t.logger.DebugContext(ctx, "apply with manager", slog.String("type", string(m.Type)), slog.String("manifest", m.Path))

	startMsg := fmt.Sprintf("[%s]", m.Type)

	if m.Name != "" {
		startMsg += " " + m.Name
	}
	if m.Description != "" {
		startMsg += " - " + m.Description
	}
	t.logger.InfoContext(ctx, startMsg)
	// Apply は適用対象となった render 済みオブジェクトを返す。これを state hash 計算に
	// 再利用することで、saveManifestState 内で再度 render する二重 render を避ける。
	objects, err := mgr.Apply(ctx, t.logger, m)
	if err != nil {
		return errors.WithStack(err)
	}

	for _, tc := range m.Tests {
		t.logger.DebugContext(ctx, "validate cluster with test plugin", slog.String("type", string(tc.Type)))
		plug, ok := testPlugins[string(tc.Type)]
		if !ok {
			return fmt.Errorf("unsupported type: %s", tc.Type)
		}

		if err := testplugin.Start(ctx, t.logger, &tc, plug.Run); err != nil {
			return errors.WithStack(err)
		}
	}

	// マニフェストの適用とテスト実行が成功した後にstateを保存する。
	// Apply が返した render 済みオブジェクトをそのまま使い、manifest単位のContent Hashを記録する。
	if err := t.saveManifestState(ctx, m, objects, store, gitCommit); err != nil {
		return errors.WithStack(err)
	}

	t.logger.InfoContext(ctx, startMsg+" ... done")
	return nil
}

// SyncManifest は --sync モードでの manifest 適用処理。
// Render() で生成したオブジェクトと既存 state を比較し、差分のあるリソースのみを
// CreateOrUpdate する。Prune が有効ならば removed リソースを Delete する。
// テストは差分の有無に関わらず実行する (旧 state sync の挙動を維持)。
// Atomic が有効な場合、state 保存は pendingSaves に詰めるだけにし、
// 呼び出し元の ApplyToCluster で全 manifest 処理後にまとめて保存される。
func (t *TazunaRunner) SyncManifest(
	ctx context.Context,
	m v1.Manifest,
	managers map[string]manager.Manager,
	testPlugins map[string]testplugin.Plugin,
	store state.StateStore,
	gitCommit string,
	pendingSaves map[string]*state.StateData,
	pendingSavesMu *sync.Mutex,
) error {
	// manifest名が未設定のものは state key を作れないためスキップする
	if m.Name == "" {
		t.logger.WarnContext(ctx, "manifest has no name, skipping state sync", slog.String("type", string(m.Type)))
		return nil
	}

	mgr, ok := managers[string(m.Type)]
	if !ok {
		return fmt.Errorf("manager %s not found", m.Type)
	}

	// 通常 apply (mgr.Apply) と同じオブジェクト群を、クラスタを変更せずに得る。
	objects, err := mgr.Render(ctx, t.logger, m)
	if err != nil {
		return errors.Wrapf(err, "failed to render manifest %q", m.Name)
	}

	hasher, err := t.stateHasher(ctx, true)
	if err != nil {
		return err
	}

	// 現在のエントリとオブジェクトのマッピングを構築
	rendered, err := t.newRenderedState(ctx, m.Name, objects, hasher)
	if err != nil {
		return err
	}
	scoper, currentEntries, objectsByKey := rendered.scoper, rendered.entries, rendered.objects

	// 既存ステートを取得
	stateData, err := store.Get(ctx, m.Name)
	if err != nil {
		return errors.Wrapf(err, "failed to get state for manifest %q", m.Name)
	}
	// 旧形式 (schema version 1) の state では cluster-scoped リソースのキーに
	// 注入 namespace が残っているため、現在のキーと突き合わせる前に正規化する。
	if err := scoper.normalizeStoredEntries(stateData); err != nil {
		return errors.Wrapf(err, "failed to normalize state keys for manifest %q", m.Name)
	}

	// GenesisSecretの場合、全キーをalways-syncとして扱う
	var alwaysSyncKeys map[string]bool
	if m.Type == v1.ManifestTypeGenesisSecret {
		alwaysSyncKeys = make(map[string]bool, len(currentEntries))
		for key := range currentEntries {
			alwaysSyncKeys[key] = true
		}
	}

	diffEntries := state.ComputeDiff(stateData, currentEntries, alwaysSyncKeys)

	// prune する場合は、クラスタに触れる前に削除対象を確定し、件数の上限と削除保護を
	// 確かめる。どちらかに引っかかったら、この manifest は apply も prune もしない。
	var prune *prunePlan
	if t.applyOpts.Prune {
		prune, err = t.planPrune(ctx, m.Name, diffEntries)
		if err != nil {
			return err
		}
	}

	if len(diffEntries) > 0 {
		// 新しいステートデータを構築（既存エントリをコピー）
		newEntries := make(map[string]state.StateEntry, len(stateData.Entries))
		for k, v := range stateData.Entries {
			newEntries[k] = v
		}

		// 今回適用したリソースの state key。適用しなかったリソースは live drift の基準
		// (LiveHash) を取り直さない。取り直すと、手で変えた内容が基準に吸収されるため。
		var appliedKeys []string
		for _, entry := range diffEntries {
			resourceDisplay := formatDiffResourceKey(entry.Key)

			switch entry.DiffType {
			case state.DiffTypeAdded, state.DiffTypeModified, state.DiffTypeAlwaysSync:
				obj, ok := objectsByKey[entry.Key]
				if !ok {
					return fmt.Errorf("object not found for key %s", entry.Key)
				}
				if err := resource.CreateOrUpdateForObject(ctx, t.k8sClient, t.logger, obj); err != nil {
					return errors.Wrapf(err, "failed to apply resource %s", resourceDisplay)
				}
				t.logger.InfoContext(ctx, "synced resource",
					slog.String("manifest", m.Name),
					slog.String("diff", string(entry.DiffType)),
					slog.String("resource", resourceDisplay))
				newEntries[entry.Key] = state.StateEntry{ContentHash: entry.NewHash}
				appliedKeys = append(appliedKeys, entry.Key)

			case state.DiffTypeRemoved:
				if prune != nil {
					if prune.typeGone[entry.Key] {
						// CRD ごと削除された等で種類自体が無い = オブジェクトも存在しない
						delete(newEntries, entry.Key)
						continue
					}
					obj, ok := prune.objects[entry.Key]
					if !ok {
						return fmt.Errorf("prune target not found for key %s", entry.Key)
					}
					if err := resource.DeleteObject(ctx, t.k8sClient, obj); err != nil {
						return errors.Wrapf(err, "failed to delete resource %s", resourceDisplay)
					}
					t.logger.InfoContext(ctx, "pruned resource",
						slog.String("manifest", m.Name),
						slog.String("resource", resourceDisplay))
					delete(newEntries, entry.Key)
				} else {
					t.logger.WarnContext(ctx, "skipped removed resource; pass --prune to delete",
						slog.String("manifest", m.Name),
						slog.String("resource", resourceDisplay))
				}
			}
		}

		// helmfile の wait: true は mgr.Apply() 経由 (通常 apply) でしか実行されない
		// ため、--sync でも同じ挙動になるようここで尊重する。差分ゼロの場合は
		// リソースが既に適用済みであるため待機しない。
		if wait, timeoutSeconds := manifestWaitConfig(m); wait {
			if err := resource.WaitForReady(ctx, t.k8sClient, t.logger, objects, timeoutSeconds); err != nil {
				return errors.Wrapf(err, "failed to wait for resources of manifest %q", m.Name)
			}
		}

		// GenesisSecret は state drift の対象外なので基準を取らない。
		if m.Type != v1.ManifestTypeGenesisSecret {
			if err := t.recordLiveHashes(ctx, m.Name, newEntries, appliedKeys); err != nil {
				return err
			}
		}

		// 今の鍵で作っていない Secret のハッシュ (旧形式の無塩 SHA-256 など) を残さない。
		hasher.ScrubForeignSecretHashes(newEntries)

		// ステートを保存（atomicモード時は後でまとめて保存）
		newStateData := &state.StateData{
			Metadata: state.StateMetadata{
				LastSyncedAt:  time.Now().UTC().Format(time.RFC3339),
				GitCommitHash: gitCommit,
			},
			Entries: newEntries,
		}
		if t.applyOpts.Atomic {
			// DAG モードでは同一層内で並列に書き込むため mutex でガードする。
			if pendingSavesMu != nil {
				pendingSavesMu.Lock()
				pendingSaves[m.Name] = newStateData
				pendingSavesMu.Unlock()
			} else {
				pendingSaves[m.Name] = newStateData
			}
		} else {
			if err := store.Save(ctx, m.Name, newStateData); err != nil {
				return errors.Wrapf(err, "failed to save state for manifest %q", m.Name)
			}
		}
	}

	// テストプラグインは差分の有無にかかわらず毎回実行する (旧 state sync 互換)
	for _, tc := range m.Tests {
		t.logger.DebugContext(ctx, "validate cluster with test plugin", slog.String("type", string(tc.Type)))
		plug, ok := testPlugins[string(tc.Type)]
		if !ok {
			return fmt.Errorf("unsupported type: %s", tc.Type)
		}
		if err := testplugin.Start(ctx, t.logger, &tc, plug.Run); err != nil {
			return errors.WithStack(err)
		}
	}

	return nil
}

// prunePlan は 1 manifest 分の prune 対象。
type prunePlan struct {
	// objects は削除するオブジェクト (state key → オブジェクト)。
	objects map[string]client.Object
	// typeGone は種類ごとクラスタから消えている state key。削除せず state から落とす。
	typeGone map[string]bool
}

// planPrune は diffEntries の removed から prune 対象を組み立て、削除の前に
// ApplyOptions.MaxPrune の上限と削除保護 (resource.PreventDeletionAnnotation) を確かめる。
func (t *TazunaRunner) planPrune(ctx context.Context, manifestName string, diffEntries []state.DiffEntry) (*prunePlan, error) {
	plan := &prunePlan{
		objects:  map[string]client.Object{},
		typeGone: map[string]bool{},
	}
	var targets []client.Object
	for _, entry := range diffEntries {
		if entry.DiffType != state.DiffTypeRemoved {
			continue
		}
		obj, err := resolveObjectFromStateKey(t.restMapper(), entry.Key)
		if errors.Is(err, errResourceTypeGone) {
			t.logger.WarnContext(ctx, "resource type no longer exists; dropping from state",
				slog.String("manifest", manifestName),
				slog.String("resource", formatDiffResourceKey(entry.Key)),
				slog.String("error", err.Error()))
			plan.typeGone[entry.Key] = true
			continue
		}
		if err != nil {
			return nil, errors.Wrapf(err, "failed to build object from state key %s", entry.Key)
		}
		plan.objects[entry.Key] = obj
		targets = append(targets, obj)
	}

	if limit := t.applyOpts.MaxPrune; limit > 0 && len(targets) > limit {
		names := make([]string, 0, len(targets))
		for _, obj := range targets {
			names = append(names, objectDisplay(obj))
		}
		return nil, errors.Newf("manifest %q would prune %d resources, exceeding --max-prune %d; nothing in this manifest was changed: %s",
			manifestName, len(targets), limit, strings.Join(names, ", "))
	}

	if err := resource.CheckDeletionProtection(ctx, t.k8sClient, targets); err != nil {
		return nil, errors.Wrapf(err, "manifest %q cannot be pruned; nothing in this manifest was changed", manifestName)
	}
	return plan, nil
}

// lockTargetManifestNames は state ロックの対象となる manifest 名を返す。
// tags フィルタで除外されるものと、state を持たない name 無しの manifest は対象外。
func lockTargetManifestNames(manifests []v1.Manifest, tags []string) []string {
	names := make([]string, 0, len(manifests))
	for _, m := range manifests {
		if m.Name == "" || !matchesTags(m, tags) {
			continue
		}
		names = append(names, m.Name)
	}
	return names
}

// manifestWaitConfig は manifest に wait 設定があるかどうかとタイムアウト秒数を返す。
// helmfile manifest 本体と、ORAS の helmfile delegate の双方に対応する。
func manifestWaitConfig(m v1.Manifest) (bool, int) {
	switch m.Type {
	case v1.ManifestTypeHelmfile:
		if m.Helmfile != nil {
			return m.Helmfile.Wait, m.Helmfile.TimeoutSeconds
		}
	case v1.ManifestTypeORAS:
		if m.ORAS != nil && m.ORAS.Delegate.Type == v1.ORASDelegateTypeHelmfile && m.ORAS.Delegate.Helmfile != nil {
			return m.ORAS.Delegate.Helmfile.Wait, m.ORAS.Delegate.Helmfile.TimeoutSeconds
		}
	}
	return false, 0
}

// saveManifestState は適用済みmanifestのstateをConfigMapに保存する。
// 通常 apply (--sync なし) で使われる。Apply() が返した render 済みオブジェクトを
// そのまま受け取り (再 Build による二重 render を回避)、manifest単位の Content Hash を
// 記録して `state list` / `state diff` から drift を可視化できるようにする。
func (t *TazunaRunner) saveManifestState(
	ctx context.Context,
	m v1.Manifest,
	objects []client.Object,
	store state.StateStore,
	gitCommit string,
) error {
	// manifest名が未設定のものはstate keyを作れないためスキップする
	if m.Name == "" {
		t.logger.WarnContext(ctx, "manifest has no name, skipping state save", slog.String("type", string(m.Type)))
		return nil
	}

	hasher, err := t.stateHasher(ctx, true)
	if err != nil {
		return err
	}

	rendered, err := t.newRenderedState(ctx, m.Name, objects, hasher)
	if err != nil {
		return err
	}
	scoper, currentEntries := rendered.scoper, rendered.entries

	// 描画したリソースはすべて適用済みなので、live drift の基準 (LiveHash) を取り直す。
	// GenesisSecret は state drift の対象外なので基準を取らない。
	if m.Type != v1.ManifestTypeGenesisSecret {
		appliedKeys := make([]string, 0, len(currentEntries))
		for key := range currentEntries {
			appliedKeys = append(appliedKeys, key)
		}
		if err := t.recordLiveHashes(ctx, m.Name, currentEntries, appliedKeys); err != nil {
			return err
		}
	}

	// manifest から消えたリソースのエントリは旧 hash のまま残す。今回の render 結果だけで
	// state を作り直すと、後から apply --sync --prune を流しても removed として検出できず
	// クラスタに orphan が残るため (--sync で prune しない場合と同じ扱いにする)。
	prev, err := store.Get(ctx, m.Name)
	if err != nil {
		return errors.Wrapf(err, "failed to get state for manifest %q", m.Name)
	}
	// 旧形式 (schema version 1) のキーを現在の形式に揃えてから突き合わせる。
	if err := scoper.normalizeStoredEntries(prev); err != nil {
		return errors.Wrapf(err, "failed to normalize state keys for manifest %q", m.Name)
	}
	removedKeys := make([]string, 0)
	for key := range prev.Entries {
		if _, ok := currentEntries[key]; !ok {
			removedKeys = append(removedKeys, key)
		}
	}
	sort.Strings(removedKeys)
	for _, key := range removedKeys {
		currentEntries[key] = prev.Entries[key]
		t.logger.WarnContext(ctx, "resource removed from manifest is kept in state; run apply --sync --prune to delete",
			slog.String("manifest", m.Name),
			slog.String("resource", formatDiffResourceKey(key)))
	}

	// 今の鍵で作っていない Secret のハッシュ (旧形式の無塩 SHA-256 など) を残さない。
	hasher.ScrubForeignSecretHashes(currentEntries)

	stateData := &state.StateData{
		Metadata: state.StateMetadata{
			LastSyncedAt:  time.Now().UTC().Format(time.RFC3339),
			GitCommitHash: gitCommit,
		},
		Entries: currentEntries,
	}

	if err := store.Save(ctx, m.Name, stateData); err != nil {
		t.logger.WarnContext(ctx, "failed to save state", slog.String("name", m.Name), slog.String("error", err.Error()))
		return errors.Wrapf(err, "failed to save state for manifest %q", m.Name)
	}

	return nil
}

// expandIncludes はincludesフィールドを持つマニフェストを展開します
func (t *TazunaRunner) expandIncludes(ctx context.Context, tazuna *v1.Tazuna, tazunaYAMLPath string) error {
	baseDir := filepath.Dir(tazunaYAMLPath)
	if err := t.ensureTFStateResolver(tazuna, tazunaYAMLPath); err != nil {
		return err
	}
	var expandedManifests []v1.Manifest

	for _, m := range tazuna.Spec.Manifests {
		if len(m.Includes) > 0 {
			// includesが指定されている場合、includeファイルを展開する
			t.logger.DebugContext(ctx, "expanding includes", slog.Int("includeFiles", len(m.Includes)))

			for _, include := range m.Includes {
				includePath := filepath.Join(baseDir, include.Path)

				// includeファイルを読み込み
				includeData, err := os.ReadFile(includePath)
				if err != nil {
					return errors.Wrapf(err, "failed to open include file: %s", includePath)
				}

				// tazuna.yaml 本体と同じく include ファイルも Go template として描画し、
				// {{ .Environment }} と tfstate / tfstateJSON 関数を解決してからパースする。
				rendered, err := tmpl.RenderWithFuncs(includePath, includeData, tmpl.Data{Environment: t.environment}, t.tfstateResolver.TemplateFuncs(ctx))
				if err != nil {
					return errors.WithStack(err)
				}

				// includeファイルをパースして完全なTazuna構造として読み込む。
				// tazuna.yaml 本体と同じく strict にデコードし、typo や重複キーをエラーにする。
				// 改名した旧キーも本体と同じく、unknown field より先に改名先を示すエラーにする。
				if err := v1.CheckRenamedTazunaKeys(rendered); err != nil {
					return errors.Wrapf(err, "failed to parse include file: %s", includePath)
				}
				var includeTazuna v1.Tazuna
				if err := yaml.UnmarshalStrict(rendered, &includeTazuna); err != nil {
					return errors.Wrapf(err, "failed to parse include file: %s", includePath)
				}

				// includeファイル内でincludesフィールドが使われていないことを確認
				for _, includeManifest := range includeTazuna.Spec.Manifests {
					if len(includeManifest.Includes) > 0 {
						return errors.Errorf("nested includes are not allowed in include file: %s", includePath)
					}
				}

				// includeファイルのマニフェストをメインの配列に追加
				expandedManifests = append(expandedManifests, includeTazuna.Spec.Manifests...)
			}
		} else {
			// includesが指定されていない場合、そのままマニフェストを追加
			expandedManifests = append(expandedManifests, m)
		}
	}

	// 展開されたマニフェスト配列で置き換える
	tazuna.Spec.Manifests = expandedManifests
	return nil
}
