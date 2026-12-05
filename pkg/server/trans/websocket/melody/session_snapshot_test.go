package melody

import (
	"testing"

	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
)

func TestMelodyManagerSendErrorHandlesNilSessionWithoutPanic(t *testing.T) {
	mm := NewMelodyManager(nil)
	defer func() { _ = mm.Close() }()

	require.NotPanics(t, func() {
		mm.sendError(nil, "/ws/ch", "test error")
		mm.sendToSession(nil, "sub", "/ws/ch", "ok")
	})
}

func TestSessionSubscriptionsSnapshotIsolatedFromInternalMap(t *testing.T) {
	ss := NewSessionSubscriptions(nil, nil, nil)
	defer ss.Cancel()
	ss.subscriptions["/api/ch"] = map[uint64]types.IRouter{1: nil}

	all := ss.GetAllSubscriptions()
	delete(all["/api/ch"], 1)
	delete(all, "/api/ch")

	byChannel := ss.GetSubscriptions("/api/ch")
	require.Len(t, byChannel, 1)
	delete(byChannel, 1)

	require.Len(t, ss.GetSubscriptions("/api/ch"), 1)
}
