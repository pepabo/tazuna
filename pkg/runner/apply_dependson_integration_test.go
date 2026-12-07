//go:build integration

package runner

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	v1 "github.com/pepabo/tazuna/api/v1"
	"github.com/pepabo/tazuna/pkg/manager"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// fakeDAGManager は依存解決と並列実行の挙動を検証するための manager 実装。
// Apply() の開始時刻と完了順を観測できるようフックを公開する。
type fakeDAGManager struct {
	// onApply は manifest 名を引数に取り、Apply() 開始直後に呼ばれる。
	// nil ならば何もしない。
	onApply func(name string) error
	// sleep を指定するとその時間だけ Apply() がブロックする。
	// 同一層で並列実行されることを timing で観測するために使う。
	// ctx が cancel されたら待たずに ctx.Err() を返す。
	sleep time.Duration
}

func (f *fakeDAGManager) Apply(ctx context.Context, logger *slog.Logger, m v1.Manifest) ([]client.Object, error) {
	if f.sleep > 0 {
		select {
		case <-time.After(f.sleep):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if f.onApply != nil {
		return nil, f.onApply(m.Name)
	}
	return nil, nil
}

func (f *fakeDAGManager) DestroyTargets(_ context.Context, _ *slog.Logger, _ v1.Manifest) ([]client.Object, error) {
	return nil, nil
}

func (f *fakeDAGManager) Build(_ context.Context, _ *slog.Logger, _ v1.Manifest) (string, error) {
	return "", nil
}

func (f *fakeDAGManager) Render(_ context.Context, _ *slog.Logger, _ v1.Manifest) ([]client.Object, error) {
	// --sync では Render() が呼ばれるが、0 オブジェクトなら state は空エントリで
	// 保存される (副作用なし)。
	return nil, nil
}

func discardLoggerForDAG() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{}))
}

// TestApply_DependsOn_OrderRespected は 3 階層のチェーンを逆順に宣言した状態で
// apply しても dependsOn が定義する順序 (a -> b -> c) で適用されることを検証する。
// 各 Apply() 呼び出し時に atomic counter を進めて記録する。
func TestApply_DependsOn_OrderRespected(t *testing.T) {
	t.Parallel()

	var counter int32
	order := make(map[string]int32, 3)
	var mu sync.Mutex

	record := func(name string) error {
		v := atomic.AddInt32(&counter, 1)
		mu.Lock()
		order[name] = v
		mu.Unlock()
		return nil
	}

	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): &fakeDAGManager{onApply: record},
	}

	c := fake.NewClientBuilder().Build()
	r := NewTazunaRunner(discardLoggerForDAG(), c, nil, WithManagersOverride(managers))

	// 宣言順は逆 (c, b, a) だが dependsOn により a -> b -> c の順で適用されるはず。
	tazuna := v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{Name: "c", Type: v1.ManifestTypeKustomize, DependsOn: []string{"b"}},
				{Name: "b", Type: v1.ManifestTypeKustomize, DependsOn: []string{"a"}},
				{Name: "a", Type: v1.ManifestTypeKustomize},
			},
		},
	}

	require.NoError(t, r.ApplyToCluster(context.Background(), tazuna))

	assert.Equal(t, int32(1), order["a"], "a must apply first")
	assert.Equal(t, int32(2), order["b"], "b must apply second")
	assert.Equal(t, int32(3), order["c"], "c must apply third")
}

