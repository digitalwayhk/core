package router

import (
	"testing"

	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
)

type traceTestRouter struct {
	info *types.RouterInfo
}

func (r *traceTestRouter) Parse(types.IRequest) error        { return nil }
func (r *traceTestRouter) Validation(types.IRequest) error   { return nil }
func (r *traceTestRouter) Do(types.IRequest) (interface{}, error) { return nil, nil }
func (r *traceTestRouter) RouterInfo() *types.RouterInfo     { return r.info }

func TestServiceAPIPayloadTraceIDWithoutStableIdentity(t *testing.T) {
	sc := &ServiceContext{
		Service: &types.Service{Name: "gateway-trace-test"},
	}
	api := &traceTestRouter{
		info: &types.RouterInfo{
			ServiceName: "users",
			Path:        "/api/private/ping",
			Method:      "GET",
		},
	}

	p1 := sc.serviceAPIPayload(api)
	p2 := sc.serviceAPIPayload(api)
	require.NotEmpty(t, p1.TraceID)
	require.NotEmpty(t, p2.TraceID)
	require.NotEqual(t, p1.TraceID, p2.TraceID)
}
