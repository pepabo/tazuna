package state

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	// HashKeyBytes は state のハッシュ鍵の長さ (バイト)。
	HashKeyBytes = 32
	// keyedHashPrefix は鍵付きハッシュの接頭辞。
	keyedHashPrefix = "hmac-sha256:"
	// keyIDMessage は鍵の ID を作るときに HMAC を取る固定の文字列。
	keyIDMessage = "tazuna.pepabo.com/state-hash-key-id"
	// keyIDBytes は鍵の ID の長さ (バイト)。
	keyIDBytes = 8
)

// Hasher は state に保存するハッシュを計算する。
//
// Secret (v1 の Secret) は値を含めたハッシュになるため、無塩の SHA-256 だと
// state ConfigMap を読める人が低エントロピーな値 (短いパスワードなど) を総当たりで
// 当てられる。そこで Secret だけ、Secret に置いた鍵 (HashKeySecretName) による
// HMAC-SHA256 にする。ConfigMap だけを読める人は鍵を知らないので照合できない。
//
// Secret の鍵付きハッシュは "hmac-sha256:<keyID>:<hex>" の形式にする。keyID は鍵から
// 導いた識別子で、どの鍵で作ったハッシュかを判別するのに使う (IsCurrent)。
// Secret 以外のハッシュは ComputeContentHash / ComputeManagedFieldsHash と同じ値にする。
type Hasher struct {
	key   []byte
	keyID string
}

// NewHasher は key を鍵とする Hasher を返す。key が HashKeyBytes より短いとエラーにする。
func NewHasher(key []byte) (*Hasher, error) {
	if len(key) < HashKeyBytes {
		return nil, fmt.Errorf("state hash key must be at least %d bytes, got %d", HashKeyBytes, len(key))
	}
	h := &Hasher{key: append([]byte(nil), key...)}
	h.keyID = hex.EncodeToString(h.mac([]byte(keyIDMessage))[:keyIDBytes])
	return h, nil
}

func (h *Hasher) mac(data []byte) []byte {
	m := hmac.New(sha256.New, h.key)
	m.Write(data)
	return m.Sum(nil)
}

func (h *Hasher) keyed(data []byte) string {
	return keyedHashPrefix + h.keyID + ":" + hex.EncodeToString(h.mac(data))
}

// ContentHash は obj の ContentHash を返す。Secret なら鍵付き、それ以外は ComputeContentHash と同じ。
func (h *Hasher) ContentHash(obj *unstructured.Unstructured) (string, error) {
	if !isSecretObject(obj) {
		return ComputeContentHash(obj)
	}
	data, err := contentHashInput(obj)
	if err != nil {
		return "", err
	}
	return h.keyed(data), nil
}

// ManagedFieldsHash は obj の LiveHash を返す。Secret なら鍵付き、それ以外は
// ComputeManagedFieldsHash と同じ。
func (h *Hasher) ManagedFieldsHash(obj *unstructured.Unstructured, manager string) (string, error) {
	if !isSecretObject(obj) {
		return ComputeManagedFieldsHash(obj, manager)
	}
	data, err := managedFieldsHashInput(obj, manager)
	if err != nil {
		return "", err
	}
	return h.keyed(data), nil
}

// IsCurrent は hash がこの Hasher の鍵で作った鍵付きハッシュかを返す。
// 鍵付きでないハッシュ (旧形式の無塩 SHA-256 や空文字) と、別の鍵で作ったハッシュは false。
func (h *Hasher) IsCurrent(hash string) bool {
	return strings.HasPrefix(hash, keyedHashPrefix+h.keyID+":")
}

// ScrubForeignSecretHashes は entries のうち Secret のエントリについて、この Hasher の鍵で
// 作っていないハッシュ (旧形式の無塩 SHA-256 や、作り直す前の鍵によるもの) を空文字にする。
//
// state を保存する直前に呼び、無塩のハッシュを ConfigMap に残さないようにする。
// 空にしたエントリは、state diff / apply --sync では modified (再適用で書き直される)、
// state drift では基準なし、removed の判定ではキーの有無だけを見るので影響しない。
func (h *Hasher) ScrubForeignSecretHashes(entries map[string]StateEntry) {
	for key, entry := range entries {
		if !IsSecretStateKey(key) {
			continue
		}
		changed := false
		if entry.ContentHash != "" && !h.IsCurrent(entry.ContentHash) {
			entry.ContentHash = ""
			changed = true
		}
		if entry.LiveHash != "" && !h.IsCurrent(entry.LiveHash) {
			entry.LiveHash = ""
			changed = true
		}
		if changed {
			entries[key] = entry
		}
	}
}

// IsSecretStateKey は state key が v1 の Secret を指すかを返す。パースできないキーは false。
func IsSecretStateKey(key string) bool {
	k, err := ParseStateKey(key)
	if err != nil {
		return false
	}
	return k.Group == "" && k.Kind == "Secret"
}

func isSecretObject(obj *unstructured.Unstructured) bool {
	gvk := obj.GroupVersionKind()
	return gvk.Group == "" && gvk.Kind == "Secret"
}
