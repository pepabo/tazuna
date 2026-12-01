package state

import (
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// StateKey はステートエントリのキーを表す構造体。
//
// API version はキーに含めない。apiVersion の昇格 (v1beta1 → v1 など) で
// 同一オブジェクトが別キーになり、--prune で適用直後のリソースを削除してしまうのを
// 防ぐため。削除・取得時の version は RESTMapper の preferred version から解決する。
type StateKey struct {
	ManifestName string
	Group        string
	Kind         string
	Namespace    string // クラスタスコープリソースの場合は空文字
	Name         string
}

// NewStateKey はK8sオブジェクトからステートキーを生成する。
// namespaced はオブジェクトの種類が namespaced かどうかで、呼び出し側が
// RESTMapper などで判定して渡す。cluster-scoped の場合、manifest 変換時に
// 注入された metadata.namespace があってもキーには含めない。
func NewStateKey(manifestName string, obj client.Object, namespaced bool) StateKey {
	gvk := obj.GetObjectKind().GroupVersionKind()
	ns := obj.GetNamespace()
	if !namespaced {
		ns = ""
	}
	return StateKey{
		ManifestName: manifestName,
		Group:        gvk.Group,
		Kind:         gvk.Kind,
		Namespace:    ns,
		Name:         obj.GetName(),
	}
}

// GroupKind はキーが指すリソースの GroupKind を返す。
func (k StateKey) GroupKind() schema.GroupKind {
	return schema.GroupKind{Group: k.Group, Kind: k.Kind}
}

// String はステートキーを文字列に変換する。
// namespaced: {manifest}/{group}/{kind}/{namespace}/{name}
// cluster-scoped: {manifest}/{group}/{kind}/{name}
func (k StateKey) String() string {
	if k.Namespace == "" {
		return fmt.Sprintf("%s/%s/%s/%s", k.ManifestName, k.Group, k.Kind, k.Name)
	}
	return fmt.Sprintf("%s/%s/%s/%s/%s", k.ManifestName, k.Group, k.Kind, k.Namespace, k.Name)
}

// ParseStateKey は文字列からStateKeyをパースする。
// namespaced (5パート): {manifest}/{group}/{kind}/{namespace}/{name}
// cluster-scoped (4パート): {manifest}/{group}/{kind}/{name}
//
// schema version 1 の state (version を含む形式) は ConfigMap から読み込む時点で
// この形式に変換されるため、ここでは扱わない。
func ParseStateKey(s string) (StateKey, error) {
	parts := strings.Split(s, "/")

	switch len(parts) {
	case 4:
		return StateKey{
			ManifestName: parts[0],
			Group:        parts[1],
			Kind:         parts[2],
			Name:         parts[3],
		}, nil
	case 5:
		return StateKey{
			ManifestName: parts[0],
			Group:        parts[1],
			Kind:         parts[2],
			Namespace:    parts[3],
			Name:         parts[4],
		}, nil
	default:
		return StateKey{}, fmt.Errorf("invalid state key format: %q (expected 4 or 5 parts separated by '/')", s)
	}
}

// parseLegacyStateKey は schema version 1 のキーをパースする。
// namespaced (6パート): {manifest}/{group}/{version}/{kind}/{namespace}/{name}
// cluster-scoped (5パート): {manifest}/{group}/{version}/{kind}/{name}
//
// version は捨てる。v1 では cluster-scoped リソースにも注入 namespace が
// 入っていることがあるが、字面からは判定できないため Namespace に残す
// (runner 側で RESTMapper を使って正規化する)。
func parseLegacyStateKey(s string) (StateKey, error) {
	parts := strings.Split(s, "/")

	switch len(parts) {
	case 5:
		return StateKey{
			ManifestName: parts[0],
			Group:        parts[1],
			Kind:         parts[3],
			Name:         parts[4],
		}, nil
	case 6:
		return StateKey{
			ManifestName: parts[0],
			Group:        parts[1],
			Kind:         parts[3],
			Namespace:    parts[4],
			Name:         parts[5],
		}, nil
	default:
		return StateKey{}, fmt.Errorf("invalid legacy state key format: %q (expected 5 or 6 parts separated by '/')", s)
	}
}
