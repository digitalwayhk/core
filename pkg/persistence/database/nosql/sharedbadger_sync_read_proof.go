// 本文件仅在已完整解码且原件逐字未变时复用队列读证明，不新增持久状态或省略版本核验。
package nosql

import (
	"crypto/sha256"
	"io"
	"strings"
	"time"

	"github.com/dgraph-io/badger/v4"
	corejson "github.com/digitalwayhk/core/pkg/json"
	jsoniter "github.com/json-iterator/go"
)

// 同DB指针+完整物理key+非零Badger MVCC版本约束已解码原件；仍重读并核对实际编码SHA256，不保留正文副本。
type syncQueueReadProof struct {
	database     *badger.DB
	key          string
	version      uint64
	updatedAt    time.Time
	encodingHash [sha256.Size]byte
	versionOnly  bool
	// sqVerified 仅在持有 lockSyncKeys 且刚从 \x00sq: 扫描并读取原件的同步轮次置 true。
	sqVerified bool
}

func (proof *syncQueueReadProof) matches(database *badger.DB, key string, version uint64, updatedAt time.Time, encoded []byte) bool {
	return proof != nil && !proof.versionOnly && proof.database == database && proof.key == key && proof.version != 0 && proof.version == version && proof.updatedAt.Equal(updatedAt) && proof.encodingHash == sha256.Sum256(encoded)
}

// matchesMetadataOnly 仅核对 DB 指针、物理 key、非零 Badger MVCC 版本和快照时间，供直接删除路径跳过值读取与 SHA256。
func (proof *syncQueueReadProof) matchesMetadataOnly(database *badger.DB, key string, version uint64, updatedAt time.Time) bool {
	return proof != nil && proof.database == database && proof.key == key && proof.version != 0 && proof.version == version && proof.updatedAt.Equal(updatedAt)
}

const (
	plainSyncFieldKey uint16 = 1 << iota
	plainSyncFieldItem
	plainSyncFieldOp
	plainSyncFieldCreatedAt
	plainSyncFieldUpdatedAt
	plainSyncFieldIsSynced
	plainSyncFieldHandedOff
	plainSyncFieldSyncedAt
	plainSyncFieldIsDeleted
	plainSyncFieldDeletedAt
)

var plainSyncFieldNames = [...]string{
	"key",
	"item",
	"op",
	"created_at",
	"updated_at",
	"is_synced",
	"handed_off",
	"synced_at",
	"is_deleted",
	"deleted_at",
}

func plainSyncFieldBit(key string) uint16 {
	switch key {
	case "key":
		return plainSyncFieldKey
	case "item":
		return plainSyncFieldItem
	case "op":
		return plainSyncFieldOp
	case "created_at":
		return plainSyncFieldCreatedAt
	case "updated_at":
		return plainSyncFieldUpdatedAt
	case "is_synced":
		return plainSyncFieldIsSynced
	case "handed_off":
		return plainSyncFieldHandedOff
	case "synced_at":
		return plainSyncFieldSyncedAt
	case "is_deleted":
		return plainSyncFieldIsDeleted
	case "deleted_at":
		return plainSyncFieldDeletedAt
	default:
		return 0
	}
}

// markPlainSyncEnvelope复用现有codec的对象遍历/Skip，直接复制原值，不自行解析或全局替换JSON文本。
func markPlainSyncEnvelope(encoded []byte, now time.Time) ([]byte, bool) {
	stamp, err := corejson.Marshal(now)
	if err != nil {
		return nil, false
	}
	return markPlainSyncEnvelopeWithStamp(encoded, stamp)
}

// markPlainSyncEnvelopeWithStamp 使用预序列化的时间字节和字段位掩码改写 SyncQueueItem 封套，减少每条确认分配。
func markPlainSyncEnvelopeWithStamp(encoded []byte, stamp []byte) ([]byte, bool) {
	if len(stamp) == 0 {
		return nil, false
	}
	codec := jsoniter.ConfigCompatibleWithStandardLibrary
	iter := codec.BorrowIterator(encoded)
	defer codec.ReturnIterator(iter)
	if iter.WhatIsNext() != jsoniter.ObjectValue {
		return nil, false
	}
	var seenMask uint16
	var extraSeen map[string]struct{}
	fieldCount := 0
	result := make([]byte, 0, len(encoded)+48)
	result = append(result, '{')
	ok := iter.ReadObjectCB(func(iter *jsoniter.Iterator, key string) bool {
		bit := plainSyncFieldBit(key)
		canonical := bit != 0
		if canonical {
			if seenMask&bit != 0 {
				return false
			}
			seenMask |= bit
		} else {
			for _, name := range plainSyncFieldNames {
				if strings.EqualFold(key, name) {
					return false
				}
			}
			if extraSeen == nil {
				extraSeen = make(map[string]struct{}, 4)
			} else if _, dup := extraSeen[key]; dup {
				return false
			}
			extraSeen[key] = struct{}{}
		}
		if fieldCount > 0 {
			result = append(result, ',')
		}
		fieldCount++
		if canonical {
			result = append(result, '"')
			result = append(result, key...)
			result = append(result, '"')
		} else {
			field, e := corejson.Marshal(key)
			if e != nil {
				return false
			}
			result = append(result, field...)
		}
		result = append(result, ':')
		switch key {
		case "is_synced":
			iter.Skip()
			result = append(result, "true"...)
		case "synced_at":
			iter.Skip()
			result = append(result, stamp...)
		default:
			result = iter.SkipAndAppendBytes(result)
		}
		return iter.Error == nil
	})
	if !ok || iter.Error != nil {
		return nil, false
	}
	if iter.WhatIsNext() != jsoniter.InvalidValue || iter.Error != io.EOF {
		return nil, false
	}
	if seenMask&plainSyncFieldIsSynced == 0 {
		if fieldCount > 0 {
			result = append(result, ',')
		}
		result = append(result, `"is_synced":true`...)
		seenMask |= plainSyncFieldIsSynced
		fieldCount++
	}
	if seenMask&plainSyncFieldSyncedAt == 0 {
		result = append(result, `,"synced_at":`...)
		result = append(result, stamp...)
	}
	return append(result, '}'), true
}
