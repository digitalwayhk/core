// 本文件实现 MySQL 建库、建表检查与嵌套关联表自动迁移。
package oltp

import (
	"errors"
	"fmt"
	"github.com/digitalwayhk/core/pkg/utils"
	"github.com/zeromicro/go-zero/core/logx"
	"gorm.io/gorm"
	"os"
	"reflect"
	"strings"
)

// EnsureModelSchema 在服务启动阶段（非事务中）完成模型建库、建表与加性补列预热。
func (m *MySQL) EnsureModelSchema(model interface{}) error {
	if m == nil {
		return errors.New("mysql instance is nil")
	}
	if m.isTansaction {
		return errors.New("schema initialization is forbidden in business transaction")
	}
	return m.hasTableWithResolvedMode(model, false, "", true)
}

// 延迟表检查方法（严格模式下禁止运行期静默建表/补列）
func (m *MySQL) ensureTable(data interface{}) error {
	return m.ensureTableWithKey(data, "")
}

func (m *MySQL) ensureTableWithKey(data interface{}, connKey string) error {
	if m.isStrictSchema() {
		return m.hasTableWithResolvedMode(data, true, connKey, false)
	}
	err := m.hasTableWithResolvedMode(data, true, connKey, true)
	return m.retryReadAfterConnectionError(err, m.isTansaction, func() error {
		// HasTable 在表缺失时会执行幂等建表/补列；连接错误发生在首次尝试时，
		// 刷新后仍由同一框架迁移契约收敛并发建表结果。
		return m.hasTableWithResolvedMode(data, false, "", true)
	})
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

// HasTable 检查并创建表（增强版）
func (m *MySQL) HasTable(model interface{}) error {
	return m.hasTableWithResolvedMode(model, false, "", true)
}

func (m *MySQL) hasTableWithResolvedMode(model interface{}, dbNameResolved bool, connKey string, allowMigrate bool) error {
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

	finalType, pointerDepth, err := unwrapModelStructType(model)
	if err != nil {
		return err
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
		queryDB := activeGormDB(m.db, m.tx, true)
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
		return fmt.Errorf("%w: 表 %s.%s 不存在，事务内禁止执行建表 DDL", ErrSchemaNotInitialized, m.Name, tableName)
	}

	if !allowMigrate {
		return fmt.Errorf("%w: table %s.%s (call oltp.EnsureModels in EnsureStorage before serving requests)", ErrSchemaNotInitialized, m.Name, tableName)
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
