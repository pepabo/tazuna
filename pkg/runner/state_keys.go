package runner

import (
	"context"
	"log/slog"
	"sort"

	"github.com/cockroachdb/errors"
	"github.com/pepabo/tazuna/pkg/state"
	"k8s.io/apimachinery/pkg/api/meta"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// errResourceTypeGone は state key が指すリソースの種類 (GroupKind) が
// クラスタに存在しないことを表す。CRD ごと削除された場合などに起こり、
// その種類のオブジェクトも存在しないとみなせる。
var errResourceTypeGone = errors.New("resource type is not served by the cluster")

// resourceScope はリソースの種類のスコープ判定結果。
type resourceScope int

const (
	scopeUnknown resourceScope = iota
	scopeNamespaced
	scopeCluster
)

// keyScoper は state key を作るために、リソースの種類が namespaced か
// cluster-scoped かを判定する。
//
// manifest 変換時には cluster-scoped リソースにも defaultNamespace が注入されるため、
// metadata.namespace の有無ではスコープを判定できない。RESTMapper を優先し、
// まだクラスタに登録されていない CRD (同じ manifest で同時に適用するもの) は
// manifest 内の CRD 定義の spec.scope を使う。
type keyScoper struct {
	mapper    meta.RESTMapper
	crdScopes map[schema.GroupKind]resourceScope
	logger    *slog.Logger
}

// newKeyScoper は mapper と、manifest 内のオブジェクトに含まれる CRD 定義から keyScoper を作る。
func newKeyScoper(mapper meta.RESTMapper, logger *slog.Logger, objects []client.Object) *keyScoper {
	s := &keyScoper{
		mapper:    mapper,
		crdScopes: map[schema.GroupKind]resourceScope{},
		logger:    logger,
	}
	for _, obj := range objects {
		gvk := obj.GetObjectKind().GroupVersionKind()
		if gvk.Group != "apiextensions.k8s.io" || gvk.Kind != "CustomResourceDefinition" {
			continue
		}
		uns, ok := obj.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		group, _, _ := unstructured.NestedString(uns.Object, "spec", "group")
		kind, _, _ := unstructured.NestedString(uns.Object, "spec", "names", "kind")
		scope, _, _ := unstructured.NestedString(uns.Object, "spec", "scope")
		if kind == "" {
			continue
		}
		gk := schema.GroupKind{Group: group, Kind: kind}
		switch scope {
		case "Namespaced":
			s.crdScopes[gk] = scopeNamespaced
		case "Cluster":
			s.crdScopes[gk] = scopeCluster
		}
	}
	return s
}

// scope は gk のスコープを返す。判定できない (mapper に無く manifest 内の CRD にも無い)
// 場合は scopeUnknown を返す。NoMatch 以外の mapper のエラー (API 障害など) は
// 推測で進めずそのまま返す。
func (s *keyScoper) scope(gk schema.GroupKind) (resourceScope, error) {
	if s.mapper != nil {
		mapping, err := s.mapper.RESTMapping(gk)
		switch {
		case err == nil:
			if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
				return scopeNamespaced, nil
			}
			return scopeCluster, nil
		case meta.IsNoMatchError(err):
			// manifest 内の CRD 定義を見る
		default:
			return scopeUnknown, errors.Wrapf(err, "failed to resolve REST mapping for %s", gk.String())
		}
	}
	if sc, ok := s.crdScopes[gk]; ok {
		return sc, nil
	}
	return scopeUnknown, nil
}

// stateKeyFor は obj の state key を作る。スコープが判定できない場合は
// metadata.namespace の有無で判定する (警告を出す)。
//
// cluster-scoped と判定できた obj からは、manifest 変換時に注入された
// metadata.namespace を取り除く (obj を書き換える)。apiserver はこの値を無視するが、
// 残しておくと content hash が defaultNamespace に依存し、ライブオブジェクトとも一致しない。
// 呼び出し側は content hash の計算より前にこれを呼ぶこと。
func (s *keyScoper) stateKeyFor(ctx context.Context, manifestName string, obj client.Object) (state.StateKey, error) {
	gk := obj.GetObjectKind().GroupVersionKind().GroupKind()
	sc, err := s.scope(gk)
	if err != nil {
		return state.StateKey{}, err
	}
	if sc == scopeCluster && obj.GetNamespace() != "" {
		obj.SetNamespace("")
	}
	namespaced := sc == scopeNamespaced
	if sc == scopeUnknown {
		namespaced = obj.GetNamespace() != ""
		if s.logger != nil {
			s.logger.WarnContext(ctx, "could not determine resource scope; falling back to metadata.namespace",
				slog.String("manifest", manifestName),
				slog.String("groupKind", gk.String()),
				slog.String("name", obj.GetName()))
		}
	}
	return state.NewStateKey(manifestName, obj, namespaced), nil
}

