// Package cachedir は tazuna がローカルに置くキャッシュのルートディレクトリを決める。
// ORAS の pull キャッシュと cluster discovery のキャッシュで同じ場所を使うため、
// 依存の少ない独立したパッケージに置いている (cmd 層からも使うため internal には置かない)。
package cachedir

import (
	"fmt"
	"os"
	"path/filepath"
)

// Root は tazuna のキャッシュのルートディレクトリを返します。
// $XDG_CACHE_HOME が設定されていれば $XDG_CACHE_HOME/tazuna、
// 未設定なら $HOME/.cache/tazuna です。ディレクトリは作りません。
func Root() (string, error) {
	if v := os.Getenv("XDG_CACHE_HOME"); v != "" {
		return filepath.Join(v, "tazuna"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home dir: %w", err)
	}
	return filepath.Join(home, ".cache", "tazuna"), nil
}
