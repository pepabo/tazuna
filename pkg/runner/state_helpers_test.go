package runner

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestGetGitCommitHash(t *testing.T) {
	t.Parallel()

	hash := getGitCommitHash(context.Background(), "")
	// gitリポジトリ内で実行されている場合、40文字のhex文字列が返る
	if hash != "" {
		assert.Len(t, hash, 40)
	}
}

func TestGetGitCommitHash_NonGitDir(t *testing.T) {
	t.Parallel()

	// git リポジトリでないディレクトリではベストエフォートで空文字列を返す
	hash := getGitCommitHash(context.Background(), t.TempDir())
	assert.Empty(t, hash)
}
