package manager

import (
	"bytes"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strings"

	"github.com/cockroachdb/errors"
	"sigs.k8s.io/yaml"
	goyaml "sigs.k8s.io/yaml/goyaml.v2"
)

// helmfileSpec は tazuna が解釈する helmfile.yaml のサブセットの schema です。
// 各型の json タグが、tazuna が受け付けるキーの一覧です。
//
// parseHelmfileSpec で strict にパースするため、ここに無いキー (typo や helmfile 本体の
// 未対応機能) を書くとエラーになります。helmfile 本体にあって tazuna が対応していない
// キーは unsupportedHelmfileKeys に載せ、未対応であることが分かるエラーにします。
type helmfileSpec struct {
	Repositories []helmfileRepository `json:"repositories"`
	Releases     []helmfileRelease    `json:"releases"`
}

// helmfileRepository は helmfile.yaml の repositories[] エントリ (サブセット) です。
// release の chart が `<name>/<chart>` 形式のとき、name に一致する repository の
// url から chart を pull します。HTTP(S) と OCI (oci:// もしくは oci: true) の
// 双方に対応します。name と url は必須です。
type helmfileRepository struct {
	Name     string `json:"name"`
	URL      string `json:"url"`
	Username string `json:"username"`
	Password string `json:"password"`
	// OCI は url が oci スキームでない場合でも OCI registry として扱うためのフラグです
	// (helmfile 互換)。url が oci:// で始まる場合は自動的に OCI と判定します。
	OCI bool `json:"oci"`
}

// helmfileRelease は 1 つの helm release 宣言です。name と chart は必須です。
type helmfileRelease struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Chart     string `json:"chart"`
	Version   string `json:"version"`
	// Values はファイルパス文字列、またはインライン map のリストです。
	Values []any `json:"values"`
}

// unsupportedHelmfileKeys は helmfile 本体にあるが tazuna が対応していないキーです。
// 値はエラーメッセージに添える案内 (空なら案内なし) です。
// checkHelmfileKeys で typo などの未知のキーと区別し、未対応の機能だと示します。
var unsupportedHelmfileKeys = struct {
	root, repository, release map[string]string
}{
	root: map[string]string{
		"environments":       "the template can read {{ .Environment.Name }} (set by -e/--environment); pass values with manifests[].helmfile.vars",
		"values":             "pass values with manifests[].helmfile.vars and refer to them as {{ .Values.<name> }}",
		"helmDefaults":       "",
		"bases":              "",
		"helmfiles":          "declare each helmfile as a separate manifest in tazuna.yaml",
		"commonLabels":       "",
		"hooks":              "",
		"templates":          "",
		"apiVersions":        "API versions are discovered from the cluster",
		"kubeVersion":        "use manifests[].helmfile.kubeVersion",
		"helmBinary":         "",
		"helmfileBinary":     "",
		"kustomizeBinary":    "",
		"missingFileHandler": "",
		"lockFilePath":       "",
		"selectors":          "",
		"state":              "",
	},
	repository: map[string]string{
		"certFile":        "",
		"keyFile":         "",
		"caFile":          "",
		"passCredentials": "",
		"skipTLSVerify":   "",
		"verify":          "",
		"keyring":         "",
		"managed":         "",
		"registryConfig":  "",
	},
	release: map[string]string{
		"needs":                    "order manifests with dependsOn in tazuna.yaml",
		"set":                      "write the values inline under values",
		"setString":                "write the values inline under values",
		"secrets":                  "",
		"installed":                "remove the release from the helmfile instead",
		"condition":                "",
		"labels":                   "",
		"hooks":                    "",
		"wait":                     "use manifests[].helmfile.wait",
		"waitForJobs":              "use manifests[].helmfile.wait",
		"timeout":                  "use manifests[].helmfile.timeoutSeconds",
		"createNamespace":          "",
		"kubeContext":              "",
		"inherit":                  "",
		"postRenderer":             "",
		"postRendererArgs":         "",
		"strategicMergePatches":    "",
		"jsonPatches":              "",
		"transformers":             "",
		"dependencies":             "",
		"adopt":                    "",
		"forceNamespace":           "",
		"missingFileHandler":       "",
		"valuesTemplate":           "",
		"setTemplate":              "",
		"verify":                   "",
		"devel":                    "",
		"atomic":                   "",
		"recreatePods":             "",
		"force":                    "",
		"historyMax":               "",
		"cleanupOnFail":            "",
		"disableValidation":        "",
		"disableOpenAPIValidation": "",
		"skipDeps":                 "",
		"suppressDiff":             "",
		"reuseValues":              "",
		"deleteWait":               "",
		"deleteTimeout":            "",
		"apiVersions":              "API versions are discovered from the cluster",
		"kubeVersion":              "use manifests[].helmfile.kubeVersion",
		"chartPath":                "",
		"suppressOutputLineRegex":  "",
		"plainHttp":                "",
		"insecureSkipTLSVerify":    "",
		"skipSchemaValidation":     "",
		"takeOwnership":            "",
		"syncReleaseLabels":        "",
	},
}

