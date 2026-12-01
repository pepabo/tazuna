package state

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseLegacyStateKey(t *testing.T) {
	t.Parallel()

	tests := []struct {
		in   string
		want string
	}{
		{in: "m/apps/v1/Deployment/web/frontend", want: "m/apps/Deployment/web/frontend"},
		{in: "m//v1/Namespace/web", want: "m//Namespace/web"},
		// v1 では cluster-scoped にも注入 namespace が入りうる。字面では判定できないので残す。
		{in: "m/rbac.authorization.k8s.io/v1/ClusterRole/web/admin", want: "m/rbac.authorization.k8s.io/ClusterRole/web/admin"},
	}
	for _, tt := range tests {
		t.Run(tt.in, func(t *testing.T) {
			t.Parallel()
			k, err := parseLegacyStateKey(tt.in)
			require.NoError(t, err)
			assert.Equal(t, tt.want, k.String())
		})
	}

	_, err := parseLegacyStateKey("m/apps/Deployment/web")
	assert.Error(t, err)
}

func entryJSON(t *testing.T, hash string) string {
	t.Helper()
	b, err := json.Marshal(StateEntry{ContentHash: hash})
	require.NoError(t, err)
	return string(b)
}

func TestParseConfigMapData_MigratesLegacyKeys(t *testing.T) {
	t.Parallel()

	data := map[string]string{
		metadataKey: `{"gitCommitHash":"abc","lastSyncedAt":"2026-01-01T00:00:00Z"}`,
		encodeStateKey("m/apps/v1/Deployment/web/frontend"):                    entryJSON(t, "h1"),
		encodeStateKey("m//v1/Namespace/web"):                                  entryJSON(t, "h2"),
		encodeStateKey("m/networking.k8s.io/v1beta1/Ingress/web/frontend"):     entryJSON(t, "old"),
		encodeStateKey("m/networking.k8s.io/v1/Ingress/web/frontend"):          entryJSON(t, "new"),
		encodeStateKey("m/rbac.authorization.k8s.io/v1/ClusterRole/web/admin"): entryJSON(t, "h3"),
	}

	sd, err := parseConfigMapData(data)
	require.NoError(t, err)

	assert.Equal(t, 0, sd.Metadata.SchemaVersion, "stored schema version is reported as-is")
	assert.Equal(t, "abc", sd.Metadata.GitCommitHash)
	assert.Equal(t, map[string]StateEntry{
		"m/apps/Deployment/web/frontend": {ContentHash: "h1"},
		"m//Namespace/web":               {ContentHash: "h2"},
		// v1 と v1beta1 は同じキーに畳まれ、元キーのソート順で後勝ち (v1beta1 > v1)
		"m/networking.k8s.io/Ingress/web/frontend": {ContentHash: "old"},
		// 注入 namespace はここでは落とさない (runner が RESTMapper で正規化する)
		"m/rbac.authorization.k8s.io/ClusterRole/web/admin": {ContentHash: "h3"},
	}, sd.Entries)
}

func TestParseConfigMapData_CurrentSchemaIsNotMigrated(t *testing.T) {
	t.Parallel()

	// v2 の namespaced キー (5 パート) は v1 の cluster-scoped キーと同じパート数。
	// schemaVersion があれば v1 として解釈してはいけない。
	data := map[string]string{
		metadataKey: `{"gitCommitHash":"abc","lastSyncedAt":"x","schemaVersion":2}`,
		encodeStateKey("m/apps/Deployment/web/frontend"): entryJSON(t, "h1"),
	}

	sd, err := parseConfigMapData(data)
	require.NoError(t, err)
	assert.Equal(t, map[string]StateEntry{
		"m/apps/Deployment/web/frontend": {ContentHash: "h1"},
	}, sd.Entries)
}

func TestBuildConfigMapData_WritesSchemaVersion(t *testing.T) {
	t.Parallel()

	in := &StateData{
		Metadata: StateMetadata{GitCommitHash: "abc", LastSyncedAt: "x"},
		Entries: map[string]StateEntry{
			"m/apps/Deployment/web/frontend":                    {ContentHash: "h1"},
			"m/rbac.authorization.k8s.io/ClusterRole/admin:foo": {ContentHash: "h2"},
		},
	}
	cm, err := buildConfigMapData(in)
	require.NoError(t, err)

	var meta StateMetadata
	require.NoError(t, json.Unmarshal([]byte(cm[metadataKey]), &meta))
	assert.Equal(t, CurrentSchemaVersion, meta.SchemaVersion)

	out, err := parseConfigMapData(cm)
	require.NoError(t, err)
	assert.Equal(t, in.Entries, out.Entries)
}