// TestApply_DependsOn_ParallelInLayer は同一層に属する 2 マニフェストが
// 同時に走り始めることを timing で検証する。各 Apply() は 200ms sleep するため、
// 直列実行なら 400ms 以上かかる。並列なら 200ms ちょっとで完了する。
func TestApply_DependsOn_ParallelInLayer(t *testing.T) {
	t.Parallel()

	const sleepPerApply = 200 * time.Millisecond

	var startTimes sync.Map // name -> time.Time
	record := func(name string) error {
		startTimes.Store(name, time.Now())
		return nil
	}

	// 開始時刻を sleep 前に観測したいので、専用の fakeDAGManagerStartObs を使う。
	mgr := &fakeDAGManagerStartObs{sleep: sleepPerApply, onStart: record}

	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): mgr,
	}

	c := fake.NewClientBuilder().Build()
	r := NewTazunaRunner(discardLoggerForDAG(), c, nil, WithManagersOverride(managers))

	// b と c は a に依存。a 完了後に b と c が同一層で並列に走るはず。
	tazuna := v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{Name: "a", Type: v1.ManifestTypeKustomize},
				{Name: "b", Type: v1.ManifestTypeKustomize, DependsOn: []string{"a"}},
				{Name: "c", Type: v1.ManifestTypeKustomize, DependsOn: []string{"a"}},
			},
		},
	}

	start := time.Now()
	require.NoError(t, r.ApplyToCluster(context.Background(), tazuna))
	elapsed := time.Since(start)

	// 直列実行なら 3 * 200ms = 600ms 以上だが、a の後で b, c が並列なら
	// 概ね 400ms 強で完了する。直列では下回れない 600ms を上限にする
	// (-race でパッケージ全体を流すと 550ms では揺れるため)。
	assert.Less(t, elapsed, 3*sleepPerApply,
		"layer 1 (b, c) must run in parallel; observed elapsed %v", elapsed)

	bStart, ok := startTimes.Load("b")
	require.True(t, ok)
	cStart, ok := startTimes.Load("c")
	require.True(t, ok)

	// b と c の開始時刻差が小さい (= 同時に走り始めた) ことを確認する。
	diff := bStart.(time.Time).Sub(cStart.(time.Time))
	if diff < 0 {
		diff = -diff
	}
	assert.Less(t, diff, 100*time.Millisecond,
		"b and c in the same layer must start nearly simultaneously; diff=%v", diff)
}

// fakeDAGManagerStartObs は Apply 開始時刻を観測するための manager。
// onStart が sleep の前に呼ばれる点が fakeDAGManager との違い。
type fakeDAGManagerStartObs struct {
	sleep   time.Duration
	onStart func(name string) error
}

func (f *fakeDAGManagerStartObs) Apply(_ context.Context, _ *slog.Logger, m v1.Manifest) ([]client.Object, error) {
	if f.onStart != nil {
		if err := f.onStart(m.Name); err != nil {
			return nil, err
		}
	}
	if f.sleep > 0 {
		time.Sleep(f.sleep)
	}
	return nil, nil
}

func (f *fakeDAGManagerStartObs) DestroyTargets(_ context.Context, _ *slog.Logger, _ v1.Manifest) ([]client.Object, error) {
	return nil, nil
}

func (f *fakeDAGManagerStartObs) Build(_ context.Context, _ *slog.Logger, _ v1.Manifest) (string, error) {
	return "", nil
}

func (f *fakeDAGManagerStartObs) Render(_ context.Context, _ *slog.Logger, _ v1.Manifest) ([]client.Object, error) {
	return nil, nil
}

// TestApply_DependsOn_LayerFailureStopsNextLayer は層 N のマニフェスト適用で
// エラーが発生したとき、層 N+1 に属するマニフェストは適用されないことを縛る。
func TestApply_DependsOn_LayerFailureStopsNextLayer(t *testing.T) {
	t.Parallel()

	var aApplied, bApplied, cApplied atomic.Bool

	failingManager := &fakeDAGManager{
		onApply: func(name string) error {
			switch name {
			case "a":
				aApplied.Store(true)
				return nil
			case "b":
				bApplied.Store(true)
				return errors.New("simulated failure in layer 1")
			case "c":
				cApplied.Store(true)
				return nil
			}
			return nil
		},
	}

	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): failingManager,
	}

	c := fake.NewClientBuilder().Build()
	r := NewTazunaRunner(discardLoggerForDAG(), c, nil, WithManagersOverride(managers))

	// 層 0: a, 層 1: b (これがエラー), 層 2: c
	tazuna := v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{Name: "a", Type: v1.ManifestTypeKustomize},
				{Name: "b", Type: v1.ManifestTypeKustomize, DependsOn: []string{"a"}},
				{Name: "c", Type: v1.ManifestTypeKustomize, DependsOn: []string{"b"}},
			},
		},
	}

	err := r.ApplyToCluster(context.Background(), tazuna)
	require.Error(t, err, "ApplyToCluster must propagate layer failure")
	assert.Contains(t, err.Error(), "layer 1 apply failed")

	assert.True(t, aApplied.Load(), "layer 0 (a) must have been applied")
	assert.True(t, bApplied.Load(), "layer 1 (b) must have been attempted")
	assert.False(t, cApplied.Load(), "layer 2 (c) must NOT be applied after layer 1 failure")
}

