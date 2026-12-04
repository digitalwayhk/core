// 本文件验证 MySQL 热路径不额外 Ping，以及连接池故障隔离与恢复边界。
package oltp

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mysqlDriver "github.com/go-sql-driver/mysql"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
)

type pingCountingConnector struct {
	pings     atomic.Int32
	pingError error
}

func (connector *pingCountingConnector) Connect(context.Context) (driver.Conn, error) {
	return &pingCountingConn{connector: connector}, nil
}

func (*pingCountingConnector) Driver() driver.Driver { return pingCountingDriver{} }

type pingCountingDriver struct{}

func (pingCountingDriver) Open(string) (driver.Conn, error) {
	return nil, driver.ErrSkip
}

type pingCountingConn struct {
	connector *pingCountingConnector
}

func (*pingCountingConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (*pingCountingConn) Close() error                        { return nil }
func (*pingCountingConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }
func (conn *pingCountingConn) Ping(context.Context) error {
	conn.connector.pings.Add(1)
	return conn.connector.pingError
}

func newPingCountingGorm(t *testing.T) (*gorm.DB, *pingCountingConnector) {
	t.Helper()
	connector := &pingCountingConnector{}
	sqlDB := sql.OpenDB(connector)
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(mysql.New(mysql.Config{
		Conn:                      sqlDB,
		SkipInitializeWithVersion: true,
	}), &gorm.Config{DisableAutomaticPing: true})
	if err != nil {
		t.Fatal(err)
	}
	return db, connector
}

func TestEnsureValidConnectionDoesNotPingCachedPool(t *testing.T) {
	db, connector := newPingCountingGorm(t)
	adapter := NewMySQL(&Config{Database: "hot_path", MaxIdleConns: 1, MaxOpenConns: 1})
	adapter.Name = "hot_path"
	adapter.db = db

	if err := adapter.ensureValidConnection(); err != nil {
		t.Fatal(err)
	}
	if got := connector.pings.Load(); got != 0 {
		t.Fatalf("cached operation performed %d Ping calls, want 0", got)
	}
}

func TestGetDBDoesNotPingConnectionManagerCache(t *testing.T) {
	db, connector := newPingCountingGorm(t)
	adapter := NewMySQL(&Config{
		Host: fmt.Sprintf("cached-%d", time.Now().UnixNano()), Port: 3306, Database: "hot_path",
		MaxIdleConns: 1, MaxOpenConns: 1,
	})
	adapter.Name = "hot_path"
	key := adapter.getConnectionKey()
	connManager.SetConnection(key, db)
	t.Cleanup(func() { connManager.Remove(key) })

	got, err := adapter.GetDB()
	if err != nil {
		t.Fatal(err)
	}
	if got != db {
		t.Fatalf("GetDB returned %p, want cached %p", got, db)
	}
	if count := connector.pings.Load(); count != 0 {
		t.Fatalf("cached GetDB performed %d Ping calls, want 0", count)
	}
}

func TestConnectionErrorIncludesClosedDatabaseAndDriverSentinels(t *testing.T) {
	for _, err := range []error{
		driver.ErrBadConn,
		sql.ErrConnDone,
		gorm.ErrInvalidDB,
		errors.New("sql: database is closed"),
		errors.New("write tcp: connection reset by peer"),
	} {
		if !isConnectionError(err) {
			t.Fatalf("error %q must be classified as connection error", err)
		}
	}
	if isConnectionError(gorm.ErrRecordNotFound) {
		t.Fatal("business errors must not be classified as connection errors")
	}
}

func TestRetryReadAfterConnectionErrorRefreshesAndRetriesOnce(t *testing.T) {
	refreshCalls := 0
	retryCalls := 0
	err := retryReadAfterConnectionError(
		errors.New("sql: database is closed"),
		false,
		func() error { refreshCalls++; return nil },
		func() error { retryCalls++; return nil },
	)
	if err != nil {
		t.Fatal(err)
	}
	if refreshCalls != 1 || retryCalls != 1 {
		t.Fatalf("refresh=%d retry=%d want=1/1", refreshCalls, retryCalls)
	}
}

func TestRetryReadAfterConnectionErrorNeverRetriesTransaction(t *testing.T) {
	want := errors.New("bad connection")
	refreshCalls := 0
	retryCalls := 0
	err := retryReadAfterConnectionError(want, true, func() error {
		refreshCalls++
		return nil
	}, func() error {
		retryCalls++
		return nil
	})
	if !errors.Is(err, want) {
		t.Fatalf("error=%v want original transaction error", err)
	}
	if refreshCalls != 0 || retryCalls != 0 {
		t.Fatalf("transaction refresh=%d retry=%d want=0/0", refreshCalls, retryCalls)
	}
}

func TestRetryReadAfterConnectionErrorPreservesRefreshFailure(t *testing.T) {
	original := errors.New("sql: database is closed")
	refreshFailure := errors.New("mysql unavailable")
	retryCalls := 0
	err := retryReadAfterConnectionError(original, false, func() error {
		return refreshFailure
	}, func() error {
		retryCalls++
		return nil
	})
	if !errors.Is(err, original) || !errors.Is(err, refreshFailure) {
		t.Fatalf("error=%v must preserve original and refresh failures", err)
	}
	if retryCalls != 0 {
		t.Fatalf("retry called %d times after refresh failure, want 0", retryCalls)
	}
}

func TestRetryReadAfterConnectionErrorReturnsSingleRetryFailure(t *testing.T) {
	retryFailure := errors.New("read retry failed")
	retryCalls := 0
	err := retryReadAfterConnectionError(errors.New("bad connection"), false, func() error {
		return nil
	}, func() error {
		retryCalls++
		return retryFailure
	})
	if !errors.Is(err, retryFailure) {
		t.Fatalf("error=%v want retry failure", err)
	}
	if retryCalls != 1 {
		t.Fatalf("retry called %d times, want 1", retryCalls)
	}
}

func TestInvalidateConnectionClearsLocalAndSharedReferences(t *testing.T) {
	db, _ := newPingCountingGorm(t)
	adapter := NewMySQL(&Config{Host: fmt.Sprintf("stale-%d", time.Now().UnixNano()), Port: 3306, Database: "hot_path"})
	adapter.Name = "hot_path"
	adapter.db = db
	key := adapter.getConnectionKey()
	connManager.SetConnection(key, db)

	adapter.invalidateConnection()
	if adapter.db != nil {
		t.Fatal("local stale database reference was not cleared")
	}
	if _, ok := connManager.GetConnection(key); ok {
		t.Fatal("shared stale database reference was not cleared")
	}
}

func TestInvalidateStaleCloneDoesNotEvictNewerSharedPool(t *testing.T) {
	staleDB, _ := newPingCountingGorm(t)
	currentDB, _ := newPingCountingGorm(t)
	adapter := NewMySQL(&Config{Host: fmt.Sprintf("stale-clone-%d", time.Now().UnixNano()), Port: 3306, Database: "hot_path"})
	adapter.Name = "hot_path"
	adapter.db = staleDB.Session(&gorm.Session{NewDB: true})
	key := adapter.getConnectionKey()
	connManager.SetConnection(key, currentDB)
	t.Cleanup(func() { connManager.Remove(key) })

	adapter.invalidateConnection()
	if adapter.db != nil {
		t.Fatal("stale clone local database reference was not cleared")
	}
	got, ok := connManager.GetConnection(key)
	if !ok || got != currentDB {
		t.Fatal("stale clone evicted the newer shared connection pool")
	}
}

func TestConnectionManagerGetOrCreatePublishesOnePoolUnderConcurrency(t *testing.T) {
	manager := NewConnectionManager()
	db, _ := newPingCountingGorm(t)
	var creates atomic.Int32
	const callers = 32
	results := make(chan *gorm.DB, callers)
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, err := manager.GetOrCreate("shared", func() (*gorm.DB, error) {
				creates.Add(1)
				return db, nil
			})
			results <- got
			errs <- err
		}()
	}
	wg.Wait()
	close(results)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	for got := range results {
		if got != db {
			t.Fatalf("GetOrCreate returned %p, want shared %p", got, db)
		}
	}
	if got := creates.Load(); got != 1 {
		t.Fatalf("connection factory called %d times, want 1", got)
	}
}

