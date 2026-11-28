// 本文件实现 MySQL 连接池生命周期、Clone 状态隔离及故障重连管理。
package oltp

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/zeromicro/go-zero/core/logx"
	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

func init() {
	// 确保全局管理器已初始化
	if connManager == nil {
		connManager = NewConnectionManager()
	}
}

// MySQL 连接管理
type MySQL struct {
	Name         string
	UpdateTime   int32
	db           *gorm.DB
	tx           *gorm.DB
	isTansaction bool
	txDBName     string
	tables       map[string]*TableMaster
	IsLog        bool
	config       *Config
	// isClone 标记此实例由 Clone() 创建，ensureValidConnection 时需用 Session 包装 *gorm.DB。
	isClone bool
}

var _ types.IDataBase = (*MySQL)(nil)

var _ types.ISchemaEnsurer = (*MySQL)(nil)

func (m *MySQL) isStrictSchema() bool {
	return (m != nil && m.config != nil && m.config.StrictSchema) || StrictSchemaEnabled()
}

func NewConnectionManager() *ConnectionManager {
	return &ConnectionManager{connections: make(map[string]*ConnectionInfo)}
}

// NewMySQL 创建 MySQL 实例
func NewMySQL(config *Config) *MySQL {
	if config == nil {
		config = DefaultConfig
	}

	return &MySQL{
		tables: make(map[string]*TableMaster),
		IsLog:  config.IsLog,
		config: config,
	}
}

func (m *MySQL) GetConfig() *Config {
	return m.config
}

// GetMaxOpenConns 实现 IMaxConcurrencyHint，返回连接池最大连接数
func (m *MySQL) GetMaxOpenConns() int {
	if m.config == nil {
		return 0
	}
	return m.config.MaxOpenConns
}

// GetSyncPoolKey 返回当前模型会命中的真实连接池标识，用于共享同步限流信号量。
func (m *MySQL) GetSyncPoolKey(data interface{}) string {
	if m == nil || m.config == nil {
		return ""
	}
	dbName := ""
	if m.config.Database != "" {
		dbName = m.config.Database
	} else if idb, ok := data.(types.IDBName); ok {
		dbName = idb.GetRemoteDBName()
		if dbName == "" {
			dbName = idb.GetLocalDBName()
		}
		if validateMySQLDBName(dbName) != nil {
			return ""
		}
	}
	if dbName == "" {
		dbName = m.Name
	}
	if validateMySQLDBName(dbName) != nil {
		return ""
	}
	return m.storageKey(dbName)
}

// ==================== 核心方法（与 SQLite 保持一致）====================

func (m *MySQL) ensureValidConnection() error {
	// 活动事务已经绑定专用连接。此时再对基础 *sql.DB 执行 Ping 会额外
	// 借用连接池槽位；当并发事务数等于 MaxOpenConns 时，所有事务都会
	// 等待不存在的下一条连接，且无法继续到 Commit/Rollback。
	// 事务连接是否有效由后续 SQL、Commit 或 Rollback 直接报告，不能在
	// 事务外重连后继续执行同一个事务。
	if m.isTansaction && m.tx != nil {
		return nil
	}
	// Clone 可能持有已被替换的池；新操作重绑当前池，活动事务仍使用原绑定连接。
	if current, ok := connManager.GetConnection(m.getConnectionKey()); ok {
		if sameConnectionPool(m.db, current) {
			return nil
		}
		m.db = current
		if m.isClone {
			m.db = current.Session(&gorm.Session{NewDB: true})
		}
		return nil
	}

	// m.db 为 nil 表示本实例尚未关联连接（懒加载），直接从连接池获取，不走重建流程
	if m.db == nil || m.isClone {
		db, err := m.GetDB()
		if err != nil {
			return err
		}
		if m.isClone {
			// clone 实例需独立 Statement，避免与其他 goroutine 共用 *gorm.DB 状态。
			m.db = db.Session(&gorm.Session{NewDB: true})
		} else {
			m.db = db
		}
		return nil
	}

	// 已绑定的 *gorm.DB 是并发安全连接池句柄。每次业务 SQL 前 Ping 会额外借用
	// 一个连接池槽位，并在池饱和时把一条 SQL 放大成两次串行排队。连接是否有效
	// 由真实操作报告；非事务只读可在连接错误后刷新重试，写入与事务不得盲目重放。
	return nil
}

