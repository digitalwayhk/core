package router

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
)

func TestResponseGetErrorDoesNotMutatePublicFields(t *testing.T) {
	err := types.NewTypeError("orders", "/api/orders/create", "validation", "database password=private", 700)
	response := &Response{
		err:          err,
		ErrorCode:    700,
		ErrorMessage: "invalid request",
	}

	require.ErrorIs(t, response.GetError(), err)
	require.Equal(t, 700, response.ErrorCode)
	require.Equal(t, "invalid request", response.ErrorMessage)
}

func TestNewResponseIsSafeBeforeRESTSerialization(t *testing.T) {
	err := types.NewTypeError("orders", "/api/orders/create", "validation", "database password=private", 700)
	response := (&Request{}).NewResponse(nil, err)

	body, marshalErr := json.Marshal(response)
	require.NoError(t, marshalErr)
	require.NotContains(t, string(body), "password")
	require.Contains(t, string(body), "invalid request")
}

func TestResponseRoundTripPreservesDownstreamPublicError(t *testing.T) {
	publicErr := types.NewPublicError(
		types.ErrorKindBusiness,
		types.PublicCodeBusiness,
		"订单数量超过最大下单数量",
		errors.New("quantity exceeds configured maximum"),
	)
	downstreamErr := types.NewTypeErrorWithCause(
		"shop-order",
		"/api/shop-order/createorder",
		"do",
		"internal operation detail",
		800,
		publicErr,
	)
	original := (&Request{}).NewResponse(nil, downstreamErr)
	body, err := json.Marshal(original)
	require.NoError(t, err)

	var decoded Response
	require.NoError(t, json.Unmarshal(body, &decoded))

	contract := types.ResolvePublicError(decoded.GetError())
	require.Equal(t, types.ErrorKindBusiness, contract.Kind)
	require.Equal(t, types.PublicCodeBusiness, contract.Code)
	require.Equal(t, 422, contract.HTTPStatus)
	require.Equal(t, "订单数量超过最大下单数量", contract.Message)
}

func TestResponseLegacyDoStageCodeFailsClosed(t *testing.T) {
	decoded := &Response{
		ErrorCode:    800,
		ErrorMessage: "business rule rejected",
		Success:      false,
	}

	contract := types.ResolvePublicError(decoded.GetError())
	require.Equal(t, types.ErrorKindInternal, contract.Kind)
	require.Equal(t, types.PublicCodeInternal, contract.Code)
	require.Equal(t, 500, contract.HTTPStatus)
	require.Equal(t, "internal server error", contract.Message)
}

func TestResponseRoundTripPreservesPayloadTooLargeAndCustomCodes(t *testing.T) {
	cases := []struct {
		name   string
		code   int
		msg    string
		kind   types.ErrorKind
		status int
	}{
		{name: "payload too large", code: types.PublicCodePayloadTooLarge, msg: "request entity too large", kind: types.ErrorKindPayloadTooLarge, status: 413},
		{name: "custom validation", code: 40017, msg: "bad input", kind: types.ErrorKindValidation, status: 400},
		{name: "custom unauthenticated", code: 40117, msg: "token expired", kind: types.ErrorKindUnauthenticated, status: 401},
		{name: "custom forbidden", code: 40317, msg: "no permission", kind: types.ErrorKindForbidden, status: 403},
		{name: "custom not found", code: 40417, msg: "missing item", kind: types.ErrorKindNotFound, status: 404},
		{name: "custom conflict", code: 40917, msg: "duplicate item", kind: types.ErrorKindConflict, status: 409},
		{name: "custom payload", code: 41317, msg: "too large", kind: types.ErrorKindPayloadTooLarge, status: 413},
		{name: "custom business", code: 42217, msg: "balance low", kind: types.ErrorKindBusiness, status: 422},
		{name: "custom rate limit", code: 42917, msg: "slow down", kind: types.ErrorKindRateLimited, status: 429},
		{name: "custom unavailable", code: 50317, msg: "upstream down", kind: types.ErrorKindUnavailable, status: 503},
		{name: "custom internal", code: 50017, msg: "internal failure", kind: types.ErrorKindInternal, status: 500},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			decoded := &Response{ErrorCode: tc.code, ErrorMessage: tc.msg, Success: false}
			contract := types.ResolvePublicError(decoded.GetError())
			require.Equal(t, tc.kind, contract.Kind)
			require.Equal(t, tc.code, contract.Code)
			require.Equal(t, tc.status, contract.HTTPStatus)
			require.Equal(t, tc.msg, contract.Message)
		})
	}
}

// TestResponseRoundTripRestoresBackpressureBreakerExempt 验证跨服务 JSON 往返后 50302 恢复熔断豁免而 50300/50301 不豁免。
func TestResponseRoundTripRestoresBackpressureBreakerExempt(t *testing.T) {
	tests := []struct {
		name   string
		code   int
		exempt bool
	}{
		{name: "backpressure 50302", code: types.PublicCodeBackpressure, exempt: true},
		{name: "unavailable 50300", code: types.PublicCodeUnavailable, exempt: false},
		{name: "auth dependency unavailable 50301", code: types.PublicCodeAuthDependencyUnavailable, exempt: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			orig := &Response{ErrorCode: tt.code, ErrorMessage: "unavailable", Success: false}
			raw, err := json.Marshal(orig)
			require.NoError(t, err)
			var decoded Response
			require.NoError(t, json.Unmarshal(raw, &decoded))
			contract := types.ResolvePublicError(decoded.GetError())
			require.Equal(t, types.ErrorKindUnavailable, contract.Kind)
			require.Equal(t, tt.code, contract.Code)
			require.Equal(t, 503, contract.HTTPStatus)
			require.Equal(t, tt.exempt, contract.BreakerExempt)
		})
	}
}