func TestCleanupExpiredLeavesHealthyServicePoolOpen(t *testing.T) {
	manager := NewConnectionManager()
	db, connector := newPingCountingGorm(t)
	manager.connections["service"] = &ConnectionInfo{
		DB: db, CreatedAt: time.Now().Add(-time.Hour), LastUsed: time.Now().Add(-time.Hour),
	}

	manager.CleanupExpired()
	if got, ok := manager.GetConnection("service"); !ok || got != db {
		t.Fatal("CleanupExpired removed a healthy long-lived service pool")
	}
	if got := connector.pings.Load(); got != 0 {
		t.Fatalf("CleanupExpired pinged a healthy service pool %d times, want 0", got)
	}
}

func TestWriteConnectionErrorInvalidatesWithoutReplay(t *testing.T) {
	db, _ := newPingCountingGorm(t)
	adapter := NewMySQL(&Config{Host: fmt.Sprintf("write-stale-%d", time.Now().UnixNano()), Port: 3306, Database: "hot_path"})
	adapter.Name = "hot_path"
	adapter.db = db
	connManager.SetConnection(adapter.getConnectionKey(), db)
	want := errors.New("sql: database is closed")
	replayCalls := 0
	err := adapter.errorHandler(want, struct{}{}, func(*gorm.DB, interface{}) error {
		replayCalls++
		return nil
	})
	if !errors.Is(err, want) {
		t.Fatalf("error=%v want original write error", err)
	}
	if replayCalls != 0 {
		t.Fatalf("write replayed %d times, want 0", replayCalls)
	}
	if adapter.db != nil {
		t.Fatal("write connection error did not invalidate local reference")
	}
}

