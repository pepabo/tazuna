package state

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/cockroachdb/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/util/retry"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// TazunaNamespace はステートConfigMapを格納するnamespace
	TazunaNamespace = "tazuna"
	// configMapPrefix はステートConfigMap名のプレフィックス
	configMapPrefix = "tazuna-state-"
	// metadataKey はConfigMap内のメタデータ用予約キー
	metadataKey = "_metadata"
	// stateKeyEncodedSep はStateKey文字列内の '/' をConfigMap data keyに収めるための置換文字列。
	// ConfigMapのdata keyは [-._a-zA-Z0-9]+ しか許さず、'/' をそのまま使えない。
	// k8s DNS-1123 名 (manifest名/group/namespace/name) はいずれも '_' を含まないため、
	// '_' 始まりのシーケンスをエスケープマーカとして安全に往復変換できる。
	// '/' は頻出するため短い '__' を維持する (既存 state との後方互換)。
	stateKeyEncodedSep = "__"
)

// encodeStateKey はStateKey.String() 形式の文字列をConfigMap data keyに使える形式へ変換する。
//   - '/' → "__" (従来どおり)
//   - その他 [-._a-zA-Z0-9] に含まれないバイト → "_x" + 16進2桁 (小文字)
//
// RBAC リソース名は "cert-manager-webhook:subjectaccessreviews" のように ':' を
// 含むことがあり、'/' 置換だけでは ConfigMap data key の制約に違反して
// Save が失敗するため、任意の不許可文字を可逆にエスケープする。
func encodeStateKey(k string) string {
	var b strings.Builder
	b.Grow(len(k))
	for i := 0; i < len(k); i++ {
		c := k[i]
		switch {
		case c == '/':
			b.WriteString(stateKeyEncodedSep)
		case c == '-' || c == '.' ||
			('a' <= c && c <= 'z') || ('A' <= c && c <= 'Z') || ('0' <= c && c <= '9'):
			b.WriteByte(c)
		default:
			// '_' 自体もここに含まれる (raw 名に現れない前提だが、現れても可逆になる)
			fmt.Fprintf(&b, "_x%02x", c)
		}
	}
	return b.String()
}

// decodeStateKey は encodeStateKey の逆変換を行う。
// 左から走査し、'_' に続く文字でエスケープ種別を判定する:
//   - "__"   → '/'
//   - "_xHH" → 16進2桁のバイト
//
// 想定外の '_' シーケンス (旧バージョンや手書きの key) はそのまま残す。
func decodeStateKey(k string) string {
	var b strings.Builder
	b.Grow(len(k))
	for i := 0; i < len(k); {
		if k[i] != '_' {
			b.WriteByte(k[i])
			i++
			continue
		}
		if i+1 < len(k) && k[i+1] == '_' {
			b.WriteByte('/')
			i += 2
			continue
		}
		if i+3 < len(k) && k[i+1] == 'x' {
			if v, err := strconv.ParseUint(k[i+2:i+4], 16, 8); err == nil {
				b.WriteByte(byte(v))
				i += 4
				continue
			}
		}
		b.WriteByte(k[i])
		i++
	}
	return b.String()
}

// ConfigMapStateStore はConfigMapベースのStateStore実装
type ConfigMapStateStore struct {
	client client.Client
	logger *slog.Logger

	// nsMu / nsEnsured はSaveごとのnamespace存在確認GETを同一store内で
	// 1回に抑えるためのフィールド。失敗時はキャッシュせず次回も再試行する。
	nsMu      sync.Mutex
	nsEnsured bool
}

// NewConfigMapStateStore はConfigMapStateStoreを生成する。
// logger は tazuna namespace の作成などのログに使う (nil ならログを捨てる)。
func NewConfigMapStateStore(c client.Client, logger *slog.Logger) *ConfigMapStateStore {
	return &ConfigMapStateStore{client: c, logger: orDiscard(logger)}
}

// ConfigMapName はmanifest名からConfigMap名を生成する
func ConfigMapName(manifestName string) string {
	return fmt.Sprintf("%s%s", configMapPrefix, manifestName)
}

// Get はmanifest名に対応するステートをConfigMapから読み込む。
// ConfigMapが存在しない場合は空のStateDataを返す。
func (s *ConfigMapStateStore) Get(ctx context.Context, manifestName string) (*StateData, error) {
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{
		Namespace: TazunaNamespace,
		Name:      ConfigMapName(manifestName),
	}

	if err := s.client.Get(ctx, key, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return &StateData{
				Entries: make(map[string]StateEntry),
			}, nil
		}
		return nil, errors.Wrapf(err, "failed to get state ConfigMap %s", key.Name)
	}

	return parseConfigMapData(cm.Data)
}