// 重建连接的方法（增强版）
func (m *MySQL) recreateConnection() error {
	// 显式重建驱逐本实例所指的旧池。只读物理故障恢复已先释放本地引用，
	// 此时不会驱逐共享池，GetDB 会复用驱动仍可使用的原池。
	m.invalidateConnection()

	//  添加重试机制
	maxRetries := 3
	for i := 0; i < maxRetries; i++ {
		// 延迟重试
		if i > 0 {
			waitTime := time.Duration(i) * time.Second
			logx.Infof(" 等待 %v 后重试连接...", waitTime)
			time.Sleep(waitTime)
		}

		// 重新获取连接
		db, err := m.GetDB()
		if err != nil {
			logx.Errorf(" 第 %d 次重建连接失败: %v", i+1, err)
			if i == maxRetries-1 {
				return fmt.Errorf("重建连接失败（已重试 %d 次）: %v", maxRetries, err)
			}
			continue
		}

		m.db = db
		if m.isClone {
			m.db = db.Session(&gorm.Session{NewDB: true})
		}
		logx.Info(" 数据库连接重建成功")
		return nil
	}

	return fmt.Errorf("重建连接失败: 已达到最大重试次数")
}

// cleanupCurrentConnection 清空本实例持有的连接引用
func (m *MySQL) cleanupCurrentConnection() {
	// 只清空本实例的引用，不关闭也不从共享连接池中移除连接。
	// 原因：contManager 是全局共享的，多个 MySQL 实例可能持有同一个 *gorm.DB 引用。
	// 如果将共享连接 Close() 掉，其他实例执行查询时会得到 "database is closed"，
	// 而它们再尝试重建时又会把刚创建的新连接关掉，形成无限循环。
	m.db = nil
	m.tx = nil
	m.isTansaction = false
	m.txDBName = ""
}

// invalidateConnection 只在非事务操作确认连接错误后驱逐失效连接池引用。
// 活动事务已经绑定专用连接，不能在事务中切换到另一连接继续执行。
func (m *MySQL) invalidateConnection() {
	if m.isTansaction {
		return
	}
	connManager.RemoveIfSame(m.getConnectionKey(), m.db)
	m.db = nil
}

// forgetFailedConnection 由驱动回收坏物理连接；仅整池关闭时才驱逐共享池，写入仍不重放。
func (m *MySQL) forgetFailedConnection(cause error) {
	if m.isTansaction {
		return
	}
	if isConnectionPoolClosed(cause) {
		m.invalidateConnection()
		return
	}
	m.db = nil
}

// retryReadAfterConnectionError 保留一次只读重试；任何活动事务都不得换池或重放。
func (m *MySQL) retryReadAfterConnectionError(initial error, inTransaction bool, retry func() error) error {
	return retryReadAfterConnectionError(initial, inTransaction || m.isTansaction, func() error {
		m.forgetFailedConnection(initial)
		return m.recreateConnection()
	}, retry)
}

// retryReadAfterConnectionError 为无副作用只读操作提供一次恢复重试。
// 非连接错误和活动事务原样返回；刷新失败同时保留原始错误链。
func retryReadAfterConnectionError(initial error, inTransaction bool, refresh func() error, retry func() error) error {
	if initial == nil || inTransaction || !isConnectionError(initial) {
		return initial
	}
	if err := refresh(); err != nil {
		return errors.Join(initial, fmt.Errorf("刷新数据库连接失败: %w", err))
	}
	return retry()
}

func (m *MySQL) GetDBName(data interface{}) error {
	resolvedDBName, err := m.resolveDBName(data)
	if err != nil {
		return err
	}

	return m.applyResolvedDBName(resolvedDBName)
}

