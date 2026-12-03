package cmd

import (
	"os"
	"testing"

	"github.com/cockroachdb/errors"
)

func TestResolveExitCode(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name       string
		err        error
		wantCode   int
		wantReport bool
	}{
		{name: "nil", err: nil, wantCode: 0, wantReport: false},
		{name: "plain error", err: errors.New("boom"), wantCode: 1, wantReport: true},
		{name: "changes detected", err: &exitCodeError{code: exitCodeChangesDetected}, wantCode: 2, wantReport: false},
		{name: "wrapped changes detected", err: errors.Wrap(&exitCodeError{code: exitCodeChangesDetected}, "ctx"), wantCode: 2, wantReport: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			code, report := resolveExitCode(tc.err)
			if code != tc.wantCode || report != tc.wantReport {
				t.Errorf("resolveExitCode(%v) = (%d, %v), want (%d, %v)", tc.err, code, report, tc.wantCode, tc.wantReport)
			}
		})
	}
}

// unsetEnv は t.Setenv で復元を登録済みの環境変数を、テスト中だけ未設定にする。
func unsetEnv(t *testing.T, key string) {
	t.Helper()
	if err := os.Unsetenv(key); err != nil {
		t.Fatalf("unsetenv %s: %v", key, err)
	}
}
