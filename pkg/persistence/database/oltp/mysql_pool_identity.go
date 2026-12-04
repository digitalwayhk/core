// 本文件按认证与驱动语义隔离共享池；运行时键不包含可离线猜解的固定密码摘要。
package oltp

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"sync"
)

var mysqlPoolIdentitySecret = func() []byte {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		panic("初始化MySQL连接池身份失败")
	}
	return key
}()

type mysqlIdentityKey struct {
	host              string
	username          string
	password          string
	name              string
	charset           string
	loc               string
	port              int
	interpolateParams bool
}

var mysqlIdentityCache sync.Map // mysqlIdentityKey -> string

func mysqlConnectionIdentity(config *Config, name string) string {
	var canonical Config
	if config != nil {
		canonical = *config
	}
	if canonical.Charset == "" {
		canonical.Charset = "utf8mb4"
	}
	if canonical.Loc == "" {
		canonical.Loc = "Local"
	}
	key := mysqlIdentityKey{
		host:              canonical.Host,
		username:          canonical.Username,
		password:          canonical.Password,
		name:              name,
		charset:           canonical.Charset,
		loc:               canonical.Loc,
		port:              canonical.Port,
		interpolateParams: canonical.InterpolateParams,
	}
	if cached, ok := mysqlIdentityCache.Load(key); ok {
		return cached.(string)
	}
	return computeAndCacheMySQLIdentity(key)
}

func computeAndCacheMySQLIdentity(key mysqlIdentityKey) string {
	// 仅编码驱动实际使用字段；parseTime始终true，池容量/日志沿用首次拥有者。
	// 长度前缀无损保留原始字节，避免分隔符歧义或JSON非法UTF8替换。
	data := make([]byte, 0, 128)
	for _, field := range []string{key.host, key.username, key.password, key.name, key.charset, key.loc} {
		data = binary.AppendUvarint(data, uint64(len(field)))
		data = append(data, field...)
	}
	data = binary.AppendVarint(data, int64(key.port))
	if key.interpolateParams {
		data = append(data, 1)
	} else {
		data = append(data, 0)
	}
	mac := hmac.New(sha256.New, mysqlPoolIdentitySecret)
	_, _ = mac.Write(data)
	identity := fmt.Sprintf("%s:%d/%s#%x", key.host, key.port, key.name, mac.Sum(nil))
	actual, _ := mysqlIdentityCache.LoadOrStore(key, identity)
	return actual.(string)
}
