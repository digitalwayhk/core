// 本文件实现 Core 自有的 REST 路由级熔断中间件 routeBreakerMiddleware，
// 接管 go-zero 默认 BreakerHandler，并在保持既有 Middlewares.Breaker 配置语义的同时，
// 对显式声明的瞬态背压 503 响应作为中性样本豁免触发熔断。
package rest

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"

	"github.com/digitalwayhk/core/pkg/server/router"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/zeromicro/go-zero/core/breaker"
	"github.com/zeromicro/go-zero/core/logx"
	zerorest "github.com/zeromicro/go-zero/rest"
)

const routeBreakerSeparator = "://"

// configureRESTBreaker 复制 REST 配置并关闭 go-zero 原生 BreakerHandler，
// 返回调用方原本的 Middlewares.Breaker 开关状态（默认 true），由 Core routeBreakerMiddleware 接管。
func configureRESTBreaker(conf zerorest.RestConf) (configured zerorest.RestConf, enabled bool) {
	configured = conf
	enabled = configured.Middlewares.Breaker
	configured.Middlewares.Breaker = false
	return configured, enabled
}

type breakerExemptSetter interface {
	MarkBreakerExempt()
}

type responseWriterUnwrapper interface {
	Unwrap() http.ResponseWriter
}

func markBreakerExemptIfApplicable(w http.ResponseWriter, contract types.PublicErrorContract) {
	if contract.HTTPStatus == http.StatusServiceUnavailable && contract.BreakerExempt {
		markResponseBreakerExempt(w)
	}
}

func markResponseBreakerExempt(w http.ResponseWriter) {
	for w != nil {
		if setter, ok := w.(breakerExemptSetter); ok {
			setter.MarkBreakerExempt()
			return
		}
		unwrapper, ok := w.(responseWriterUnwrapper)
		if !ok {
			return
		}
		w = unwrapper.Unwrap()
	}
}

type routeBreakerOutcome int

const (
	breakerOutcomeAccept routeBreakerOutcome = iota
	breakerOutcomeExempt
	breakerOutcomeReject
)

func classifyRouteBreakerOutcome(statusCode int, breakerExempt bool) routeBreakerOutcome {
	if statusCode < http.StatusInternalServerError {
		return breakerOutcomeAccept
	}
	if statusCode == http.StatusServiceUnavailable && breakerExempt {
		return breakerOutcomeExempt
	}
	return breakerOutcomeReject
}

func routeBreakerMiddleware(sc *router.ServiceContext, service, method, route string, next http.Handler) http.Handler {
	brk := breaker.NewBreaker(breaker.WithName(strings.Join([]string{method, route}, routeBreakerSeparator)))
	return routeBreakerMiddlewareWithBreaker(sc, brk, service, method, route, next)
}

func routeBreakerMiddlewareWithBreaker(
	sc *router.ServiceContext,
	brk breaker.Breaker,
	service, method, route string,
	next http.Handler,
) http.Handler {
	if next == nil {
		next = http.NotFoundHandler()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		promise, err := brk.Allow()
		if err != nil {
			logx.WithContext(r.Context()).Errorw("http_route_breaker_dropped",
				logx.Field("service", service),
				logx.Field("method", method),
				logx.Field("route", route),
			)
			writeServicePublicError(w, r, sc, types.NewPublicError(types.ErrorKindUnavailable, types.PublicCodeUnavailable, "", nil))
			return
		}

		cw := &breakerResponseWriter{
			ResponseWriter: w,
			code:           http.StatusOK,
		}
		panicked := true
		defer func() {
			if panicked {
				promise.Reject("panic")
				return
			}
			switch classifyRouteBreakerOutcome(cw.code, cw.breakerExempt) {
			case breakerOutcomeAccept:
				promise.Accept()
			case breakerOutcomeExempt:
				// 显式瞬态背压 503 作为中性样本：既不计入失败触发熔断，也不伪造成功掩盖同窗口真实 5xx。
			default:
				promise.Reject(fmt.Sprintf("%d %s", cw.code, http.StatusText(cw.code)))
			}
		}()

		next.ServeHTTP(cw, r)
		panicked = false
	})
}

type breakerResponseWriter struct {
	http.ResponseWriter
	code          int
	headerWritten bool
	breakerExempt bool
}

func (w *breakerResponseWriter) MarkBreakerExempt() {
	w.breakerExempt = true
}

func (w *breakerResponseWriter) markHeader(code int) {
	if w.headerWritten || (code >= 100 && code < 200 && code != http.StatusSwitchingProtocols) {
		return
	}
	w.code = code
	w.headerWritten = true
}

func (w *breakerResponseWriter) WriteHeader(code int) {
	w.markHeader(code)
	w.ResponseWriter.WriteHeader(code)
}

func (w *breakerResponseWriter) Write(data []byte) (int, error) {
	w.markHeader(http.StatusOK)
	return w.ResponseWriter.Write(data)
}

func (w *breakerResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *breakerResponseWriter) Flush() {
	if flusher, ok := w.ResponseWriter.(http.Flusher); ok {
		flusher.Flush()
	}
}

func (w *breakerResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if hijacker, ok := w.ResponseWriter.(http.Hijacker); ok {
		conn, buf, err := hijacker.Hijack()
		if err == nil {
			w.markHeader(http.StatusSwitchingProtocols)
		}
		return conn, buf, err
	}
	return nil, nil, http.ErrNotSupported
}

func (w *breakerResponseWriter) ReadFrom(source io.Reader) (int64, error) {
	if rf, ok := w.ResponseWriter.(io.ReaderFrom); ok {
		w.markHeader(http.StatusOK)
		return rf.ReadFrom(source)
	}
	w.markHeader(http.StatusOK)
	return io.Copy(w.ResponseWriter, source)
}
