package runner

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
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
	"golang.org/x/sync/errgroup"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utildiff "k8s.io/apimachinery/pkg/util/diff"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// liveGetConcurrency は read 系コマンド (plan / drift / status) がライブクラスタへ
// リソースを GET する際の並列数。read-only なので安全に並列化でき、
// リソース数に比例した所要時間の短縮が見込める。
const liveGetConcurrency = 8

// planChangeKind は plan で検出されるリソース変更の種類を表す
type planChangeKind string

const (
	// planChangeCreate は live にまだ存在しないリソース (新規作成予定) を表す
	planChangeCreate planChangeKind = "create"
	// planChangeUpdate は live と desired の間にフィールド差分があるリソースを表す
	planChangeUpdate planChangeKind = "update"
	// planChangeReplace は apply で Delete→Create される Job / Pod のうち、内容が変わったものを表す
	planChangeReplace planChangeKind = "replace"
)

// planChange は 1 リソースに対する plan の検出結果を表す
type planChange struct {
	kind        planChangeKind
	resourceKey string // "Kind/namespace/name" 形式の表示用キー
	resource    planResourceJSON
	// diff は planChangeUpdate / planChangeReplace のときに live と適用後の姿を比較した
	// unified diff 文字列。planChangeCreate のときは空。
	diff string
}

// Plan は tazuna.yaml で宣言された manifest を Render() でレンダリングし、apply した場合に
// ライブクラスタがどう変わるかをフィールド単位で出力する。apply で変わるリソースが 1 つでも
// あれば hasChanges に true を返す。
//
// 既存のリソースは apply と同じ Server-Side Apply を dry-run (DryRunAll) で送り、
// 返ってきた「適用後の姿」とライブオブジェクトを util/diff.Diff で比べる。
// 描画結果をそのままライブと比べると、サーバが入れたデフォルト値がすべて差分に出てしまうため。
// dry-run には対象リソースへの patch 権限が要る。Job / Pod は apply と同じく
// AppliedContentHashAnnotation で作り直しの要否を判定する (computePlanChangeForObject 参照)。
// Secret の値は diff に出さない (maskSecretValuesForDiff 参照)。
//
// 出力形式は WithOutputFormat で選ぶ。text は manifest ごとに逐次書き出し、json は
// すべての manifest を比較し終えてから 1 つの JSON オブジェクトを書く (途中でエラーに
// なったときは何も書かない)。
func (t *TazunaRunner) Plan(
	ctx context.Context,
	tazuna v1.Tazuna,
	tazunaYAMLPath string,
	w io.Writer,
) (hasChanges bool, retErr error) {
	ctx, span := otel.Tracer(runnerTracerName).Start(ctx, "tazuna.Plan",
		trace.WithAttributes(
			attribute.String("tazuna.yaml.path", tazunaYAMLPath),
			attribute.Int("manifests.count", len(tazuna.Spec.Manifests)),
		))
	defer func() {
		spanutil.RecordError(span, retErr)
		span.End()
	}()

	if err := t.expandIncludes(ctx, &tazuna, tazunaYAMLPath); err != nil {
		return false, errors.WithStack(err)
	}

	baseDir := filepath.Dir(tazunaYAMLPath)
	t.ConvertManifestPathFromCwd(baseDir, &tazuna)
	t.providersBaseDir = baseDir

	managers, err := t.resolvePlanManagers(tazuna)
	if err != nil {
		return false, errors.Wrap(err, "failed to setup managers")
	}

	asJSON := t.outputFormat == OutputFormatJSON
	out := planOutputJSON{FormatVersion: outputFormatVersion, Manifests: []planManifestJSON{}}
	for i, m := range tazuna.Spec.Manifests {
		if m.Name == "" {
			t.logger.WarnContext(ctx, "manifest has no name, skipping plan", slog.Int("index", i), slog.String("type", string(m.Type)))
			continue
		}

		if !matchesTags(m, t.tags) {
			t.logger.InfoContext(ctx, "skip manifest due to tags filter", slog.String("manifest-tags", strings.Join(m.Tags, ",")), slog.String("filter-tags", strings.Join(t.tags, ",")))
			continue
		}

		// GenesisSecret は always-sync 扱いで apply 時に毎回再シンクされるため、
		// plan のフィールド diff という概念に合わない。drift と同様にスキップする。
		if m.Type == v1.ManifestTypeGenesisSecret {
			t.logger.DebugContext(ctx, "genesis-secret manifest is always-sync, skipping plan", slog.String("name", m.Name))
			continue
		}

		mgr, ok := managers[string(m.Type)]
		if !ok {
			return false, fmt.Errorf("manager %s not found", m.Type)
		}

		// 通常 apply (mgr.Apply) と同じオブジェクト群を、クラスタを変更せずに得る。
		objects, err := mgr.Render(ctx, t.logger, m)
		if err != nil {
			return false, errors.Wrapf(err, "failed to render manifest %q", m.Name)
		}

		changes, err := t.computePlanChanges(ctx, objects)
		if err != nil {
			return false, errors.Wrapf(err, "failed to compute plan changes for %q", m.Name)
		}
		if len(changes) == 0 {
			continue
		}

		hasChanges = true
		if asJSON {
			out.Manifests = append(out.Manifests, newPlanManifestJSON(m.Name, changes))
			continue
		}
		if err := writePlanManifestHeader(w, m.Name); err != nil {
			return false, err
		}
		colorize := shouldColorize(t.colorMode, w)
		for _, ch := range changes {
			if err := writePlanChange(w, ch, colorize); err != nil {
				return false, err
			}
		}
		if _, err := fmt.Fprintln(w); err != nil {
			return false, errors.WithStack(err)
		}
	}

	if asJSON {
		out.HasChanges = hasChanges
		return hasChanges, writeJSON(w, out)
	}
	if !hasChanges {
		if _, err := fmt.Fprintln(w, "No changes detected."); err != nil {
			return false, errors.WithStack(err)
		}
	}

	return hasChanges, nil
}