func (m *MySQL) resolveDBName(data interface{}) (string, error) {
	// 1⃣ config 中硬编码的数据库名优先级最高（静态配置场景）
	if m.config != nil && m.config.Database != "" {
		if err := validateMySQLDBName(m.config.Database); err != nil {
			return "", err
		}
		return m.config.Database, nil
	}

	// 2⃣ 从模型动态获取数据库名（多库路由场景：fail-closed，实现 IDBName 时为空/未绑定/非法即报错，不得回退 m.Name）
	if data != nil {
		if idb, ok := data.(types.IDBName); ok {
			dbName := idb.GetRemoteDBName()
			if dbName == "" {
				dbName = idb.GetLocalDBName()
			}
			if err := validateMySQLDBName(dbName); err != nil {
				return "", err
			}
			return dbName, nil
		}
	}

	// 3⃣ 仅未实现 IDBName 时（如 nil 管理调用或切片）使用并校验缓存 m.Name
	if m.Name != "" {
		if err := validateMySQLDBName(m.Name); err != nil {
			return "", err
		}
		return m.Name, nil
	}

	return "", errors.New("db name is empty: config.Database, m.Name and model.GetRemoteDBName() are all empty")
}

func (m *MySQL) applyResolvedDBName(dbName string) error {
	if m.isTansaction {
		if m.txDBName == "" {
			if dbName == "" {
				return errors.New("transaction db name is empty")
			}
			m.txDBName = dbName
		}

		if dbName != "" && dbName != m.txDBName {
			return fmt.Errorf("transaction is bound to db %s, got %s", m.txDBName, dbName)
		}

		dbName = m.txDBName
	}

	if dbName == "" {
		return errors.New("db name is empty")
	}

	if m.Name != dbName {
		m.Name = dbName
		if !m.isTansaction || m.tx == nil {
			m.db = nil
		}
	}

	return nil
}

func (m *MySQL) GetModelDB(model interface{}) (interface{}, error) {
	err := m.init(model)
	return m.db, err
}

// GetDB 获取或创建数据库连接
func (m *MySQL) GetDB() (*gorm.DB, error) {
	// 确保数据库名已设置（但允许为空，用于管理操作）
	connKey := m.getConnectionKey()
	db, err := connManager.GetOrCreate(connKey, m.newDB)
	if err != nil {
		return nil, err
	}
	m.db = db
	return db, nil
}

// 修复 init 方法 - 确保调用顺序正确
func (m *MySQL) init(data interface{}) error {
	resolvedDBName, err := m.resolveDBName(data)
	if err != nil {
		return err
	}

	if err := m.applyResolvedDBName(resolvedDBName); err != nil {
		return err
	}

	//  确保有效连接（此时 m.Name 已设置）
	if err := m.ensureValidConnection(); err != nil {
		return err
	}

	if m.isTansaction {
		if m.tx == nil {
			// Transaction() 只登记事务状态；首次数据访问时再绑定连接。
			m.tx = m.db.Begin()
			if m.tx.Error != nil {
				err := m.tx.Error
				m.tx = nil
				m.isTansaction = false
				if isConnectionError(err) {
					m.forgetFailedConnection(err)
				}
				return fmt.Errorf("懒加载事务失败: %w", err)
			}
		}
	}

	return nil
}

