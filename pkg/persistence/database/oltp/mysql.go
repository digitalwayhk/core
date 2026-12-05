// 本文件实现 MySQL 数据访问、事务连接绑定及共享池故障恢复。
package oltp

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/utils"
	"github.com/zeromicro/go-zero/core/logx"

	"gorm.io/driver/mysql"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

func init() {
	// 确保全局管理器已初始化
	if connManager == nil {
		connManager = NewConnectionManager()
	}
}

// MySQL 配置
type Config struct {
	Host         string
	Port         int
	Username     string
	Password     string
	Database     string
	Charset      string
	ParseTime    bool
	Loc          string
	MaxIdleConns int
	MaxOpenConns int
	MaxLifetime  time.Duration
	IsLog        bool
	// InterpolateParams 显式启用驱动插值；仅支持已验证的 utf8mb4，默认关闭。
	InterpolateParams bool
}

func (c *Config) MysqlDSN() string {
	if c.Charset == "" {
		c.Charset = "utf8mb4"
	}
	if c.ParseTime == false {
		c.ParseTime = true
	}
	if c.Loc == "" {
		c.Loc = "Local"
	}
	dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=%s&parseTime=%t&loc=%s",
		c.Username, c.Password, c.Host, c.Port, c.Database, c.Charset, c.ParseTime, c.Loc)
	if c.MaxIdleConns > 0 {
		dsn += "&maxIdleConns=" + strconv.Itoa(c.MaxIdleConns)
	}
	if c.MaxOpenConns > 0 {
		dsn += "&maxOpenConns=" + strconv.Itoa(c.MaxOpenConns)
	}
	if c.MaxLifetime > 0 {
		dsn += "&maxLifetime=" + c.MaxLifetime.String()
	}
	if c.IsLog {
		dsn += "&isLog=true"
	}
	if c.InterpolateParams {
		dsn += "&interpolateParams=true"
	}
	return dsn
}
func (c *Config) SetMysqlDSN(dsn string) error {
	// 例: user:pass@tcp(host:3306)/dbname?charset=utf8mb4&parseTime=True&loc=Local
	upAndRest := strings.SplitN(dsn, "@tcp(", 2)
	if len(upAndRest) != 2 {
		return errors.New("invalid DSN format")
	}
	userPass := upAndRest[0]
	rest := upAndRest[1]

	// 用户名和密码
	userParts := strings.SplitN(userPass, ":", 2)
	if len(userParts) != 2 {
		return errors.New("invalid DSN user:pass format")
	}
	c.Username = userParts[0]
	c.Password = userParts[1]

	// host:port)/dbname?params
	hostAndDb := strings.SplitN(rest, ")/", 2)
	if len(hostAndDb) != 2 {
		return errors.New("invalid DSN format")
	}

	hostPort := strings.TrimSuffix(hostAndDb[0], ")")
	hostPortParts := strings.SplitN(hostPort, ":", 2)
	if len(hostPortParts) != 2 {
		return errors.New("invalid DSN host:port format")
	}
	c.Host = hostPortParts[0]
	fmt.Sscanf(hostPortParts[1], "%d", &c.Port)

	// dbname?params
	dbAndParams := strings.SplitN(hostAndDb[1], "?", 2)
	c.Database = dbAndParams[0]
	// if c.Database == "" {
	// 	return errors.New("invalid DSN: database name is empty")
	// }
	// 解析参数
	if len(dbAndParams) == 2 {
		params := dbAndParams[1]
		for _, kv := range strings.Split(params, "&") {
			kvParts := strings.SplitN(kv, "=", 2)
			if len(kvParts) != 2 {
				continue
			}
			switch kvParts[0] {
			case "interpolateParams":
				value, err := strconv.ParseBool(kvParts[1])
				if err != nil {
					return errors.New("invalid interpolateParams value")
				}
				c.InterpolateParams = value
			case "charset":
				c.Charset = kvParts[1]
			case "parseTime":
				c.ParseTime = strings.EqualFold(kvParts[1], "true")
			case "loc":
				c.Loc = kvParts[1]
			case "maxIdleConns":
				if v, err := strconv.Atoi(kvParts[1]); err == nil {
					c.MaxIdleConns = v
				}
			case "maxOpenConns":
				if v, err := strconv.Atoi(kvParts[1]); err == nil {
					c.MaxOpenConns = v
				}
			case "maxLifetime":
				if v, err := time.ParseDuration(kvParts[1]); err == nil {
					c.MaxLifetime = v
				}
			case "isLog":
				c.IsLog = strings.EqualFold(kvParts[1], "true")
			}
		}
	}
	return nil
}