// fakeCtxManager は manifest 名ごとに Apply() の中身を差し替えられる manager。
// ctx を受け取れるので、cancel の伝搬を観測できる。
type fakeCtxManager struct {
	apply func(ctx context.Context, name string) error
}

func (f *fakeCtxManager) Apply(ctx context.Context, _ *slog.Logger, m v1.Manifest) ([]client.Object, error) {
	return nil, f.apply(ctx, m.Name)
}

func (f *fakeCtxManager) DestroyTargets(_ context.Context, _ *slog.Logger, _ v1.Manifest) ([]client.Object, error) {
	return nil, nil
}

func (f *fakeCtxManager) Build(_ context.Context, _ *slog.Logger, _ v1.Manifest) (string, error) {
	return "", nil
}

func (f *fakeCtxManager) Render(_ context.Context, _ *slog.Logger, _ v1.Manifest) ([]client.Object, error) {
	return nil, nil
}

// TestApply_Parallelism_LimitsConcurrency は同一層の manifest が Parallelism 件までしか
// 同時に適用されないことを縛る。
func TestApply_Parallelism_LimitsConcurrency(t *testing.T) {
	t.Parallel()

	const limit = 2
	var running, maxRunning, applied atomic.Int32
	mgr := &fakeCtxManager{apply: func(_ context.Context, _ string) error {
		n := running.Add(1)
		defer running.Add(-1)
		for {
			cur := maxRunning.Load()
			if n <= cur || maxRunning.CompareAndSwap(cur, n) {
				break
			}
		}
		time.Sleep(50 * time.Millisecond)
		applied.Add(1)
		return nil
	}}

	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): mgr,
	}
	c := fake.NewClientBuilder().Build()
	r := NewTazunaRunner(discardLoggerForDAG(), c, nil,
		WithManagersOverride(managers),
		WithApplyOptions(ApplyOptions{Parallelism: limit}))

	// dependsOn を 1 つでも使うと DAG モードになり、依存の無い manifest は同じ層に入る。
	tazuna := v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{Name: "root", Type: v1.ManifestTypeKustomize},
				{Name: "a", Type: v1.ManifestTypeKustomize, DependsOn: []string{"root"}},
				{Name: "b", Type: v1.ManifestTypeKustomize, DependsOn: []string{"root"}},
				{Name: "c", Type: v1.ManifestTypeKustomize, DependsOn: []string{"root"}},
				{Name: "d", Type: v1.ManifestTypeKustomize, DependsOn: []string{"root"}},
				{Name: "e", Type: v1.ManifestTypeKustomize, DependsOn: []string{"root"}},
				{Name: "f", Type: v1.ManifestTypeKustomize, DependsOn: []string{"root"}},
			},
		},
	}

	require.NoError(t, r.ApplyToCluster(context.Background(), tazuna))
	assert.Equal(t, int32(7), applied.Load(), "all manifests must be applied")
	assert.Equal(t, int32(limit), maxRunning.Load(),
		"concurrency within a layer must reach but not exceed the parallelism limit")
}

