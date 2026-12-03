package cmd

import (
	"strings"
	"testing"
)

func TestCheckDestroyExecutable(t *testing.T) {
	cases := []struct {
		name    string
		value   string
		set     bool
		wantErr string
	}{
		{name: "unset", set: false, wantErr: "is not set"},
		{name: "empty", value: "", set: true, wantErr: "is not set"},
		{name: "false", value: "false", set: true, wantErr: "is false"},
		{name: "invalid", value: "yes", set: true, wantErr: "is not a boolean"},
		{name: "true", value: "true", set: true},
		{name: "one", value: "1", set: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// t.Setenv は親を含め t.Parallel と併用できないため直列で回す。
			t.Setenv(destroyExecutableEnv, tc.value)
			if !tc.set {
				// t.Setenv で復元を登録したうえで unset する。
				unsetEnv(t, destroyExecutableEnv)
			}
			err := checkDestroyExecutable()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("checkDestroyExecutable() = %v, want nil", err)
				}
				return
			}
			if err == nil {
				t.Fatalf("checkDestroyExecutable() = nil, want error containing %q", tc.wantErr)
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("checkDestroyExecutable() = %q, want error containing %q", err, tc.wantErr)
			}
		})
	}
}

// TestDestroyCmdRefusesWithoutEnv は環境変数が無いとき、tazuna.yaml の読み込みや
// クラスタへの接続より前にエラーで止まることを確かめる。
func TestDestroyCmdRefusesWithoutEnv(t *testing.T) {
	t.Setenv(destroyExecutableEnv, "")
	unsetEnv(t, destroyExecutableEnv)

	err := destroyCmd.RunE(destroyCmd, nil)
	if err == nil {
		t.Fatal("destroy RunE returned nil, want error")
	}
	if !strings.Contains(err.Error(), destroyExecutableEnv) {
		t.Errorf("destroy RunE error = %q, want it to mention %s", err, destroyExecutableEnv)
	}
}
