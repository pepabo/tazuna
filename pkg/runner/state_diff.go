package runner

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"

	"github.com/cockroachdb/errors"
	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/manifest"
	"github.com/pepabo/tazuna/pkg/state"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// StateDiff は各managerのBuild()で生成したマニフェストとステートを比較し、差分を出力する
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
		recordRunnerSpanErr(span, retErr)
		span.End()
	}()

	if err := t.expandIncludes(ctx, &tazuna, tazunaYAMLPath); err != nil {
		return false, errors.WithStack(err)
	}

	baseDir := filepath.Dir(tazunaYAMLPath)
	t.ConvertManifestPathFromCwd(baseDir, &tazuna)
	t.providersBaseDir = baseDir

	managers, err := setupManagers(t.k8sClient, t.opClient, t.orasPullOpts, tazuna.Spec.Providers, t.providersBaseDir, t.environment, t.restConfig, t.allowCapabilitiesFallback, t.tfstateResolver)
	if err != nil {
		return false, errors.Wrap(err, "failed to setup managers")
	}
	store := state.NewConfigMapStateStore(t.k8sClient)
	// state diff はクラスタを変更しないので、鍵の Secret が無くても作らない。
	hasher, err := t.stateHasher(ctx, false)
	if err != nil {
		return false, err
	}

	for i, m := range tazuna.Spec.Manifests {
		if m.Name == "" {
			t.logger.WarnContext(ctx, "manifest has no name, skipping state diff", slog.Int("index", i), slog.String("type", string(m.Type)))
			continue
		}

		mgr, ok := managers[string(m.Type)]
		if !ok {
			return false, fmt.Errorf("manager %s not found", m.Type)
		}

		// Build()で現在のマニフェストを生成
		out, err := mgr.Build(ctx, t.logger, m)
		if err != nil {
			return false, errors.Wrapf(err, "failed to build manifest %q", m.Name)
		}

		// YAMLをunstructuredオブジェクトに変換
		defaultNs := getDefaultNamespace(m)
		objects, err := manifest.ConvertManifestsToObjects([]byte(out), defaultNs)
		if err != nil {
			return false, errors.Wrapf(err, "failed to convert manifests to objects for %q", m.Name)
		}

		// 現在のエントリを構築
		scoper := newKeyScoper(t.restMapper(), t.logger, objects)
		currentEntries := make(map[string]state.StateEntry, len(objects))
		for _, obj := range objects {
			key, err := scoper.stateKeyFor(ctx, m.Name, obj)
			if err != nil {
				return false, errors.Wrapf(err, "failed to build state key for manifest %q", m.Name)
			}
			uns, ok := obj.(*unstructured.Unstructured)
			if !ok {
				continue
			}
			hash, err := hasher.ContentHash(uns)
			if err != nil {
				return false, errors.Wrapf(err, "failed to compute content hash for %s", key.String())
			}
			currentEntries[key.String()] = state.StateEntry{ContentHash: hash}
		}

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

	if !hasDiff {
		if _, err := fmt.Fprintln(w, "No changes detected."); err != nil {
			return false, errors.WithStack(err)
		}
	}

	return hasDiff, nil
}

// getDefaultNamespace はmanifestタイプに応じたdefaultNamespaceを返す。
// ORAS の場合は委譲先 (helmfile / kustomize) の設定を返す。通常 apply では委譲先
// manager がこの値で namespace を補完するため、sync / plan / state diff でも同じ値を
// 使わないと state key と適用先 namespace が通常 apply と食い違う。
func getDefaultNamespace(m v1.Manifest) string {
	switch m.Type {
	case v1.ManifestTypeKustomize:
		if m.Kustomize != nil {
			return m.Kustomize.DefaultNamespace
		}
	case v1.ManifestTypeHelmfile:
		if m.Helmfile != nil {
			return m.Helmfile.DefaultNamespace
		}
	case v1.ManifestTypeORAS:
		if m.ORAS == nil {
			return ""
		}
		switch m.ORAS.Delegate.Type {
		case v1.ORASDelegateTypeHelmfile:
			if m.ORAS.Delegate.Helmfile != nil {
				return m.ORAS.Delegate.Helmfile.DefaultNamespace
			}
		case v1.ORASDelegateTypeKustomize:
			if m.ORAS.Delegate.Kustomize != nil {
				return m.ORAS.Delegate.Kustomize.DefaultNamespace
			}
		}
	}
	return ""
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
