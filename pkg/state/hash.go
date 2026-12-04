package state

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// AppliedContentHashAnnotation は、tazuna が Delete→Create で適用した immutable な
// リソース (Job / Pod) に、適用時の ContentHash を記録するアノテーション。
// 次回の apply で desired のハッシュと比較し、内容に変更があるときだけ再作成する。
// tazuna 自身が付与するものなので ContentHash の計算対象からは除外する。
const AppliedContentHashAnnotation = "tazuna.pepabo.com/applied-content-hash"

// RemoveAppliedContentHashAnnotation は metadata.annotations から
// AppliedContentHashAnnotation を取り除く。取り除いた結果 annotations が空になった
// 場合は annotations ごと削除する (元から空の annotations はそのまま残す)。
func RemoveAppliedContentHashAnnotation(obj map[string]interface{}) {
	metadata, ok := obj["metadata"].(map[string]interface{})
	if !ok {
		return
	}
	annotations, ok := metadata["annotations"].(map[string]interface{})
	if !ok {
		return
	}
	if _, found := annotations[AppliedContentHashAnnotation]; !found {
		return
	}
	delete(annotations, AppliedContentHashAnnotation)
	if len(annotations) == 0 {
		delete(metadata, "annotations")
	}
}

// ComputeContentHash はunstructured.UnstructuredオブジェクトからSHA-256コンテンツハッシュを算出する。
// server-side付与のフィールド（resourceVersion, uid等）とstatus、
// tazuna 自身が付与する AppliedContentHashAnnotation は除外してハッシュを計算する。
func ComputeContentHash(obj *unstructured.Unstructured) (string, error) {
	data, err := contentHashInput(obj)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:]), nil
}

// contentHashInput は ComputeContentHash がハッシュを取る対象のバイト列 (正規化した JSON) を返す。
// Hasher も同じバイト列から鍵付きのハッシュを取る。
func contentHashInput(obj *unstructured.Unstructured) ([]byte, error) {
	// ディープコピーしてオリジナルを変更しない
	// NOTE: obj.DeepCopy()はint64値でpanicするため、JSON経由でコピーする
	raw, err := json.Marshal(obj.Object)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal object for copying: %w", err)
	}
	var copied map[string]interface{}
	if err := json.Unmarshal(raw, &copied); err != nil {
		return nil, fmt.Errorf("failed to unmarshal object for copying: %w", err)
	}

	// server-side付与のmetadataフィールドを除外
	if metadata, ok := copied["metadata"].(map[string]interface{}); ok {
		delete(metadata, "resourceVersion")
		delete(metadata, "uid")
		delete(metadata, "creationTimestamp")
		delete(metadata, "generation")
		delete(metadata, "managedFields")
		delete(metadata, "selfLink")
	}
	RemoveAppliedContentHashAnnotation(copied)

	// statusフィールドを除外
	delete(copied, "status")

	data, err := json.Marshal(copied)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal object for hashing: %w", err)
	}
	return data, nil
}