// 默认配置
var DefaultConfig = &Config{
	Host:         "localhost",
	Port:         3306,
	Username:     "root",
	Password:     "",
	Database:     "test",
	Charset:      "utf8mb4",
	ParseTime:    true,
	Loc:          "Local",
	MaxIdleConns: 5,
	MaxOpenConns: 10,
	MaxLifetime:  30 * time.Minute,
	IsLog:        false,
}

// MySQL 连接管理
type MySQL struct {
	Name         string
	UpdateTime   int32
	db           *gorm.DB
	tx           *gorm.DB
	txOptions    *sql.TxOptions
	isTansaction bool
	txDBName     string
	tables       map[string]*TableMaster
	IsLog        bool
	config       *Config
	// isClone 标记此实例由 Clone() 创建，ensureValidConnection 时需用 Session 包装 *gorm.DB。
	isClone bool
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

func validateMySQLDBName(name string) error {
	if name == "" {
		return errors.New("db name is empty")
	}
	if name == "__unbound_market__" {
		return errors.New("db name is unbound")
	}
	if len(name) > 64 {
		return fmt.Errorf("invalid mysql database name: %q", name)
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_' || c == '-') {
			return fmt.Errorf("invalid mysql database name: %q", name)
		}
	}
	return nil
}

func validateMySQLCharset(charset string) error {
	if len(charset) == 0 || len(charset) > 32 {
		return fmt.Errorf("invalid mysql charset: %q", charset)
	}
	for i := 0; i < len(charset); i++ {
		c := charset[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '_') {
			return fmt.Errorf("invalid mysql charset: %q", charset)
		}
	}
	return nil
}

// ==================== 核心方法（与 SQLite 保持一致）====================

func (m *MySQL) ensureValidConnection() error {
	_, err := m.ensureValidConnectionWithKey()
	return err
}

