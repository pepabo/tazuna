//go:build integration

package runner_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/errors"
	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/manager"
	"github.com/pepabo/tazuna/pkg/manifest"
	"github.com/pepabo/tazuna/pkg/runner"
	"github.com/pepabo/tazuna/pkg/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// planFakeClient は server-side dry-run を模す fake client と、dry-run の Apply の呼び出し回数。
type planFakeClient struct {
	client.Client
	dryRunApplies atomic.Int32
}

// newPlanFakeClient は dry-run の Apply をサーバのように扱う fake client を返す。
//
// controller-runtime の fake client は Apply の DryRun を無視して実際に書き込んでしまう
// (PatchOptions.Raw にだけ DryRun が入り、判定に使われない)。そこで dry-run の Apply を
// interceptor で受け、書き込まずに「ライブに desired を重ねたもの」に defaulter で
// デフォルト値を入れて返す。defaulter が nil のときはデフォルト値を入れない。
func newPlanFakeClient(t *testing.T, defaulter func(*unstructured.Unstructured)) *planFakeClient {
	t.Helper()
	pc := &planFakeClient{}
	pc.Client = newFakeClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Apply: func(ctx context.Context, c client.WithWatch, obj runtime.ApplyConfiguration, opts ...client.ApplyOption) error {
			applyOpts := &client.ApplyOptions{}
			applyOpts.ApplyOptions(opts)
			if !slices.Contains(applyOpts.DryRun, metav1.DryRunAll) {
				return c.Apply(ctx, obj, opts...)
			}
			pc.dryRunApplies.Add(1)
			return simulateDryRunApply(ctx, c, obj, defaulter)
		},
	}).Build()
	return pc
}

func simulateDryRunApply(ctx context.Context, c client.Client, obj runtime.ApplyConfiguration, defaulter func(*unstructured.Unstructured)) error {
	raw, err := json.Marshal(obj)
	if err != nil {
		return err
	}
	desired := &unstructured.Unstructured{}
	if err := json.Unmarshal(raw, &desired.Object); err != nil {
		return err
	}

	result := &unstructured.Unstructured{}
	result.SetGroupVersionKind(desired.GroupVersionKind())
	if err := c.Get(ctx, client.ObjectKeyFromObject(desired), result); err != nil {
		if !apierrors.IsNotFound(err) {
			return err
		}
		result.Object = map[string]any{}
	}
	mergeInto(result.Object, desired.Object)
	if defaulter != nil {
		defaulter(result)
	}

	out, err := json.Marshal(result.Object)
	if err != nil {
		return err
	}
	return json.Unmarshal(out, obj)
}

// mergeInto は src を dst に再帰的に重ねる (map は再帰、それ以外は置き換え)。
func mergeInto(dst, src map[string]any) {
	for k, v := range src {
		sm, ok := v.(map[string]any)
		dm, ok2 := dst[k].(map[string]any)
		if ok && ok2 {
			mergeInto(dm, sm)
			continue
		}
		dst[k] = v
	}
}

// defaultService は API サーバが Service に入れるデフォルト値を模す。
func defaultService(u *unstructured.Unstructured) {
	if u.GetKind() != "Service" {
		return
	}
	setDefault := func(v any, fields ...string) {
		if _, found, _ := unstructured.NestedFieldNoCopy(u.Object, fields...); !found {
			_ = unstructured.SetNestedField(u.Object, v, fields...)
		}
	}
	setDefault("10.96.0.10", "spec", "clusterIP")
	setDefault([]any{"10.96.0.10"}, "spec", "clusterIPs")
	setDefault("ClusterIP", "spec", "type")
	setDefault("None", "spec", "sessionAffinity")
	setDefault("Cluster", "spec", "internalTrafficPolicy")
	ports, _, _ := unstructured.NestedSlice(u.Object, "spec", "ports")
	for _, p := range ports {
		pm := p.(map[string]any)
		if _, ok := pm["protocol"]; !ok {
			pm["protocol"] = "TCP"
		}
		if _, ok := pm["targetPort"]; !ok {
			pm["targetPort"] = pm["port"]
		}
	}
	_ = unstructured.SetNestedSlice(u.Object, ports, "spec", "ports")
}

