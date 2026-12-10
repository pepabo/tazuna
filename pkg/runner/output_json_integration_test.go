//go:build integration

package runner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/manager"
	"github.com/pepabo/tazuna/pkg/runner"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

// 以下は --output json の出力を受け取る側 (jq やスクリプト) から見た形。
// runner の内部型ではなく、JSON のキー名に対して縛る。

type planJSON struct {
	FormatVersion int  `json:"formatVersion"`
	HasChanges    bool `json:"hasChanges"`
	Manifests     []struct {
		Name    string `json:"name"`
		Changes []struct {
			Action   string `json:"action"`
			Resource struct {
				APIVersion string `json:"apiVersion"`
				Kind       string `json:"kind"`
				Namespace  string `json:"namespace"`
				Name       string `json:"name"`
			} `json:"resource"`
			Diff *string `json:"diff"`
		} `json:"changes"`
	} `json:"manifests"`
}

type stateEntryResourceJSON struct {
	Group     string `json:"group"`
	Kind      string `json:"kind"`
	Namespace string `json:"namespace"`
	Name      string `json:"name"`
}

type stateDiffJSON struct {
	FormatVersion int  `json:"formatVersion"`
	HasChanges    bool `json:"hasChanges"`
	Manifests     []struct {
		Name    string `json:"name"`
		Entries []struct {
			Status   string                  `json:"status"`
			Key      string                  `json:"key"`
			Resource *stateEntryResourceJSON `json:"resource"`
			OldHash  string                  `json:"oldHash"`
			NewHash  string                  `json:"newHash"`
		} `json:"entries"`
	} `json:"manifests"`
}

type stateDriftJSON struct {
	FormatVersion int  `json:"formatVersion"`
	HasDrift      bool `json:"hasDrift"`
	Manifests     []struct {
		Name    string `json:"name"`
		Entries []struct {
			Status     string                  `json:"status"`
			Key        string                  `json:"key"`
			Resource   *stateEntryResourceJSON `json:"resource"`
			StoredHash string                  `json:"storedHash"`
			LiveHash   *string                 `json:"liveHash"`
		} `json:"entries"`
	} `json:"manifests"`
}

func decodeJSON(t *testing.T, raw []byte, v any) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	require.NoError(t, dec.Decode(v), "output must be a single JSON object: %s", raw)
	assert.False(t, dec.More(), "output must contain exactly one JSON value")
}

// TestPlan_JSONOutput は --output json で create / update がリソースごとに出て、
// update には diff が付き、create には付かないことを縛る。
func TestPlan_JSONOutput(t *testing.T) {
	t.Parallel()

	c := newPlanFakeClient(t, defaultService)
	seedUnstructured(t, c, liveServiceWithDefaults)

	desiredYAML := `apiVersion: v1
kind: Service
metadata:
  name: nginx
  namespace: default
spec:
  selector:
    app: nginx-v2
  ports:
  - port: 80
---
apiVersion: v1
kind: Namespace
metadata:
  name: newns
`
	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): &planBuildManager{buildOut: desiredYAML},
	}
	r := runner.NewTazunaRunner(discardLogger(), c, nil,
		runner.WithManagersOverride(managers),
		runner.WithOutputFormat(runner.OutputFormatJSON),
		// json では色付けしない
		runner.WithColorMode(runner.ColorModeOn),
	)

	var buf bytes.Buffer
	hasChanges, err := r.Plan(context.Background(), makePlanKustomizeTazuna("kustomize"),
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)
	assert.True(t, hasChanges)
	assert.NotContains(t, buf.String(), "\x1b[", "json output must not be colorized")

	var got planJSON
	decodeJSON(t, buf.Bytes(), &got)
	assert.Equal(t, 1, got.FormatVersion)
	assert.True(t, got.HasChanges)
	require.Len(t, got.Manifests, 1)
	assert.Equal(t, "kustomize", got.Manifests[0].Name)

	changes := got.Manifests[0].Changes
	require.Len(t, changes, 2)

	create := changes[0]
	assert.Equal(t, "create", create.Action)
	assert.Equal(t, "v1", create.Resource.APIVersion)
	assert.Equal(t, "Namespace", create.Resource.Kind)
	assert.Empty(t, create.Resource.Namespace)
	assert.Equal(t, "newns", create.Resource.Name)
	assert.Nil(t, create.Diff, "create has no diff")

	update := changes[1]
	assert.Equal(t, "update", update.Action)
	assert.Equal(t, "Service", update.Resource.Kind)
	assert.Equal(t, "default", update.Resource.Namespace)
	assert.Equal(t, "nginx", update.Resource.Name)
	require.NotNil(t, update.Diff)
	// JSON の diff は text 出力と違ってインデントを付けない、util/diff.Diff の出力そのまま
	var changed []string
	for _, line := range strings.Split(*update.Diff, "\n") {
		if strings.HasPrefix(line, "+") || strings.HasPrefix(line, "-") {
			changed = append(changed, line)
		}
	}
	assert.Equal(t, []string{`-   "app": "nginx"`, `+   "app": "nginx-v2"`}, changed)
}