// newDB 创建新的数据库连接（完全对标 SQLite 配置）
func (m *MySQL) newDB() (*gorm.DB, error) {
	if m.config.InterpolateParams && m.config.Charset != "" && !strings.EqualFold(m.config.Charset, "utf8mb4") {
		return nil, errors.New("MySQL 驱动插值仅支持 utf8mb4")
	}
	var dsn string
	var db *gorm.DB
	var err error

	//  根据数据库名情况选择连接策略
	if m.Name != "" {
		// 有数据库名：先检查数据库是否存在
		tempDB, err := m.createTempConnection()
		if err != nil {
			return nil, fmt.Errorf("创建临时连接失败: %v", err)
		}

		dbExists := m.checkDatabaseExists(tempDB, m.Name)
		m.closeTempConnection(tempDB)

		if !dbExists {
			//  数据库不存在，先连接到 MySQL 服务器创建数据库
			dsn = m.buildDSN()
			db, err = gorm.Open(mysql.Open(dsn), m.getGormConfig())
			if err != nil {
				return nil, fmt.Errorf("创建数据库连接失败: %v", err)
			}

			// 创建数据库
			if err := m.ensureDatabase(db); err != nil {
				if sqlDB, e := db.DB(); e == nil {
					sqlDB.Close()
				}
				return nil, err
			}

			//  关键修复：创建数据库后，关闭连接，重新使用带数据库名的 DSN 连接
			if sqlDB, e := db.DB(); e == nil {
				sqlDB.Close()
			}
		}

		//  使用带数据库名的 DSN 连接（无论数据库是否已存在）
		dsn = m.buildDSNWithDB(m.Name)
		db, err = gorm.Open(mysql.Open(dsn), m.getGormConfig())
		if err != nil {
			return nil, fmt.Errorf("连接数据库失败: %v", err)
		}
	} else {
		// 无数据库名，连接到 MySQL 服务器（用于管理操作）
		dsn = m.buildDSN()
		db, err = gorm.Open(mysql.Open(dsn), m.getGormConfig())
		if err != nil {
			return nil, fmt.Errorf("创建 MySQL 连接失败: %v", err)
		}
	}

	// 配置连接池
	if err := m.configureConnectionPool(db); err != nil {
		if sqlDB, e := db.DB(); e == nil {
			sqlDB.Close()
		}
		return nil, err
	}

	return db, nil
}

// ==================== 辅助方法 ====================

// createTempConnection 创建临时连接（用于检查数据库是否存在）
func (m *MySQL) createTempConnection() (*gorm.DB, error) {
	return gorm.Open(mysql.Open(m.buildDSN()), &gorm.Config{
		Logger: logger.Default.LogMode(logger.Silent),
	})
}

// closeTempConnection 关闭临时连接
func (m *MySQL) closeTempConnection(db *gorm.DB) {
	if db != nil {
		if sqlDB, err := db.DB(); err == nil {
			sqlDB.Close()
		}
	}
}

// checkDatabaseExists 检查数据库是否存在
func (m *MySQL) checkDatabaseExists(db *gorm.DB, dbName string) bool {
	var count int64
	err := db.Raw("SELECT COUNT(*) FROM INFORMATION_SCHEMA.SCHEMATA WHERE SCHEMA_NAME = ?", dbName).Scan(&count).Error
	return err == nil && count > 0
}

// configureConnectionPool 配置连接池
func (m *MySQL) configureConnectionPool(db *gorm.DB) error {
	sqlDB, err := db.DB()
	if err != nil {
		return fmt.Errorf("获取底层数据库连接失败: %v", err)
	}

	sqlDB.SetMaxIdleConns(m.config.MaxIdleConns)
	sqlDB.SetMaxOpenConns(m.config.MaxOpenConns)
	sqlDB.SetConnMaxLifetime(m.config.MaxLifetime)
	sqlDB.SetConnMaxIdleTime(10 * time.Minute)

	return nil
}

// getConnectionKey 获取连接键
func (m *MySQL) getConnectionKey() string {
	// 使用 Name 而不是 config.Database，因为 Name 是最终确定的数据库名
	return m.storageKey(m.Name)
}