// liveServiceWithDefaults は、サーバがデフォルト値を入れた後のライブの Service。
const liveServiceWithDefaults = `apiVersion: v1
kind: Service
metadata:
  name: nginx
  namespace: default
  annotations:
    example.com/added-by-controller: "true"
spec:
  clusterIP: 10.96.0.10
  clusterIPs:
  - 10.96.0.10
  internalTrafficPolicy: Cluster
  sessionAffinity: None
  type: ClusterIP
  selector:
    app: nginx
  ports:
  - port: 80
    protocol: TCP
    targetPort: 80
`

// TestPlan_NoChangeWithServerDefaults は、ライブにサーバのデフォルト値やコントローラが
// 足したフィールドがあっても、desired を適用して変わらなければ差分なしになることを縛る。
// 以前は描画結果とライブを直接比べていたため、デフォルト値がすべて差分に出ていた。
func TestPlan_NoChangeWithServerDefaults(t *testing.T) {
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
	r := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithManagersOverride(managers))

	var buf bytes.Buffer
	_, err := r.Plan(context.Background(), makePlanKustomizeTazuna("kustomize"),
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)

	out := buf.String()
	assert.Equal(t, "No changes detected.\n", out)
	assert.Equal(t, int32(1), c.dryRunApplies.Load(), "plan must compare against the server-side dry-run result")
}