// TestPhysicalConnectionFailureDoesNotCloseSharedPool 验证单物理连接失败不能关闭其他调用方共用的池，写入不重放。
func TestPhysicalConnectionFailureDoesNotCloseSharedPool(t *testing.T) {
	db, _ := newPingCountingGorm(t)
	adapter := NewMySQL(&Config{Host: fmt.Sprintf("physical-failure-%d", time.Now().UnixNano()), Port: 3306, Database: "hot_path"})
	adapter.Name, adapter.db = "hot_path", db
	key := adapter.getConnectionKey()
	connManager.SetConnection(key, db)
	t.Cleanup(func() { connManager.Remove(key) })
	replays := 0
	err := adapter.errorHandler(mysqlDriver.ErrInvalidConn, struct{}{}, func(*gorm.DB, interface{}) error {
		replays++
		return nil
	})
	if !errors.Is(err, mysqlDriver.ErrInvalidConn) || replays != 0 {
		t.Fatalf("写入错误必须原样返回且不重放: err=%v replays=%d", err, replays)
	}
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	if err := pool.Ping(); err != nil {
		t.Fatalf("单物理连接失败关闭了共享池: %v", err)
	}
	if got, ok := connManager.GetConnection(key); !ok || !sameConnectionPool(got, db) {
		t.Fatal("共享池被单物理连接错误驱逐")
	}
}

// TestPhysicalReadRecoveryReusesPool 验证物理连接错误只读重试使用原池，不制造整池重建。
func TestPhysicalReadRecoveryReusesPool(t *testing.T) {
	db, _ := newPingCountingGorm(t)
	adapter := NewMySQL(&Config{Host: fmt.Sprintf("physical-read-%d", time.Now().UnixNano()), Port: 3306, Database: "hot_path"})
	adapter.Name, adapter.db = "hot_path", db
	key := adapter.getConnectionKey()
	connManager.SetConnection(key, db)
	t.Cleanup(func() { connManager.Remove(key) })
	pool, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	err = adapter.retryReadAfterConnectionError(mysqlDriver.ErrInvalidConn, false, pool.Ping)
	if err != nil {
		t.Fatal(err)
	}
	if !sameConnectionPool(adapter.db, db) {
		t.Fatal("只读恢复未复用健康共享池")
	}
}

