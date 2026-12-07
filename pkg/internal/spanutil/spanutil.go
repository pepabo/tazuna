// Package spanutil は OpenTelemetry の span を扱う小さなヘルパを集める。
// pkg/runner / pkg/manager / pkg/manager/oras から共通に使うため、otel 以外に
// 依存しない独立したパッケージに置いている (循環依存を避ける)。
package spanutil

import (
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
)

// RecordError は err を span に記録し、span の status を Error にする。
// err == nil は no-op で、defer の最後で呼んでも安全に動作する。
func RecordError(span trace.Span, err error) {
	if err == nil {
		return
	}
	span.RecordError(err)
	span.SetStatus(codes.Error, err.Error())
}
