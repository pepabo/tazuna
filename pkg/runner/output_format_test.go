package runner

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseOutputFormat(t *testing.T) {
	t.Parallel()
	cases := []struct {
		in      string
		want    OutputFormat
		wantErr bool
	}{
		{in: "", want: OutputFormatText},
		{in: "text", want: OutputFormatText},
		{in: "json", want: OutputFormatJSON},
		{in: " JSON ", want: OutputFormatJSON},
		{in: "yaml", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			t.Parallel()
			got, err := ParseOutputFormat(tc.in)
			if tc.wantErr {
				require.Error(t, err)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

// TestWriteJSON_DoesNotEscapeHTML は diff に含まれる "<" / ">" / "&" をエスケープせずに
// 出すことを縛る (jq で取り出したときに元の文字列のまま読めるように)。
func TestWriteJSON_DoesNotEscapeHTML(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	require.NoError(t, writeJSON(&buf, map[string]string{"diff": "a < b && c > d"}))
	assert.Equal(t, "{\n  \"diff\": \"a < b && c > d\"\n}\n", buf.String())
}

// TestStateKeyResourceJSON は state key からリソース情報を取り出し、
// パースできないキーでは nil を返すことを縛る。
func TestStateKeyResourceJSON(t *testing.T) {
	t.Parallel()
	got := newStateKeyResourceJSON("kustomize/apps/Deployment/default/nginx")
	require.NotNil(t, got)
	assert.Equal(t, stateKeyResourceJSON{Group: "apps", Kind: "Deployment", Namespace: "default", Name: "nginx"}, *got)

	assert.Nil(t, newStateKeyResourceJSON("broken"))
}