// ensureDatabase 确保数据库存在
func (m *MySQL) ensureDatabase(db *gorm.DB) error {
	//  验证数据库名合法性，防止非法标识符拼入 DDL
	if err := validateMySQLDBName(m.Name); err != nil {
		return fmt.Errorf("invalid database name: %w", err)
	}

	// 检查数据库是否存在
	var count int64
	err := db.Raw("SELECT COUNT(*) FROM INFORMATION_SCHEMA.SCHEMATA WHERE SCHEMA_NAME = ?", m.Name).Scan(&count).Error
	if err != nil {
		return fmt.Errorf("检查数据库失败: %v", err)
	}

	// 数据库不存在，创建它
	if count == 0 {
		charset := m.config.Charset
		if charset == "" {
			charset = "utf8mb4"
		}
		if err := validateMySQLCharset(charset); err != nil {
			return err
		}
		createSQL := fmt.Sprintf("CREATE DATABASE IF NOT EXISTS `%s` CHARACTER SET %s COLLATE %s_general_ci",
			m.Name, charset, charset)

		if err := db.Exec(createSQL).Error; err != nil {
			return fmt.Errorf("创建数据库失败: %v", err)
		}
		logx.Infof(" 创建数据库成功: %s", m.Name)
	}

	// 切换到目标数据库
	if err := db.Exec(fmt.Sprintf("USE `%s`", m.Name)).Error; err != nil {
		return fmt.Errorf("切换数据库失败: %v", err)
	}

	return nil
}

// Clone 返回一个独立事务状态的新实例，供并发 goroutine 使用。
// 底层 *sql.DB 连接池通过 Session(NewDB:true) 共享，但 GORM 的 Statement
// 是独立的，避免多 goroutine 共用同一 *gorm.DB 导致的协议错乱（commands out of sync）。
func (m *MySQL) Clone() types.IDataAction {
	clone := &MySQL{
		Name:         m.Name,
		txDBName:     "",
		tables:       m.tables, // 共享表缓存（map 只读，无并发写）
		IsLog:        m.IsLog,
		config:       m.config, // 共享配置（只读）
		isClone:      true,     // 标记为 clone，ensureValidConnection 时用 Session 包装
		isTansaction: false,
		tx:           nil,
	}
	if m.db != nil {
		// Session(NewDB:true) 创建独立 Statement 但共享底层 *sql.DB 连接池的新实例，
		// 确保并发调用 Begin / Find / Create 等时互不干扰 gorm 内部状态。
		clone.db = m.db.Session(&gorm.Session{NewDB: true})
	}
	return clone
}

// ==================== 数据库管理方法 ====================

// DeleteDB 删除数据库
func (m *MySQL) DeleteDB() error {
	if err := validateMySQLDBName(m.Name); err != nil {
		return fmt.Errorf("cannot drop database with invalid name: %w", err)
	}
	// 关闭所有连接
	if err := m.closeAllConnections(); err != nil {
		logx.Errorf("关闭数据库连接失败: %v", err)
	}

	// 清除连接缓存
	connKey := m.getConnectionKey()
	connManager.SetConnection(connKey, nil)

	// 重置当前实例的连接
	m.db = nil
	m.tx = nil
	m.isTansaction = false
	m.txDBName = ""

	// 创建临时连接用于删除数据库
	tempDB, err := gorm.Open(mysql.Open(m.buildDSN()), &gorm.Config{})
	if err != nil {
		return fmt.Errorf("创建临时连接失败: %v", err)
	}
	defer func() {
		if sqlDB, err := tempDB.DB(); err == nil {
			sqlDB.Close()
		}
	}()

	// 删除数据库
	dropSQL := fmt.Sprintf("DROP DATABASE IF EXISTS `%s`", m.Name)
	if err := tempDB.Exec(dropSQL).Error; err != nil {
		return fmt.Errorf("删除数据库失败: %v", err)
	}

	// 清除表缓存
	m.clearTableCache()

	logx.Infof(" 成功删除数据库: %s", m.Name)
	return nil
}

// RecreateConnection 重建连接
func (m *MySQL) RecreateConnection() error {
	return m.recreateConnection()
}

// closeAllConnections 关闭所有数据库连接
func (m *MySQL) closeAllConnections() error {
	lastError := closeTxAndDB(m.tx, m.db)
	m.tx = nil
	m.isTansaction = false
	m.txDBName = ""
	m.db = nil
	return lastError
}

// clearTableCache 清除表缓存
func (m *MySQL) clearTableCache() {
	clearTableCacheByPath(m.getConnectionKey())
}

func (m *MySQL) storageKey(name string) string {
	return mysqlConnectionIdentity(m.config, name)
}
