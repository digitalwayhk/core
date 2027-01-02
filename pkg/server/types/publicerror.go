package types

import (
	"errors"
	"fmt"
)

type ErrorKind string

const (
	ErrorKindValidation      ErrorKind = "validation"
	ErrorKindUnauthenticated ErrorKind = "unauthenticated"
	ErrorKindForbidden       ErrorKind = "forbidden"
	ErrorKindNotFound        ErrorKind = "not_found"
	ErrorKindConflict        ErrorKind = "conflict"
	ErrorKindBusiness        ErrorKind = "business"
	ErrorKindRateLimited     ErrorKind = "rate_limited"
	ErrorKindPayloadTooLarge ErrorKind = "payload_too_large"
	ErrorKindUnavailable     ErrorKind = "unavailable"
	ErrorKindInternal        ErrorKind = "internal"
)

const (
	PublicCodeValidation                = 40001
	PublicCodeUnauthenticated           = 40100
	PublicCodeRefreshInvalid            = 40101
	PublicCodeRefreshRevoked            = 40102
	PublicCodeForbidden                 = 40300
	PublicCodeNotFound                  = 40400
	PublicCodeConflict                  = 40900
	PublicCodeBusiness                  = 42200
	PublicCodeRateLimited               = 42900
	PublicCodePayloadTooLarge           = 41300
	PublicCodeInternal                  = 50000
	PublicCodeUnavailable               = 50300
	PublicCodeAuthDependencyUnavailable = 50301
	// PublicCodeBackpressure 表示显式声明的瞬态背压 503 错误，默认豁免 REST 路由熔断。
	PublicCodeBackpressure = 50302
)

type PublicErrorContract struct {
	Kind          ErrorKind
	Code          int
	HTTPStatus    int
	Message       string
	BreakerExempt bool
}

type PublicError struct {
	contract PublicErrorContract
	cause    error
}

func NewPublicError(kind ErrorKind, code int, safeMessage string, cause error) *PublicError {
	contract := defaultPublicErrorContract(kind)
	if code != 0 {
		contract.Code = code
	}
	if safeMessage != "" {
		contract.Message = safeMessage
	}
	if kind == ErrorKindUnavailable && contract.Code == PublicCodeBackpressure {
		contract.BreakerExempt = true
	}
	return &PublicError{contract: contract, cause: cause}
}

// NewBackpressureError 构造显式瞬态背压 503 错误（PublicCodeBackpressure=50302），
// 在 REST routeBreakerMiddleware 中作为中性样本豁免触发路由熔断。
func NewBackpressureError(safeMessage string, cause error) *PublicError {
	return NewPublicError(ErrorKindUnavailable, PublicCodeBackpressure, safeMessage, cause)
}

// WithBreakerExempt 返回携带熔断豁免标记的副本，不修改原错误；
// 仅对 HTTP 503 错误生效，防止误将普通 500/4xx 豁免出熔断统计。
func (e *PublicError) WithBreakerExempt() *PublicError {
	if e == nil {
		return nil
	}
	cp := *e
	if cp.contract.HTTPStatus == 503 {
		cp.contract.BreakerExempt = true
	}
	return &cp
}

func (e *PublicError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.cause != nil {
		return fmt.Sprintf("%s: %v", e.contract.Kind, e.cause)
	}
	return string(e.contract.Kind)
}

func (e *PublicError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

func (e *PublicError) PublicErrorContract() PublicErrorContract {
	if e == nil {
		return defaultPublicErrorContract(ErrorKindInternal)
	}
	return e.contract
}

type publicErrorProvider interface {
	PublicErrorContract() PublicErrorContract
}

func ResolvePublicError(err error) PublicErrorContract {
	if err != nil {
		var provider publicErrorProvider
		if errors.As(err, &provider) {
			return provider.PublicErrorContract()
		}
	}
	return defaultPublicErrorContract(ErrorKindInternal)
}

func defaultPublicErrorContract(kind ErrorKind) PublicErrorContract {
	switch kind {
	case ErrorKindValidation:
		return PublicErrorContract{Kind: kind, Code: PublicCodeValidation, HTTPStatus: 400, Message: "invalid request"}
	case ErrorKindUnauthenticated:
		return PublicErrorContract{Kind: kind, Code: PublicCodeUnauthenticated, HTTPStatus: 401, Message: "authentication failed"}
	case ErrorKindForbidden:
		return PublicErrorContract{Kind: kind, Code: PublicCodeForbidden, HTTPStatus: 403, Message: "permission denied"}
	case ErrorKindNotFound:
		return PublicErrorContract{Kind: kind, Code: PublicCodeNotFound, HTTPStatus: 404, Message: "resource not found"}
	case ErrorKindConflict:
		return PublicErrorContract{Kind: kind, Code: PublicCodeConflict, HTTPStatus: 409, Message: "resource conflict"}
	case ErrorKindBusiness:
		return PublicErrorContract{Kind: kind, Code: PublicCodeBusiness, HTTPStatus: 422, Message: "business rule rejected"}
	case ErrorKindRateLimited:
		return PublicErrorContract{Kind: kind, Code: PublicCodeRateLimited, HTTPStatus: 429, Message: "rate limit exceeded"}
	case ErrorKindPayloadTooLarge:
		return PublicErrorContract{Kind: kind, Code: PublicCodePayloadTooLarge, HTTPStatus: 413, Message: "request entity too large"}
	case ErrorKindUnavailable:
		return PublicErrorContract{Kind: kind, Code: PublicCodeUnavailable, HTTPStatus: 503, Message: "service unavailable"}
	default:
		return PublicErrorContract{Kind: ErrorKindInternal, Code: PublicCodeInternal, HTTPStatus: 500, Message: "internal server error"}
	}
}
