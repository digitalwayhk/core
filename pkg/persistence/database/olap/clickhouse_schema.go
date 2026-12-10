// 本文件实现 ClickHouse 建表 DDL 生成与模型列/数值字段类型映射。
package olap

import (
	"fmt"
	"github.com/zeromicro/go-zero/core/logx"
	"gorm.io/gorm"
	"reflect"
	"strings"
	"time"
	"unicode"
)

// 表引擎配置
type TableEngineConfig struct {
	Engine           string        // MergeTree, ReplicatedMergeTree 等
	PartitionBy      string        // 分区键，如 "toYYYYMM(created_at)"
	OrderBy          []string      // 排序键
	TTL              time.Duration // 数据保留时间
	TTLMode          string        //  TTL 模式: "DELETE" | "TO VOLUME" | "TO DISK"
	TTLVolume        string        //  冷存储卷名（当 TTLMode = "TO VOLUME" 时使用）
	IndexGranularity int           // 索引粒度
}

// 默认表引擎配置
func DefaultTableEngineConfig() *TableEngineConfig {
	return &TableEngineConfig{
		Engine:           "MergeTree()",
		PartitionBy:      "toYYYYMM(created_at)",
		OrderBy:          []string{"created_at"},
		TTL:              365 * 24 * time.Hour, // 365天
		TTLMode:          "DELETE",             //  默认删除模式
		IndexGranularity: 8192,
	}
}

// ---------------------------------------------------------------------------
// 客户端插入缓冲（解决单条 INSERT 网络往返慢的问题）
// 每个 Go 类型对应一个 insertBuffer，满 100 条或 500ms 到期时触发批量写入。
// ---------------------------------------------------------------------------

// 创建业务表
func (ch *ClickHouse) CreateTable(model interface{}, engineCfg ...*TableEngineConfig) error {
	// 使用默认配置
	cfg := DefaultTableEngineConfig()
	if len(engineCfg) > 0 && engineCfg[0] != nil {
		cfg = engineCfg[0]
	}

	// 获取表名
	tableName := ch.getTableName(model)

	// 检查是否继承自 entity.Model
	if !ch.isEntityModel(model) {
		return fmt.Errorf("模型必须继承自 entity.Model")
	}

	// 生成建表 SQL
	createSQL := ch.generateCreateTableSQL(model, tableName, cfg)

	// 执行建表
	if err := ch.db.Exec(createSQL).Error; err != nil {
		logx.Errorf("创建表失败 [%s]: %v", tableName, err)
		return err
	}

	logx.Infof(" 创建业务表成功 [%s]", tableName)

	return nil
}

// 生成建表 SQL (修复版)
func (ch *ClickHouse) generateCreateTableSQL(model interface{}, tableName string, cfg *TableEngineConfig) string {
	var columns []string

	// 解析模型字段
	modelType := reflect.TypeOf(model)
	if modelType.Kind() == reflect.Ptr {
		modelType = modelType.Elem()
	}

	columns = ch.parseStructFields(modelType, "")

	// 构建 SQL
	var sql strings.Builder
	sql.WriteString(fmt.Sprintf("CREATE TABLE IF NOT EXISTS %s (\n", tableName))
	sql.WriteString(strings.Join(columns, ",\n"))
	sql.WriteString("\n)")

	// ENGINE
	sql.WriteString(fmt.Sprintf("\nENGINE = %s", cfg.Engine))

	// PARTITION BY
	if cfg.PartitionBy != "" {
		sql.WriteString(fmt.Sprintf("\nPARTITION BY %s", cfg.PartitionBy))
	}

	// ORDER BY
	if len(cfg.OrderBy) > 0 {
		sql.WriteString(fmt.Sprintf("\nORDER BY (%s)", strings.Join(cfg.OrderBy, ", ")))
	}

	//  修复: TTL 策略（添加删除模式）
	if cfg.TTL > 0 {
		days := int(cfg.TTL.Hours() / 24)

		//  根据 TTLMode 生成不同的 TTL 子句
		switch cfg.TTLMode {
		case "DELETE", "": // 默认删除模式
			sql.WriteString(fmt.Sprintf("\nTTL created_at + INTERVAL %d DAY DELETE", days))

		case "TO VOLUME": // 移动到冷存储
			if cfg.TTLVolume != "" && validateClickHouseIdent(cfg.TTLVolume) == nil {
				sql.WriteString(fmt.Sprintf("\nTTL created_at + INTERVAL %d DAY TO VOLUME '%s'", days, cfg.TTLVolume))
			} else {
				logx.Errorf("TTLMode 设置为 TO VOLUME，但 TTLVolume 未指定或非法，使用 DELETE 模式")
				sql.WriteString(fmt.Sprintf("\nTTL created_at + INTERVAL %d DAY DELETE", days))
			}

		case "TO DISK": // 移动到指定磁盘
			if cfg.TTLVolume != "" && validateClickHouseIdent(cfg.TTLVolume) == nil { // 复用 TTLVolume 字段存储磁盘名
				sql.WriteString(fmt.Sprintf("\nTTL created_at + INTERVAL %d DAY TO DISK '%s'", days, cfg.TTLVolume))
			} else {
				logx.Errorf("TTLMode 设置为 TO DISK，但磁盘名未指定或非法，使用 DELETE 模式")
				sql.WriteString(fmt.Sprintf("\nTTL created_at + INTERVAL %d DAY DELETE", days))
			}

		default:
			logx.Errorf("未知的 TTLMode: %s，使用 DELETE 模式", cfg.TTLMode)
			sql.WriteString(fmt.Sprintf("\nTTL created_at + INTERVAL %d DAY DELETE", days))
		}
	}

	// SETTINGS
	if cfg.IndexGranularity > 0 {
		sql.WriteString(fmt.Sprintf("\nSETTINGS index_granularity = %d", cfg.IndexGranularity))
	}

	return sql.String()
}

