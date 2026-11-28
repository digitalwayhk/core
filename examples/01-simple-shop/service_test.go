package simpleshop

import (
	"os"
	"testing"

	"github.com/digitalwayhk/core/examples/01-simple-shop/contract"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
)

func TestShopServiceImplementsInitializeAndPrewarmsStorage(t *testing.T) {
	workDir := t.TempDir()
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))
	t.Cleanup(func() {
		_ = os.Chdir(origDir)
	})

	svc := &ShopService{}
	require.Equal(t, contract.ServiceName, svc.ServiceName())

	initializer, ok := interface{}(svc).(types.IInitializeService)
	require.True(t, ok)
	require.NoError(t, initializer.Initialize())
	require.NoError(t, initializer.Initialize())
}
