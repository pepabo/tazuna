package state

import (
	"context"
	"io"
	"log/slog"

	"github.com/cockroachdb/errors"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// EnsureNamespace はtazuna namespaceが存在することを保証する。
// 存在しない場合は新規作成し、既に存在する場合は何もしない。
// 並列applyでは複数goroutineが同時にここへ到達するため、Createの
// AlreadyExistsはレースの敗者として成功扱いにする。
// logger が nil の場合はログを捨てる。
func EnsureNamespace(ctx context.Context, c client.Client, logger *slog.Logger) error {
	logger = orDiscard(logger)
	ns := &corev1.Namespace{}
	err := c.Get(ctx, client.ObjectKey{Name: TazunaNamespace}, ns)
	if err == nil {
		logger.DebugContext(ctx, "namespace already exists", "namespace", TazunaNamespace)
		return nil
	}

	if !apierrors.IsNotFound(err) {
		return errors.Wrapf(err, "failed to get namespace %s", TazunaNamespace)
	}

	ns = &corev1.Namespace{
		ObjectMeta: metav1.ObjectMeta{
			Name: TazunaNamespace,
		},
	}
	if err := c.Create(ctx, ns); err != nil {
		if apierrors.IsAlreadyExists(err) {
			logger.DebugContext(ctx, "namespace was created concurrently", "namespace", TazunaNamespace)
			return nil
		}
		return errors.Wrapf(err, "failed to create namespace %s", TazunaNamespace)
	}

	logger.InfoContext(ctx, "created namespace", "namespace", TazunaNamespace)
	return nil
}

// orDiscard は logger が nil ならログを捨てる logger を返す。
func orDiscard(logger *slog.Logger) *slog.Logger {
	if logger == nil {
		return slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	return logger
}
