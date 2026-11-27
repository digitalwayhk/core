package event

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStreamSubscribeDuplicateHandlerCancelsIndependently(t *testing.T) {
	s := NewStream()
	var calls atomic.Int32
	fn := func(*Envelope) { calls.Add(1) }

	cancel1, err := s.Subscribe("evt.dup", fn)
	require.NoError(t, err)
	cancel2, err := s.Subscribe("evt.dup", fn)
	require.NoError(t, err)

	require.NoError(t, s.Publish(context.Background(), NewEnvelope("svc", "evt.dup", nil)))
	require.Equal(t, int32(2), calls.Load())

	cancel1()
	cancel1() // idempotent
	require.NoError(t, s.Publish(context.Background(), NewEnvelope("svc", "evt.dup", nil)))
	require.Equal(t, int32(3), calls.Load(), "canceling first subscription must leave second active")

	cancel2()
	require.NoError(t, s.Publish(context.Background(), NewEnvelope("svc", "evt.dup", nil)))
	require.Equal(t, int32(3), calls.Load())

	var anyCalls atomic.Int32
	anyFn := func(*Envelope) { anyCalls.Add(1) }
	c1, err := s.SubscribeAny(anyFn)
	require.NoError(t, err)
	c2, err := s.SubscribeAny(anyFn)
	require.NoError(t, err)
	c1()
	require.NoError(t, s.Publish(context.Background(), NewEnvelope("svc", "evt.other", nil)))
	require.Equal(t, int32(1), anyCalls.Load())
	c2()
}
