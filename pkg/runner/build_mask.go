package runner

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"sigs.k8s.io/yaml"
)

// maskedValueKey は build の出力で Secret の値の代わりに置くマップのキー。
const maskedValueKey = "masked"

// maskedBuildValue は build の出力で Secret の値の代わりに置く値を返す。
//
// 文字列ではなくマップにするのは、マスクした出力を誤って kubectl apply に流したときに
// 拒否させるため。data / stringData / annotations はどれも値が文字列の型なので、
// マップが入っていると kubectl / API server がデコードに失敗する。文字列の placeholder だと
// stringData ではそのまま受け付けられ、実際の Secret が placeholder で上書きされてしまう。
func maskedBuildValue() map[string]any {
	return map[string]any{maskedValueKey: sensitiveValuePlaceholder}
}

// maskSecretsInBuildOutput は build の出力 (multi-document YAML) のうち Secret
// (v1 の Secret。kind: List の items 内も含む) の値を伏せた出力を返す。
// 伏せた Secret が 1 件でもあれば 2 つ目の戻り値が true になる。
//
// 伏せるのは data / stringData のすべての値と、
// metadata.annotations."kubectl.kubernetes.io/last-applied-configuration"
// (client-side の kubectl apply が付け、data を丸ごと含む)。キーは残す。
//
// Secret を含まないドキュメントはバイト列をそのまま出す。Secret が 1 件も無ければ
// 入力をそのまま返す。Secret を含むドキュメントだけを YAML として出し直すため、
// そのドキュメントのコメントやキーの並びは保たれない。
//
// パースできないドキュメントがあるとエラーを返す。値を伏せられたか確かめられない
// まま出力しないため。
func maskSecretsInBuildOutput(out string) (string, bool, error) {
	reader := utilyaml.NewYAMLReader(bufio.NewReader(strings.NewReader(out)))
	var docs []string
	maskedAny := false
	for {
		raw, err := reader.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", false, fmt.Errorf("failed to split build output into YAML documents: %w", err)
		}

		doc, masked, err := maskSecretsInDocument(raw)
		if err != nil {
			return "", false, err
		}
		maskedAny = maskedAny || masked
		docs = append(docs, doc)
	}
	if !maskedAny {
		return out, false, nil
	}

	var b strings.Builder
	first := true
	for _, doc := range docs {
		// YAMLReader は先頭ドキュメントの前にある区切り行を取り除かずに返すので、
		// 区切りを二重に出さないよう落とす。
		doc = strings.TrimPrefix(doc, "---\n")
		if strings.TrimSpace(doc) == "" {
			continue
		}
		if !first {
			b.WriteString("---\n")
		}
		first = false
		b.WriteString(doc)
		if !strings.HasSuffix(doc, "\n") {
			b.WriteString("\n")
		}
	}
	return strings.TrimSuffix(b.String(), "\n"), true, nil
}

// maskSecretsInDocument は YAML ドキュメント 1 件の Secret の値を伏せる。
// Secret を含まないときは raw をそのまま返す。
func maskSecretsInDocument(raw []byte) (string, bool, error) {
	var data map[string]any
	if err := yaml.Unmarshal(raw, &data); err != nil {
		return "", false, fmt.Errorf("failed to parse build output document: %w", err)
	}
	if data == nil {
		// 空ドキュメント、コメントだけのドキュメント
		return string(raw), false, nil
	}

	masked := maskSecretObject(data)
	if data["kind"] == "List" {
		if items, ok := data["items"].([]any); ok {
			for _, item := range items {
				if m, ok := item.(map[string]any); ok && maskSecretObject(m) {
					masked = true
				}
			}
		}
	}
	if !masked {
		return string(raw), false, nil
	}

	b, err := yaml.Marshal(data)
	if err != nil {
		return "", false, fmt.Errorf("failed to marshal masked Secret: %w", err)
	}
	return string(bytes.TrimRight(b, "\n")) + "\n", true, nil
}

// maskSecretObject は obj が Secret なら値を伏せて true を返す。Secret でなければ何もせず false を返す。
// 伏せる値が無い Secret (data / stringData が空) でも true を返す。
func maskSecretObject(obj map[string]any) bool {
	if !isSecret(&unstructured.Unstructured{Object: obj}) {
		return false
	}
	for _, field := range []string{"data", "stringData"} {
		if m, ok := obj[field].(map[string]any); ok {
			for k := range m {
				m[k] = maskedBuildValue()
			}
		}
	}
	if metadata, ok := obj["metadata"].(map[string]any); ok {
		if annotations, ok := metadata["annotations"].(map[string]any); ok {
			if _, found := annotations[lastAppliedConfigAnnotation]; found {
				annotations[lastAppliedConfigAnnotation] = maskedBuildValue()
			}
		}
	}
	return true
}