// TestCachedCloneRebindsCurrentPool 验证新操作不会继续使用被替换的旧池，且不额外 Ping。
func TestCachedCloneRebindsCurrentPool(t *testing.T) {
	stale, _ := newPingCountingGorm(t)
	current, counter := newPingCountingGorm(t)
	base := NewMySQL(&Config{Host: fmt.Sprintf("rebind-%d", time.Now().UnixNano()), Port: 3306, Database: "hot_path"})
	base.Name, base.db = "hot_path", stale
	key := base.getConnectionKey()
	connManager.SetConnection(key, current)
	t.Cleanup(func() { connManager.Remove(key) })
	clone := base.Clone().(*MySQL)
	if err := clone.ensureValidConnection(); err != nil {
		t.Fatal(err)
	}
	if !sameConnectionPool(clone.db, current) {
		t.Fatal("Clone 保留了过期连接池")
	}
	if counter.pings.Load() != 0 {
		t.Fatal("重绑缓存池不应额外 Ping")
	}
}

// TestHealthProbeTimeoutDoesNotEvictPool 验证探测超时不能被当作整池失效。
func TestHealthProbeTimeoutDoesNotEvictPool(t *testing.T) {
	db, counter := newPingCountingGorm(t)
	counter.pingError = context.DeadlineExceeded
	key := fmt.Sprintf("probe-timeout-%d", time.Now().UnixNano())
	connManager.SetConnection(key, db)
	t.Cleanup(func() { connManager.Remove(key) })
	checkConnectionHealth()
	if got, ok := connManager.GetConnection(key); !ok || !sameConnectionPool(got, db) {
		t.Fatal("健康探测超时关闭了共享池")
	}
}

// TestConnectionManagerGetConnectionConcurrentRaceAndLastUsed 验证 GetConnection 的 RLock 无锁争用读取、1 秒节流原子更新 lastUsedUnix 及并发快照一致性。
func TestConnectionManagerGetConnectionConcurrentRaceAndLastUsed(t *testing.T) {
	manager := NewConnectionManager()
	db, _ := newPingCountingGorm(t)

	manager.SetConnection("hot", db)

	staleTime := time.Now().Add(-2 * time.Second)
	staleInfo := &ConnectionInfo{
		DB:        db,
		CreatedAt: staleTime,
		LastUsed:  staleTime,
	}
	staleInfo.lastUsedUnix.Store(staleTime.UnixNano())
	manager.mutex.Lock()
	manager.connections["stale"] = staleInfo
	manager.connections["literal_only"] = &ConnectionInfo{
		DB:        db,
		CreatedAt: staleTime,
		LastUsed:  staleTime,
	}
	manager.mutex.Unlock()

	// 在 1 秒窗口内再次访问不应触发 lastUsedUnix CAS 写入
	hotInfo := manager.connections["hot"]
	initialHotUnix := hotInfo.lastUsedUnix.Load()
	if got, ok := manager.GetConnection("hot"); !ok || got != db {
		t.Fatalf("GetConnection(hot) = %v, %v, want %p, true", got, ok, db)
	}
	if gotUnix := hotInfo.lastUsedUnix.Load(); gotUnix != initialHotUnix {
		t.Fatalf("1s 节流期内不应改写 lastUsedUnix: got=%d want=%d", gotUnix, initialHotUnix)
	}

	// 并发调用 GetConnection、GetOrCreate 与 GetAllConnections，验证 -race 无竞争且快照读取最新原子时间
	var wg sync.WaitGroup
	start := make(chan struct{})
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			<-start
			for j := 0; j < 200; j++ {
				if got, ok := manager.GetConnection("hot"); !ok || got != db {
					t.Errorf("concurrent GetConnection(hot) failed: %v, %v", got, ok)
					return
				}
				if got, ok := manager.GetConnection("stale"); !ok || got != db {
					t.Errorf("concurrent GetConnection(stale) failed: %v, %v", got, ok)
					return
				}
				if got, err := manager.GetOrCreate("hot", func() (*gorm.DB, error) {
					return nil, errors.New("must hit cache")
				}); err != nil || got != db {
					t.Errorf("concurrent GetOrCreate(hot) failed: %v, %v", got, err)
					return
				}
				if j%20 == 0 {
					snap := manager.GetAllConnections()
					if snap["stale"] == nil || !snap["stale"].LastUsed.After(staleTime) {
						t.Errorf("GetAllConnections 未反映原子更新后的 LastUsed")
						return
					}
				}
			}
		}(i)
	}
	close(start)
	wg.Wait()

	snap := manager.GetAllConnections()
	if snap["stale"] == nil || !snap["stale"].LastUsed.After(staleTime) {
		t.Fatalf("stale 连接的 LastUsed 应已更新: got=%v staleTime=%v", snap["stale"], staleTime)
	}
	if snap["literal_only"] == nil || snap["literal_only"].LastUsed.Before(staleTime) {
		t.Fatalf("直接构造的 ConnectionInfo 应保留有效 LastUsed: %v", snap["literal_only"])
	}
	if _, ok := manager.GetConnection("missing"); ok {
		t.Fatal("不存在的 key 不应命中")
	}
}

