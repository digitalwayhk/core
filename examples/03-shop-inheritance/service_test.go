package inheritanceshop

import (
	"os"
	"testing"

	"github.com/digitalwayhk/core/examples/03-shop-inheritance/contract"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShopServiceRegistersCompleteInheritanceExample(t *testing.T) {
	service := &ShopService{}

	assert.Equal(t, contract.ServiceName, service.ServiceName())
	assert.Len(t, service.Routers(), 36)
}

func TestInheritanceShopServiceImplementsInitializeAndPrewarmsStorage(t *testing.T) {
	workDir := t.TempDir()
	origDir, err := os.Getwd()
	require.NoError(t, err)
	require.NoError(t, os.Chdir(workDir))
	t.Cleanup(func() {
		_ = os.Chdir(origDir)
	})

	var svc interface{} = &ShopService{}
	initializer, ok := svc.(types.IInitializeService)
	require.True(t, ok)
	require.NoError(t, initializer.Initialize())
	require.NoError(t, initializer.Initialize())
}