// newPlanManifestJSON は 1 manifest 分の planChange を JSON 出力用に変換する。
func newPlanManifestJSON(name string, changes []planChange) planManifestJSON {
	out := planManifestJSON{Name: name, Changes: make([]planChangeJSON, 0, len(changes))}
	for _, ch := range changes {
		out.Changes = append(out.Changes, planChangeJSON{
			Action:   ch.kind,
			Resource: ch.resource,
			Diff:     ch.diff,
		})
	}
	return out
}

// resolvePlanManagers は plan 用に manifest type -> Manager のマップを取得する。
// テスト用 override がセットされていればそちらを優先する。
func (t *TazunaRunner) resolvePlanManagers(tazuna v1.Tazuna) (map[string]manager.Manager, error) {
	if t.managersOverride != nil {
		out := make(map[string]manager.Manager, len(t.managersOverride))
		for k, v := range t.managersOverride {
			out[k] = v
		}
		return out, nil
	}
	return setupManagers(t.k8sClient, t.opClient, t.orasPullOpts, tazuna.Spec.Providers, t.providersBaseDir, t.environment, t.restConfig, t.allowCapabilitiesFallback, t.discoveryCacheRoot, t.tfstateResolver)
}

// computePlanChanges は desired (Render() 由来) オブジェクト群とライブクラスタの状態を
// 比較し、planChange のスライスとして返す。差分なしのものは含めない。
// ライブ GET は read-only なので errgroup で並列化する。
// 安定した出力のため resourceKey でソートする。
func (t *TazunaRunner) computePlanChanges(
	ctx context.Context,
	desiredObjects []client.Object,
) ([]planChange, error) {
	results := make([]*planChange, len(desiredObjects))

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(liveGetConcurrency)
	for i, desired := range desiredObjects {
		g.Go(func() error {
			ch, err := t.computePlanChangeForObject(gctx, desired)
			if err != nil {
				return err
			}
			results[i] = ch
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	changes := make([]planChange, 0, len(desiredObjects))
	for _, ch := range results {
		if ch != nil {
			changes = append(changes, *ch)
		}
	}

	sort.Slice(changes, func(i, j int) bool {
		if changes[i].kind != changes[j].kind {
			return planChangeOrder(changes[i].kind) < planChangeOrder(changes[j].kind)
		}
		return changes[i].resourceKey < changes[j].resourceKey
	})

	return changes, nil
}

// computePlanChangeForObject は 1 つの desired オブジェクトをライブクラスタと比較する。
// 差分がなければ nil を返す。
func (t *TazunaRunner) computePlanChangeForObject(
	ctx context.Context,
	desired client.Object,
) (*planChange, error) {
	desiredUns, ok := desired.(*unstructured.Unstructured)
	if !ok {
		return nil, nil
	}

	resourceKey := formatPlanResourceKey(desiredUns)
	res := planResourceJSON{
		APIVersion: desiredUns.GetAPIVersion(),
		Kind:       desiredUns.GetKind(),
		Namespace:  desiredUns.GetNamespace(),
		Name:       desiredUns.GetName(),
	}

	live := &unstructured.Unstructured{}
	live.SetGroupVersionKind(desiredUns.GroupVersionKind())
	err := t.k8sClient.Get(ctx, client.ObjectKey{
		Namespace: desiredUns.GetNamespace(),
		Name:      desiredUns.GetName(),
	}, live)

	if err != nil {
		if apierrors.IsNotFound(err) {
			return &planChange{
				kind:        planChangeCreate,
				resourceKey: resourceKey,
				resource:    res,
			}, nil
		}
		return nil, errors.Wrapf(err, "failed to get live resource for %s", resourceKey)
	}

	// Job / Pod は apply で SSA ではなく Delete→Create される (immutable なフィールドの変更は
	// dry-run でもエラーになる)。apply と同じくアノテーションのハッシュで作り直しの要否を判定し、
	// 作り直すときは描画結果との diff を付ける。ライブ側はデフォルト値やコントローラが付けた
	// ラベルで埋まっているので、描画結果に書かれたフィールドの範囲に絞ってから比べる。
	if resource.IsRecreatedKind(desiredUns.GroupVersionKind()) {
		recreate, err := resource.NeedsRecreate(live, desiredUns)
		if err != nil {
			return nil, err
		}
		if !recreate {
			return nil, nil
		}
		return &planChange{
			kind:        planChangeReplace,
			resourceKey: resourceKey,
			resource:    res,
			diff:        planDiff(live, desiredUns, true),
		}, nil
	}

	// apply と同じ SSA を dry-run で送り、サーバが返す適用後の姿 (デフォルト値や
	// admission webhook の書き換えを含む) とライブを比べる。
	applied, err := resource.DryRunApply(ctx, t.k8sClient, desiredUns)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to dry-run apply %s", resourceKey)
	}

	diff := planDiff(live, applied, false)
	if strings.TrimSpace(diff) == "" {
		return nil, nil
	}

	return &planChange{
		kind:        planChangeUpdate,
		resourceKey: resourceKey,
		resource:    res,
		diff:        diff,
	}, nil
}

// planDiff は live (before) と適用後の姿 (after) の unified diff を返す。
// 比較に不要な server-managed フィールドを落として diff のノイズを減らし
// (resourceVersion / managedFields などは dry-run でも書き換わるため)、Secret の値をマスクする。
// pruneLive が true のときは、live を after に書かれたフィールドの範囲に絞ってから比べる
// (after が dry-run 結果ではなく描画結果のとき用)。
func planDiff(live, after *unstructured.Unstructured, pruneLive bool) string {
	before := sanitizeForDiff(live)
	if pruneLive {
		pruned, _ := pruneToShape(before.Object, after.Object).(map[string]any)
		before = &unstructured.Unstructured{Object: pruned}
	}
	afterSanitized := sanitizeForDiff(after)
	maskSecretValuesForDiff(before, afterSanitized)
	return utildiff.Diff(before.Object, afterSanitized.Object)
}

const (
	// sensitiveValuePlaceholder は plan の diff で Secret の値の代わりに出す文字列。
	sensitiveValuePlaceholder = "(sensitive value)"
	// changedSensitiveValuePlaceholder は値が変わる Secret のキーで、適用後の側に出す文字列。
	// before 側の sensitiveValuePlaceholder と異なるので、diff に変更行として現れる。
	changedSensitiveValuePlaceholder = "(sensitive value, changed)"
	// lastAppliedConfigAnnotation は client-side の kubectl apply が付けるアノテーション。
	// Secret では data を丸ごと含むので、値と同じく伏せる。
	lastAppliedConfigAnnotation = "kubectl.kubernetes.io/last-applied-configuration"
)

// maskSecretValuesForDiff は、before / after が Secret のとき、diff に値が出ないよう
// data / stringData の各値と last-applied-configuration アノテーションを placeholder に置き換える。
// plan の出力は CI ログなどに残るため。unified diff は変更行の前後も文脈行として出すので、
// 変わったキーだけでなくすべての値を伏せる。
//
// 値の同一性は placeholder に引き継ぐ。両側で同じ値は同じ placeholder になり diff に出ず、
// 違う値は after 側を changedSensitiveValuePlaceholder にして変更行として出す。
// 片側だけにあるキーは追加 / 削除として出る。このため置き換えの前後で差分の有無は変わらない。
// 引数は sanitizeForDiff が返した写しを想定しており、破壊的に書き換える。
func maskSecretValuesForDiff(before, after *unstructured.Unstructured) {
	if !isSecret(before) && !isSecret(after) {
		return
	}
	for _, field := range []string{"data", "stringData"} {
		maskSensitiveValues(nestedMapNoCopy(before, field), nestedMapNoCopy(after, field), allKeys)
	}
	maskSensitiveValues(
		nestedMapNoCopy(before, "metadata", "annotations"),
		nestedMapNoCopy(after, "metadata", "annotations"),
		func(k string) bool { return k == lastAppliedConfigAnnotation },
	)
}

func isSecret(u *unstructured.Unstructured) bool {
	gvk := u.GroupVersionKind()
	return gvk.Group == "" && gvk.Kind == "Secret"
}

// nestedMapNoCopy は u の fields にある map を (コピーせずに) 返す。無ければ nil。
func nestedMapNoCopy(u *unstructured.Unstructured, fields ...string) map[string]any {
	v, found, err := unstructured.NestedFieldNoCopy(u.Object, fields...)
	if !found || err != nil {
		return nil
	}
	m, _ := v.(map[string]any)
	return m
}

func allKeys(string) bool { return true }

// maskSensitiveValues は before / after のうち target が true を返すキーの値を、
// maskSecretValuesForDiff の規則で placeholder に置き換える。target が false のキーは触らない。
// 置き換えるかどうかの判定は、両方を書き換える前に済ませる。
func maskSensitiveValues(before, after map[string]any, target func(string) bool) {
	masked := make(map[string]string)
	for k, bv := range before {
		if !target(k) {
			continue
		}
		masked[k] = sensitiveValuePlaceholder
		if av, ok := after[k]; ok && !reflect.DeepEqual(av, bv) {
			masked[k] = changedSensitiveValuePlaceholder
		}
	}
	for k := range after {
		if !target(k) {
			continue
		}
		if p, ok := masked[k]; ok {
			after[k] = p
		} else {
			after[k] = sensitiveValuePlaceholder
		}
	}
	for k := range masked {
		before[k] = sensitiveValuePlaceholder
	}
}

// sanitizeForDiff は diff の前にライブオブジェクトから server-side で付与される
// 比較ノイズを取り除いた写しを返す。元のオブジェクトは変更しない。
func sanitizeForDiff(in *unstructured.Unstructured) *unstructured.Unstructured {
	out := in.DeepCopy()
	out.SetResourceVersion("")
	out.SetUID("")
	out.SetGeneration(0)
	// status は live にしか付かないことが多く desired との比較でノイズになるので落とす。
	unstructured.RemoveNestedField(out.Object, "status")
	unstructured.RemoveNestedField(out.Object, "metadata", "managedFields")
	unstructured.RemoveNestedField(out.Object, "metadata", "creationTimestamp")
	unstructured.RemoveNestedField(out.Object, "metadata", "selfLink")
	// Job / Pod に tazuna が付与する再作成判定用のアノテーションは desired 側に無いので落とす。
	state.RemoveAppliedContentHashAnnotation(out.Object)
	sanitizeNamespaceForDiff(out)
	return out
}

// pruneToShape は live から、shape (描画結果) に書かれていないフィールドを取り除いた写しを返す。
// map は shape にあるキーだけを残して再帰する。要素数が同じリストは要素ごとに再帰し、
// それ以外の値はそのまま返す (shape に書かれた値と比べるため)。
func pruneToShape(live, shape any) any {
	switch s := shape.(type) {
	case map[string]any:
		l, ok := live.(map[string]any)
		if !ok {
			return live
		}
		out := make(map[string]any, len(s))
		for k, sv := range s {
			if lv, ok := l[k]; ok {
				out[k] = pruneToShape(lv, sv)
			}
		}
		return out
	case []any:
		l, ok := live.([]any)
		if !ok || len(l) != len(s) {
			return live
		}
		out := make([]any, len(l))
		for i := range l {
			out[i] = pruneToShape(l[i], s[i])
		}
		return out
	default:
		return live
	}
}

// sanitizeNamespaceForDiff は Namespace に対して Kubernetes がサーバサイドで
// 自動付与するフィールドを剥がす。desired 側のマニフェストに書かれていないのが
// 通常のため、剥がさないと毎回 diff としてノイズになる。
//   - metadata.labels."kubernetes.io/metadata.name": NamespaceDefaultLabelName admission controller が付与
//   - spec.finalizers: ["kubernetes"]: Namespace controller が付与
func sanitizeNamespaceForDiff(out *unstructured.Unstructured) {
	if out.GetKind() != "Namespace" || out.GetAPIVersion() != "v1" {
		return
	}
	labels := out.GetLabels()
	if _, ok := labels["kubernetes.io/metadata.name"]; ok {
		delete(labels, "kubernetes.io/metadata.name")
		if len(labels) == 0 {
			unstructured.RemoveNestedField(out.Object, "metadata", "labels")
		} else {
			out.SetLabels(labels)
		}
	}
	if finalizers, ok, _ := unstructured.NestedStringSlice(out.Object, "spec", "finalizers"); ok && len(finalizers) == 1 && finalizers[0] == "kubernetes" {
		unstructured.RemoveNestedField(out.Object, "spec", "finalizers")
		if spec, ok, _ := unstructured.NestedMap(out.Object, "spec"); ok && len(spec) == 0 {
			unstructured.RemoveNestedField(out.Object, "spec")
		}
	}
}

// formatPlanResourceKey はリソース表示用のキーを返す。
// namespaced: "Kind/namespace/name", cluster-scoped: "Kind/name"
func formatPlanResourceKey(u *unstructured.Unstructured) string {
	kind := u.GetKind()
	ns := u.GetNamespace()
	name := u.GetName()
	if ns == "" {
		return fmt.Sprintf("%s/%s", kind, name)
	}
	return fmt.Sprintf("%s/%s/%s", kind, ns, name)
}

// planChangeOrder は planChange を安定ソートするための優先度を返す。
// create -> update -> replace の順で並べる。
func planChangeOrder(k planChangeKind) int {
	switch k {
	case planChangeCreate:
		return 0
	case planChangeUpdate:
		return 1
	case planChangeReplace:
		return 2
	default:
		return 3
	}
}

// writePlanManifestHeader は manifest 単位のヘッダを書き出す。
func writePlanManifestHeader(w io.Writer, name string) error {
	if _, err := fmt.Fprintf(w, "Manifest: %s\n", name); err != nil {
		return errors.WithStack(err)
	}
	return nil
}

// writePlanChange は 1 件の planChange を出力する。
//   - create: "  + <Kind/ns/name> (to be created)"
//   - update: "  ~ <Kind/ns/name>" の直後に util/diff.Diff の unified diff をインデントして出力
//   - replace: "  -/+ <Kind/ns/name> (to be recreated)" の直後に update と同じ形式で diff を出力
//
// colorize が true のとき、update / replace の diff 行に対して colorizeDiff で ANSI カラーを付与する。
func writePlanChange(w io.Writer, ch planChange, colorize bool) error {
	switch ch.kind {
	case planChangeCreate:
		if _, err := fmt.Fprintf(w, "  + %s (to be created)\n", ch.resourceKey); err != nil {
			return errors.WithStack(err)
		}
	case planChangeUpdate, planChangeReplace:
		header := fmt.Sprintf("  ~ %s", ch.resourceKey)
		if ch.kind == planChangeReplace {
			header = fmt.Sprintf("  -/+ %s (to be recreated)", ch.resourceKey)
		}
		if _, err := fmt.Fprintln(w, header); err != nil {
			return errors.WithStack(err)
		}
		diff := ch.diff
		if colorize {
			diff = colorizeDiff(diff)
		}
		// util/diff.Diff の出力をそのまま流すと先頭行が "--- a..." 形式で長くなるので、
		// 行頭にインデントを付けて読みやすくする。空行は潰す。
		for _, line := range strings.Split(strings.TrimRight(diff, "\n"), "\n") {
			if line == "" {
				continue
			}
			if _, err := fmt.Fprintf(w, "    %s\n", line); err != nil {
				return errors.WithStack(err)
			}
		}
	}
	return nil
}