// TestPlan_JSONOutputNoChanges は差分なしでも JSON を出し (manifests は空配列)、
// "No changes detected." を出さないことを縛る。
func TestPlan_JSONOutputNoChanges(t *testing.T) {
	t.Parallel()

	c := newPlanFakeClient(t, defaultService)
	seedUnstructured(t, c, liveServiceWithDefaults)

	desiredYAML := `apiVersion: v1
kind: Service
metadata:
  name: nginx
  namespace: default
spec:
  selector:
    app: nginx
  ports:
  - port: 80
`
	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): &planBuildManager{buildOut: desiredYAML},
	}
	r := runner.NewTazunaRunner(discardLogger(), c, nil,
		runner.WithManagersOverride(managers),
		runner.WithOutputFormat(runner.OutputFormatJSON),
	)

	var buf bytes.Buffer
	hasChanges, err := r.Plan(context.Background(), makePlanKustomizeTazuna("kustomize"),
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)
	assert.False(t, hasChanges)
	assert.JSONEq(t, `{"formatVersion": 1, "hasChanges": false, "manifests": []}`, buf.String())
}

// TestPlan_JSONOutputMasksSecretValues は JSON 出力の diff でも Secret の値を伏せることを縛る。
func TestPlan_JSONOutputMasksSecretValues(t *testing.T) {
	t.Parallel()

	c := newPlanFakeClient(t, nil)
	seedUnstructured(t, c, liveSecretForPlan)

	desiredYAML := `apiVersion: v1
kind: Secret
metadata:
  name: db-creds
  namespace: default
type: Opaque
data:
  host: ZGIuaW50ZXJuYWw=
  password: bmV3LXBhc3N3b3Jk
  username: YWRtaW4=
`
	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): &planBuildManager{buildOut: desiredYAML},
	}
	r := runner.NewTazunaRunner(discardLogger(), c, nil,
		runner.WithManagersOverride(managers),
		runner.WithOutputFormat(runner.OutputFormatJSON),
	)

	var buf bytes.Buffer
	hasChanges, err := r.Plan(context.Background(), makePlanKustomizeTazuna("kustomize"),
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)
	assert.True(t, hasChanges)

	out := buf.String()
	for _, secret := range []string{
		"ZGIuaW50ZXJuYWw=", "b2xkLXBhc3N3b3Jk", "bmV3LXBhc3N3b3Jk", "YWRtaW4=",
		"db.internal", "old-password", "new-password", "admin",
	} {
		assert.NotContains(t, out, secret, "plan json output must not contain secret values")
	}

	var got planJSON
	decodeJSON(t, buf.Bytes(), &got)
	require.Len(t, got.Manifests, 1)
	require.Len(t, got.Manifests[0].Changes, 1)
	require.NotNil(t, got.Manifests[0].Changes[0].Diff)
	assert.Contains(t, *got.Manifests[0].Changes[0].Diff, "(sensitive value, changed)")
}

