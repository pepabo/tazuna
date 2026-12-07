package manager

import (
	"github.com/pepabo/tazuna/pkg/manifest"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// renderedManifest は manifest 1 件の描画結果です。
//
// 組み込み Manager は manifest ごとの描画をこの型を返す関数 1 本に集約し、
// Build は YAML() を、Apply / Render / DestroyTargets は Objects() を使います。
// Build の YAML とオブジェクト群が同じ描画から作られることを型で保証し、
// 片方だけ描画手順を変えて結果がずれることを防ぎます (Manager.Build の契約参照)。
type renderedManifest struct {
	yaml string
	// defaultNamespace は metadata.namespace を持たないオブジェクトに補完する namespace。
	// Build の YAML には補完しない (helm template / kustomize build の出力をそのまま返す)。
	defaultNamespace string
}

// YAML は Build が返す描画結果の YAML テキストです。
func (r renderedManifest) YAML() string {
	return r.yaml
}

// Objects は YAML() を default namespace の補完込みで client.Object 群に変換します。
// 返すオブジェクトは *unstructured.Unstructured です。
func (r renderedManifest) Objects() ([]client.Object, error) {
	return manifest.ConvertManifestsToObjects([]byte(r.yaml), r.defaultNamespace)
}
