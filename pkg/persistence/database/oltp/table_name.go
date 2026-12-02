package oltp

import (
	"reflect"
	"strings"
	"sync"
	"sync/atomic"

	"gorm.io/gorm/schema"
)

type namingSnapshot struct {
	prefix    string
	singular  bool
	noLower   bool
	maxLen    int
	tableName string
}

type modelTableCacheEntry struct {
	customName string
	mu         sync.Mutex
	strategies atomic.Pointer[[]namingSnapshot]
}

var modelTableNameCache sync.Map // reflect.Type -> *modelTableCacheEntry

func defaultNamingParams(namer schema.Namer) (prefix string, singular, noLower bool, maxLen int, ok bool) {
	switch ns := namer.(type) {
	case schema.NamingStrategy:
		if ns.NameReplacer != nil {
			return "", false, false, 0, false
		}
		return ns.TablePrefix, ns.SingularTable, ns.NoLowerCase, ns.IdentifierMaxLength, true
	case *schema.NamingStrategy:
		if ns == nil {
			return "", false, false, 0, true
		}
		if ns.NameReplacer != nil {
			return "", false, false, 0, false
		}
		return ns.TablePrefix, ns.SingularTable, ns.NoLowerCase, ns.IdentifierMaxLength, true
	default:
		return "", false, false, 0, false
	}
}

// modelTableName 返回 GORM 对模型实际使用的表名；自定义 TableName 优先于默认命名策略。
func modelTableName(namer schema.Namer, modelType reflect.Type) string {
	for modelType.Kind() == reflect.Ptr {
		modelType = modelType.Elem()
	}
	var entry *modelTableCacheEntry
	if cached, ok := modelTableNameCache.Load(modelType); ok {
		entry = cached.(*modelTableCacheEntry)
	} else {
		created := &modelTableCacheEntry{}
		if modelType.Kind() == reflect.Struct {
			if tabler, ok := reflect.New(modelType).Interface().(schema.Tabler); ok {
				created.customName = strings.TrimSpace(tabler.TableName())
			}
		}
		actual, _ := modelTableNameCache.LoadOrStore(modelType, created)
		entry = actual.(*modelTableCacheEntry)
	}
	if entry.customName != "" {
		return entry.customName
	}
	prefix, singular, noLower, maxLen, cacheable := defaultNamingParams(namer)
	if !cacheable {
		return namer.TableName(modelType.Name())
	}
	if snaps := entry.strategies.Load(); snaps != nil {
		for _, snap := range *snaps {
			if snap.prefix == prefix && snap.singular == singular && snap.noLower == noLower && snap.maxLen == maxLen {
				return snap.tableName
			}
		}
	}
	name := namer.TableName(modelType.Name())
	entry.mu.Lock()
	var next []namingSnapshot
	if cur := entry.strategies.Load(); cur != nil {
		for _, snap := range *cur {
			if snap.prefix == prefix && snap.singular == singular && snap.noLower == noLower && snap.maxLen == maxLen {
				entry.mu.Unlock()
				return snap.tableName
			}
		}
		next = make([]namingSnapshot, len(*cur), len(*cur)+1)
		copy(next, *cur)
	}
	next = append(next, namingSnapshot{
		prefix: prefix, singular: singular, noLower: noLower, maxLen: maxLen, tableName: name,
	})
	entry.strategies.Store(&next)
	entry.mu.Unlock()
	return name
}
