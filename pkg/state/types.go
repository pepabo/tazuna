package state

import (
	"context"
)

// StateEntry はステートに保存される個別リソースのエントリ
type StateEntry struct {
	// ContentHash は apply したときの描画結果のハッシュ。state diff と apply --sync が
	// 「manifest の内容が変わったか」の判定に使う。
	ContentHash string `json:"contentHash"`
	// LiveHash は apply 直後のライブオブジェクトから、tazuna が所有するフィールドだけを
	// 取り出したハッシュ (ComputeManagedFieldsHash)。state drift が基準として使う。
	// この項目が入る前の tazuna が保存した state では空。
	LiveHash string `json:"liveHash,omitempty"`
}

// CurrentSchemaVersion は state ConfigMap に書き込むキー形式のバージョン。
//
//   - 1 (未記録): {manifest}/{group}/{version}/{kind}/[{namespace}/]{name}
//   - 2: {manifest}/{group}/{kind}/[{namespace}/]{name}
//
// 1 の state は読み込み時に 2 の形式へ変換され、次回の保存で 2 として書き直される。
const CurrentSchemaVersion = 2

// StateMetadata はステートConfigMapのメタデータ (_metadata キー)
type StateMetadata struct {
	GitCommitHash string `json:"gitCommitHash"`
	LastSyncedAt  string `json:"lastSyncedAt"`
	// SchemaVersion はキー形式のバージョン。保存時は常に CurrentSchemaVersion が書かれる。
	// 0 は schemaVersion を持たない旧 state (= 1) を表す。
	SchemaVersion int `json:"schemaVersion,omitempty"`
}

// StateData はmanifest単位のステート全体を表す
type StateData struct {
	Metadata StateMetadata
	Entries  map[string]StateEntry // キー: ステートキー文字列
}

// StateStore はステートの読み書きインターフェース
type StateStore interface {
	// Get はmanifest名に対応するステートを取得する。
	// ConfigMapが存在しない場合は空のStateDataを返す。
	Get(ctx context.Context, manifestName string) (*StateData, error)
	// Save はmanifest名に対応するステートを保存する。
	Save(ctx context.Context, manifestName string, data *StateData) error
	// Delete はmanifest名に対応するステートを削除する。存在しない場合は何もしない。
	Delete(ctx context.Context, manifestName string) error
}
