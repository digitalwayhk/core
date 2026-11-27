// 本文件只处理 Redis legacy 自动编号的启动租约。槽位与旧版 Register 共用。
package cluster

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/redis/go-redis/v9"
)

var reserveRedisLegacySlot = redis.NewScript(`
local owner = redis.call('GET', KEYS[1])
if owner and owner ~= ARGV[1] then return 0 end
redis.call('SET', KEYS[1], ARGV[1], 'PX', ARGV[2])
return 1
`)

var renewRedisLegacySlot = redis.NewScript(`
if redis.call('GET', KEYS[1]) ~= ARGV[1] then return 0 end
return redis.call('PEXPIRE', KEYS[1], ARGV[2])
`)

var releaseRedisLegacySlot = redis.NewScript(`
if redis.call('GET', KEYS[1]) == ARGV[1] then redis.call('DEL', KEYS[1]) end
if redis.call('EXISTS', KEYS[2], KEYS[3]) > 0 then
  redis.call('DEL', KEYS[2], KEYS[3])
  redis.call('SREM', KEYS[4], ARGV[1])
  redis.call('XADD', KEYS[5], 'MAXLEN', '~', ARGV[3], '*', 'service', ARGV[2], 'action', 'delete', 'node_id', ARGV[1])
end
return 1
`)

var withdrawRedisLegacyNode = redis.NewScript(`
if redis.call('EXISTS', KEYS[6]) == 1 then return -1 end
local owner = redis.call('GET', KEYS[1])
local deleted = redis.call('DEL', KEYS[2], KEYS[3])
local removed = redis.call('SREM', KEYS[4], ARGV[1])
if deleted > 0 or removed > 0 then
  redis.call('XADD', KEYS[5], 'MAXLEN', '~', ARGV[3], '*', 'service', ARGV[2], 'action', 'delete', 'node_id', ARGV[1])
end
if owner and owner ~= ARGV[1] then return -1 end
if owner == ARGV[1] then
  redis.call('PEXPIRE', KEYS[1], ARGV[4])
end
return 1
`)

// LegacyMachineIDLease holds a Redis MachineID slot without advertising a node.
type LegacyMachineIDLease struct {
	provider *RedisProvider
	node     NodeInfo
}

// ReserveLegacyMachineID reserves exactly the nominated slot without discovery writes.
func (p *RedisProvider) ReserveLegacyMachineID(ctx context.Context, node *NodeInfo) (*LegacyMachineIDLease, error) {
	if node == nil || node.ID == "" || node.ServiceName == "" {
		return nil, errors.New("cluster: invalid legacy machine ID reservation")
	}
	lease := &LegacyMachineIDLease{provider: p, node: *cloneNode(node)}
	claimed, err := reserveRedisLegacySlot.Run(ctx, p.client, []string{p.slotKey(node)}, node.ID, p.ttl.Milliseconds()).Int()
	if err != nil {
		// 超时可能发生在 Lua 已提交之后。调用者可按同一个 ID 补偿。
		return lease, err
	}
	if claimed != 1 {
		return nil, fmt.Errorf("%w: service=%s datacenter=%d machine=%d", ErrSlotConflict, node.ServiceName, node.DataCenterID, node.MachineID)
	}
	return lease, nil
}

// Renew extends only the existing lease, so an expired claimant cannot revive itself.
func (l *LegacyMachineIDLease) Renew(ctx context.Context) error {
	p := l.provider
	renewed, err := renewRedisLegacySlot.Run(ctx, p.client, []string{p.slotKey(&l.node)}, l.node.ID, p.ttl.Milliseconds()).Int()
	if err == nil && renewed != 1 {
		return ErrRegistrationFenced
	}
	return err
}

// Publish promotes the live reservation to normal discovery, using final endpoint data.
func (l *LegacyMachineIDLease) Publish(ctx context.Context, node *NodeInfo) error {
	if node == nil || node.ID != l.node.ID || node.ServiceName != l.node.ServiceName ||
		node.DataCenterID != l.node.DataCenterID || node.MachineID != l.node.MachineID {
		return ErrRegistrationFenced
	}
	return l.provider.register(ctx, node, true)
}

// Release removes this claimant's reservation and any ambiguous publication.
func (l *LegacyMachineIDLease) Release(ctx context.Context) error {
	p, n := l.provider, &l.node
	keys := []string{p.slotKey(n), p.nodeKey(n.ServiceName, n.ID), p.indexKey(n.ID), p.serviceKey(n.ServiceName), p.eventsKey()}
	return releaseRedisLegacySlot.Run(ctx, p.client, keys, n.ID, n.ServiceName, redisDiscoveryEventMaxLen).Err()
}

// AppliesTo reports whether this lease owns nodeID on provider.
func (l *LegacyMachineIDLease) AppliesTo(provider ClusterRegistry, nodeID string) bool {
	if l == nil {
		return false
	}
	redisProvider, ok := provider.(*RedisProvider)
	return ok && redisProvider != nil && l.provider == redisProvider && l.node.ID != "" && l.node.ID == nodeID
}

// WithdrawDiscovery removes the Redis discovery entry while keeping the slot reservation active until Release.
func (l *LegacyMachineIDLease) WithdrawDiscovery(ctx context.Context) error {
	if l == nil || l.provider == nil || l.provider.closed.Load() {
		return errors.New("cluster: provider closed")
	}
	p, n := l.provider, &l.node
	keys := []string{p.slotKey(n), p.nodeKey(n.ServiceName, n.ID), p.indexKey(n.ID), p.serviceKey(n.ServiceName), p.eventsKey(), p.prefix + ":owners:" + n.ID}
	result, err := withdrawRedisLegacyNode.Run(ctx, p.client, keys, n.ID, n.ServiceName, redisDiscoveryEventMaxLen, p.ttl.Milliseconds()).Int()
	if err != nil {
		return err
	}
	if result == -1 {
		return ErrRegistrationFenced
	}
	return nil
}

// TTL returns the Redis lease duration used by startup renewal.
func (l *LegacyMachineIDLease) TTL() time.Duration { return l.provider.ttl }