// 递归解析结构体字段(包括嵌入字段)
func (ch *ClickHouse) parseStructFields(structType reflect.Type, prefix string) []string {
	var columns []string

	for i := 0; i < structType.NumField(); i++ {
		field := structType.Field(i)

		// 跳过 gorm 忽略的字段
		if gormTag := field.Tag.Get("gorm"); strings.Contains(gormTag, "-") {
			continue
		}

		//  处理嵌入结构体(Anonymous field)
		if field.Anonymous {
			fieldType := field.Type
			if fieldType.Kind() == reflect.Ptr {
				fieldType = fieldType.Elem()
			}
			if fieldType.Kind() == reflect.Struct {
				// 递归解析嵌入结构体
				embeddedColumns := ch.parseStructFields(fieldType, prefix)
				columns = append(columns, embeddedColumns...)
				continue
			}
		}

		columnName := ch.getColumnName(field)
		columnType := ch.getClickHouseType(field)

		if columnName != "" && columnType != "" {
			fullColumnName := columnName
			if prefix != "" {
				fullColumnName = prefix + "_" + columnName
			}
			columns = append(columns, fmt.Sprintf("    %s %s", fullColumnName, columnType))
		}
	}

	return columns
}

func (ch *ClickHouse) getTableName(model interface{}) string {
	stmt := &gorm.Statement{DB: ch.db}
	stmt.Parse(model)
	return stmt.Schema.Table
}

func (ch *ClickHouse) isEntityModel(model interface{}) bool {
	modelType := reflect.TypeOf(model)
	if modelType.Kind() == reflect.Ptr {
		modelType = modelType.Elem()
	}

	// 检查是否有 CreatedAt 字段
	_, hasCreatedAt := modelType.FieldByName("CreatedAt")
	return hasCreatedAt
}

func (ch *ClickHouse) getColumnName(field reflect.StructField) string {
	// 检查 gorm tag
	if gormTag := field.Tag.Get("gorm"); gormTag != "" {
		tags := strings.Split(gormTag, ";")
		for _, tag := range tags {
			if strings.HasPrefix(tag, "column:") {
				return strings.TrimPrefix(tag, "column:")
			}
		}
	}

	// 使用 snake_case
	return toSnakeCase(field.Name)
}

func (ch *ClickHouse) getClickHouseType(field reflect.StructField) string {
	fieldType := field.Type

	//  处理指针类型
	if fieldType.Kind() == reflect.Ptr {
		fieldType = fieldType.Elem()
	}

	//  新增: 处理 decimal.Decimal 类型
	if fieldType.PkgPath() == "github.com/shopspring/decimal" && fieldType.Name() == "Decimal" {
		return "Decimal(20, 8)" // 20位总长度, 8位小数
	}

	switch fieldType.Kind() {
	case reflect.Bool:
		return "UInt8"
	case reflect.Int8:
		return "Int8"
	case reflect.Int16:
		return "Int16"
	case reflect.Int32, reflect.Int:
		return "Int32"
	case reflect.Int64:
		return "Int64"
	case reflect.Uint8:
		return "UInt8"
	case reflect.Uint16:
		return "UInt16"
	case reflect.Uint32, reflect.Uint:
		return "UInt32"
	case reflect.Uint64:
		return "UInt64"
	case reflect.Float32:
		return "Float32"
	case reflect.Float64:
		return "Float64"
	case reflect.String:
		return "String"
	case reflect.Struct:
		// 处理 time.Time 类型
		if fieldType.PkgPath() == "time" && fieldType.Name() == "Time" {
			return "DateTime"
		}
		return "String"
	default:
		return "String"
	}
}

