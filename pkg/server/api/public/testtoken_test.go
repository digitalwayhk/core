package public

import (
	"testing"

	"github.com/digitalwayhk/core/pkg/server/router"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
)

func TestTestTokenValidationRejectsRemoteEvenWithRemoteAccessManageAPI(t *testing.T) {
	const name = "testtoken-remote-guard"
	sc := router.NewServiceContextWithConfig(&router.InitRequest{}, nil)
	_ = sc

	ctx := &router.ServiceContext{}
	ctx.SetServerOption(&types.ServerOption{RemoteAccessManageAPI: true})

	tt := &TestToken{}
	reqRemote := &transportStatsRequest{
		publicRateLimitRequest: &publicRateLimitRequest{clientIP: "203.0.113.10", serviceName: name},
		service:                ctx,
	}
	err := tt.Validation(reqRemote)
	require.Error(t, err)

	reqLoopback := &transportStatsRequest{
		publicRateLimitRequest: &publicRateLimitRequest{clientIP: "127.0.0.1", serviceName: name},
		service:                ctx,
	}
	require.NoError(t, tt.Validation(reqLoopback))

	reqIPv6Loopback := &transportStatsRequest{
		publicRateLimitRequest: &publicRateLimitRequest{clientIP: "[::1]:8080", serviceName: name},
		service:                ctx,
	}
	require.NoError(t, tt.Validation(reqIPv6Loopback))
}
