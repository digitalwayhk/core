// 本文件实现 ClickHouse 连接池管理、配置解析与自定义 DecimalValue 编解码。
package olap

import (
	"crypto/sha256"
	"database/sql/driver"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/shopspring/decimal"
	"github.com/zeromicro/go-zero/core/logx"
	gormClickHouse "gorm.io/driver/clickhouse"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

type ClickHouse struct {
	db            *gorm.DB
	config        *Config
	configDB      *gorm.DB
	insertBuffers sync.Map // map[string]*insertBuffer，按 Go 类型名分组的写入缓冲
}

// ClickHouse 配置
type Config struct {
	Host             string
	Port             int
	Database         string
	Username         string
	Password         string
	Debug            bool
	MaxOpenConns     int
	MaxIdleConns     int
	AutoCreateDB     bool // 自动创建数据库
	Logger           logger.Interface
	DialTimeout      int // 秒
	MaxExecutionTime int // 秒
}

func (c *Config) Hash() string {
	data := fmt.Sprintf("%s:%d/%s@%s:%d:%d:%v",
		c.Host, c.Port, c.Database, c.Username,
		c.MaxOpenConns, c.MaxIdleConns, c.Debug)
	hash := sha256.Sum256([]byte(data))
	return fmt.Sprintf("%x", hash[:8])
}

func (c *Config) ClickHouseDSN() string {
	if c.DialTimeout == 0 {
		c.DialTimeout = 10
	}
	if c.MaxExecutionTime == 0 {
		c.MaxExecutionTime = 60
	}

	return fmt.Sprintf("clickhouse://%s:%s@%s:%d/%s?dial_timeout=%ds&max_execution_time=%d&async_insert=1&wait_for_async_insert=0&async_insert_max_data_size=10485760&async_insert_busy_timeout_ms=1000",
		c.Username,
		c.Password,
		c.Host,
		c.Port,
		c.Database,
		c.DialTimeout,
		c.MaxExecutionTime,
	)
}

func (c *Config) SetClickHouseDSN(dsn string) error {
	// 例: clickhouse://user:pass@host:9000/dbname?dial_timeout=10s&max_execution_time=60
	if !strings.HasPrefix(dsn, "clickhouse://") {
		return fmt.Errorf("无效的 DSN 格式: 缺少 clickhouse:// 前缀")
	}
	// 去掉前缀
	rest := strings.TrimPrefix(dsn, "clickhouse://")
	// user:pass@host:port/dbname?params
	upAndHost := strings.SplitN(rest, "@", 2)
	if len(upAndHost) != 2 {
		return fmt.Errorf("无效的 DSN 格式: 缺少 @")
	}
	userPass := upAndHost[0]
	hostAndDb := upAndHost[1]

	// 用户名和密码
	userParts := strings.SplitN(userPass, ":", 2)
	if len(userParts) != 2 {
		return fmt.Errorf("无效的 DSN 格式: 用户名或密码缺失")
	}
	c.Username = userParts[0]
	c.Password = userParts[1]

	// host:port/dbname?params
	hostDbParts := strings.SplitN(hostAndDb, "/", 2)
	if len(hostDbParts) != 2 {
		return fmt.Errorf("无效的 DSN 格式: 缺少数据库名")
	}
	hostPort := hostDbParts[0]
	dbAndParams := hostDbParts[1]

	// 主机和端口
	hostPortParts := strings.SplitN(hostPort, ":", 2)
	if len(hostPortParts) != 2 {
		return fmt.Errorf("无效的 DSN 格式: 主机或端口缺失")
	}
	c.Host = hostPortParts[0]
	fmt.Sscanf(hostPortParts[1], "%d", &c.Port)

	// 数据库和参数
	dbParts := strings.SplitN(dbAndParams, "?", 2)
	c.Database = dbParts[0]
	if c.Database == "" {
		return fmt.Errorf("无效的 DSN: 数据库名为空")
	}
	// 解析参数
	if len(dbParts) == 2 {
		params := dbParts[1]
		for _, kv := range strings.Split(params, "&") {
			kvParts := strings.SplitN(kv, "=", 2)
			if len(kvParts) != 2 {
				continue
			}
			switch kvParts[0] {
			case "dial_timeout":
				fmt.Sscanf(kvParts[1], "%ds", &c.DialTimeout)
			case "max_execution_time":
				fmt.Sscanf(kvParts[1], "%d", &c.MaxExecutionTime)
			}
		}
	}
	if c.DialTimeout == 0 {
		c.DialTimeout = 10
	}
	if c.MaxExecutionTime == 0 {
		c.MaxExecutionTime = 60
	}
	return nil
}

// DecimalValue - 自定义 Decimal 类型包装器,用于 ClickHouse 的 Scan 和 Value 实现
type DecimalValue struct {
	decimal.Decimal
}

// Scan 实现 sql.Scanner 接口,从数据库读取时自动转换
func (d *DecimalValue) Scan(value interface{}) error {
	if value == nil {
		d.Decimal = decimal.Zero
		return nil
	}

	switch v := value.(type) {
	case string:
		//  从 ClickHouse 读取的 Decimal 是 string 类型
		dec, err := decimal.NewFromString(v)
		if err != nil {
			return err
		}
		d.Decimal = dec
		return nil
	case []byte:
		dec, err := decimal.NewFromString(string(v))
		if err != nil {
			return err
		}
		d.Decimal = dec
		return nil
	case float64:
		d.Decimal = decimal.NewFromFloat(v)
		return nil
	case int64:
		d.Decimal = decimal.NewFromInt(v)
		return nil
	default:
		return fmt.Errorf("无法将 %T 转换为 Decimal", value)
	}
}

// Value 实现 driver.Valuer 接口,写入数据库时自动转换
func (d DecimalValue) Value() (driver.Value, error) {
	//  写入 ClickHouse 时转换为 string
	return d.Decimal.String(), nil
}

var (
	instances sync.Map
	mu        sync.Mutex
)

var validClickHouseIdentRegexp = regexp.MustCompile(`^[a-zA-Z0-9_]{1,64}$`)

func validateClickHouseIdent(ident string) error {
	if !validClickHouseIdentRegexp.MatchString(ident) {
		return fmt.Errorf("非法的 ClickHouse 标识符: %q", ident)
	}
	return nil
}

func NewClickHouse(cfg *Config) (*ClickHouse, error) {
	if cfg == nil {
		return nil, fmt.Errorf("ClickHouse 配置不能为空")
	}
	if err := validateClickHouseIdent(cfg.Database); err != nil {
		return nil, fmt.Errorf("非法的 ClickHouse 数据库名: %w", err)
	}
	// 生成配置的唯一键
	key := cfg.Hash()

	// 检查是否已存在
	if instance, ok := instances.Load(key); ok {
		existingCH := instance.(*ClickHouse)

		//  验证连接是否有效且数据库存在
		if sqlDB, err := existingCH.db.DB(); err == nil {
			if err := sqlDB.Ping(); err == nil {
				//  验证数据库是否存在
				var exists uint8
				if err := existingCH.db.Raw("SELECT 1 FROM system.databases WHERE name = ?", cfg.Database).Scan(&exists).Error; err == nil && exists == 1 {
					logx.Infof(" 复用现有 ClickHouse 连接 [%s]", key)
					return existingCH, nil
				}
				// 数据库不存在,删除此连接并重建
				logx.Infof(" 数据库 %s 不存在,重建连接 [%s]", cfg.Database, key)
			}
		}
		// 连接无效,删除并重建
		instances.Delete(key)
		//  关闭旧连接
		if sqlDB, err := existingCH.db.DB(); err == nil {
			sqlDB.Close()
		}
	}

	mu.Lock()
	defer mu.Unlock()

	// 双重检查
	if instance, ok := instances.Load(key); ok {
		return instance.(*ClickHouse), nil
	}

	// 创建新连接（原有逻辑）
	if cfg.MaxOpenConns == 0 {
		cfg.MaxOpenConns = 10
	}
	if cfg.MaxIdleConns == 0 {
		cfg.MaxIdleConns = 5
	}

	//  修复:自动创建数据库逻辑
	if cfg.AutoCreateDB {
		// 第一步:连接到 default 数据库并创建目标数据库
		defaultDSN := fmt.Sprintf("clickhouse://%s:%s@%s:%d/default?dial_timeout=10s&max_execution_time=60",
			cfg.Username,
			cfg.Password,
			cfg.Host,
			cfg.Port,
		)

		defaultDB, err := gorm.Open(gormClickHouse.Open(defaultDSN), &gorm.Config{
			NamingStrategy: schema.NamingStrategy{
				SingularTable: true,
			},
			Logger:               nil,
			DisableAutomaticPing: false,
		})
		if err != nil {
			return nil, fmt.Errorf("连接 ClickHouse default 数据库失败: %w", err)
		}

		// 创建目标数据库
		createDBSQL := fmt.Sprintf("CREATE DATABASE IF NOT EXISTS %s", cfg.Database)
		if err := defaultDB.Exec(createDBSQL).Error; err != nil {
			return nil, fmt.Errorf("创建数据库 %s 失败: %w", cfg.Database, err)
		}

		logx.Infof(" 已创建/验证数据库: %s", cfg.Database)

		//  关闭 default 数据库连接
		if sqlDB, err := defaultDB.DB(); err == nil {
			sqlDB.Close()
		}
	}

	// 第二步:连接到目标数据库
	dsn := cfg.ClickHouseDSN()
	db, err := gorm.Open(gormClickHouse.Open(dsn), &gorm.Config{
		NamingStrategy: schema.NamingStrategy{
			SingularTable: true,
		},
		Logger:               nil,
		DisableAutomaticPing: false,
	})
	if err != nil {
		return nil, fmt.Errorf("连接 ClickHouse 失败: %w", err)
	}

	if cfg.Debug {
		db = db.Debug()
	}

	sqlDB, err := db.DB()
	if err != nil {
		return nil, err
	}

	sqlDB.SetMaxOpenConns(cfg.MaxOpenConns)
	sqlDB.SetMaxIdleConns(cfg.MaxIdleConns)
	sqlDB.SetConnMaxLifetime(time.Hour)

	instance := &ClickHouse{
		db:     db,
		config: cfg,
	}

	instances.Store(key, instance)
	logx.Infof(" ClickHouse 连接成功 [%s]", key)

	return instance, nil
}

func (ch *ClickHouse) GetDB() *gorm.DB {
	return ch.db
}

func (ch *ClickHouse) DeleteDB(databaseName ...string) error {
	if len(databaseName) == 0 {
		databaseName = []string{ch.config.Database}
	}
	for _, dbname := range databaseName {
		if dbname == "" {
			continue
		}
		if err := validateClickHouseIdent(dbname); err != nil {
			return err
		}
		sql := fmt.Sprintf("DROP DATABASE IF EXISTS %s", dbname)
		if err := ch.db.Exec(sql).Error; err != nil {
			return fmt.Errorf("删除数据库 %s 失败: %w", dbname, err)
		}
		logx.Infof(" 删除数据库成功: %s", dbname)
	}
	return nil
}

func (ch *ClickHouse) Close() error {
	// 关闭前先将缓冲中的数据全部写入 ClickHouse
	ch.Flush()
	sqlDB, err := ch.db.DB()
	if err != nil {
		return err
	}
	return sqlDB.Close()
}

// 关闭所有连接
func CloseAllConnections() error {
	var errs []error
	instances.Range(func(key, value interface{}) bool {
		if ch, ok := value.(*ClickHouse); ok {
			if err := ch.Close(); err != nil {
				errs = append(errs, err)
			}
		}
		instances.Delete(key)
		return true
	})

	if len(errs) > 0 {
		return fmt.Errorf("关闭连接时发生 %d 个错误", len(errs))
	}
	return nil
}