// 获取数值型字段(排除 Decimal)
func (ch *ClickHouse) getNumericFields(model interface{}) []string {
	var fields []string

	modelType := reflect.TypeOf(model)
	if modelType.Kind() == reflect.Ptr {
		modelType = modelType.Elem()
	}

	for i := 0; i < modelType.NumField(); i++ {
		field := modelType.Field(i)

		// 跳过 gorm 忽略的字段
		if gormTag := field.Tag.Get("gorm"); strings.Contains(gormTag, "-") {
			continue
		}

		//  处理嵌入结构体
		if field.Anonymous {
			fieldType := field.Type
			if fieldType.Kind() == reflect.Ptr {
				fieldType = fieldType.Elem()
			}
			if fieldType.Kind() == reflect.Struct {
				continue // 跳过嵌入结构体本身
			}
		}

		fieldType := field.Type
		if fieldType.Kind() == reflect.Ptr {
			fieldType = fieldType.Elem()
		}

		//  跳过 Decimal 类型(单独处理)
		isDecimal := fieldType.PkgPath() == "github.com/shopspring/decimal" &&
			fieldType.Name() == "Decimal"
		if isDecimal {
			continue
		}

		// 只统计普通数值类型字段
		switch fieldType.Kind() {
		case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64,
			reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64,
			reflect.Float32, reflect.Float64:

			columnName := ch.getColumnName(field)
			// 排除 ID 和时间戳字段
			if columnName != "id" && columnName != "created_at" && columnName != "updated_at" {
				fields = append(fields, columnName)
			}
		}
	}

	return fields
}

// 获取 Decimal 类型字段
func (ch *ClickHouse) getDecimalFields(model interface{}) []string {
	var fields []string

	modelType := reflect.TypeOf(model)
	if modelType.Kind() == reflect.Ptr {
		modelType = modelType.Elem()
	}

	for i := 0; i < modelType.NumField(); i++ {
		field := modelType.Field(i)

		// 跳过 gorm 忽略的字段
		if gormTag := field.Tag.Get("gorm"); strings.Contains(gormTag, "-") {
			continue
		}

		//  处理嵌入结构体
		if field.Anonymous {
			fieldType := field.Type
			if fieldType.Kind() == reflect.Ptr {
				fieldType = fieldType.Elem()
			}
			if fieldType.Kind() == reflect.Struct {
				continue
			}
		}

		fieldType := field.Type
		if fieldType.Kind() == reflect.Ptr {
			fieldType = fieldType.Elem()
		}

		//  检查是否为 decimal.Decimal 类型
		isDecimal := fieldType.PkgPath() == "github.com/shopspring/decimal" &&
			fieldType.Name() == "Decimal"

		if isDecimal {
			columnName := ch.getColumnName(field)
			// 排除 ID 和时间戳字段
			if columnName != "id" && columnName != "created_at" && columnName != "updated_at" {
				fields = append(fields, columnName)
			}
		}
	}

	return fields
}

// 工具函数：转换为 snake_case
// toSnakeCase 将驼峰命名转换为下划线命名
// 支持:
// - UserID -> user_id
// - HTTPServer -> http_server
// - XMLHTTPRequest -> xmlhttp_request
// - createdAt -> created_at
func toSnakeCase(s string) string {
	if s == "" {
		return ""
	}

	var result []rune
	runes := []rune(s)

	for i := 0; i < len(runes); i++ {
		r := runes[i]

		// 如果是大写字母
		if unicode.IsUpper(r) {
			// 不是第一个字符时需要判断是否添加下划线
			if i > 0 {
				prevChar := runes[i-1]

				// 情况1: 前一个是小写字母 (如 userId 的 I)
				if unicode.IsLower(prevChar) {
					result = append(result, '_')
				} else if unicode.IsUpper(prevChar) && i+1 < len(runes) {
					// 情况2: 前一个是大写,当前是大写,下一个是小写
					// (如 HTTPServer 的 S, 需要在 S 前加下划线)
					nextChar := runes[i+1]
					if unicode.IsLower(nextChar) {
						result = append(result, '_')
					}
				}
			}
			result = append(result, unicode.ToLower(r))
		} else {
			result = append(result, r)
		}
	}

	return string(result)
}
