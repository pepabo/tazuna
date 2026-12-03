package cmd

import (
	"fmt"

	"github.com/cockroachdb/errors"
)

// exitCodeChangesDetected は `state diff --exit-code` / `state drift --exit-code` が
// 差分または drift を検出したときの終了コード。`terraform plan -detailed-exitcode`
// と同じく 0 = 差分なし, 1 = エラー, 2 = 差分あり とする。
const exitCodeChangesDetected = 2

// exitCodeError は「失敗ではないが非ゼロで終了したい」ことを ExecuteContext へ
// 伝えるためのエラー。ExecuteContext はこのエラーを受け取ると `error: ...` を
// 出さずに code で終了する。結果はすでに標準出力に書かれているため、
// メッセージは出さない。
type exitCodeError struct {
	code int
}

func (e *exitCodeError) Error() string {
	return fmt.Sprintf("exit status %d", e.code)
}

// resolveExitCode はコマンドが返したエラーから終了コードを決める。
// report が true のときは、呼び出し側が標準エラーへエラーを出す。
func resolveExitCode(err error) (code int, report bool) {
	if err == nil {
		return 0, false
	}
	var ec *exitCodeError
	if errors.As(err, &ec) {
		return ec.code, false
	}
	return 1, true
}
