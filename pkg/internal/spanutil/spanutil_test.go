package spanutil_test

import (
	"context"
	"testing"

	"github.com/cockroachdb/errors"
	"github.com/pepabo/tazuna/pkg/internal/spanutil"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func recordOne(t *testing.T, err error) sdktrace.ReadOnlySpan {
	t.Helper()
	recorder := tracetest.NewSpanRecorder()
	tp := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	_, span := tp.Tracer("test").Start(context.Background(), "op")
	spanutil.RecordError(span, err)
	span.End()
	ended := recorder.Ended()
	require.Len(t, ended, 1)
	return ended[0]
}

func TestRecordError_SetsErrorStatusAndEvent(t *testing.T) {
	span := recordOne(t, errors.New("boom"))
	require.Equal(t, codes.Error, span.Status().Code)
	require.Equal(t, "boom", span.Status().Description)
	require.Len(t, span.Events(), 1)
	require.Equal(t, "exception", span.Events()[0].Name)
}

func TestRecordError_NilIsNoop(t *testing.T) {
	span := recordOne(t, nil)
	require.Equal(t, codes.Unset, span.Status().Code)
	require.Empty(t, span.Events())
}
