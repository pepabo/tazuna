package state

import (
	"context"
	"crypto/rand"
	"log/slog"

	"github.com/cockroachdb/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	// HashKeySecretName は state のハッシュ鍵 (Hasher 参照) を置く Secret の名前。
	// TazunaNamespace に置く。
	HashKeySecretName = "tazuna-state-hash-key"
	// hashKeyDataKey は鍵を入れる Secret の data のキー。
	hashKeyDataKey = "key"
)

// LoadHashKey は state のハッシュ鍵を TazunaNamespace の HashKeySecretName から読み込む。
//
// 鍵の Secret が無いとき、create が true なら HashKeyBytes の乱数で作って返す
// (apply 用。並列 apply の競合で AlreadyExists になったら、勝った側の鍵を読み直す)。
// create が false なら found = false を返す (state diff / state drift のような読むだけの
// コマンド用。鍵は apply でしか作らない)。
//
// 鍵が HashKeyBytes より短いときはエラーにする。
// logger は tazuna namespace の作成などのログに使う (nil ならログを捨てる)。
func LoadHashKey(ctx context.Context, c client.Client, logger *slog.Logger, create bool) (key []byte, found bool, err error) {
	key, found, err = getHashKey(ctx, c)
	if err != nil || found || !create {
		return key, found, err
	}

	if err := EnsureNamespace(ctx, c, logger); err != nil {
		return nil, false, errors.Wrapf(err, "failed to ensure %s namespace before creating the state hash key", TazunaNamespace)
	}
	key = make([]byte, HashKeyBytes)
	if _, err := rand.Read(key); err != nil {
		return nil, false, errors.Wrap(err, "failed to generate the state hash key")
	}
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace: TazunaNamespace,
			Name:      HashKeySecretName,
			Labels:    map[string]string{"app.kubernetes.io/managed-by": "tazuna"},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{hashKeyDataKey: key},
	}
	if err := c.Create(ctx, secret); err != nil {
		if apierrors.IsAlreadyExists(err) {
			return getHashKey(ctx, c)
		}
		return nil, false, errors.Wrapf(err, "failed to create Secret %s/%s for the state hash key", TazunaNamespace, HashKeySecretName)
	}
	return key, true, nil
}

func getHashKey(ctx context.Context, c client.Client) ([]byte, bool, error) {
	secret := &corev1.Secret{}
	err := c.Get(ctx, client.ObjectKey{Namespace: TazunaNamespace, Name: HashKeySecretName}, secret)
	if apierrors.IsNotFound(err) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, errors.Wrapf(err, "failed to get Secret %s/%s for the state hash key", TazunaNamespace, HashKeySecretName)
	}
	key := secret.Data[hashKeyDataKey]
	if len(key) < HashKeyBytes {
		return nil, false, errors.Errorf("Secret %s/%s has an invalid state hash key in data.%s: must be at least %d bytes, got %d",
			TazunaNamespace, HashKeySecretName, hashKeyDataKey, HashKeyBytes, len(key))
	}
	return key, true, nil
}
