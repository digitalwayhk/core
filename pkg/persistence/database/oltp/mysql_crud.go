// 本文件实现 MySQL CRUD 操作、事务控制与连接异常重试查询。
package oltp

import (
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"github.com/digitalwayhk/core/pkg/persistence/types"
	"github.com/digitalwayhk/core/pkg/utils"
	"github.com/zeromicro/go-zero/core/logx"
	"gorm.io/gorm"
	"strings"
)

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
			return sum(activeGormDB(m.db, m.tx, m.isTansaction), item, result)
		}
		return m.retryReadAfterConnectionError(runSum(), m.isTansaction, runSum)
	}

	runLoad := func() error {
		return load(activeGormDB(m.db, m.tx, m.isTansaction), item, result)
	}

	loadErr := runLoad()
	if loadErr != nil && !m.isTansaction && m.isTableNotExistsError(loadErr) {
		if m.isStrictSchema() {
			return fmt.Errorf("%w: %v", ErrSchemaNotInitialized, loadErr)
		}
		// ensureTable 建表后仍收到 Error 1146（极罕见，如并发 DROP 或路由切库）
		// 清除缓存强制重建，然后重试一次（事务内禁止执行建表 DDL）
		logx.Infof(" Load 检测到表不存在，尝试重建: %v", loadErr)
		if finalType, _, typeErr := unwrapModelStructType(item.Model); typeErr == nil {
			tableName := modelTableName(m.db.NamingStrategy, finalType)
			if connKey == "" {
				connKey = m.getConnectionKey()
			}
			tableCache.Delete(TableCacheKey{DBPath: connKey, TableName: tableName})
		}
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
		return activeGormDB(m.db, m.tx, m.isTansaction).Raw(sql).Scan(data).Error
	}
	return m.retryReadAfterConnectionError(runRaw(), m.isTansaction, runRaw)
}

func (m *MySQL) Exec(sql string, data interface{}) error {
	err := m.init(data)
	if err != nil {
		return err
	}
	err = activeGormDB(m.db, m.tx, m.isTansaction).Exec(sql, data).Error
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
		if m.isStrictSchema() {
			return fmt.Errorf("%w: %v", ErrSchemaNotInitialized, err)
		}
		logx.Infof(" 检测到表不存在错误，尝试创建表: %v", err)

		// 清除表缓存
		if m.Name != "" {
			if finalType, _, typeErr := unwrapModelStructType(data); typeErr == nil {
				tableName := modelTableName(m.db.NamingStrategy, finalType)
				cacheKey := TableCacheKey{
					DBPath:    m.getConnectionKey(),
					TableName: tableName,
				}
				tableCache.Delete(cacheKey)
				logx.Infof(" 清除表缓存: %s.%s", m.Name, tableName)
			}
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
		if m.isStrictSchema() {
			return fmt.Errorf("%w: %v", ErrSchemaNotInitialized, err)
		}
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
	connKey, err := m.initModel(data)
	if err != nil {
		return normalizePersistenceError(err)
	}
	if m.isStrictSchema() {
		if err := m.ensureTableWithKey(data, connKey); err != nil {
			return normalizePersistenceError(err)
		}
	}

	//  优化：先尝试插入，失败时再检查表
	prepareRowHashes(data)

	insertErr := createData(activeGormDB(m.db, m.tx, m.isTansaction), data)

	//  只有在插入失败时才检查表
	if insertErr != nil {
		if m.isTansaction {
			return normalizePersistenceError(insertErr)
		}
		// 检查是否是"表不存在"错误
		if m.isTableNotExistsError(insertErr) {
			if m.isStrictSchema() {
				return normalizePersistenceError(fmt.Errorf("%w: %v", ErrSchemaNotInitialized, insertErr))
			}
			// 创建表
			if err := m.ensureTableWithKey(data, connKey); err != nil {
				return normalizePersistenceError(err)
			}

			// 重试插入
			return normalizePersistenceError(createData(activeGormDB(m.db, m.tx, m.isTansaction), data))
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
	connKey, err := m.initModel(data)
	if err != nil {
		return normalizePersistenceError(err)
	}
	if m.isStrictSchema() {
		if err := m.ensureTableWithKey(data, connKey); err != nil {
			return normalizePersistenceError(err)
		}
	}

	prepareRowHashes(data)

	updateErr := updateData(activeGormDB(m.db, m.tx, m.isTansaction), data)

	if updateErr != nil {
		if m.isTansaction {
			return normalizePersistenceError(updateErr)
		}
		if m.isTableNotExistsError(updateErr) {
			if m.isStrictSchema() {
				return normalizePersistenceError(fmt.Errorf("%w: %v", ErrSchemaNotInitialized, updateErr))
			}
			if err := m.ensureTableWithKey(data, connKey); err != nil {
				return normalizePersistenceError(err)
			}

			return normalizePersistenceError(updateData(activeGormDB(m.db, m.tx, m.isTansaction), data))
		}
		return normalizePersistenceError(m.errorHandler(updateErr, data, updateData))
	}

	return nil
}

// Delete 删除数据（同样优化）
func (m *MySQL) Delete(data interface{}) error {
	connKey, err := m.initModel(data)
	if err != nil {
		return normalizePersistenceError(err)
	}
	if m.isStrictSchema() {
		if err := m.ensureTableWithKey(data, connKey); err != nil {
			return normalizePersistenceError(err)
		}
	}

	deleteErr := deleteData(activeGormDB(m.db, m.tx, m.isTansaction), data)

	if deleteErr != nil {
		if m.isTableNotExistsError(deleteErr) {
			if m.isStrictSchema() {
				return normalizePersistenceError(fmt.Errorf("%w: %v", ErrSchemaNotInitialized, deleteErr))
			}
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

// existsWithRetry 统一处理 MySQL 存在性查询的初始化、建表检查与只读断连单次恢复。
func (m *MySQL) existsWithRetry(model interface{}, query func(db *gorm.DB) (bool, error)) (bool, error) {
	connKey, err := m.initModel(model)
	if err != nil {
		return false, err
	}
	if err := m.ensureTableWithKey(model, connKey); err != nil {
		return false, err
	}
	exists, readErr := query(activeGormDB(m.db, m.tx, m.isTansaction))
	if readErr == nil || m.isTansaction || !isConnectionError(readErr) {
		return exists, readErr
	}
	readErr = m.retryReadAfterConnectionError(readErr, false, func() error {
		exists, readErr = query(m.db)
		return readErr
	})
	return exists, readErr
}

// Exists 判断数据行是否存在
func (m *MySQL) Exists(data interface{}) (bool, error) {
	return m.existsWithRetry(data, func(db *gorm.DB) (bool, error) {
		return existsData(db, data)
	})
}

// ExistsByCondition 根据自定义条件判断数据行是否存在
func (m *MySQL) ExistsByCondition(model interface{}, condition string, args ...interface{}) (bool, error) {
	return m.existsWithRetry(model, func(db *gorm.DB) (bool, error) {
		return existsByCondition(db, model, condition, args...)
	})
}

// ExistsByHashcode 根据 hashcode 判断数据行是否存在（快速方法）
func (m *MySQL) ExistsByHashcode(model interface{}, hashcode string) (bool, error) {
	return m.existsWithRetry(model, func(db *gorm.DB) (bool, error) {
		return existsByHashcode(db, model, hashcode)
	})
}

// ExistsByID 根据 ID 判断数据行是否存在（快速方法）
func (m *MySQL) ExistsByID(model interface{}, id int64) (bool, error) {
	return m.existsWithRetry(model, func(db *gorm.DB) (bool, error) {
		return existsByID(db, model, id)
	})
}