// TestApply_LayerFailureCancelsSiblings は同一層の manifest が失敗したとき、
// 同じ層で実行中の manifest が cancel され、失敗した manifest のエラーが返ることを縛る。
func TestApply_LayerFailureCancelsSiblings(t *testing.T) {
	t.Parallel()

	const longWait = 10 * time.Second
	errBoom := errors.New("simulated failure of a")
	slowStarted := make(chan struct{})
	var slowCanceled atomic.Bool

	mgr := &fakeCtxManager{apply: func(ctx context.Context, name string) error {
		switch name {
		case "fail":
			// slow が走り始めてから失敗させ、実行中の manifest への cancel を確かめる。
			select {
			case <-slowStarted:
			case <-time.After(longWait):
			}
			return errBoom
		case "slow":
			close(slowStarted)
			select {
			case <-time.After(longWait):
				return nil
			case <-ctx.Done():
				slowCanceled.Store(true)
				return ctx.Err()
			}
		}
		return nil
	}}

	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): mgr,
	}
	c := fake.NewClientBuilder().Build()
	r := NewTazunaRunner(discardLoggerForDAG(), c, nil, WithManagersOverride(managers))

	tazuna := v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{Name: "fail", Type: v1.ManifestTypeKustomize},
				{Name: "slow", Type: v1.ManifestTypeKustomize},
				{Name: "after", Type: v1.ManifestTypeKustomize, DependsOn: []string{"fail", "slow"}},
			},
		},
	}

	start := time.Now()
	err := r.ApplyToCluster(context.Background(), tazuna)
	elapsed := time.Since(start)

	require.Error(t, err)
	assert.ErrorIs(t, err, errBoom, "the error of the failed manifest must be returned")
	assert.NotErrorIs(t, err, context.Canceled, "errors of canceled siblings must not be reported")
	assert.Contains(t, err.Error(), "layer 0 apply failed")
	assert.True(t, slowCanceled.Load(), "the running sibling must observe cancellation")
	assert.Less(t, elapsed, longWait/2, "apply must not wait for the canceled sibling; elapsed %v", elapsed)
}

// TestApply_DependsOn_TagExcludedDependencyFails は --tags で依存先が除外され
// 依存元だけが選ばれた場合に、どの manifest も適用せずエラーになることを縛る。
func TestApply_DependsOn_TagExcludedDependencyFails(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var applied []string
	recorder := &fakeDAGManager{
		onApply: func(name string) error {
			mu.Lock()
			defer mu.Unlock()
			applied = append(applied, name)
			return nil
		},
	}
	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): recorder,
	}

	c := fake.NewClientBuilder().Build()
	r := NewTazunaRunner(discardLoggerForDAG(), c, nil,
		WithManagersOverride(managers), WithTags([]string{"app"}))

	tazuna := v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{Name: "other", Type: v1.ManifestTypeKustomize, Tags: []string{"app"}},
				{Name: "a", Type: v1.ManifestTypeKustomize, Tags: []string{"infra"}},
				{Name: "b", Type: v1.ManifestTypeKustomize, Tags: []string{"app"}, DependsOn: []string{"a"}},
			},
		},
	}

	err := r.ApplyToCluster(context.Background(), tazuna)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `"b" depends on "a"`)

	mu.Lock()
	defer mu.Unlock()
	assert.Empty(t, applied, "no manifest must be applied when a dependency is excluded by tags")
}

// TestApply_DependsOn_TagIncludesDependency は依存先のタグも --tags に含めれば
// 従来どおり依存順に適用されることを縛る。
func TestApply_DependsOn_TagIncludesDependency(t *testing.T) {
	t.Parallel()

	var mu sync.Mutex
	var applied []string
	recorder := &fakeDAGManager{
		onApply: func(name string) error {
			mu.Lock()
			defer mu.Unlock()
			applied = append(applied, name)
			return nil
		},
	}
	managers := map[string]manager.Manager{
		string(v1.ManifestTypeKustomize): recorder,
	}

	c := fake.NewClientBuilder().Build()
	r := NewTazunaRunner(discardLoggerForDAG(), c, nil,
		WithManagersOverride(managers), WithTags([]string{"app", "infra"}))

	tazuna := v1.Tazuna{
		Spec: v1.TazunaSpec{
			Manifests: []v1.Manifest{
				{Name: "b", Type: v1.ManifestTypeKustomize, Tags: []string{"app"}, DependsOn: []string{"a"}},
				{Name: "a", Type: v1.ManifestTypeKustomize, Tags: []string{"infra"}},
				{Name: "skipped", Type: v1.ManifestTypeKustomize, Tags: []string{"batch"}},
			},
		},
	}

	require.NoError(t, r.ApplyToCluster(context.Background(), tazuna))

	mu.Lock()
	defer mu.Unlock()
	assert.Equal(t, []string{"a", "b"}, applied)
}