// parseHelmfileSpec は描画済みの helmfile.yaml (rendered) を strict にパースします。
// path はエラーメッセージ用です。次のいずれかに当たるとエラーを返します。
//   - 空でない YAML ドキュメントが 2 つ以上ある (helmfile の `---` による多段構成は未対応)
//   - helmfileSpec に無いキー (helmfile 本体の未対応機能 unsupportedHelmfileKeys、typo など)
//   - 重複キー、型の合わないキー
//   - releases[].name / chart、repositories[].name / url の欠落、repositories[].name の重複
func parseHelmfileSpec(path string, rendered []byte) (helmfileSpec, error) {
	if err := checkSingleHelmfileDocument(rendered); err != nil {
		return helmfileSpec{}, errors.Wrapf(err, "failed to parse helmfile %s", path)
	}
	if err := checkHelmfileKeys(rendered); err != nil {
		return helmfileSpec{}, errors.Wrapf(err, "failed to parse helmfile %s", path)
	}
	var spec helmfileSpec
	if err := yaml.UnmarshalStrict(rendered, &spec); err != nil {
		return helmfileSpec{}, errors.Wrapf(err, "failed to parse helmfile %s", path)
	}
	if err := validateHelmfileSpec(&spec); err != nil {
		return helmfileSpec{}, errors.Wrapf(err, "invalid helmfile %s", path)
	}
	return spec, nil
}

// checkSingleHelmfileDocument は data に空でない YAML ドキュメントが 2 つ以上あればエラーを返します。
// sigs.k8s.io/yaml は先頭のドキュメントしか読まず、残りを黙って捨てるため、その前に検出します。
// 空のドキュメント (先頭の `---` だけ、コメントだけ等) は数えません。
// 先頭のドキュメントが YAML として読めない場合は nil を返し、エラーは後続のパースに任せます。
func checkSingleHelmfileDocument(data []byte) error {
	dec := goyaml.NewDecoder(bytes.NewReader(data))
	docs := 0
	for {
		var doc any
		err := dec.Decode(&doc)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			if docs > 0 {
				return errors.Wrap(err, "helmfile must be a single YAML document; failed to parse the content after ---")
			}
			return nil
		}
		if doc == nil {
			continue
		}
		docs++
		if docs > 1 {
			return errors.New("helmfile must be a single YAML document; " +
				"multiple documents separated by --- (helmfile's layered states) are not supported by tazuna")
		}
	}
}

