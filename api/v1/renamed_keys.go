package v1

import (
	"fmt"
	"sort"
	"strings"

	"sigs.k8s.io/yaml"
)

// renamedSpecKeys は spec と spec.environments.<name> で snake_case から camelCase に
// 改名したキーの対応 (旧 → 新) です。
var renamedSpecKeys = map[string]string{
	"context_matches":    "contextMatches",
	"context_match_mode": "contextMatchMode",
	"server_matches":     "serverMatches",
	"cluster_uid":        "clusterUID",
}

// renamedHintVarKeys は tazuna.hint.yaml の vars.<name> で snake_case から camelCase に
// 改名したキーの対応 (旧 → 新) です。
var renamedHintVarKeys = map[string]string{
	"required_with":    "requiredWith",
	"required_without": "requiredWithout",
}

// CheckRenamedTazunaKeys は tazuna.yaml (include ファイルを含む) の data に、camelCase へ
// 改名した旧キー (spec.context_matches など) が残っていればエラーを返します。
// strict パースの unknown field エラーより先に呼び、どのキーに書き換えればよいかを示すためのものです。
// data が YAML として読めない場合は nil を返し、エラーは後続のパースに任せます。
func CheckRenamedTazunaKeys(data []byte) error {
	var root map[string]any
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil
	}
	spec, ok := root["spec"].(map[string]any)
	if !ok {
		return nil
	}

	var found []string
	found = append(found, findRenamedKeys(spec, "spec.", renamedSpecKeys)...)
	if envs, ok := spec["environments"].(map[string]any); ok {
		for _, name := range sortedKeys(envs) {
			env, ok := envs[name].(map[string]any)
			if !ok {
				continue
			}
			found = append(found, findRenamedKeys(env, fmt.Sprintf("spec.environments[%q].", name), renamedSpecKeys)...)
		}
	}
	return renamedKeysError(found)
}

// CheckRenamedHintKeys は tazuna.hint.yaml の data に、camelCase へ改名した旧キー
// (vars.<name>.required_with など) が残っていればエラーを返します。
// hint ファイルは strict にパースしないため、これが無いと旧キーは黙って無視されます。
// data が YAML として読めない場合は nil を返し、エラーは後続のパースに任せます。
func CheckRenamedHintKeys(data []byte) error {
	var root map[string]any
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil
	}
	vars, ok := root["vars"].(map[string]any)
	if !ok {
		return nil
	}

	var found []string
	for _, name := range sortedKeys(vars) {
		v, ok := vars[name].(map[string]any)
		if !ok {
			continue
		}
		found = append(found, findRenamedKeys(v, fmt.Sprintf("vars[%q].", name), renamedHintVarKeys)...)
	}
	return renamedKeysError(found)
}

// findRenamedKeys は m に含まれる旧キーを「<prefix><旧> has been renamed to <新>」の形で、
// 旧キー名の順に返します。
func findRenamedKeys(m map[string]any, prefix string, renamed map[string]string) []string {
	var found []string
	for _, oldKey := range sortedKeys(renamed) {
		if _, ok := m[oldKey]; ok {
			found = append(found, fmt.Sprintf("%s%s has been renamed to %s", prefix, oldKey, renamed[oldKey]))
		}
	}
	return found
}

func renamedKeysError(found []string) error {
	if len(found) == 0 {
		return nil
	}
	return fmt.Errorf("renamed fields are no longer accepted: %s", strings.Join(found, "; "))
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
