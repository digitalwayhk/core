package controlnotify

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/stretchr/testify/require"
)

func TestKafkaControlNotifyRoundtrip(t *testing.T) {
	rawBrokers := strings.TrimSpace(os.Getenv("CORE_TEST_KAFKA_BROKERS"))
	if rawBrokers == "" {
		t.Skip("NOT_RUN: set CORE_TEST_KAFKA_BROKERS to run Kafka controlnotify test")
	}
	cfg := config.MQConfig{
		Mode:     "on",
		Provider: "redpanda",
		Usage:    []string{"event-stream"},
		Kafka: config.KafkaMQConfig{
			Brokers:           strings.Split(rawBrokers, ","),
			Prefix:            fmt.Sprintf("test-cn-%d", time.Now().UnixNano()),
			ReplicationFactor: 1,
		},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	sub, err := Open(ctx, cfg, "users", "identity")
	require.NoError(t, err)
	defer sub.Close()

	pub, err := Open(ctx, cfg, "users", "identity")
	require.NoError(t, err)
	defer pub.Close()

	payload := []byte(`{"event":"revoked"}`)
	require.NoError(t, pub.Publish(ctx, payload))

	got, err := sub.Receive(ctx)
	require.NoError(t, err)
	require.Equal(t, payload, got)
}
