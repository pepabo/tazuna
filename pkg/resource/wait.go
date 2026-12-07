package resource

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/cockroachdb/errors"
	"golang.org/x/sync/errgroup"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// defaultWaitTimeoutSeconds は WaitForReady のデフォルトタイムアウト秒数。
const defaultWaitTimeoutSeconds = 300

// readyPollInterval は WaitForReady が Ready をまだ満たさないリソースを確認し直す間隔。
const readyPollInterval = 2 * time.Second

// readyCheckConcurrency は WaitForReady が 1 ラウンドでライブを GET する並列数。
// read-only な GET なので並列にしても安全で、待つリソースの数に比例した待ち時間を減らせる。
const readyCheckConcurrency = 8

// WaitForReady は objects がすべて Ready になるまでポーリングして待機します。
// timeoutSeconds が 0 以下の場合はデフォルト (300 秒) を使います。
// helmfile の wait: true など、apply / sync の双方から利用されます。
//
// まだ Ready でないリソースを毎ラウンドまとめて (並列に) 確認し、最初の確認はすぐに行います。
// Ready にならないことが確定したリソース (Failed の Job など) があれば、タイムアウトを
// 待たずにエラーを返します。タイムアウトした場合は、Ready にならなかったリソースをすべて挙げます。
func WaitForReady(ctx context.Context, c client.Client, logger *slog.Logger, objects []client.Object, timeoutSeconds int) error {
	if timeoutSeconds <= 0 {
		timeoutSeconds = defaultWaitTimeoutSeconds
	}
	return waitForReady(ctx, c, logger, objects, time.Duration(timeoutSeconds)*time.Second, readyPollInterval)
}

func waitForReady(ctx context.Context, c client.Client, logger *slog.Logger, objects []client.Object, timeout, interval time.Duration) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	for _, obj := range objects {
		logger.InfoContext(ctx, "waiting for resource to be ready",
			slog.String("namespace", obj.GetNamespace()),
			slog.String("name", obj.GetName()),
			slog.String("kind", obj.GetObjectKind().GroupVersionKind().Kind))
	}

	remaining := objects
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		next, err := checkReadyRound(ctx, c, logger, remaining)
		if err != nil {
			return err
		}
		remaining = next
		if len(remaining) == 0 {
			return nil
		}

		select {
		case <-ctx.Done():
			names := make([]string, 0, len(remaining))
			for _, obj := range remaining {
				names = append(names, describeObject(obj))
			}
			return errors.Errorf("timeout waiting for %s to be ready", strings.Join(names, ", "))
		case <-ticker.C:
		}
	}
}

// checkReadyRound は objects のライブを並列に確認し、まだ Ready でないものを元の順で返す。
// Ready にならないことが確定したエラー (Failed の Job など) は、objects の順で最初のものを返す。
// タイムアウトで ctx が切れて確認できなかったものは、Ready でない扱いにする。
func checkReadyRound(ctx context.Context, c client.Client, logger *slog.Logger, objects []client.Object) ([]client.Object, error) {
	ready := make([]bool, len(objects))
	errs := make([]error, len(objects))

	// エラーでも他の確認を止めない (どのエラーを返すかを objects の順で決めるため) ので、
	// errgroup.WithContext は使わず、個々の結果を errs に集める。
	var g errgroup.Group
	g.SetLimit(readyCheckConcurrency)
	for i, obj := range objects {
		g.Go(func() error {
			ready[i], errs[i] = isResourceReady(ctx, c, logger, obj)
			return nil
		})
	}
	_ = g.Wait()

	next := make([]client.Object, 0, len(objects))
	for i, obj := range objects {
		if errs[i] != nil {
			if ctx.Err() != nil {
				next = append(next, obj)
				continue
			}
			return nil, errors.Wrapf(errs[i], "failed to wait for resource %s/%s", obj.GetNamespace(), obj.GetName())
		}
		if !ready[i] {
			next = append(next, obj)
			continue
		}
		logger.InfoContext(ctx, "resource is ready",
			slog.String("namespace", obj.GetNamespace()),
			slog.String("name", obj.GetName()),
			slog.String("kind", obj.GetObjectKind().GroupVersionKind().Kind))
	}
	return next, nil
}

// isResourceReady はリソースをライブ取得して Ready 状態かどうかを確認します。
func isResourceReady(ctx context.Context, c client.Client, logger *slog.Logger, obj client.Object) (bool, error) {
	gvk := obj.GetObjectKind().GroupVersionKind()
	key := client.ObjectKey{
		Namespace: obj.GetNamespace(),
		Name:      obj.GetName(),
	}

	current := &unstructured.Unstructured{}
	current.SetGroupVersionKind(gvk)
	if err := c.Get(ctx, key, current); err != nil {
		if client.IgnoreNotFound(err) == nil {
			// wait は apply の後に動くため、Job が NotFound になるのは
			// ttlSecondsAfterFinished により完了後に削除されたケースとみなす。
			if gvk.GroupKind() == jobGK {
				logger.DebugContext(ctx, "job not found; assuming it was deleted after completion (ttlSecondsAfterFinished)",
					slog.String("namespace", obj.GetNamespace()),
					slog.String("name", obj.GetName()))
				return true, nil
			}
			// リソースがまだ存在しない場合は ready ではない
			return false, nil
		}
		return false, errors.WithStack(err)
	}

	return IsReady(current)
}
