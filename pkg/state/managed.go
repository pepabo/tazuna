package state

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/structured-merge-diff/v6/fieldpath"
)

const (
	// managedValueAbsent は、所有しているはずのフィールドがオブジェクトに無いことを表す印。
	managedValueAbsent = "<absent>"
	// managedValuePresent は、子を持つメンバー (".": {} 付きのリスト要素など) が存在することを表す印。
	// 要素全体の値を取ると、所有していない子フィールドまでハッシュに入ってしまうため、存在だけを記録する。
	managedValuePresent = "<present>"
)

// managedFieldValue はハッシュ計算に使う「フィールドのパス」と「その値の JSON」の組。
type managedFieldValue struct {
	Path  string `json:"p"`
	Value string `json:"v"`
}

// ComputeManagedFieldsHash は、obj の metadata.managedFields のうち manager が所有している
// フィールド (subresource なし) だけを obj から取り出し、その SHA-256 ハッシュを返す。
//
// state drift はこのハッシュを apply 直後とライブ取得時で比べる。所有していないフィールド
// (サーバが入れたデフォルト値、コントローラが付けるアノテーション、status など) は
// ハッシュに入らないので、それらが変わっても drift にならない。所有しているフィールドの
// 値が変わったとき、または他の manager に所有権が移ったときにハッシュが変わる。
//
// manager の managedFields エントリが無い場合は、空集合のハッシュを返す。
func ComputeManagedFieldsHash(obj *unstructured.Unstructured, manager string) (string, error) {
	data, err := managedFieldsHashInput(obj, manager)
	if err != nil {
		return "", err
	}
	hash := sha256.Sum256(data)
	return hex.EncodeToString(hash[:]), nil
}

// managedFieldsHashInput は ComputeManagedFieldsHash がハッシュを取る対象のバイト列を返す。
// Hasher も同じバイト列から鍵付きのハッシュを取る。
func managedFieldsHashInput(obj *unstructured.Unstructured, manager string) ([]byte, error) {
	owned := &fieldpath.Set{}
	for _, entry := range obj.GetManagedFields() {
		if entry.Manager != manager || entry.Subresource != "" || entry.FieldsV1 == nil {
			continue
		}
		s := &fieldpath.Set{}
		if err := s.FromJSON(bytes.NewReader(entry.FieldsV1.Raw)); err != nil {
			return nil, fmt.Errorf("failed to parse managedFields of manager %q: %w", manager, err)
		}
		owned = owned.Union(s)
	}

	values := make([]managedFieldValue, 0, owned.Size())
	if err := collectManagedValues(owned, obj.Object, fieldpath.Path{}, &values); err != nil {
		return nil, err
	}
	sort.Slice(values, func(i, j int) bool { return values[i].Path < values[j].Path })

	data, err := json.Marshal(values)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal managed fields for hashing: %w", err)
	}
	return data, nil
}

// collectManagedValues は set をたどり、メンバーのパスごとに node 内の値を values に集める。
// node が nil (親が存在しない) のときは、配下のメンバーをすべて managedValueAbsent として記録する。
func collectManagedValues(set *fieldpath.Set, node any, prefix fieldpath.Path, values *[]managedFieldValue) error {
	var walkErr error
	set.Members.Iterate(func(pe fieldpath.PathElement) {
		if walkErr != nil {
			return
		}
		path := appendPath(prefix, pe)
		child, ok := lookupPathElement(node, pe)
		v := managedValueAbsent
		switch {
		case !ok:
		case hasChildren(set, pe):
			v = managedValuePresent
		default:
			raw, err := json.Marshal(child)
			if err != nil {
				walkErr = fmt.Errorf("failed to marshal value at %s: %w", path.String(), err)
				return
			}
			v = string(raw)
		}
		*values = append(*values, managedFieldValue{Path: path.String(), Value: v})
	})
	if walkErr != nil {
		return walkErr
	}

	set.Children.Iterate(func(pe fieldpath.PathElement) {
		if walkErr != nil {
			return
		}
		sub, _ := set.Children.Get(pe)
		child, ok := lookupPathElement(node, pe)
		if !ok {
			child = nil
		}
		walkErr = collectManagedValues(sub, child, appendPath(prefix, pe), values)
	})
	return walkErr
}

func hasChildren(set *fieldpath.Set, pe fieldpath.PathElement) bool {
	_, ok := set.Children.Get(pe)
	return ok
}

// appendPath は prefix を書き換えずに pe を足したパスを返す。
func appendPath(prefix fieldpath.Path, pe fieldpath.PathElement) fieldpath.Path {
	out := make(fieldpath.Path, 0, len(prefix)+1)
	out = append(out, prefix...)
	return append(out, pe)
}

// lookupPathElement は node から pe が指す子を取り出す。見つからなければ false を返す。
func lookupPathElement(node any, pe fieldpath.PathElement) (any, bool) {
	switch {
	case pe.FieldName != nil:
		m, ok := node.(map[string]any)
		if !ok {
			return nil, false
		}
		v, ok := m[*pe.FieldName]
		return v, ok
	case pe.Key != nil:
		list, ok := node.([]any)
		if !ok {
			return nil, false
		}
		for _, item := range list {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if keyFieldsMatch(m, pe) {
				return item, true
			}
		}
		return nil, false
	case pe.Value != nil:
		list, ok := node.([]any)
		if !ok {
			return nil, false
		}
		want := (*pe.Value).Unstructured()
		for _, item := range list {
			if jsonEqual(item, want) {
				return item, true
			}
		}
		return nil, false
	case pe.Index != nil:
		list, ok := node.([]any)
		if !ok || *pe.Index < 0 || *pe.Index >= len(list) {
			return nil, false
		}
		return list[*pe.Index], true
	}
	return nil, false
}

func keyFieldsMatch(m map[string]any, pe fieldpath.PathElement) bool {
	for _, f := range *pe.Key {
		v, ok := m[f.Name]
		if !ok || !jsonEqual(v, f.Value.Unstructured()) {
			return false
		}
	}
	return true
}

// jsonEqual は a と b を JSON に直して比べる。unstructured の int64 と
// fieldpath の値 (int64 / float64) のような表現の違いを吸収するため。
func jsonEqual(a, b any) bool {
	ra, err := json.Marshal(a)
	if err != nil {
		return false
	}
	rb, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return bytes.Equal(ra, rb)
}