// checkHelmfileKeys は data のキーを helmfileSpec の schema と突き合わせ、
// 受け付けないキーがあれば位置 (releases[0].set など) 付きでまとめてエラーを返します。
// helmfile 本体にあって tazuna が対応していないキー (unsupportedHelmfileKeys) と、
// それ以外の未知のキー (typo など) は分けて示します。
// YAML として読めない場合や想定外の型の場合は nil を返し、エラーは後続の strict パースに任せます。
func checkHelmfileKeys(data []byte) error {
	var root map[string]any
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil
	}

	var unsupported, unknown []string
	check := func(m map[string]any, prefix string, typ reflect.Type, unsupportedKeys map[string]string) {
		u, k := findUnacceptedKeys(m, prefix, jsonFieldNames(typ), unsupportedKeys)
		unsupported = append(unsupported, u...)
		unknown = append(unknown, k...)
	}
	check(root, "", reflect.TypeOf(helmfileSpec{}), unsupportedHelmfileKeys.root)
	for _, section := range []struct {
		key             string
		typ             reflect.Type
		unsupportedKeys map[string]string
	}{
		{"repositories", reflect.TypeOf(helmfileRepository{}), unsupportedHelmfileKeys.repository},
		{"releases", reflect.TypeOf(helmfileRelease{}), unsupportedHelmfileKeys.release},
	} {
		items, ok := root[section.key].([]any)
		if !ok {
			continue
		}
		for i, item := range items {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			check(m, fmt.Sprintf("%s[%d].", section.key, i), section.typ, section.unsupportedKeys)
		}
	}

	var msgs []string
	if len(unsupported) > 0 {
		msgs = append(msgs, "helmfile keys not supported by tazuna: "+strings.Join(unsupported, "; "))
	}
	if len(unknown) > 0 {
		msgs = append(msgs, "unknown helmfile keys: "+strings.Join(unknown, ", "))
	}
	if len(msgs) == 0 {
		return nil
	}
	return errors.New(strings.Join(msgs, "; "))
}

// jsonFieldNames は struct 型 typ の json タグのキー名の集合を返します。
func jsonFieldNames(typ reflect.Type) map[string]bool {
	names := make(map[string]bool, typ.NumField())
	for i := range typ.NumField() {
		name, _, _ := strings.Cut(typ.Field(i).Tag.Get("json"), ",")
		if name != "" && name != "-" {
			names[name] = true
		}
	}
	return names
}

// findUnacceptedKeys は m のキーのうち allowed に無いものを、unsupportedKeys に載っているもの
// (「<prefix><key>」、案内があれば「 (<案内>)」付き) とそれ以外 (「<prefix><key>」) に分けて、
// それぞれキー名順に返します。
func findUnacceptedKeys(m map[string]any, prefix string, allowed map[string]bool, unsupportedKeys map[string]string) (unsupported, unknown []string) {
	keys := make([]string, 0, len(m))
	for k := range m {
		if !allowed[k] {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		hint, ok := unsupportedKeys[k]
		if !ok {
			unknown = append(unknown, prefix+k)
			continue
		}
		s := prefix + k
		if hint != "" {
			s += " (" + hint + ")"
		}
		unsupported = append(unsupported, s)
	}
	return unsupported, unknown
}

// validateHelmfileSpec は必須フィールドと repositories[].name の重複を検査します。
func validateHelmfileSpec(spec *helmfileSpec) error {
	seen := make(map[string]bool, len(spec.Repositories))
	for i, r := range spec.Repositories {
		if r.Name == "" {
			return errors.Errorf("repositories[%d]: name is required", i)
		}
		if r.URL == "" {
			return errors.Errorf("repository %q: url is required", r.Name)
		}
		if seen[r.Name] {
			return errors.Errorf("repository %q is declared more than once", r.Name)
		}
		seen[r.Name] = true
	}
	for i, rel := range spec.Releases {
		if rel.Name == "" {
			return errors.Errorf("releases[%d]: name is required", i)
		}
		if rel.Chart == "" {
			return errors.Errorf("release %q has no chart", rel.Name)
		}
	}
	return nil
}
