package runner

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/cockroachdb/errors"
	v1 "github.com/pepabo/tazuna/api/v1"
)

// matchesTags は manifest がタグフィルタに合致するかを返す。
// filter が空なら常に true。manifest のタグのいずれかが filter に
// 含まれれば true (OR 評価)。apply / build / destroy で共通利用する。
func matchesTags(m v1.Manifest, filter []string) bool {
	if len(filter) == 0 {
		return true
	}
	for _, tag := range filter {
		if slices.Contains(m.Tags, tag) {
			return true
		}
	}
	return false
}

// checkTagFilteredDependencies は --tags で選ばれた manifest の dependsOn に、
// タグで除外された manifest が含まれていればエラーを返す。
// dependsOn は「apply 前に必ず完了している」ことを約束するため、依存先だけが
// skip されて依存元が実行されるとその約束が黙って破られる。filter が空なら常に nil。
// 直接の依存だけを見れば、選択された manifest 同士を辿る推移的なケースも
// 途中の manifest の違反として検出できる。存在しない参照は validator /
// ResolveDependencyOrder がエラーにするため、ここでは無視する。
func checkTagFilteredDependencies(manifests []v1.Manifest, filter []string) error {
	if len(filter) == 0 {
		return nil
	}

	// 同名の manifest が複数ある場合は、いずれかが選ばれていれば選択扱いにする。
	selected := make(map[string]bool, len(manifests))
	for _, m := range manifests {
		selected[m.Name] = selected[m.Name] || matchesTags(m, filter)
	}

	var violations []string
	for _, m := range manifests {
		if !matchesTags(m, filter) {
			continue
		}
		for _, dep := range m.DependsOn {
			if isSelected, exists := selected[dep]; exists && !isSelected {
				violations = append(violations, fmt.Sprintf("%q depends on %q", m.Name, dep))
			}
		}
	}
	if len(violations) == 0 {
		return nil
	}
	return errors.Newf(
		"dependencies excluded by --tags %s: %s; include the dependencies' tags in --tags",
		strings.Join(filter, ","), strings.Join(violations, ", "))
}

func (t *TazunaRunner) ListTags(ctx context.Context, tazuna *v1.Tazuna, tazunaYAMLPath string) (map[string][]string, error) {
	if err := t.expandIncludes(ctx, tazuna, tazunaYAMLPath); err != nil {
		return nil, err
	}

	tags := make(map[string][]string)
	for _, m := range tazuna.Spec.Manifests {
		// 名前未設定の manifest を "" として出力に混ぜない
		if m.Name == "" {
			continue
		}
		for _, tag := range m.Tags {
			if _, exists := tags[tag]; !exists {
				tags[tag] = []string{}
			}

			tags[tag] = append(tags[tag], m.Name)
		}
	}

	return tags, nil
}