func (m *MySQL) ensureValidConnectionWithKey() (string, error) {
	// 活动事务已经绑定专用连接。此时再对基础 *sql.DB 执行 Ping 会额外
	// 借用连接池槽位；当并发事务数等于 MaxOpenConns 时，所有事务都会
	// 等待不存在的下一条连接，且无法继续到 Commit/Rollback。
	// 事务连接是否有效由后续 SQL、Commit 或 Rollback 直接报告，不能在
	// 事务外重连后继续执行同一个事务。
	if m.isTansaction && m.tx != nil {
		return "", nil
	}
	connKey := m.getConnectionKey()
	// Clone 可能持有已被替换的池；新操作重绑当前池，活动事务仍使用原绑定连接。
	if current, ok := connManager.GetConnection(connKey); ok {
		if sameConnectionPool(m.db, current) {
			return connKey, nil
		}
		m.db = current
		if m.isClone {
			m.db = current.Session(&gorm.Session{NewDB: true})
		}
		return connKey, nil
	}

	// m.db 为 nil 表示本实例尚未关联连接（懒加载），直接从连接池获取，不走重建流程
	if m.db == nil || m.isClone {
		db, err := m.getDBWithKey(connKey)
		if err != nil {
			return "", err
		}
		if m.isClone {
			// clone 实例需独立 Statement，避免与其他 goroutine 共用 *gorm.DB 状态。
			m.db = db.Session(&gorm.Session{NewDB: true})
		} else {
			m.db = db
		}
		return connKey, nil
	}

	// 已绑定的 *gorm.DB 是并发安全连接池句柄。每次业务 SQL 前 Ping 会额外借用
	// 一个连接池槽位，并在池饱和时把一条 SQL 放大成两次串行排队。连接是否有效
	// 由真实操作报告；非事务只读可在连接错误后刷新重试，写入与事务不得盲目重放。
	return connKey, nil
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

// 延迟表检查方法
func (m *MySQL) ensureTable(data interface{}) error {
	return m.ensureTableWithKey(data, "")
}

func (m *MySQL) ensureTableWithKey(data interface{}, connKey string) error {
	err := m.hasTableWithResolved(data, true, connKey)
	return m.retryReadAfterConnectionError(err, m.isTansaction, func() error {
		// HasTable 在表缺失时会执行幂等建表/补列；连接错误发生在首次尝试时，
		// 刷新后仍由同一框架迁移契约收敛并发建表结果。
		return m.hasTableWithResolved(data, false, "")
	})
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
	return m.getDBWithKey(m.getConnectionKey())
}

func (m *MySQL) getDBWithKey(connKey string) (*gorm.DB, error) {
	db, err := connManager.GetOrCreate(connKey, m.newDB)
	if err != nil {
		return nil, err
	}
	m.db = db
	return db, nil
}

// 修复 init 方法 - 确保调用顺序正确
func (m *MySQL) init(data interface{}) error {
	_, err := m.initModel(data)
	return err
}

func (m *MySQL) initModel(data interface{}) (string, error) {
	resolvedDBName, err := m.resolveDBName(data)
	if err != nil {
		return "", err
	}

	if err := m.applyResolvedDBName(resolvedDBName); err != nil {
		return "", err
	}

	// 确保有效连接（此时 m.Name 已设置）
	connKey, err := m.ensureValidConnectionWithKey()
	if err != nil {
		return "", err
	}

	if m.isTansaction {
		if m.tx == nil {
			// Transaction() 只登记事务状态；首次数据访问时再绑定连接。
			if m.txOptions != nil {
				m.tx = m.db.Begin(m.txOptions)
			} else {
				m.tx = m.db.Begin()
			}
			if m.tx.Error != nil {
				err := m.tx.Error
				m.tx = nil
				m.txOptions = nil
				m.isTansaction = false
				if isConnectionError(err) {
					m.forgetFailedConnection(err)
				}
				return "", fmt.Errorf("懒加载事务失败: %w", err)
			}
		}
	}

	return connKey, nil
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

// ==================== DSN 构建 ====================

// buildDSN 构建不带数据库名的 DSN（用于管理操作或创建数据库）
func (m *MySQL) buildDSN() string {
	return m.buildDSNWithDB("")
}

// buildDSNWithDB 只读配置构建DSN，默认化不得与并发连接池身份读取竞争。
func (m *MySQL) buildDSNWithDB(dbName string) string {
	charset := m.config.Charset
	if charset == "" {
		charset = "utf8mb4"
	}
	loc := m.config.Loc
	if loc == "" {
		loc = "Local"
	}
	dsn := fmt.Sprintf("%s:%s@tcp(%s:%d)/%s?charset=%s&parseTime=true&loc=%s", m.config.Username, m.config.Password, m.config.Host, m.config.Port, dbName, charset, loc)
	if m.config.InterpolateParams {
		dsn += "&interpolateParams=true"
	}
	return dsn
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

// getGormConfig 获取 GORM 配置
func (m *MySQL) getGormConfig() *gorm.Config {
	return &gorm.Config{
		DisableForeignKeyConstraintWhenMigrating: true,
		NamingStrategy: schema.NamingStrategy{
			SingularTable: true,
			//NoLowerCase:   true,
		},
		PrepareStmt:              false,
		DisableAutomaticPing:     false,
		DisableNestedTransaction: true,
		SkipDefaultTransaction:   true,
		Logger:                   m.getLogger(),
	}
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

// getLogger 获取日志配置
func (m *MySQL) getLogger() logger.Interface {
	if m.IsLog {
		return logger.Default.LogMode(logger.Info)
	}
	return logger.Default.LogMode(logger.Error)
}

// HasTable 检查并创建表（增强版）
func (m *MySQL) HasTable(model interface{}) error {
	return m.hasTableWithResolved(model, false, "")
}

func (m *MySQL) hasTableWithResolved(model interface{}, dbNameResolved bool, connKey string) error {
	if !dbNameResolved {
		if err := m.GetDBName(model); err != nil {
			return err
		}
	}

	if m.db == nil {
		if connKey != "" {
			if _, err := m.getDBWithKey(connKey); err != nil {
				return err
			}
		} else if _, err := m.GetDB(); err != nil {
			return err
		}
	}

	modelType := reflect.TypeOf(model)
	if modelType == nil {
		return errors.New("模型为 nil")
	}

	pointerDepth := 0
	finalType := modelType
	for finalType.Kind() == reflect.Ptr {
		finalType = finalType.Elem()
		pointerDepth++
	}

	if finalType.Kind() != reflect.Struct {
		return errors.New("模型必须是结构体类型")
	}

	if pointerDepth > 1 {
		return errors.New("模型不能是多级指针")
	}

	if connKey == "" {
		connKey = m.getConnectionKey()
	}
	tableName := modelTableName(m.db.NamingStrategy, finalType)
	cacheKey := TableCacheKey{
		DBPath:    connKey,
		TableName: tableName,
	}

	// DB_FORCE_MIGRATE=true 时跳过缓存，强制检查并重建/修改表（用于开发调试或上线前结构同步）
	forceMigrate := os.Getenv("DB_FORCE_MIGRATE") == "true"

	if !forceMigrate {
		// 命中缓存：表已确认存在且迁移完毕，直接返回
		if _, cached := tableCache.Load(cacheKey); cached {
			return nil
		}
	}

	if m.isTansaction {
		// 事务内严禁执行 CreateTable / safeAutoMigrate 等会引发 MySQL 隐式提交的 DDL；
		// 仅通过当前连接查询表是否存在，存在则写入缓存，缺失则立即报错。
		queryDB := m.tx
		if queryDB == nil {
			queryDB = m.db
		}
		if queryDB == nil {
			return errors.New("transaction database connection is nil")
		}
		var count int64
		if err := queryDB.Raw("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?",
			m.Name, tableName).Scan(&count).Error; err != nil {
			return err
		}
		if count > 0 {
			tableCache.Store(cacheKey, true)
			return nil
		}
		return fmt.Errorf("表 %s.%s 不存在，事务内禁止执行建表 DDL", m.Name, tableName)
	}

	migrationLock.Lock()
	defer migrationLock.Unlock()

	if !forceMigrate {
		// 双检锁：加锁后再判断一次缓存，防止并发重复迁移
		if _, cached := tableCache.Load(cacheKey); cached {
			return nil
		}
	}

	// 查询数据库确认表是否真实存在
	var count int64
	err := m.db.Raw("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?",
		m.Name, tableName).Scan(&count).Error

	if err != nil {
		logx.Errorf("检查表是否存在失败: %s.%s, 错误: %v", m.Name, tableName, err)
		return err
	}

	// 表已存在，检查并补全字段/索引
	if count > 0 {
		modelForMigration := reflect.New(finalType).Interface()
		if err := m.safeAutoMigrate(modelForMigration, tableName); err != nil {
			logx.Errorf("更新表结构失败: %s, 错误: %v", tableName, err)
			// 不返回错误，允许继续使用现有表
		}

		tableCache.Store(cacheKey, true)
		return m.processNestedTablesOptimized(modelForMigration, make(map[string]bool), 0, 2)
	}

	// 表不存在，创建表
	logx.Infof(" 表不存在，开始创建: %s.%s", m.Name, tableName)

	modelForMigration := reflect.New(finalType).Interface()
	migrator := m.db.Migrator()

	if err := migrator.CreateTable(modelForMigration); err != nil {
		errStr := err.Error()

		// 并发场景：其他进程/goroutine 已建好了
		if strings.Contains(errStr, "already exists") || strings.Contains(errStr, "Error 1050") {
			logx.Infof(" 表已被其他进程创建: %s", tableName)
			tableCache.Store(cacheKey, true)
			return m.processNestedTablesOptimized(modelForMigration, make(map[string]bool), 0, 2)
		}

		// 其他错误：直接返回，不再调 safeAutoMigrate。
		// safeAutoMigrate 只负责给已存在的表补列/索引，对不存在的表
		// 它会把所有 AddColumn 错误静默吞掉并返回 nil，误导调用方。
		logx.Errorf("CreateTable 失败: %s.%s, 错误: %v", m.Name, tableName, err)
		return err
	}

	//  再次验证表是否创建成功
	var verifyCount int64
	err = m.db.Raw("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?",
		m.Name, tableName).Scan(&verifyCount).Error

	if err != nil || verifyCount == 0 {
		tableCache.Delete(cacheKey)
		return fmt.Errorf("表创建失败或验证失败: %s.%s", m.Name, tableName)
	}

	logx.Infof(" 表创建成功: %s.%s", m.Name, tableName)
	tableCache.Store(cacheKey, true)

	return m.processNestedTablesOptimized(modelForMigration, make(map[string]bool), 0, 2)
}

// processNestedTablesOptimized 优化嵌套表处理（与 SQLite 完全一致）
func (m *MySQL) processNestedTablesOptimized(model interface{}, processed map[string]bool, depth, maxDepth int) error {
	if depth >= maxDepth {
		return nil
	}

	typeName := utils.GetTypeName(model)
	if processed[typeName] {
		return nil
	}
	processed[typeName] = true

	utils.DeepForItem(model, func(field, parent reflect.StructField, kind utils.TypeKind) {
		for _, directive := range strings.Split(field.Tag.Get("gorm"), ";") {
			directive = strings.TrimSpace(strings.ToLower(directive))
			if directive == "-" || directive == "-:migration" || directive == "-:all" {
				return
			}
		}
		if kind == utils.Array {
			t := field.Type.Elem()
			if t.Kind() == reflect.Ptr {
				t = t.Elem()
			}
			if t.Kind() != reflect.Struct {
				return
			}

			name1 := t.Name()
			pname := utils.GetTypeName(model)
			if name1 == pname {
				return
			}

			nestedTableName := modelTableName(m.db.NamingStrategy, t)
			var tableExists int64
			err := m.db.Raw("SELECT COUNT(*) FROM information_schema.tables WHERE table_schema = ? AND table_name = ?",
				m.Name, nestedTableName).Scan(&tableExists).Error

			if err != nil {
				logx.Errorf("检查嵌套表失败: %s, 错误: %v", nestedTableName, err)
				return
			}

			obj := reflect.New(t).Interface()

			if tableExists == 0 {
				//  表不存在，使用 CreateTable 创建
				migrator := m.db.Migrator()
				if err := migrator.CreateTable(obj); err != nil {
					logx.Errorf("创建嵌套表失败: %s -> %s, 错误: %v", pname, name1, err)
					return
				}
				logx.Infof(" 创建嵌套表成功: %s", nestedTableName)
			} else {
				//  表已存在，使用安全的迁移方式
				if err := m.safeAutoMigrate(obj, nestedTableName); err != nil {
					logx.Errorf("迁移嵌套表失败: %s, 错误: %v", nestedTableName, err)
					return
				}
			}

			// 递归处理更深层的嵌套
			m.processNestedTablesOptimized(obj, processed, depth+1, maxDepth)
		}
	})

	return nil
}

// safeAutoMigrate 安全的自动迁移方法（完全重写）
func (m *MySQL) safeAutoMigrate(model interface{}, tableName string) error {
	migrator := m.db.Migrator()

	//  获取模型的 schema 信息
	stmt := &gorm.Statement{DB: m.db}
	if err := stmt.Parse(model); err != nil {
		return err
	}

	//  手动添加缺失的列（不使用 AutoMigrate）
	for _, field := range stmt.Schema.Fields {
		if field.DBName == "" {
			continue
		}

		// 检查列是否存在
		hasColumn := migrator.HasColumn(model, field.DBName)
		if !hasColumn {
			// 只添加新列
			if err := migrator.AddColumn(model, field.DBName); err != nil {
				errStr := err.Error()
				// 忽略列已存在的错误
				if !strings.Contains(errStr, "Duplicate column") &&
					!strings.Contains(errStr, "Error 1060") {
					logx.Errorf("添加列失败: %s.%s - %v", tableName, field.DBName, err)
				}
			} else {
				logx.Infof(" 添加新列: %s.%s", tableName, field.DBName)
			}
		}
	}

	//  手动创建索引（跳过已存在的）
	for _, idx := range stmt.Schema.ParseIndexes() {
		if !migrator.HasIndex(model, idx.Name) {
			if err := migrator.CreateIndex(model, idx.Name); err != nil {
				errStr := err.Error()
				// 忽略：索引已存在、重复键、重复值（表中已有重复数据无法建唯一索引）
				if !strings.Contains(errStr, "Duplicate key") &&
					!strings.Contains(errStr, "Error 1061") &&
					!strings.Contains(errStr, "already exists") &&
					!strings.Contains(errStr, "Error 1062") &&
					!strings.Contains(errStr, "Duplicate entry") {
					logx.Infof(" 创建索引失败（忽略）: %s.%s - %v", tableName, idx.Name, err)
				}
			} else {
				logx.Infof(" 创建索引: %s.%s", tableName, idx.Name)
			}
		}
	}

	logx.Infof(" 表迁移完成: %s", tableName)
	return nil
}

// ==================== 数据操作方法（与 SQLite 完全一致）====================

func (m *MySQL) Load(item *types.SearchItem, result interface{}) error {
	connKey, err := m.initModel(item.Model)
	if err != nil {
		return err
	}
	err = m.ensureTableWithKey(item.Model, connKey)
	if err != nil {
		return err
	}
	if item.IsStatistical {
		runSum := func() error {
			if m.isTansaction && m.tx != nil {
				return sum(m.tx, item, result)
			}
			return sum(m.db, item, result)
		}
		return m.retryReadAfterConnectionError(runSum(), m.isTansaction, runSum)
	}

	runLoad := func() error {
		if m.isTansaction && m.tx != nil {
			return load(m.tx, item, result)
		}
		return load(m.db, item, result)
	}

	loadErr := runLoad()
	if loadErr != nil && !m.isTansaction && m.isTableNotExistsError(loadErr) {
		// ensureTable 建表后仍收到 Error 1146（极罕见，如并发 DROP 或路由切库）
		// 清除缓存强制重建，然后重试一次（事务内禁止执行建表 DDL）
		logx.Infof(" Load 检测到表不存在，尝试重建: %v", loadErr)
		tableName := modelTableName(m.db.NamingStrategy, reflect.TypeOf(item.Model))
		if connKey == "" {
			connKey = m.getConnectionKey()
		}
		tableCache.Delete(TableCacheKey{DBPath: connKey, TableName: tableName})
		if rebuildErr := m.ensureTableWithKey(item.Model, connKey); rebuildErr != nil {
			return loadErr
		}
		return runLoad()
	}
	return m.retryReadAfterConnectionError(loadErr, m.isTansaction, runLoad)
}

func (m *MySQL) Raw(sql string, data interface{}) error {
	obj := utils.NewArrayItem(data)
	err := m.init(obj)
	if err != nil {
		return err
	}
	runRaw := func() error {
		db := m.db
		if m.isTansaction && m.tx != nil {
			db = m.tx
		}
		return db.Raw(sql).Scan(data).Error
	}
	return m.retryReadAfterConnectionError(runRaw(), m.isTansaction, runRaw)
}

func (m *MySQL) Exec(sql string, data interface{}) error {
	err := m.init(data)
	if err != nil {
		return err
	}
	execDB := m.db
	if m.isTansaction && m.tx != nil {
		execDB = m.tx
	}
	err = execDB.Exec(sql, data).Error
	if !m.isTansaction && isConnectionError(err) {
		// Exec 可承载任意写入，连接错误时提交结果未知，不得自动重放。
		m.forgetFailedConnection(err)
	}
	return err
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
		txOptions:    nil,
	}
	if m.db != nil {
		// Session(NewDB:true) 创建独立 Statement 但共享底层 *sql.DB 连接池的新实例，
		// 确保并发调用 Begin / Find / Create 等时互不干扰 gorm 内部状态。
		clone.db = m.db.Session(&gorm.Session{NewDB: true})
	}
	return clone
}

func (m *MySQL) Transaction() error {
	if m.isTansaction {
		return nil
	}
	m.tx = nil
	m.txOptions = nil
	m.isTansaction = true
	if m.config != nil && m.config.Database != "" {
		m.txDBName = m.config.Database
	} else {
		m.txDBName = ""
	}
	return nil
}

// TransactionWithOptions 按显式 sql.TxOptions（如 READ COMMITTED）开启懒加载事务。
func (m *MySQL) TransactionWithOptions(opts *sql.TxOptions) error {
	if m.isTansaction {
		return nil
	}
	if err := m.Transaction(); err != nil {
		return err
	}
	m.txOptions = opts
	return nil
}

// errorHandler 错误处理（MySQL 版本 - 增强版）
func (m *MySQL) errorHandler(err error, data interface{}, fn func(db *gorm.DB, data interface{}) error) error {
	if m.isTansaction {
		// 事务内禁止执行 HasTable/CreateTable 等 DDL（会隐式提交）或向 m.db 重放写入
		if err == nil && m.tx != nil {
			return fn(m.tx, data)
		}
		return err
	}
	if err == nil {
		return fn(m.db, data)
	}

	// MySQL 特定的错误检查
	errStr := err.Error()

	//  表不存在错误
	if strings.Contains(errStr, "doesn't exist") || strings.Contains(errStr, "Error 1146") {
		logx.Infof(" 检测到表不存在错误，尝试创建表: %v", err)

		// 清除表缓存
		if m.Name != "" {
			modelType := reflect.TypeOf(data)
			if modelType.Kind() == reflect.Ptr {
				modelType = modelType.Elem()
			}
			tableName := modelTableName(m.db.NamingStrategy, modelType)
			cacheKey := TableCacheKey{
				DBPath:    m.getConnectionKey(),
				TableName: tableName,
			}
			tableCache.Delete(cacheKey)
			logx.Infof(" 清除表缓存: %s.%s", m.Name, tableName)
		}

		// 强制创建表
		if err := m.HasTable(data); err != nil {
			logx.Errorf(" 自动创建表失败: %v", err)
			return err
		}

		// 重试操作
		logx.Infof(" 表创建成功，重试操作...")
		return fn(m.db, data)
	}

	//  字段不存在或其他结构问题
	if strings.Contains(errStr, "Unknown column") ||
		strings.Contains(errStr, "Column") && strings.Contains(errStr, "cannot be null") {
		logx.Infof(" 检测到字段错误，尝试更新表结构: %v", err)

		if err := m.HasTable(data); err != nil {
			return err
		}

		return fn(m.db, data)
	}

	//  数据库不存在错误（Error 1049: Unknown database）。
	// 场景：DB 被运行时删除（如 APP_ENV=test 清库操作）。
	// 常规读写不做预先 Ping，且 server 级 Ping 也无法证明具体库存在，
	// 因此在真实 SQL 返回 1049 时主动重建库 + 重连。
	if !m.isTansaction && (strings.Contains(errStr, "Unknown database") || strings.Contains(errStr, "Error 1049")) {
		logx.Infof(" 检测到数据库不存在，尝试重建数据库并重连: %v", err)

		// 清除连接缓存，让 newDB() 重新走 checkDatabaseExists → ensureDatabase 流程
		connKey := m.getConnectionKey()
		connManager.SetConnection(connKey, nil)
		m.cleanupCurrentConnection()

		if rebuildErr := m.recreateConnection(); rebuildErr != nil {
			logx.Errorf(" 数据库重建失败: %v", rebuildErr)
			return rebuildErr
		}

		// 确保表存在
		if tableErr := m.ensureTable(data); tableErr != nil {
			logx.Errorf(" 重建数据库后建表失败: %v", tableErr)
			return tableErr
		}

		logx.Infof(" 数据库重建成功，重试操作...")
		return fn(m.db, data)
	}

	// 连接级错误下写入的提交结果可能未知。非事务写只释放本地引用并返回原错误，
	// 由上层业务幂等边界决定是否重试；活动事务保持原连接并由 Rollback 收敛。
	if !m.isTansaction && isConnectionError(err) {
		logx.Infof(" 检测到写入连接错误，释放失效引用但不自动重放: %v", err)
		m.forgetFailedConnection(err)
		return err
	}

	return err
}

// ==================== 插入方法优化 ====================

// Insert 插入数据（延迟表检查优化）
func (m *MySQL) Insert(data interface{}) error {
	err := m.init(data)
	if err != nil {
		return normalizePersistenceError(err)
	}

	//  优化：先尝试插入，失败时再检查表
	if rowcode, ok := data.(types.IRowCode); ok {
		rowcode.SetHashcode(rowcode.GetHash())
	}

	var insertErr error
	if m.isTansaction {
		insertErr = createData(m.tx, data)
	} else {
		insertErr = createData(m.db, data)
	}

	//  只有在插入失败时才检查表
	if insertErr != nil {
		if m.isTansaction {
			return normalizePersistenceError(insertErr)
		}
		// 检查是否是"表不存在"错误
		if m.isTableNotExistsError(insertErr) {
			// 创建表
			if err := m.ensureTable(data); err != nil {
				return normalizePersistenceError(err)
			}

			// 重试插入
			if m.isTansaction {
				return normalizePersistenceError(createData(m.tx, data))
			}
			return normalizePersistenceError(createData(m.db, data))
		}

		// 其他类型的错误，尝试自动修复
		return normalizePersistenceError(m.errorHandler(insertErr, data, createData))
	}

	return nil
}

// isTableNotExistsError 判断是否是"表不存在"错误
func (m *MySQL) isTableNotExistsError(err error) bool {
	if err == nil {
		return false
	}

	errStr := err.Error()
	return strings.Contains(errStr, "Table") && strings.Contains(errStr, "doesn't exist") ||
		strings.Contains(errStr, "Error 1146") // MySQL 错误码：表不存在
}

// isConnectionError 判断是否是连接级错误（坏连接、MySQL 协议失步等）。
// go-sql-driver 的 "commands out of sync" / "invalid connection" 不返回 driver.ErrBadConn，
// 所以不能依赖 database/sql 自动重试；本适配器仅对无副作用读恢复一次，写入由业务幂等边界决定。
func isConnectionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, driver.ErrBadConn) || errors.Is(err, sql.ErrConnDone) || errors.Is(err, gorm.ErrInvalidDB) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "bad connection") ||
		strings.Contains(s, "invalid connection") ||
		strings.Contains(s, "database is closed") ||
		strings.Contains(s, "commands out of sync") ||
		strings.Contains(s, "broken pipe") ||
		strings.Contains(s, "connection reset by peer")
}