// TestPlan_ModifiedFieldWithServerDefaults は、デフォルト値の入ったライブに対して
// 変更したフィールドだけが差分に出ることを縛る。
func TestPlan_ModifiedFieldWithServerDefaults(t *testing.T) {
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
`
	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): &planBuildManager{buildOut: desiredYAML},
	}
	r := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithManagersOverride(managers))

	var buf bytes.Buffer
	_, err := r.Plan(context.Background(), makePlanKustomizeTazuna("kustomize"),
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "~ Service/default/nginx")
	// diff の前後の文脈行にはデフォルト値も出るので、変更行 (+ / -) だけを確かめる
	assert.Equal(t, []string{`-   "app": "nginx"`, `+   "app": "nginx-v2"`}, changedDiffLines(out))

	// plan はクラスタを変更しない
	live := &unstructured.Unstructured{}
	live.SetAPIVersion("v1")
	live.SetKind("Service")
	require.NoError(t, c.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "nginx"}, live))
	selector, _, _ := unstructured.NestedStringMap(live.Object, "spec", "selector")
	assert.Equal(t, "nginx", selector["app"])
}

// TestPlan_DryRunErrorFailsPlan は dry-run が拒否されたとき (admission webhook など)、
// plan がエラーで終わることを縛る。
func TestPlan_DryRunErrorFailsPlan(t *testing.T) {
	t.Parallel()

	liveYAML := `apiVersion: v1
kind: ConfigMap
metadata:
  name: app-config
  namespace: default
data:
  foo: bar
`
	c := newFakeClientBuilder().WithInterceptorFuncs(interceptor.Funcs{
		Apply: func(_ context.Context, _ client.WithWatch, _ runtime.ApplyConfiguration, _ ...client.ApplyOption) error {
			return errors.New("denied by webhook")
		},
	}).Build()
	seedUnstructured(t, c, liveYAML)

	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): &planBuildManager{buildOut: liveYAML},
	}
	r := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithManagersOverride(managers))

	var buf bytes.Buffer
	_, err := r.Plan(context.Background(), makePlanKustomizeTazuna("kustomize"),
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to dry-run apply ConfigMap/default/app-config")
	assert.Contains(t, err.Error(), "denied by webhook")
}

// changedDiffLines は plan の出力から diff の変更行 (+ / - で始まる行) を取り出す。
func changedDiffLines(out string) []string {
	var lines []string
	for _, line := range strings.Split(out, "\n") {
		trimmed := strings.TrimPrefix(line, "    ")
		if trimmed == line {
			continue
		}
		if strings.HasPrefix(trimmed, "+") || strings.HasPrefix(trimmed, "-") {
			lines = append(lines, trimmed)
		}
	}
	return lines
}

const planJobYAML = `apiVersion: batch/v1
kind: Job
metadata:
  name: migrate
  namespace: default
spec:
  template:
    spec:
      restartPolicy: Never
      containers:
      - name: migrate
        image: migrate:v1
`

// seedAppliedJob は、tazuna が planJobYAML を適用した後のライブ (ハッシュのアノテーション付き) を作る。
func seedAppliedJob(t *testing.T, c client.Client) {
	t.Helper()
	objects, err := manifest.ConvertManifestsToObjects([]byte(planJobYAML), "")
	require.NoError(t, err)
	job := objects[0].(*unstructured.Unstructured)
	hash, err := state.ComputeContentHash(job)
	require.NoError(t, err)
	job.SetAnnotations(map[string]string{state.AppliedContentHashAnnotation: hash})
	require.NoError(t, c.Create(context.Background(), job))
}

// TestPlan_JobUnchanged は、適用済みの Job と desired が同じなら差分なしになり、
// dry-run も送らないことを縛る (immutable なフィールドの変更は dry-run でもエラーになるため)。
func TestPlan_JobUnchanged(t *testing.T) {
	t.Parallel()

	c := newPlanFakeClient(t, nil)
	seedAppliedJob(t, c)
	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): &planBuildManager{buildOut: planJobYAML},
	}
	r := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithManagersOverride(managers))

	var buf bytes.Buffer
	_, err := r.Plan(context.Background(), makePlanKustomizeTazuna("kustomize"),
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)

	assert.Equal(t, "No changes detected.\n", buf.String())
	assert.Zero(t, c.dryRunApplies.Load())
}

// TestPlan_JobChangedIsReplaced は、内容が変わった Job が apply と同じく
// 作り直し (to be recreated) として出力されることを縛る。
func TestPlan_JobChangedIsReplaced(t *testing.T) {
	t.Parallel()

	c := newPlanFakeClient(t, nil)
	seedAppliedJob(t, c)
	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): &planBuildManager{buildOut: strings.Replace(planJobYAML, "migrate:v1", "migrate:v2", 1)},
	}
	r := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithManagersOverride(managers))

	var buf bytes.Buffer
	_, err := r.Plan(context.Background(), makePlanKustomizeTazuna("kustomize"),
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "-/+ Job/default/migrate (to be recreated)")
	// 描画結果に書かれたフィールドの範囲で比べるので、変わった image だけが差分に出る
	assert.Equal(t, []string{`-      "image": "migrate:v1",`, `+      "image": "migrate:v2",`}, changedDiffLines(out))
	assert.Zero(t, c.dryRunApplies.Load())
}

// planBuildManager は plan のテスト専用の manager で、Build() が任意の YAML を返し、
// Render() はその YAML をオブジェクト化して返す。
// kustomize 等の本物の manager を介さず、レンダリング結果を直接固定するため、
// fake client 経由で確認したい diff の挙動だけを孤立して検証できる。
type planBuildManager struct {
	buildOut string
}

func (f *planBuildManager) Apply(_ context.Context, _ *slog.Logger, _ v1.Manifest) ([]client.Object, error) {
	return nil, nil
}

func (f *planBuildManager) DestroyTargets(_ context.Context, _ *slog.Logger, _ v1.Manifest) ([]client.Object, error) {
	return nil, nil
}

func (f *planBuildManager) Build(_ context.Context, _ *slog.Logger, _ v1.Manifest) (string, error) {
	return f.buildOut, nil
}

func (f *planBuildManager) Render(_ context.Context, _ *slog.Logger, _ v1.Manifest) ([]client.Object, error) {
	return manifest.ConvertManifestsToObjects([]byte(f.buildOut), "")
}

// makePlanKustomizeTazuna は plan テスト用に kustomize 型 manifest 1 件のみを持つ
// v1.Tazuna を組み立てる。Path はテスト用 manager が無視するため何でも良い。
func makePlanKustomizeTazuna(name string) v1.Tazuna {
	return v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{
					Name: name,
					Type: v1.ManifestTypeKustomize,
					Path: "testdata/ok/kustomize",
				},
			},
		},
	}
}

// TestPlan_NewResource はライブクラスタに存在しないリソースが Build() 出力に
// 含まれている場合、"+ Kind/ns/name (to be created)" が出力されることを縛る。
func TestPlan_NewResource(t *testing.T) {
	t.Parallel()

	yaml := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: nginx-deployment
  namespace: default
spec:
  replicas: 3
`
	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): &planBuildManager{buildOut: yaml},
	}

	c := newPlanFakeClient(t, nil)
	r := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithManagersOverride(managers))
	tazuna := makePlanKustomizeTazuna("kustomize")

	var buf bytes.Buffer
	_, err := r.Plan(context.Background(), tazuna,
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "Manifest: kustomize")
	assert.Contains(t, out, "+ Deployment/default/nginx-deployment (to be created)")
	assert.NotContains(t, out, "No changes detected.")
}

