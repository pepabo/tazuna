package cliutil_test

import (
	"bytes"
	"context"
	"io"
	"net"
	"testing"
	"time"

	"github.com/pepabo/tazuna/cmd/internal/cliutil"
	"go.opentelemetry.io/otel/trace/noop"
)

// TestSetupTracer_EmptyEndpoint は --otlp-endpoint 未指定 (= 空文字) のときに
// noop TracerProvider が返り、shutdown が安全に呼べることを確認します。
func TestSetupTracer_EmptyEndpoint(t *testing.T) {
	t.Parallel()

	tp, shutdown, err := cliutil.SetupTracer(context.Background(), "", true)
	if err != nil {
		t.Fatalf("SetupTracer returned error: %v", err)
	}
	if tp == nil {
		t.Fatal("SetupTracer returned nil TracerProvider")
	}
	// noop provider と同じ実装が返ることを検証する。SDK TracerProvider が返って
	// しまうと CLI のデフォルト動作で OTLP 接続を試みてしまうため重要。
	if _, ok := tp.(noop.TracerProvider); !ok {
		t.Errorf("SetupTracer with empty endpoint returned %T, want noop.TracerProvider", tp)
	}
	if shutdown == nil {
		t.Fatal("SetupTracer returned nil shutdown func")
	}
	if err := shutdown(context.Background()); err != nil {
		t.Errorf("noop shutdown returned error: %v", err)
	}
}

// TestSetupTracer_NoopTracerUsable は返された TracerProvider から Tracer/Span を
// 取得しても panic しないこと、Span 操作が no-op として完結することを確認します。
func TestSetupTracer_NoopTracerUsable(t *testing.T) {
	t.Parallel()

	tp, shutdown, err := cliutil.SetupTracer(context.Background(), "", false)
	if err != nil {
		t.Fatalf("SetupTracer returned error: %v", err)
	}
	defer func() {
		if err := shutdown(context.Background()); err != nil {
			t.Errorf("shutdown returned error: %v", err)
		}
	}()

	tracer := tp.Tracer("tazuna-test")
	_, span := tracer.Start(context.Background(), "test-span")
	span.End()
}

// firstBytesFromExporter は 127.0.0.1 で待ち受け、OTLP exporter が span を送ろうとして
// 張った接続の先頭 n バイトを返します。collector としては応答しないので export
// 自体は失敗するが、ここで見たいのは exporter が最初に送るバイト列 (TLS か平文か) だけ。
func firstBytesFromExporter(t *testing.T, insecure bool, n int) []byte {
	t.Helper()

	// 実行環境の OTEL_EXPORTER_OTLP_* が exporter の設定に混ざらないようにする。
	for _, k := range []string{
		"OTEL_EXPORTER_OTLP_INSECURE",
		"OTEL_EXPORTER_OTLP_TRACES_INSECURE",
		"OTEL_EXPORTER_OTLP_ENDPOINT",
		"OTEL_EXPORTER_OTLP_TRACES_ENDPOINT",
		"OTEL_EXPORTER_OTLP_CERTIFICATE",
		"OTEL_EXPORTER_OTLP_TRACES_CERTIFICATE",
	} {
		t.Setenv(k, "")
	}

	var lc net.ListenConfig
	ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	got := make(chan []byte, 1)
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			got <- nil
			return
		}
		defer conn.Close()
		_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, n)
		if _, err := io.ReadFull(conn, buf); err != nil {
			got <- nil
			return
		}
		got <- buf
	}()

	tp, shutdown, err := cliutil.SetupTracer(context.Background(), ln.Addr().String(), insecure)
	if err != nil {
		t.Fatalf("SetupTracer returned error: %v", err)
	}
	_, span := tp.Tracer("tazuna-test").Start(context.Background(), "test-span")
	span.End()

	// shutdown で span が flush され、そこで初めて接続が張られる。collector が
	// 応答しないので shutdown はエラーになるが、ここでは無視する。
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = shutdown(shutdownCtx)

	select {
	case b := <-got:
		if b == nil {
			t.Fatal("failed to read the first bytes sent by the OTLP exporter")
		}
		return b
	case <-time.After(10 * time.Second):
		t.Fatal("OTLP exporter did not connect to the listener")
		return nil
	}
}

// TestSetupTracer_DefaultsToTLS は insecure=false (--otlp-insecure のデフォルト) の
// とき、exporter が TLS で接続することを確認します。先頭が TLS の handshake
// レコード (content type 0x16, version 0x03xx) なら TLS の ClientHello。
func TestSetupTracer_DefaultsToTLS(t *testing.T) {
	b := firstBytesFromExporter(t, false, 2)
	if b[0] != 0x16 || b[1] != 0x03 {
		t.Errorf("first bytes = %#v, want a TLS handshake record (0x16 0x03)", b)
	}
}

// TestSetupTracer_InsecureUsesPlaintext は insecure=true (--otlp-insecure) のとき、
// exporter が平文の HTTP/2 (gRPC) で接続することを確認します。
func TestSetupTracer_InsecureUsesPlaintext(t *testing.T) {
	preface := []byte("PRI * HTTP/2.0")
	b := firstBytesFromExporter(t, true, len(preface))
	if !bytes.Equal(b, preface) {
		t.Errorf("first bytes = %q, want the HTTP/2 client preface %q", b, preface)
	}
}