// normalizeStoredEntries は保存済み state のキーを現在のスコープ判定で正規化する。
// schema version 1 の state では cluster-scoped リソースのキーに注入 namespace が
// 残っているため、それを落とす。冪等で、スコープが判定できないキーやパースできない
// キーはそのまま残す。正規化で同じキーになった場合は、元のキーをソートした順で後勝ちにする。
func (s *keyScoper) normalizeStoredEntries(data *state.StateData) error {
	if data == nil || len(data.Entries) == 0 {
		return nil
	}
	keys := make([]string, 0, len(data.Entries))
	for k := range data.Entries {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	normalized := make(map[string]state.StateEntry, len(data.Entries))
	for _, k := range keys {
		entry := data.Entries[k]
		parsed, err := state.ParseStateKey(k)
		if err != nil || parsed.Namespace == "" {
			normalized[k] = entry
			continue
		}
		sc, err := s.scope(parsed.GroupKind())
		if err != nil {
			return err
		}
		if sc == scopeCluster {
			parsed.Namespace = ""
		}
		normalized[parsed.String()] = entry
	}
	data.Entries = normalized
	return nil
}

// resolveObjectFromStateKey は state key から取得・削除に使う unstructured オブジェクトを作る。
// version は RESTMapper の preferred version を使う。種類がクラスタに存在しない場合は
// errResourceTypeGone を返す。
func resolveObjectFromStateKey(mapper meta.RESTMapper, keyStr string) (*unstructured.Unstructured, error) {
	parsed, err := state.ParseStateKey(keyStr)
	if err != nil {
		return nil, err
	}
	if mapper == nil {
		return nil, errors.New("REST mapper is not available")
	}

	mapping, err := mapper.RESTMapping(parsed.GroupKind())
	if err != nil {
		if meta.IsNoMatchError(err) {
			return nil, errors.Mark(errors.Wrapf(err, "%s", parsed.GroupKind().String()), errResourceTypeGone)
		}
		return nil, errors.Wrapf(err, "failed to resolve REST mapping for %s", parsed.GroupKind().String())
	}

	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(mapping.GroupVersionKind)
	obj.SetName(parsed.Name)
	if mapping.Scope.Name() == meta.RESTScopeNameNamespace {
		obj.SetNamespace(parsed.Namespace)
	}
	return obj, nil
}

// restMapper は k8sClient の RESTMapper を返す。client が無い場合は nil。
func (t *TazunaRunner) restMapper() meta.RESTMapper {
	if t.k8sClient == nil {
		return nil
	}
	return t.k8sClient.RESTMapper()
}

// renderedState は manifest の描画結果 (Manager.Render / Apply の戻り値) を
// state key で引けるようにしたもの。
type renderedState struct {
	// scoper は描画結果の CRD 定義を踏まえたスコープ判定器。保存済み state の
	// キーの正規化 (normalizeStoredEntries) にも同じものを使う。
	scoper *keyScoper
	// entries は state key → 描画結果の content hash。
	entries map[string]state.StateEntry
	// objects は state key → 描画したオブジェクト。
	objects map[string]client.Object
}

// newRenderedState は描画結果の各オブジェクトに state key と content hash を付ける。
// 通常 apply の state 保存 / apply --sync / state diff が同じ経路でキーを作るために使う。
// hash は *unstructured.Unstructured に対してのみ計算し、それ以外は entries に含めない。
func (t *TazunaRunner) newRenderedState(ctx context.Context, manifestName string, objects []client.Object, hasher *state.Hasher) (*renderedState, error) {
	rs := &renderedState{
		scoper:  newKeyScoper(t.restMapper(), t.logger, objects),
		entries: make(map[string]state.StateEntry, len(objects)),
		objects: make(map[string]client.Object, len(objects)),
	}
	for _, obj := range objects {
		key, err := rs.scoper.stateKeyFor(ctx, manifestName, obj)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to build state key for manifest %q", manifestName)
		}
		uns, ok := obj.(*unstructured.Unstructured)
		if !ok {
			continue
		}
		hash, err := hasher.ContentHash(uns)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to compute content hash for %s", key.String())
		}
		rs.entries[key.String()] = state.StateEntry{ContentHash: hash}
		rs.objects[key.String()] = obj
	}
	return rs, nil
}