// Update 更新数据（同样优化）
func (m *MySQL) Update(data interface{}) error {
	err := m.init(data)
	if err != nil {
		return normalizePersistenceError(err)
	}

	if rowcode, ok := data.(types.IRowCode); ok {
		rowcode.SetHashcode(rowcode.GetHash())
	}

	var updateErr error
	if m.isTansaction {
		updateErr = updateData(m.tx, data)
	} else {
		updateErr = updateData(m.db, data)
	}

	if updateErr != nil {
		if m.isTansaction {
			return normalizePersistenceError(updateErr)
		}
		if m.isTableNotExistsError(updateErr) {
			if err := m.ensureTable(data); err != nil {
				return normalizePersistenceError(err)
			}

			if m.isTansaction {
				return normalizePersistenceError(updateData(m.tx, data))
			}
			return normalizePersistenceError(updateData(m.db, data))
		}
		return normalizePersistenceError(m.errorHandler(updateErr, data, updateData))
	}

	return nil
}

// Delete 删除数据（同样优化）
func (m *MySQL) Delete(data interface{}) error {
	err := m.init(data)
	if err != nil {
		return normalizePersistenceError(err)
	}

	var deleteErr error
	if m.isTansaction {
		deleteErr = deleteData(m.tx, data)
	} else {
		deleteErr = deleteData(m.db, data)
	}

	if deleteErr != nil {
		if m.isTableNotExistsError(deleteErr) {
			// 删除操作遇到表不存在，直接返回成功（表都不存在了）
			return nil
		}
		if m.isTansaction {
			return normalizePersistenceError(deleteErr)
		}
		return normalizePersistenceError(m.errorHandler(deleteErr, data, deleteData))
	}

	return nil
}

