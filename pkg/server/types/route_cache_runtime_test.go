package types

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

type fakeRouteCacheRuntime struct {
	enabled int
	sets    int
	deletes int
	value   interface{}
}

func (f *fakeRouteCacheRuntime) EnableRoute(string, time.Duration) error {
	f.enabled++
	return nil
}
func (f *fakeRouteCacheRuntime) Get(string, interface{}) (interface{}, bool, error) {
	return f.value, f.value != nil, nil
}
func (f *fakeRouteCacheRuntime) Set(string, interface{}, interface{}, time.Duration) error {
	f.sets++
	return nil
}
func (f *fakeRouteCacheRuntime) Delete(string, interface{}) error {
	f.deletes++
	return nil
}
func (f *fakeRouteCacheRuntime) DeleteRoute(string) error {
	f.deletes++
	return nil
}

func TestRouterInfoUseCacheDelegatesToManager(t *testing.T) {
	runtime := &fakeRouteCacheRuntime{value: "cached"}
	info := &RouterInfo{Path: "/api/items", ServiceName: "test"}
	info.SetCacheManager("test", runtime)
	info.UseCache(time.Second)
	api := &plainPoolRouter{}

	cache := info.getCache(api)
	if cache == nil || cache.data != "cached" {
		t.Fatalf("getCache() = %#v, want cached", cache)
	}
	info.setCache(api, "fresh")
	info.FailureCache(api)

	if runtime.enabled != 1 || runtime.sets != 1 || runtime.deletes != 1 {
		t.Fatalf("delegate counts = enabled:%d sets:%d deletes:%d", runtime.enabled, runtime.sets, runtime.deletes)
	}
}

func TestRouterInfoUseCacheRejectsFrozenMetadataMutation(t *testing.T) {
	runtime := &fakeRouteCacheRuntime{}
	info := &RouterInfo{Path: "/api/items", ServiceName: "test"}
	info.SetCacheManager("test", runtime)
	info.Freeze("test")
	info.Path = "/api/changed"

	defer func() {
		if recover() == nil {
			t.Fatal("冻结元数据被修改后 UseCache 必须 fail closed")
		}
		if runtime.enabled != 0 {
			t.Fatalf("缓存运行时不应收到被篡改的路由: enabled=%d", runtime.enabled)
		}
	}()
	info.UseCache(time.Second)
}

type captureCacheRuntime struct {
	sources []interface{}
}

func (*captureCacheRuntime) EnableRoute(string, time.Duration) error { return nil }
func (c *captureCacheRuntime) Get(_ string, src interface{}) (interface{}, bool, error) {
	c.sources = append(c.sources, src)
	return nil, false, nil
}
func (c *captureCacheRuntime) Set(_ string, src interface{}, _ interface{}, _ time.Duration) error {
	c.sources = append(c.sources, src)
	return nil
}
func (c *captureCacheRuntime) Delete(_ string, src interface{}) error {
	c.sources = append(c.sources, src)
	return nil
}
func (*captureCacheRuntime) DeleteRoute(string) error { return nil }

type authCacheRequest struct {
	shardTestRequest
	userID string
}

func (r *authCacheRequest) GetUser() (string, string) { return r.userID, "" }

func TestRouterInfoAuthRouteScopesCacheByUser(t *testing.T) {
	runtime := &captureCacheRuntime{}
	info := &RouterInfo{Path: "/api/private/report", ServiceName: "test", Auth: true, PathType: PrivateType}
	info.SetCacheManager("test", runtime)
	info.UseCache(time.Second)
	api := &plainPoolRouter{}

	_ = info.getCacheForRequest(api, &authCacheRequest{userID: "user-1"})
	_ = info.getCacheForRequest(api, &authCacheRequest{userID: "user-2"})
	require.Len(t, runtime.sources, 2)
	s1, ok1 := runtime.sources[0].(scopedRouteCacheSource)
	s2, ok2 := runtime.sources[1].(scopedRouteCacheSource)
	require.True(t, ok1)
	require.True(t, ok2)
	require.Equal(t, "user-1", s1.UserID)
	require.Equal(t, "user-2", s2.UserID)
	_, _, _, hasHash := s1.ScopedHashKey()
	require.False(t, hasHash)

	hashed := scopedRouteCacheSource{PathType: PrivateType, UserID: "user-1", HasHashKey: true, HashKey: 99}
	pt, uid, hk, ok := hashed.ScopedHashKey()
	require.True(t, ok)
	require.Equal(t, string(PrivateType), pt)
	require.Equal(t, "user-1", uid)
	require.Equal(t, uint64(99), hk)
}
