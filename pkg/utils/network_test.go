// 本文件验证 GetLocalIP 缓存、可信代理前缀缓存和 X-Forwarded-For 从右向左扫描行为。
package utils

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestGetLocalIPCachesNonEmptyValueWithinTTL(t *testing.T) {
	prev := localIPCache.Load()
	t.Cleanup(func() {
		localIPCache.Store(prev)
	})

	localIPCache.Store(&localIPCacheEntry{
		ip:                "198.51.100.42",
		expiresAtUnixNano: time.Now().Add(10 * time.Second).UnixNano(),
	})
	require.Equal(t, "198.51.100.42", GetLocalIP())

	localIPCache.Store(&localIPCacheEntry{
		ip:                "198.51.100.42",
		expiresAtUnixNano: time.Now().Add(-time.Second).UnixNano(),
	})
	expected, _ := GetLocalIPs()
	got := GetLocalIP()
	if len(expected) > 0 {
		require.Equal(t, expected[0], got)
		cached := localIPCache.Load()
		require.NotNil(t, cached)
		require.Equal(t, expected[0], cached.ip)
		require.Greater(t, cached.expiresAtUnixNano, time.Now().UnixNano())
	} else {
		require.Empty(t, got)
	}
}

func TestGetLocalIPDoesNotTrustCachedEmptyEntry(t *testing.T) {
	prev := localIPCache.Load()
	t.Cleanup(func() {
		localIPCache.Store(prev)
	})

	localIPCache.Store(&localIPCacheEntry{
		ip:                "",
		expiresAtUnixNano: time.Now().Add(10 * time.Second).UnixNano(),
	})
	expected, _ := GetLocalIPs()
	got := GetLocalIP()
	if len(expected) > 0 {
		require.Equal(t, expected[0], got)
	} else {
		require.Empty(t, got)
	}
}

func TestClientPublicIPMultiHopXFFAndTrustedProxyCache(t *testing.T) {
	proxies := []string{" 10.0.0.0/8 ", "172.16.0.0/12", "2001:db8:1::/48", ""}

	tests := []struct {
		name     string
		remote   string
		xff      string
		realIP   string
		expected string
	}{
		{
			name:     "multi-hop picks rightmost untrusted",
			remote:   "10.1.2.3:443",
			xff:      "198.51.100.1, 203.0.113.9, 172.16.5.4, 10.0.0.8",
			expected: "203.0.113.9",
		},
		{
			name:     "leading and trailing commas with ipv6 proxy",
			remote:   "[2001:db8:1::5]:443",
			xff:      ", 198.51.100.25, 2001:db8:1::9, ",
			expected: "198.51.100.25",
		},
		{
			name:     "ipv4 mapped ipv6 candidate unmapped",
			remote:   "10.0.0.1:443",
			xff:      "::ffff:203.0.113.44, 10.0.0.2",
			expected: "203.0.113.44",
		},
		{
			name:     "all xff trusted falls back to x-real-ip",
			remote:   "10.0.0.1:443",
			xff:      "10.0.0.2, 172.16.0.9",
			realIP:   "203.0.113.77",
			expected: "203.0.113.77",
		},
		{
			name:     "all hops trusted or unsafe returns empty",
			remote:   "10.0.0.1:443",
			xff:      "127.0.0.1, 10.0.0.2",
			realIP:   "10.0.0.3",
			expected: "",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := ipRequest(tc.remote, tc.xff, tc.realIP)
			require.Equal(t, tc.expected, ClientPublicIP(req, proxies...))
		})
	}

	// 验证缓存隔离：调用方修改输入切片不影响后续结果。
	proxiesCopy := append([]string(nil), proxies...)
	req := ipRequest("10.1.2.3:443", "203.0.113.9, 10.0.0.8", "")
	require.Equal(t, "203.0.113.9", ClientPublicIP(req, proxiesCopy...))
	proxiesCopy[0] = "198.51.100.0/24"
	require.Equal(t, "203.0.113.9", ClientPublicIP(req, proxies...))
}

func TestTrustedProxyCacheBoundedAndConcurrent(t *testing.T) {
	prev := trustedProxyCache.Load()
	t.Cleanup(func() {
		trustedProxyCache.Store(prev)
	})

	for i := 0; i < maxTrustedProxyCacheEntries+20; i++ {
		cidr := fmt.Sprintf("10.%d.%d.0/24", i/256, i%256)
		prefixes := proxyPrefixes([]string{cidr})
		require.Len(t, prefixes, 1)
	}
	cached := trustedProxyCache.Load()
	require.NotNil(t, cached)
	require.LessOrEqual(t, len(*cached), maxTrustedProxyCacheEntries)

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				req := ipRequest("10.0.0.5:443", "198.51.100.2, 203.0.113.8, 10.0.0.9", "")
				got := ClientPublicIP(req, "10.0.0.0/8", fmt.Sprintf("172.%d.0.0/16", 16+(id%8)))
				require.Equal(t, "203.0.113.8", got)
			}
		}(g)
	}
	wg.Wait()
}
