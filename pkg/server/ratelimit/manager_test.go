package ratelimit

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/stretchr/testify/require"
)

func TestManagerIsolatesRouteAndClient(t *testing.T) {
	manager := NewManager("shop", time.Minute)
	policy := types.ExternalRateLimitPolicy{Rate: 1, Burst: 1}

	require.True(t, manager.Allow("/a", "203.0.113.1", policy))
	require.False(t, manager.Allow("/a", "203.0.113.1", policy))
	require.True(t, manager.Allow("/b", "203.0.113.1", policy))
	require.True(t, manager.Allow("/a", "203.0.113.2", policy))
}

func TestManagerUsesSharedUnknownClientBucket(t *testing.T) {
	manager := NewManager("shop", time.Minute)
	policy := types.ExternalRateLimitPolicy{Rate: 1, Burst: 1}

	require.True(t, manager.Allow("/a", "", policy))
	require.False(t, manager.Allow("/a", "", policy))
}

func TestManagerFailsClosedAfterClose(t *testing.T) {
	manager := NewManager("shop", time.Minute)
	policy := types.ExternalRateLimitPolicy{Rate: 100, Burst: 1}
	require.True(t, manager.Allow("/a", "203.0.113.1", policy))

	manager.Close()
	require.False(t, manager.Allow("/a", "203.0.113.2", policy))
}

func TestManagerRejectsInvalidPolicy(t *testing.T) {
	manager := NewManager("shop", time.Minute)
	require.False(t, manager.Allow("/a", "203.0.113.1", types.ExternalRateLimitPolicy{}))
}

func TestManagerCleansIdleEntriesAfterTTL(t *testing.T) {
	manager := NewManager("shop", 15*time.Millisecond)
	policy := types.ExternalRateLimitPolicy{Rate: 1, Burst: 1}

	require.True(t, manager.Allow("/a", "203.0.113.1", policy))
	require.False(t, manager.Allow("/a", "203.0.113.1", policy))

	time.Sleep(25 * time.Millisecond)

	// 触发同一分片的清理并验证过期客户端状态已被回收且新请求可正常通过。
	require.True(t, manager.Allow("/a", "203.0.113.1", policy))
}

func TestManagerPolicyChangeReplacesLimiter(t *testing.T) {
	manager := NewManager("shop", time.Minute)
	strict := types.ExternalRateLimitPolicy{Rate: 1, Burst: 1}
	relaxed := types.ExternalRateLimitPolicy{Rate: 100, Burst: 3}

	require.True(t, manager.Allow("/a", "203.0.113.1", strict))
	require.False(t, manager.Allow("/a", "203.0.113.1", strict))

	require.True(t, manager.Allow("/a", "203.0.113.1", relaxed))
	require.True(t, manager.Allow("/a", "203.0.113.1", relaxed))
	require.True(t, manager.Allow("/a", "203.0.113.1", relaxed))
	require.False(t, manager.Allow("/a", "203.0.113.1", relaxed))
}

func TestManagerConcurrentAllowAndClose(t *testing.T) {
	manager := NewManager("shop", 10*time.Millisecond)
	policy := types.ExternalRateLimitPolicy{Rate: 1000, Burst: 100}

	var wg sync.WaitGroup
	for g := 0; g < 16; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				route := fmt.Sprintf("/route-%d", (id+i)%8)
				ip := fmt.Sprintf("203.0.113.%d", (i%32)+1)
				manager.Allow(route, ip, policy)
			}
		}(g)
	}
	time.Sleep(2 * time.Millisecond)
	manager.Close()
	wg.Wait()

	require.False(t, manager.Allow("/route-0", "203.0.113.1", policy))
}