type tableProbeConnector struct {
	queries atomic.Int32
}

func (c *tableProbeConnector) Connect(context.Context) (driver.Conn, error) {
	return &tableProbeConn{connector: c}, nil
}

func (*tableProbeConnector) Driver() driver.Driver { return pingCountingDriver{} }

type tableProbeConn struct {
	connector *tableProbeConnector
}

func (*tableProbeConn) Prepare(string) (driver.Stmt, error) { return nil, driver.ErrSkip }
func (*tableProbeConn) Close() error                        { return nil }
func (*tableProbeConn) Begin() (driver.Tx, error)           { return nil, driver.ErrSkip }
func (c *tableProbeConn) QueryContext(_ context.Context, _ string, _ []driver.NamedValue) (driver.Rows, error) {
	c.connector.queries.Add(1)
	return &tableProbeCountRows{val: 1}, nil
}

type tableProbeCountRows struct {
	val  int64
	done bool
}

func (*tableProbeCountRows) Columns() []string { return []string{"count"} }
func (*tableProbeCountRows) Close() error      { return nil }
func (r *tableProbeCountRows) Next(dest []driver.Value) error {
	if r.done {
		return io.EOF
	}
	r.done = true
	dest[0] = r.val
	return nil
}

type hotPathTableProbe struct {
	ID uint `gorm:"primaryKey"`
}

func (hotPathTableProbe) TableName() string { return "hot_path_probe" }

// TestMySQLHasTableCacheAndForceMigrateEnv 验证热路径命中 tableCache 且运行时 t.Setenv("DB_FORCE_MIGRATE", "true") 仍可生效。
func TestMySQLHasTableCacheAndForceMigrateEnv(t *testing.T) {
	connector := &tableProbeConnector{}
	sqlDB := sql.OpenDB(connector)
	t.Cleanup(func() { _ = sqlDB.Close() })
	db, err := gorm.Open(mysql.New(mysql.Config{
		Conn:                      sqlDB,
		SkipInitializeWithVersion: true,
	}), &gorm.Config{DisableAutomaticPing: true})
	if err != nil {
		t.Fatal(err)
	}

	adapter := NewMySQL(&Config{
		Host:     fmt.Sprintf("table-cache-%d", time.Now().UnixNano()),
		Port:     3306,
		Database: "hot_path",
	})
	adapter.Name = "hot_path"
	adapter.db = db
	connKey := adapter.getConnectionKey()
	cacheKey := TableCacheKey{DBPath: connKey, TableName: "hot_path_probe"}
	tableCache.Store(cacheKey, true)
	t.Cleanup(func() { tableCache.Delete(cacheKey) })

	if err := adapter.HasTable(&hotPathTableProbe{}); err != nil {
		t.Fatal(err)
	}
	if got := connector.queries.Load(); got != 0 {
		t.Fatalf("命中 tableCache 时不应查询数据库: got=%d", got)
	}

	// 运行时动态设置 DB_FORCE_MIGRATE=true 必须跳过缓存重新探测表结构
	t.Setenv("DB_FORCE_MIGRATE", "true")
	if err := adapter.HasTable(&hotPathTableProbe{}); err != nil {
		t.Fatal(err)
	}
	if got := connector.queries.Load(); got == 0 {
		t.Fatal("设置 DB_FORCE_MIGRATE=true 后必须跳过 tableCache 重新查询数据库")
	}
}