// TestStateDiff_JSONOutput は state が無い manifest の diff を JSON で出すと、
// 描画したリソースが added として state key とリソース情報付きで出ることを縛る。
func TestStateDiff_JSONOutput(t *testing.T) {
	t.Parallel()

	c := newFakeClientBuilder().Build()
	r := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithOutputFormat(runner.OutputFormatJSON))
	tazuna := makeDriftTazuna("kustomize", "testdata/ok/kustomize")

	var buf bytes.Buffer
	hasDiff, err := r.StateDiff(context.Background(), tazuna, "tazuna.yaml", &buf)
	require.NoError(t, err)
	assert.True(t, hasDiff)

	var got stateDiffJSON
	decodeJSON(t, buf.Bytes(), &got)
	assert.Equal(t, 1, got.FormatVersion)
	assert.True(t, got.HasChanges)
	require.Len(t, got.Manifests, 1)
	assert.Equal(t, "kustomize", got.Manifests[0].Name)
	require.Len(t, got.Manifests[0].Entries, 2)

	kinds := map[string]bool{}
	for _, e := range got.Manifests[0].Entries {
		assert.Equal(t, "added", e.Status)
		assert.NotEmpty(t, e.Key)
		assert.NotEmpty(t, e.NewHash)
		assert.Empty(t, e.OldHash, "added entries have no old hash")
		require.NotNil(t, e.Resource)
		assert.Equal(t, "default", e.Resource.Namespace)
		kinds[e.Resource.Kind] = true
	}
	assert.Equal(t, map[string]bool{"Deployment": true, "Service": true}, kinds)
}

// TestStateDiff_JSONOutputNoChanges は apply 直後に JSON で diff すると、
// manifests が空配列の JSON を出すことを縛る。
func TestStateDiff_JSONOutputNoChanges(t *testing.T) {
	t.Parallel()

	c := newFakeClientBuilder().Build()
	tazuna := makeDriftTazuna("kustomize", "testdata/ok/kustomize")
	require.NoError(t, runner.NewTazunaRunner(discardLogger(), c, nil).ApplyToCluster(context.Background(), tazuna))

	r := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithOutputFormat(runner.OutputFormatJSON))
	var buf bytes.Buffer
	hasDiff, err := r.StateDiff(context.Background(), tazuna, "tazuna.yaml", &buf)
	require.NoError(t, err)
	assert.False(t, hasDiff)
	assert.JSONEq(t, `{"formatVersion": 1, "hasChanges": false, "manifests": []}`, buf.String())
}

// TestStateDrift_JSONOutput は live-missing を JSON で出すと、liveHash を持たず、
// storedHash とリソース情報付きで出ることを縛る。
func TestStateDrift_JSONOutput(t *testing.T) {
	t.Parallel()

	c := newDriftFakeClient()
	tazuna := applyForDrift(t, c, "kustomize")

	svc := &corev1.Service{}
	require.NoError(t, c.Get(context.Background(),
		types.NamespacedName{Namespace: "default", Name: "nginx"}, svc))
	require.NoError(t, c.Delete(context.Background(), svc))

	r := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithOutputFormat(runner.OutputFormatJSON))
	var buf bytes.Buffer
	hasDrift, err := r.StateDrift(context.Background(), tazuna,
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)
	assert.True(t, hasDrift)

	var got stateDriftJSON
	decodeJSON(t, buf.Bytes(), &got)
	assert.Equal(t, 1, got.FormatVersion)
	assert.True(t, got.HasDrift)
	require.Len(t, got.Manifests, 1)
	require.Len(t, got.Manifests[0].Entries, 1)
	e := got.Manifests[0].Entries[0]
	assert.Equal(t, string(runner.DriftTypeMissing), e.Status)
	assert.NotEmpty(t, e.StoredHash)
	assert.Nil(t, e.LiveHash, "live-missing has no live hash")
	require.NotNil(t, e.Resource)
	assert.Equal(t, stateEntryResourceJSON{Group: "", Kind: "Service", Namespace: "default", Name: "nginx"}, *e.Resource)
}

// TestStateDrift_JSONOutputNoDrift は drift が無いとき manifests が空配列の JSON を出すことを縛る。
func TestStateDrift_JSONOutputNoDrift(t *testing.T) {
	t.Parallel()

	c := newDriftFakeClient()
	tazuna := applyForDrift(t, c, "kustomize")

	r := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithOutputFormat(runner.OutputFormatJSON))
	var buf bytes.Buffer
	hasDrift, err := r.StateDrift(context.Background(), tazuna,
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)
	assert.False(t, hasDrift)
	assert.JSONEq(t, `{"formatVersion": 1, "hasDrift": false, "manifests": []}`, buf.String())
}
