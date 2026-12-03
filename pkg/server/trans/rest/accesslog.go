// 本文件为正式 REST 服务提供不读取请求 Header、查询参数和 Body 的安全结构化访问日志。
package rest

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/digitalwayhk/core/pkg/server/observability"
	"github.com/zeromicro/go-zero/core/logx"
	zerorest "github.com/zeromicro/go-zero/rest"
)

func httpAccessLogErrorsOnly() bool {
	return strings.EqualFold(strings.TrimSpace(os.Getenv("CORE_HTTP_ACCESS_LOG_ERRORS_ONLY")), "true")
}

// secureRESTLogConfiguration 复制 REST 配置并关闭会在 500 响应时 dump 请求的 go-zero 原生日志。
// 返回值 enabled 表示调用方原本启用了访问日志，应改挂 safeHTTPAccessLog。
func secureRESTLogConfiguration(conf zerorest.RestConf) (secured zerorest.RestConf, enabled bool) {
	secured = conf
	enabled = secured.Middlewares.Log
	secured.Middlewares.Log = false
	return secured, enabled
}

// safeHTTPAccessLog 只记录服务、方法、静态路由、状态码、耗时和响应大小。
func safeHTTPAccessLog(service string, next http.Handler) http.Handler {
	if next == nil {
		next = http.NotFoundHandler()
	}
	errorsOnly := httpAccessLogErrorsOnly()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metrics := captureSafeHTTPMetrics(next, w, r)
		if errorsOnly && metrics.code < http.StatusBadRequest {
			return
		}
		fields := []logx.LogField{
			logx.Field("service", service),
			logx.Field("method", r.Method),
			logx.Field("route", r.URL.Path),
			logx.Field("status", metrics.code),
			logx.Field("duration_ms", metrics.duration.Milliseconds()),
			logx.Field("response_bytes", metrics.written),
		}
		logger := logx.WithContext(r.Context())
		if metrics.code >= http.StatusInternalServerError {
			logger.Errorw("http_request_failed", fields...)
			return
		}
		logger.Infow("http_request_completed", fields...)
	})
}

// runtimeHTTPMetrics 使用逻辑服务名和已注册路由记录 Core 入站 HTTP 指标。
func runtimeHTTPMetrics(service, route string, next http.Handler) http.Handler {
	if next == nil {
		next = http.NotFoundHandler()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metrics := captureSafeHTTPMetrics(next, w, r)
		observability.RecordInboundRequest(
			service,
			route,
			"http",
			observability.ClassifyHTTPStatus(metrics.code),
			metrics.duration,
		)
	})
}

type safeHTTPMetrics struct {
	code     int
	duration time.Duration
	written  int64
}

type safeResponseMetricsWriter struct {
	http.ResponseWriter
	code          int
	written       int64
	headerWritten bool
}

func (w *safeResponseMetricsWriter) markHeader(code int) {
	if w.headerWritten || (code >= 100 && code < 200 && code != http.StatusSwitchingProtocols) {
		return
	}
	w.code = code
	w.headerWritten = true
}

func (w *safeResponseMetricsWriter) WriteHeader(code int) {
	w.ResponseWriter.WriteHeader(code)
	w.markHeader(code)
}

func (w *safeResponseMetricsWriter) Write(data []byte) (int, error) {
	n, err := w.ResponseWriter.Write(data)
	w.markHeader(http.StatusOK)
	w.written += int64(n)
	return n, err
}

func (w *safeResponseMetricsWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *safeResponseMetricsWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *safeResponseMetricsWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hijacker, ok := w.ResponseWriter.(http.Hijacker); ok {
		conn, buf, err := hijacker.Hijack()
		if err == nil {
			w.markHeader(http.StatusSwitchingProtocols)
		}
		return conn, buf, err
	}
	return nil, nil, http.ErrNotSupported
}

func (w *safeResponseMetricsWriter) ReadFrom(source io.Reader) (int64, error) {
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		n, err := rf.ReadFrom(source)
		w.markHeader(http.StatusOK)
		w.written += n
		return n, err
	}
	n, err := io.Copy(w.ResponseWriter, source)
	w.markHeader(http.StatusOK)
	w.written += n
	return n, err
}

// captureSafeHTTPMetrics 使用零反射包装保留底层 ResponseWriter 的可选接口，并把成功 Hijack 视为协议切换。
func captureSafeHTTPMetrics(next http.Handler, w http.ResponseWriter, r *http.Request) safeHTTPMetrics {
	started := time.Now()
	wrapped := &safeResponseMetricsWriter{
		ResponseWriter: w,
		code:           http.StatusOK,
	}
	next.ServeHTTP(wrapped, r)
	return safeHTTPMetrics{
		code:     wrapped.code,
		duration: time.Since(started),
		written:  wrapped.written,
	}
}