// TestPlan_ModifiedField はライブクラスタに既存のリソースを置き、Build() 出力で
// 1 フィールドだけ違う desired を宣言したとき、"~ Kind/ns/name" と unified diff
// にそのフィールドが含まれることを縛る。
//
// 注: Deployment 等 typed-known kind は fake client の tracker が defaulting で
// selector/strategy などを補ってしまい、replicas 以外にも差分が乗ってしまう。
// 「狙ったフィールドだけ差分になる」ことを確認するため、defaulting がほぼ無い
// ConfigMap で検証する。
func TestPlan_ModifiedField(t *testing.T) {
	t.Parallel()

	// live: data.replicas="1"
	liveYAML := `apiVersion: v1
kind: ConfigMap
metadata:
  name: app-config
  namespace: default
data:
  replicas: "1"
`
	c := newPlanFakeClient(t, nil)
	seedUnstructured(t, c, liveYAML)

	// desired: data.replicas="3" (差分は replicas のみ)
	desiredYAML := `apiVersion: v1
kind: ConfigMap
metadata:
  name: app-config
  namespace: default
data:
  replicas: "3"
`
	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): &planBuildManager{buildOut: desiredYAML},
	}

	r := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithManagersOverride(managers))
	tazuna := makePlanKustomizeTazuna("kustomize")

	var buf bytes.Buffer
	_, err := r.Plan(context.Background(), tazuna,
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "Manifest: kustomize")
	assert.Contains(t, out, "~ ConfigMap/default/app-config")
	// unified diff で replicas の変更が含まれることを確認する
	assert.Contains(t, out, "replicas")
	// 旧値 ("1") から新値 ("3") への遷移であることをそれぞれ確認
	assert.Contains(t, out, `-  "replicas": "1"`)
	assert.Contains(t, out, `+  "replicas": "3"`)
	assert.NotContains(t, out, "to be created")
	assert.NotContains(t, out, "No changes detected.")
}

// TestPlan_NoChange はライブクラスタが desired と完全一致するとき、
// "No changes detected." だけが出力され manifest ヘッダが出ないことを縛る。
//
// 注: fake client の tracker は typed-known kind (Deployment 等) に対し
// unstructured で Create しても typed defaulting で selector/strategy 等を
// nil として埋めるため、Deployment では live と desired が一致しない。
// ConfigMap は単純な data フィールドのみで defaulting がほぼ無いため、
// "完全一致" の検証に向いている。
func TestPlan_NoChange(t *testing.T) {
	t.Parallel()

	yaml := `apiVersion: v1
kind: ConfigMap
metadata:
  name: app-config
  namespace: default
data:
  foo: bar
`
	c := newPlanFakeClient(t, nil)
	// live にも同じオブジェクトを作成して desired と一致させる
	seedUnstructured(t, c, yaml)

	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): &planBuildManager{buildOut: yaml},
	}

	r := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithManagersOverride(managers))
	tazuna := makePlanKustomizeTazuna("kustomize")

	var buf bytes.Buffer
	_, err := r.Plan(context.Background(), tazuna,
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "No changes detected.")
	assert.NotContains(t, out, "Manifest: kustomize")
}

// liveSecretForPlan は、過去に kubectl apply (client-side) された Secret。
// last-applied-configuration アノテーションにも data が丸ごと入っている。
const liveSecretForPlan = `apiVersion: v1
kind: Secret
metadata:
  name: db-creds
  namespace: default
  annotations:
    kubectl.kubernetes.io/last-applied-configuration: '{"apiVersion":"v1","data":{"password":"b2xkLXBhc3N3b3Jk"},"kind":"Secret"}'
type: Opaque
data:
  host: ZGIuaW50ZXJuYWw=
  password: b2xkLXBhc3N3b3Jk
  username: YWRtaW4=
`