func (m *MySQL) Commit() error {
	m.isTansaction = false
	m.txOptions = nil
	m.txDBName = ""
	if m.tx != nil {
		err := m.tx.Commit().Error
		m.tx = nil
		return err
	}
	return nil
}

func (m *MySQL) GetRunDB() interface{} {
	return m.db
}

func (m *MySQL) Rollback() error {
	// 始终重置事务状态，防止回滚失败（如连接已断）时 isTansaction 残留，
	// 导致后续逐条降级操作误入事务分支开启未提交的新事务。
	defer func() {
		m.tx = nil
		m.txOptions = nil
		m.isTansaction = false
		m.txDBName = ""
	}()
	if m.tx != nil {
		return m.tx.Rollback().Error
	}
	return nil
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
	var lastError error

	// 关闭事务连接
	if m.tx != nil {
		if tx := m.tx.Rollback(); tx != nil {
			logx.Errorf("回滚事务失败: %v", tx.Error)
			lastError = tx.Error
		}
		m.tx = nil
		m.isTansaction = false
		m.txDBName = ""
	}

	// 关闭主数据库连接
	if m.db != nil {
		if sqlDB, err := m.db.DB(); err == nil {
			if err := sqlDB.Close(); err != nil {
				logx.Errorf("关闭数据库连接失败: %v", err)
				lastError = err
			}
		}
		m.db = nil
	}

	return lastError
}

