// 本文件定义 MySQL 配置结构体、DSN 构建解析与标识符安全校验。
package oltp

import (
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"gorm.io/gorm/schema"
)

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
	// StrictSchema 开启后，请求期读写遇到未通过 EnsureStorage/EnsureModels 预热的模型表将直接 fail-closed 报错。
	StrictSchema bool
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

var (
	validMySQLDBNameRegexp  = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)
	validMySQLCharsetRegexp = regexp.MustCompile(`^[a-zA-Z0-9_]{1,32}$`)
)

func validateMySQLDBName(name string) error {
	if name == "" {
		return errors.New("db name is empty")
	}
	if name == "__unbound_market__" {
		return errors.New("db name is unbound")
	}
	if !validMySQLDBNameRegexp.MatchString(name) {
		return fmt.Errorf("invalid mysql database name: %q", name)
	}
	return nil
}

func validateMySQLCharset(charset string) error {
	if !validMySQLCharsetRegexp.MatchString(charset) {
		return fmt.Errorf("invalid mysql charset: %q", charset)
	}
	return nil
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

// getLogger 获取日志配置
func (m *MySQL) getLogger() logger.Interface {
	if m.IsLog {
		return logger.Default.LogMode(logger.Info)
	}
	return logger.Default.LogMode(logger.Error)
}