// TestPlan_SecretValuesAreMasked は、plan の diff に Secret の値が出ないことを縛る。
// 変わったキーだけでなく、unified diff の文脈行に出る変わっていないキーや
// last-applied-configuration アノテーションの値も伏せる。キーの変更・追加は placeholder で分かる。
func TestPlan_SecretValuesAreMasked(t *testing.T) {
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
  port: NTQzMg==
  username: YWRtaW4=
`
	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): &planBuildManager{buildOut: desiredYAML},
	}
	r := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithManagersOverride(managers))

	var buf bytes.Buffer
	_, err := r.Plan(context.Background(), makePlanKustomizeTazuna("kustomize"),
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "~ Secret/default/db-creds")
	for _, secret := range []string{
		// base64 のまま
		"ZGIuaW50ZXJuYWw=", "b2xkLXBhc3N3b3Jk", "bmV3LXBhc3N3b3Jk", "NTQzMg==", "YWRtaW4=",
		// デコード後
		"db.internal", "old-password", "new-password", "5432", "admin",
	} {
		assert.NotContains(t, out, secret, "plan output must not contain secret values")
	}
	assert.ElementsMatch(t, []string{
		`-  "password": "(sensitive value)",`,
		`+  "password": "(sensitive value, changed)",`,
		`+  "port": "(sensitive value)",`,
	}, changedDiffLines(out))
	assert.Contains(t, out, `"host": "(sensitive value)"`, "unchanged keys appear as context lines, masked")
}

// TestPlan_UnchangedSecretHasNoChanges は、マスクしても値が同じ Secret は差分なしのままであることを縛る。
func TestPlan_UnchangedSecretHasNoChanges(t *testing.T) {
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
  password: b2xkLXBhc3N3b3Jk
  username: YWRtaW4=
`
	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): &planBuildManager{buildOut: desiredYAML},
	}
	r := runner.NewTazunaRunner(discardLogger(), c, nil, runner.WithManagersOverride(managers))

	var buf bytes.Buffer
	_, err := r.Plan(context.Background(), makePlanKustomizeTazuna("kustomize"),
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)

	assert.Equal(t, "No changes detected.\n", buf.String())
}

// TestPlan_SkipGenesisSecret は GenesisSecret manifest がスキップされ、
// plan の対象外であることを縛る。GenesisSecret は always-sync 扱いのため
// 「事前にフィールド差分を見る」という plan の概念に当てはまらない。
func TestPlan_SkipGenesisSecret(t *testing.T) {
	t.Parallel()

	c := newPlanFakeClient(t, nil)
	logBuf := &bytes.Buffer{}
	logger := slog.New(slog.NewTextHandler(logBuf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	r := runner.NewTazunaRunner(logger, c, nil)

	tazuna := v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{
					Name: "genesis-secret-manifest",
					Type: v1.ManifestTypeGenesisSecret,
					Path: "testdata/include/secret.yaml",
				},
			},
		},
	}

	var buf bytes.Buffer
	_, err := r.Plan(context.Background(), tazuna,
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "No changes detected.")
	assert.NotContains(t, out, "Manifest: genesis-secret-manifest")
	assert.NotContains(t, out, "to be created")

	assert.Contains(t, logBuf.String(), "genesis-secret manifest is always-sync",
		"debug log noting GenesisSecret is skipped should be emitted")
}

// TestPlan_TagsFilter は --tags 指定時、タグに合致しない manifest が
// Build/live 比較の対象から外れ、その名前が出力に現れないことを縛る。
// apply/build/destroy と同様のフィルタが plan にも効くことを保証する。
func TestPlan_TagsFilter(t *testing.T) {
	t.Parallel()

	yaml := `apiVersion: apps/v1
kind: Deployment
metadata:
  name: nginx-deployment
  namespace: default
spec:
  replicas: 3
`
	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): &planBuildManager{buildOut: yaml},
	}

	c := newPlanFakeClient(t, nil)
	r := runner.NewTazunaRunner(discardLogger(), c, nil,
		runner.WithManagersOverride(managers),
		runner.WithTags([]string{"only-me"}))

	tazuna := v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{
					Name: "matched",
					Type: v1.ManifestTypeKustomize,
					Path: "testdata/ok/kustomize",
					Tags: []string{"only-me"},
				},
				{
					Name: "skipped",
					Type: v1.ManifestTypeKustomize,
					Path: "testdata/ok/kustomize",
					Tags: []string{"other"},
				},
			},
		},
	}

	var buf bytes.Buffer
	_, err := r.Plan(context.Background(), tazuna,
		filepath.Join(t.TempDir(), "tazuna.yaml"), &buf)
	require.NoError(t, err)

	out := buf.String()
	assert.Contains(t, out, "Manifest: matched")
	assert.NotContains(t, out, "Manifest: skipped")
}

// seedUnstructured は YAML をパースして unstructured で live に Create する。
// Build() 出力と同じ Unstructured 経路で揃えるため、テストの "完全一致" 条件を
// 作るのに使う。
func seedUnstructured(t *testing.T, c client.Client, yamlStr string) {
	t.Helper()
	objects, err := manifest.ConvertManifestsToObjects([]byte(yamlStr), "")
	require.NoError(t, err)
	ctx := context.Background()
	for _, obj := range objects {
		require.NoError(t, c.Create(ctx, obj))
	}
}
