package cmd

import (
	"github.com/cockroachdb/errors"
	"github.com/pepabo/tazuna/pkg/cachedir"
	orasmanager "github.com/pepabo/tazuna/pkg/manager/oras"
	"github.com/spf13/cobra"
)

// addORASPullFlags は ORAS pull とキャッシュの挙動を制御する共通フラグをコマンドに追加します。
// apply / build / destroy / plan で同一フラグを共有するため 1 か所に集約しています。
// build では、--no-cache は cluster の discovery キャッシュも使わなくします
// (discovery キャッシュを使うのは build だけ。discoveryCacheRoot を参照)。
func addORASPullFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("no-cache", false, "Bypass local caches: always re-fetch from the registry on ORAS pull (build also skips the cluster discovery cache)")
	cmd.Flags().Bool("offline", false, "Disallow registry access on ORAS pull (cache miss results in an error)")
}

// buildORASPullOptions は cobra コマンドから --no-cache / --offline を読み取り、
// 両立不可ならエラーを返します。
func buildORASPullOptions(cmd *cobra.Command) (orasmanager.PullOptions, error) {
	noCache, err := cmd.Flags().GetBool("no-cache")
	if err != nil {
		return orasmanager.PullOptions{}, errors.WithStack(err)
	}
	offline, err := cmd.Flags().GetBool("offline")
	if err != nil {
		return orasmanager.PullOptions{}, errors.WithStack(err)
	}
	if noCache && offline {
		return orasmanager.PullOptions{}, errors.New("--no-cache and --offline cannot be specified together")
	}
	return orasmanager.PullOptions{NoCache: noCache, Offline: offline}, nil
}

// discoveryCacheRoot は helmfile manager が cluster の discovery の結果を置く
// ディスクキャッシュのルート ($XDG_CACHE_HOME/tazuna など) を返します。
// --no-cache が指定された場合、フラグを読めない場合、キャッシュの置き場所を決められない
// 場合 (HOME が無いなど) は空文字を返し、キャッシュを使わずに discovery します。
//
// build でだけ使います。ローカルのキャッシュは、そのディレクトリに書き込める人なら
// 改ざんでき (ETag を残して本文だけ書き換えると API server は 304 を返す)、render に使う
// Capabilities を変えられてしまいます。cluster を変更する plan / apply / destroy と、
// その判断に使う state diff には、検証できないキャッシュを使いません。
func discoveryCacheRoot(cmd *cobra.Command) string {
	noCache, err := cmd.Flags().GetBool("no-cache")
	if err != nil || noCache {
		return ""
	}
	root, err := cachedir.Root()
	if err != nil {
		return ""
	}
	return root
}