// clearTableCache 清除表缓存
func (m *MySQL) clearTableCache() {
	tableCache.Range(func(key, value interface{}) bool {
		if cacheKey, ok := key.(TableCacheKey); ok {
			if cacheKey.DBPath == m.getConnectionKey() {
				tableCache.Delete(key)
			}
		}
		return true
	})
}

// Exists 判断数据行是否存在
func (m *MySQL) Exists(data interface{}) (bool, error) {
	connKey, err := m.initModel(data)
	if err != nil {
		return false, err
	}

	// 确保表存在
	if err := m.ensureTableWithKey(data, connKey); err != nil {
		return false, err
	}

	var db *gorm.DB
	if m.isTansaction {
		db = m.tx
	} else {
		db = m.db
	}

	//  调用通用方法
	exists, readErr := existsData(db, data)
	if readErr == nil || m.isTansaction || !isConnectionError(readErr) {
		return exists, readErr
	}
	readErr = m.retryReadAfterConnectionError(readErr, false, func() error {
		exists, readErr = existsData(m.db, data)
		return readErr
	})
	return exists, readErr
}

// ExistsByCondition 根据自定义条件判断数据行是否存在
func (m *MySQL) ExistsByCondition(model interface{}, condition string, args ...interface{}) (bool, error) {
	connKey, err := m.initModel(model)
	if err != nil {
		return false, err
	}

	// 确保表存在
	if err := m.ensureTableWithKey(model, connKey); err != nil {
		return false, err
	}

	var db *gorm.DB
	if m.isTansaction {
		db = m.tx
	} else {
		db = m.db
	}

	//  调用通用方法
	exists, readErr := existsByCondition(db, model, condition, args...)
	if readErr == nil || m.isTansaction || !isConnectionError(readErr) {
		return exists, readErr
	}
	readErr = m.retryReadAfterConnectionError(readErr, false, func() error {
		exists, readErr = existsByCondition(m.db, model, condition, args...)
		return readErr
	})
	return exists, readErr
}

