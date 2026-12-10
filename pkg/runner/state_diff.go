package runner

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"

	"github.com/cockroachdb/errors"
	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/internal/spanutil"
	"github.com/pepabo/tazuna/pkg/state"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// StateDiff は各managerのRender()で生成したオブジェクトとステートを比較し、差分を出力する。
// 出力形式は WithOutputFormat で選ぶ。json はすべての manifest を比較し終えてから書く。
func (t *TazunaRunner) StateDiff(
	ctx context.Context,
	tazuna v1.Tazuna,
	tazunaYAMLPath string,
	w io.Writer,
) (hasDiff bool, retErr error) {
	ctx, span := otel.Tracer(runnerTracerName).Start(ctx, "tazuna.StateDiff",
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

	managers, err := setupManagers(t.k8sClient, t.opClient, t.orasPullOpts, tazuna.Spec.Providers, t.providersBaseDir, t.environment, t.restConfig, t.allowCapabilitiesFallback, t.discoveryCacheRoot, t.tfstateResolver)
	if err != nil {
		return false, errors.Wrap(err, "failed to setup managers")
	}
	store := state.NewConfigMapStateStore(t.k8sClient, t.logger)
	// state diff はクラスタを変更しないので、鍵の Secret が無くても作らない。
	hasher, err := t.stateHasher(ctx, false)
	if err != nil {
		return false, err
	}

	asJSON := t.outputFormat == OutputFormatJSON
	out := stateDiffOutputJSON{FormatVersion: outputFormatVersion, Manifests: []stateDiffManifestJSON{}}
	for i, m := range tazuna.Spec.Manifests {
		if m.Name == "" {
			t.logger.WarnContext(ctx, "manifest has no name, skipping state diff", slog.Int("index", i), slog.String("type", string(m.Type)))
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

		// 現在のエントリを構築
		rendered, err := t.newRenderedState(ctx, m.Name, objects, hasher)
		if err != nil {
			return false, err
		}
		scoper, currentEntries := rendered.scoper, rendered.entries

		// 既存ステートを取得
		stateData, err := store.Get(ctx, m.Name)
		if err != nil {
			return false, errors.Wrapf(err, "failed to get state for manifest %q", m.Name)
		}
		if err := scoper.normalizeStoredEntries(stateData); err != nil {
			return false, errors.Wrapf(err, "failed to normalize state keys for manifest %q", m.Name)
		}

		// GenesisSecretの場合、全キーをalways-syncとして扱う
		var alwaysSyncKeys map[string]bool
		if m.Type == v1.ManifestTypeGenesisSecret {
			alwaysSyncKeys = make(map[string]bool, len(currentEntries))
			for key := range currentEntries {
				alwaysSyncKeys[key] = true
			}
		}

		// diff算出
		diffEntries := state.ComputeDiff(stateData, currentEntries, alwaysSyncKeys)
		if len(diffEntries) == 0 {
			continue
		}

		hasDiff = true
		if asJSON {
			out.Manifests = append(out.Manifests, newStateDiffManifestJSON(m.Name, diffEntries))
			continue
		}
		if _, err := fmt.Fprintf(w, "Manifest: %s\n", m.Name); err != nil {
			return false, errors.WithStack(err)
		}
		if _, err := fmt.Fprintf(w, "  %-14s %-60s %s\n", "STATUS", "RESOURCE", "HASH"); err != nil {
			return false, errors.WithStack(err)
		}

		for _, entry := range diffEntries {
			resource := formatDiffResourceKey(entry.Key)
			hashDisplay := formatDiffHash(entry)
			if _, err := fmt.Fprintf(w, "  %-14s %-60s %s\n", entry.DiffType, resource, hashDisplay); err != nil {
				return false, errors.WithStack(err)
			}
		}
		if _, err := fmt.Fprintln(w); err != nil {
			return false, errors.WithStack(err)
		}
	}

	if asJSON {
		out.HasChanges = hasDiff
		return hasDiff, writeJSON(w, out)
	}
	if !hasDiff {
		if _, err := fmt.Fprintln(w, "No changes detected."); err != nil {
			return false, errors.WithStack(err)
		}
	}

	return hasDiff, nil
}

// formatDiffResourceKey はステートキー文字列からmanifest名を除いたリソース識別子を返す
func formatDiffResourceKey(keyStr string) string {
	parsed, err := state.ParseStateKey(keyStr)
	if err != nil {
		return keyStr
	}
	return formatResourceKey(parsed)
}

// formatDiffHash はDiffEntryに応じたハッシュ表示文字列を返す
func formatDiffHash(entry state.DiffEntry) string {
	switch entry.DiffType {
	case state.DiffTypeRemoved:
		return fmt.Sprintf("(was: %s)", entry.OldHash)
	default:
		return entry.NewHash
	}
}