// Save はmanifest名に対応するステートをConfigMapに保存する。
// ConfigMapが存在しない場合は新規作成、存在する場合は更新する。
// state ConfigMap は tazuna namespace 配下に作成されるため、書き込み前に
// namespace の存在を保証する (呼び出し側での ensure 忘れを防ぐ)。
//
// Get → Update の間に他者が書き込んで Conflict になった場合は読み直して再試行する。
// 同じ manifest への同時 apply による後勝ちは Locker で防ぐ前提で、ここでの再試行は
// 一過性の競合 (同一 ConfigMap への他の書き込み) を吸収するためのもの。
func (s *ConfigMapStateStore) Save(ctx context.Context, manifestName string, data *StateData) error {
	// ロックを失って cancel された context で state を書かないよう、先に確かめる
	if ctx.Err() != nil {
		return errors.Wrapf(context.Cause(ctx), "refusing to save state for manifest %q", manifestName)
	}

	cmData, err := buildConfigMapData(data)
	if err != nil {
		return err
	}
	if size := configMapDataSize(cmData); size > maxConfigMapDataBytes {
		return errors.Newf(
			"state for manifest %q is too large to store in a ConfigMap: %d bytes for %d entries (limit %d bytes); split the manifest into smaller ones",
			manifestName, size, len(data.Entries), maxConfigMapDataBytes)
	}

	return s.writeConfigMapData(ctx, manifestName, cmData)
}

// writeConfigMapData は manifest の state ConfigMap の data を cmData で置き換える
// (無ければ作る)。Save と Restore が共有する。
func (s *ConfigMapStateStore) writeConfigMapData(ctx context.Context, manifestName string, cmData map[string]string) error {
	if err := s.ensureNamespaceOnce(ctx); err != nil {
		return errors.Wrapf(err, "failed to ensure %s namespace before saving state", TazunaNamespace)
	}

	cmName := ConfigMapName(manifestName)
	key := types.NamespacedName{
		Namespace: TazunaNamespace,
		Name:      cmName,
	}

	return retry.OnError(retry.DefaultRetry, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}, func() error {
		existing := &corev1.ConfigMap{}
		err := s.client.Get(ctx, key, existing)
		if err == nil {
			existing.Data = cmData
			if err := s.client.Update(ctx, existing); err != nil {
				return errors.Wrapf(err, "failed to update state ConfigMap %s", cmName)
			}
			return nil
		}

		if apierrors.IsNotFound(err) {
			cm := &corev1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{
					Name:      cmName,
					Namespace: TazunaNamespace,
				},
				Data: cmData,
			}
			if err := s.client.Create(ctx, cm); err != nil {
				return errors.Wrapf(err, "failed to create state ConfigMap %s", cmName)
			}
			return nil
		}

		return errors.Wrapf(err, "failed to get state ConfigMap %s for save", cmName)
	})
}

// Delete はmanifest名に対応するステートConfigMapを削除する。
// ConfigMapが存在しない場合は何もしない。destroy でリソースを消し終えた manifest の
// state を残さないために使う (残すと次の apply --sync が適用済みと誤認する)。
func (s *ConfigMapStateStore) Delete(ctx context.Context, manifestName string) error {
	// ロックを失って cancel された context で state を書かないよう、先に確かめる
	if ctx.Err() != nil {
		return errors.Wrapf(context.Cause(ctx), "refusing to delete state for manifest %q", manifestName)
	}

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: TazunaNamespace,
			Name:      ConfigMapName(manifestName),
		},
	}
	if err := s.client.Delete(ctx, cm); client.IgnoreNotFound(err) != nil {
		return errors.Wrapf(err, "failed to delete state ConfigMap %s", cm.Name)
	}
	return nil
}

// Snapshot は state ConfigMap のある時点の中身です。Restore でそのまま書き戻せます。
type Snapshot struct {
	manifestName string
	// exists は Snapshot を取った時点で ConfigMap が存在したかどうか。
	exists bool
	// data は ConfigMap の data の複製 (exists のときだけ意味を持つ)。
	data map[string]string
}

// ManifestName は Snapshot を取った manifest 名を返す。
func (s *Snapshot) ManifestName() string { return s.manifestName }

// Snapshot は manifest の state ConfigMap の今の中身を取る。
//
// Get + Save で戻すと「ConfigMap が無い」と「エントリが空」を区別できず、キー形式の移行や
// metadata の書き直しも起きるため、ConfigMap の data を加工せずに複製して持つ。
// apply --atomic の一括保存が途中で失敗したときに、保存済みの manifest を元に戻すために使う。
func (s *ConfigMapStateStore) Snapshot(ctx context.Context, manifestName string) (*Snapshot, error) {
	cm := &corev1.ConfigMap{}
	key := types.NamespacedName{
		Namespace: TazunaNamespace,
		Name:      ConfigMapName(manifestName),
	}
	if err := s.client.Get(ctx, key, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return &Snapshot{manifestName: manifestName}, nil
		}
		return nil, errors.Wrapf(err, "failed to get state ConfigMap %s for snapshot", key.Name)
	}
	return &Snapshot{manifestName: manifestName, exists: true, data: maps.Clone(cm.Data)}, nil
}

