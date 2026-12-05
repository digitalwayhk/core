package adapter

import (
	"testing"

	"github.com/stretchr/testify/require"
)

type stubRemoteModel struct{}

func (*stubRemoteModel) GetLocalDBName() string  { return "local_only" }
func (*stubRemoteModel) GetRemoteDBName() string { return "missing_remote" }

func TestDefaultAdapterLocalAndRemoteErrors(t *testing.T) {
	db := GetDefalueLocalDB("adapter_safe_init")
	require.NotNil(t, db)

	ada := NewCustomAdapter(0)
	_, err := ada.getRemoteDB(&stubRemoteModel{}, 0)
	require.Error(t, err)
}
