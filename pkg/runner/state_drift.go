package runner

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"sort"

	"github.com/cockroachdb/errors"
	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/internal/spanutil"
	"github.com/pepabo/tazuna/pkg/resource"
	"github.com/pepabo/tazuna/pkg/state"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"golang.org/x/sync/errgroup"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// DriftType はライブクラスタとステートの間で検出された差分の種類を表す
type DriftType string

const (
	// DriftTypeDrifted は保存ハッシュとライブから再計算したハッシュが一致しない状態を表す
	DriftTypeDrifted DriftType = "live-drifted"
	// DriftTypeMissing は保存ステートに存在するリソースがライブクラスタ上で見つからない状態を表す
	DriftTypeMissing DriftType = "live-missing"
)

// DriftEntry は個別リソースの drift 情報を表す
type DriftEntry struct {
	Key        string    // ステートキー文字列
	DriftType  DriftType // drift の種類
	StoredHash string    // 保存されていたハッシュ
	LiveHash   string    // ライブ取得時のハッシュ (Missing なら空)
}

// StateDrift は保存ステートとライブクラスタを比較し、手動変更や削除を検知して出力する。
// 出力形式は WithOutputFormat で選ぶ。json はすべての manifest を比較し終えてから書く。
func (t *TazunaRunner) StateDrift(
	ctx context.Context,
	tazuna v1.Tazuna,
	tazunaYAMLPath string,
	w io.Writer,
) (hasDrift bool, retErr error) {
	ctx, span := otel.Tracer(runnerTracerName).Start(ctx, "tazuna.StateDrift",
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

	store := state.NewConfigMapStateStore(t.k8sClient, t.logger)

	asJSON := t.outputFormat == OutputFormatJSON
	out := stateDriftOutputJSON{FormatVersion: outputFormatVersion, Manifests: []stateDriftManifestJSON{}}
	for i, m := range tazuna.Spec.Manifests {
		if m.Name == "" {
			t.logger.WarnContext(ctx, "manifest has no name, skipping state drift", slog.Int("index", i), slog.String("type", string(m.Type)))
			continue
		}

		// GenesisSecret は always-sync 扱いであり drift という概念を持たないためスキップ
		if m.Type == v1.ManifestTypeGenesisSecret {
			t.logger.DebugContext(ctx, "genesis-secret manifest is always-sync, skipping state drift", slog.String("name", m.Name))
			continue
		}

		stateData, err := store.Get(ctx, m.Name)
		if err != nil {
			return false, errors.Wrapf(err, "failed to get state for manifest %q", m.Name)
		}

		// 保存ステートが空の manifest は apply / sync されていないため drift 検知対象外
		if len(stateData.Entries) == 0 {
			continue
		}

		driftEntries, err := t.detectDriftForManifest(ctx, m.Name, stateData)
		if err != nil {
			return false, errors.WithStack(err)
		}

		if len(driftEntries) == 0 {
			continue
		}

		hasDrift = true
		if asJSON {
			out.Manifests = append(out.Manifests, newStateDriftManifestJSON(m.Name, driftEntries))
			continue
		}
		if _, err := fmt.Fprintf(w, "Manifest: %s\n", m.Name); err != nil {
			return false, errors.WithStack(err)
		}
		if _, err := fmt.Fprintf(w, "  %-14s %-60s %s\n", "STATUS", "RESOURCE", "HASH"); err != nil {
			return false, errors.WithStack(err)
		}

		for _, entry := range driftEntries {
			resource := formatDiffResourceKey(entry.Key)
			hashDisplay := formatDriftHash(entry)
			if _, err := fmt.Fprintf(w, "  %-14s %-60s %s\n", entry.DriftType, resource, hashDisplay); err != nil {
				return false, errors.WithStack(err)
			}
		}
		if _, err := fmt.Fprintln(w); err != nil {
			return false, errors.WithStack(err)
		}
	}

	if asJSON {
		out.HasDrift = hasDrift
		return hasDrift, writeJSON(w, out)
	}
	if !hasDrift {
		if _, err := fmt.Fprintln(w, "No drift detected."); err != nil {
			return false, errors.WithStack(err)
		}
	}

	return hasDrift, nil
}

// detectDriftForManifest は保存ステートの各エントリについてライブクラスタを取得し、
// 不一致または存在しないものを DriftEntry として返す。
// ライブ GET は read-only なので errgroup で並列化する。
func (t *TazunaRunner) detectDriftForManifest(
	ctx context.Context,
	manifestName string,
	stateData *state.StateData,
) ([]DriftEntry, error) {
	keys := make([]string, 0, len(stateData.Entries))
	for k := range stateData.Entries {
		keys = append(keys, k)
	}

	results := make([]*DriftEntry, len(keys))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(liveGetConcurrency)
	for i, keyStr := range keys {
		stored := stateData.Entries[keyStr]
		g.Go(func() error {
			entry, err := t.detectDriftForEntry(gctx, manifestName, keyStr, stored)
			if err != nil {
				return err
			}
			results[i] = entry
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	var entries []DriftEntry
	for _, entry := range results {
		if entry != nil {
			entries = append(entries, *entry)
		}
	}

	// 安定したソート: DriftType → Key の順
	sort.Slice(entries, func(i, j int) bool {
		if entries[i].DriftType != entries[j].DriftType {
			return driftTypeOrder(entries[i].DriftType) < driftTypeOrder(entries[j].DriftType)
		}
		return entries[i].Key < entries[j].Key
	})

	return entries, nil
}

// detectDriftForEntry は 1 つの state エントリについてライブクラスタと比較する。
// drift がなければ nil を返す。
func (t *TazunaRunner) detectDriftForEntry(
	ctx context.Context,
	manifestName string,
	keyStr string,
	stored state.StateEntry,
) (*DriftEntry, error) {
	if _, err := state.ParseStateKey(keyStr); err != nil {
		t.logger.WarnContext(ctx, "failed to parse state key, skipping",
			slog.String("manifest", manifestName),
			slog.String("key", keyStr),
			slog.String("error", err.Error()))
		return nil, nil
	}

	// state drift はクラスタを変更しないので、鍵の Secret が無くても作らない。
	hasher, err := t.stateHasher(ctx, false)
	if err != nil {
		return nil, err
	}
	liveHash, found, err := t.fetchLiveHash(ctx, hasher, keyStr)
	if err != nil {
		return nil, err
	}
	if !found {
		return &DriftEntry{
			Key:        keyStr,
			DriftType:  DriftTypeMissing,
			StoredHash: stored.LiveHash,
		}, nil
	}

	// LiveHash はこの判定方法を入れた後の apply で記録される。それより前の state には
	// 比べる基準が無いので、drift とは判定しない (描画結果のハッシュ ContentHash は
	// サーバが入れるデフォルト値を含まないので、ライブとは比べられない)。
	//
	// Secret の LiveHash は鍵付きなので、今の鍵で作っていないもの (鍵を入れる前の tazuna が
	// 保存した無塩のハッシュや、鍵の Secret を作り直す前のハッシュ) とは比べられない。
	// これも基準なしとして扱い、drift と誤検知しない。
	if stored.LiveHash == "" || (state.IsSecretStateKey(keyStr) && !hasher.IsCurrent(stored.LiveHash)) {
		t.logger.WarnContext(ctx, "no baseline recorded for live drift detection; re-run apply to enable it",
			slog.String("manifest", manifestName),
			slog.String("resource", formatDiffResourceKey(keyStr)))
		return nil, nil
	}

	if liveHash != stored.LiveHash {
		return &DriftEntry{
			Key:        keyStr,
			DriftType:  DriftTypeDrifted,
			StoredHash: stored.LiveHash,
			LiveHash:   liveHash,
		}, nil
	}

	return nil, nil
}

// fetchLiveHash は state key が指すライブオブジェクトを取得し、tazuna が所有する
// フィールドのハッシュ (state.Hasher.ManagedFieldsHash。Secret は鍵付き) を返す。
// オブジェクトが無い (種類ごとクラスタに無い場合を含む) ときは found = false を返す。
//
// apply 直後の基準の記録 (recordLiveHashes) と state drift の両方がこれを使う。
// 同じ version で取得して同じ関数でハッシュを取るので、両者を比べられる。
func (t *TazunaRunner) fetchLiveHash(ctx context.Context, hasher *state.Hasher, keyStr string) (hash string, found bool, err error) {
	obj, err := resolveObjectFromStateKey(t.restMapper(), keyStr)
	if errors.Is(err, errResourceTypeGone) {
		// 種類自体がクラスタに無い = オブジェクトも存在しない
		return "", false, nil
	}
	if err != nil {
		return "", false, errors.Wrapf(err, "failed to resolve resource for %s", keyStr)
	}

	if err := t.k8sClient.Get(ctx, client.ObjectKeyFromObject(obj), obj); err != nil {
		if apierrors.IsNotFound(err) {
			return "", false, nil
		}
		return "", false, errors.Wrapf(err, "failed to get live resource for %s", keyStr)
	}

	hash, err = hasher.ManagedFieldsHash(obj, resource.FieldManager)
	if err != nil {
		return "", false, errors.Wrapf(err, "failed to compute live hash for %s", keyStr)
	}
	return hash, true, nil
}

// recordLiveHashes は apply したリソースについて、apply 直後のライブから取った
// fetchLiveHash を entries の LiveHash に記録する。state drift はこれを基準に比べる。
// keys に含まれない entry は変更しない。オブジェクトが見つからなければ LiveHash を空にする。
func (t *TazunaRunner) recordLiveHashes(ctx context.Context, manifestName string, entries map[string]state.StateEntry, keys []string) error {
	hasher, err := t.stateHasher(ctx, true)
	if err != nil {
		return err
	}
	hashes := make([]string, len(keys))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(liveGetConcurrency)
	for i, key := range keys {
		g.Go(func() error {
			hash, found, err := t.fetchLiveHash(gctx, hasher, key)
			if err != nil {
				return err
			}
			if !found {
				t.logger.WarnContext(gctx, "applied resource was not found; live drift baseline is not recorded",
					slog.String("manifest", manifestName),
					slog.String("resource", formatDiffResourceKey(key)))
			}
			hashes[i] = hash
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return errors.Wrapf(err, "failed to record live drift baseline for manifest %q", manifestName)
	}
	for i, key := range keys {
		entry := entries[key]
		entry.LiveHash = hashes[i]
		entries[key] = entry
	}
	return nil
}

// driftTypeOrder は DriftType の安定ソート順を返す
func driftTypeOrder(d DriftType) int {
	switch d {
	case DriftTypeDrifted:
		return 0
	case DriftTypeMissing:
		return 1
	default:
		return 2
	}
}

// formatDriftHash は DriftEntry に応じたハッシュ表示文字列を返す
func formatDriftHash(entry DriftEntry) string {
	switch entry.DriftType {
	case DriftTypeMissing:
		if entry.StoredHash == "" {
			// liveHash を記録しない古い tazuna が保存した state
			return "(no baseline)"
		}
		return fmt.Sprintf("(stored: %s)", entry.StoredHash)
	default:
		return fmt.Sprintf("%s (stored: %s)", entry.LiveHash, entry.StoredHash)
	}
}
