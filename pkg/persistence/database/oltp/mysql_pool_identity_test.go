// 本文件验证同地址/库的不同认证不得借用已有共享连接。
package oltp

import (
	"context"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// TestMySQLPoolIdentitySeparatesCredentials 验证认证、字符集及数据库隔离，同时保留同配置复用。
func TestMySQLPoolIdentitySeparatesCredentials(t *testing.T) {
	config := Config{Host: "127.0.0.1", Port: 3306, Username: "account_a", Password: "secret_password_marker", Database: "orders"}
	base := NewMySQL(&config)
	first := base.getConnectionKey()
	require.Equal(t, first, base.getConnectionKey())
	require.NotContains(t, first, config.Password)
	for _, change := range []func(*Config){func(c *Config) { c.Username = "account_b" }, func(c *Config) { c.Password = "another_password" }, func(c *Config) { c.Charset = "latin1" }, func(c *Config) { c.Loc = "UTC" }} {
		changed := config
		change(&changed)
		require.NotEqual(t, first, NewMySQL(&changed).getConnectionKey())
		require.NotEqual(t, base.GetSyncPoolKey(nil), NewMySQL(&changed).GetSyncPoolKey(nil))
	}
	identical := config
	identical.Charset = "utf8mb4"
	identical.Loc = "Local"
	identical.ParseTime = true
	identical.MaxIdleConns = 20
	identical.MaxOpenConns = 20
	identical.IsLog = true
	require.Equal(t, first, NewMySQL(&identical).getConnectionKey())
	require.Equal(t, base.GetSyncPoolKey(nil), NewMySQL(&identical).GetSyncPoolKey(nil))
	other := NewMySQL(&config)
	other.Name = "other_orders"
	require.NotEqual(t, first, other.getConnectionKey())
}

// TestMySQLPoolIdentityRejectsWrongCredentials 验证真实MySQL错误凭据不能借用首个账号已认证的连接池。
func TestMySQLPoolIdentityRejectsWrongCredentials(t *testing.T) {
	address := os.Getenv("CORE_POOL_MYSQL_ADDR")
	if address == "" {
		t.Skip("需要本轮独占CORE_POOL_MYSQL_ADDR")
	}
	host, port, err := net.SplitHostPort(address)
	require.NoError(t, err)
	number, err := strconv.Atoi(port)
	require.NoError(t, err)
	config := Config{Host: host, Port: number, Username: "root", Password: os.Getenv("CORE_POOL_MYSQL_PASSWORD"), Charset: "utf8mb4", Loc: "Local", ParseTime: true, MaxOpenConns: 2, MaxIdleConns: 2}
	base := NewMySQL(&config)
	db, err := base.GetDB()
	require.NoError(t, err)
	t.Cleanup(func() {
		connManager.Remove(base.getConnectionKey())
		pool, e := db.DB()
		if e == nil {
			_ = pool.Close()
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var authenticated string
	require.NoError(t, db.WithContext(ctx).Raw("SELECT CURRENT_USER()").Scan(&authenticated).Error)
	require.True(t, strings.HasPrefix(authenticated, "root@"))
	same := NewMySQL(&config)
	reused, err := same.GetDB()
	require.NoError(t, err)
	require.Same(t, db, reused)
	wrong := config
	wrong.Username = "core_queue_audit_nonexistent"
	wrong.Password = "not-a-valid-password"
	_, err = NewMySQL(&wrong).GetDB()
	require.Error(t, err, "错误凭据不得借用已认证连接")
}

// TestMySQLPoolIdentityCacheAndAllFields 验证身份缓存覆盖全部键字段、不修改入参 Config 且支持并发复用。
func TestMySQLPoolIdentityCacheAndAllFields(t *testing.T) {
	baseCfg := Config{
		Host:              "127.0.0.1",
		Port:              3306,
		Username:          "cache_user",
		Password:          "cache_secret",
		Database:          "ignored_db",
		Charset:           "",
		Loc:               "",
		InterpolateParams: false,
	}
	snapshot := baseCfg
	baseKey := mysqlConnectionIdentity(&baseCfg, "orders")
	require.Equal(t, snapshot, baseCfg, "缓存计算不得回写调用方 Config 默认值")
	require.Equal(t, baseKey, mysqlConnectionIdentity(&baseCfg, "orders"))

	cachedVal, ok := mysqlIdentityCache.Load(mysqlIdentityKey{
		host:              "127.0.0.1",
		username:          "cache_user",
		password:          "cache_secret",
		name:              "orders",
		charset:           "utf8mb4",
		loc:               "Local",
		port:              3306,
		interpolateParams: false,
	})
	require.True(t, ok, "首次计算后应写入 mysqlIdentityCache")
	require.Equal(t, baseKey, cachedVal)

	// 验证所有影响驱动连接语义的字段变更都不会误命中旧缓存
	mutations := []struct {
		name   string
		dbName string
		mutate func(*Config)
	}{
		{name: "host", dbName: "orders", mutate: func(c *Config) { c.Host = "127.0.0.2" }},
		{name: "port", dbName: "orders", mutate: func(c *Config) { c.Port = 3307 }},
		{name: "username", dbName: "orders", mutate: func(c *Config) { c.Username = "other_user" }},
		{name: "password", dbName: "orders", mutate: func(c *Config) { c.Password = "other_secret" }},
		{name: "dbName", dbName: "payments", mutate: func(c *Config) {}},
		{name: "charset", dbName: "orders", mutate: func(c *Config) { c.Charset = "utf8" }},
		{name: "loc", dbName: "orders", mutate: func(c *Config) { c.Loc = "UTC" }},
		{name: "interpolateParams", dbName: "orders", mutate: func(c *Config) { c.InterpolateParams = true }},
	}
	for _, tc := range mutations {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseCfg
			tc.mutate(&cfg)
			require.NotEqual(t, baseKey, mysqlConnectionIdentity(&cfg, tc.dbName))
		})
	}

	// 验证非键字段（显式默认字符集/时区、连接池与日志参数）复用同一缓存项
	same := baseCfg
	same.Database = "another_ignored_db"
	same.Charset = "utf8mb4"
	same.Loc = "Local"
	same.ParseTime = true
	same.MaxIdleConns = 32
	same.MaxOpenConns = 64
	same.MaxLifetime = time.Hour
	same.IsLog = true
	require.Equal(t, baseKey, mysqlConnectionIdentity(&same, "orders"))

	// 验证 nil 配置安全兜底
	require.NotEmpty(t, mysqlConnectionIdentity(nil, "nil_cfg"))

	// 验证高并发读取缓存无数据竞争且返回一致标识
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 100; j++ {
				require.Equal(t, baseKey, mysqlConnectionIdentity(&baseCfg, "orders"))
			}
		}()
	}
	wg.Wait()
}

// BenchmarkMySQLConnectionIdentityCached 测量缓存命中时的身份计算耗时与分配开销。
func BenchmarkMySQLConnectionIdentityCached(b *testing.B) {
	cfg := &Config{Host: "127.0.0.1", Port: 3306, Username: "bench", Password: "secret"}
	_ = mysqlConnectionIdentity(cfg, "orders")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		_ = mysqlConnectionIdentity(cfg, "orders")
	}
}