// ExistsByHashcode 根据 hashcode 判断数据行是否存在（快速方法）
func (m *MySQL) ExistsByHashcode(model interface{}, hashcode string) (bool, error) {
	connKey, err := m.initModel(model)
	if err != nil {
		return false, err
	}

	// 确保表存在
	if err := m.ensureTableWithKey(model, connKey); err != nil {
		return false, err
	}

	var db *gorm.DB
	if m.isTansaction {
		db = m.tx
	} else {
		db = m.db
	}

	//  调用通用方法
	exists, readErr := existsByHashcode(db, model, hashcode)
	if readErr == nil || m.isTansaction || !isConnectionError(readErr) {
		return exists, readErr
	}
	readErr = m.retryReadAfterConnectionError(readErr, false, func() error {
		exists, readErr = existsByHashcode(m.db, model, hashcode)
		return readErr
	})
	return exists, readErr
}

// ExistsByID 根据 ID 判断数据行是否存在（快速方法）
func (m *MySQL) ExistsByID(model interface{}, id int64) (bool, error) {
	connKey, err := m.initModel(model)
	if err != nil {
		return false, err
	}

	// 确保表存在
	if err := m.ensureTableWithKey(model, connKey); err != nil {
		return false, err
	}

	var db *gorm.DB
	if m.isTansaction {
		db = m.tx
	} else {
		db = m.db
	}

	//  调用通用方法
	exists, readErr := existsByID(db, model, id)
	if readErr == nil || m.isTansaction || !isConnectionError(readErr) {
		return exists, readErr
	}
	readErr = m.retryReadAfterConnectionError(readErr, false, func() error {
		exists, readErr = existsByID(m.db, model, id)
		return readErr
	})
	return exists, readErr
}

func (m *MySQL) storageKey(name string) string {
	return mysqlConnectionIdentity(m.config, name)
}