// Restore は state ConfigMap を snap の時点の中身に戻す。snap の時点で ConfigMap が
// 無かった場合は削除する。何度呼んでも結果は同じ。
func (s *ConfigMapStateStore) Restore(ctx context.Context, snap *Snapshot) error {
	// ロックを失って cancel された context で state を書かないよう、先に確かめる
	if ctx.Err() != nil {
		return errors.Wrapf(context.Cause(ctx), "refusing to restore state for manifest %q", snap.manifestName)
	}
	// 既に snap と同じ中身なら書かない。Save が書き込む前に失敗した manifest では、
	// Save と同じ原因で書き込みが失敗し続けていても巻き戻しを成功として扱える。
	current := &corev1.ConfigMap{}
	key := types.NamespacedName{Namespace: TazunaNamespace, Name: ConfigMapName(snap.manifestName)}
	switch err := s.client.Get(ctx, key, current); {
	case apierrors.IsNotFound(err):
		if !snap.exists {
			return nil
		}
	case err != nil:
		return errors.Wrapf(err, "failed to get state ConfigMap %s for restore", key.Name)
	case snap.exists && maps.Equal(current.Data, snap.data):
		return nil
	}

	if !snap.exists {
		return s.Delete(ctx, snap.manifestName)
	}
	return s.writeConfigMapData(ctx, snap.manifestName, maps.Clone(snap.data))
}

// maxConfigMapDataBytes は ConfigMap の data に入れられる合計バイト数の上限
// (API サーバの ConfigMap validation と同じ 1MiB)。
const maxConfigMapDataBytes = 1 << 20

// configMapDataSize は API サーバの validation と同じく key と value の長さの合計を返す
func configMapDataSize(data map[string]string) int {
	total := 0
	for k, v := range data {
		total += len(k) + len(v)
	}
	return total
}

// ensureNamespaceOnce は同一store内でnamespaceのensureを成功するまで1回に抑える。
// 成功した後はGETを発行しない。失敗はキャッシュしないため次回のSaveで再試行される。
func (s *ConfigMapStateStore) ensureNamespaceOnce(ctx context.Context) error {
	s.nsMu.Lock()
	defer s.nsMu.Unlock()
	if s.nsEnsured {
		return nil
	}
	if err := EnsureNamespace(ctx, s.client, s.logger); err != nil {
		return err
	}
	s.nsEnsured = true
	return nil
}

// parseConfigMapData はConfigMapのdataフィールドからStateDataをパースする
func parseConfigMapData(data map[string]string) (*StateData, error) {
	sd := &StateData{
		Entries: make(map[string]StateEntry),
	}

	if v, ok := data[metadataKey]; ok {
		var meta StateMetadata
		if err := json.Unmarshal([]byte(v), &meta); err != nil {
			return nil, errors.Wrapf(err, "failed to parse state metadata")
		}
		sd.Metadata = meta
	}
	legacy := sd.Metadata.SchemaVersion < CurrentSchemaVersion

	// 旧形式からの変換で複数のキーが同じキーになる場合 (例: 同一オブジェクトが
	// v1beta1 と v1 の両方で記録されていた) に結果を決定的にするため、
	// 元のキーをソートしてから処理し、後勝ちにする。
	rawKeys := make([]string, 0, len(data))
	for k := range data {
		if k != metadataKey {
			rawKeys = append(rawKeys, k)
		}
	}
	sort.Strings(rawKeys)

	for _, k := range rawKeys {
		var entry StateEntry
		if err := json.Unmarshal([]byte(data[k]), &entry); err != nil {
			return nil, errors.Wrapf(err, "failed to parse state entry for key %q", k)
		}
		key := decodeStateKey(k)
		if legacy {
			key = migrateLegacyStateKey(key)
		}
		sd.Entries[key] = entry
	}
	return sd, nil
}

// migrateLegacyStateKey は schema version 1 のキー文字列を現行形式に変換する。
// パースできないキーはそのまま返す (呼び出し側で警告してスキップされる)。
func migrateLegacyStateKey(s string) string {
	k, err := parseLegacyStateKey(s)
	if err != nil {
		return s
	}
	return k.String()
}

// buildConfigMapData はStateDataからConfigMap用のdataマップを構築する
func buildConfigMapData(data *StateData) (map[string]string, error) {
	cmData := make(map[string]string)

	meta := data.Metadata
	meta.SchemaVersion = CurrentSchemaVersion
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		return nil, errors.Wrapf(err, "failed to marshal state metadata")
	}
	cmData[metadataKey] = string(metaJSON)

	for k, entry := range data.Entries {
		entryJSON, err := json.Marshal(entry)
		if err != nil {
			return nil, errors.Wrapf(err, "failed to marshal state entry for key %q", k)
		}
		cmData[encodeStateKey(k)] = string(entryJSON)
	}

	return cmData, nil
}
