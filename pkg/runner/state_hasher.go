package runner

import (
	"context"
	"crypto/rand"
	"log/slog"

	"github.com/cockroachdb/errors"
	"github.com/pepabo/tazuna/pkg/state"
)

// stateHasher は state に保存するハッシュの計算に使う state.Hasher を返す。
// 鍵 (state.HashKeySecretName) は最初の呼び出しで読み込み、以降は使い回す。
// DAG apply では複数の manifest から並列に呼ばれるので mutex で守る。
//
// create が true (apply) のときは、鍵の Secret が無ければ作る。
// create が false (state diff / state drift) のときは作らない。鍵が無ければ、
// この実行の間だけ使う一時鍵で Hasher を作り、警告を出す。一時鍵で計算した Secret の
// ハッシュは state のどれとも一致しないので、state diff では modified、state drift では
// 基準なしになる (どちらも変更を見落とさない側に倒れる)。
func (t *TazunaRunner) stateHasher(ctx context.Context, create bool) (*state.Hasher, error) {
	t.hasherMu.Lock()
	defer t.hasherMu.Unlock()
	if t.hasher != nil && (!t.hasherEphemeral || !create) {
		return t.hasher, nil
	}

	key, found, err := state.LoadHashKey(ctx, t.k8sClient, t.logger, create)
	if err != nil {
		return nil, errors.Wrap(err, "failed to load the state hash key")
	}
	ephemeral := false
	if !found {
		t.logger.WarnContext(ctx, "state hash key Secret is not found; Secret entries in state cannot be compared until the next apply creates it",
			slog.String("namespace", state.TazunaNamespace),
			slog.String("secret", state.HashKeySecretName))
		key = make([]byte, state.HashKeyBytes)
		if _, err := rand.Read(key); err != nil {
			return nil, errors.Wrap(err, "failed to generate a temporary state hash key")
		}
		ephemeral = true
	}
	h, err := state.NewHasher(key)
	if err != nil {
		return nil, errors.WithStack(err)
	}
	t.hasher = h
	t.hasherEphemeral = ephemeral
	return h, nil
}
