// 本文件只在原按键lease内领取既有PEL连续前缀；不等凑批、不改组标记/W/游标。
package mq

import (
	"context"
	"errors"
	"fmt"
	"github.com/redis/go-redis/v9"
)

const redisSharedBatchClaimScript = `
if redis.call("GET",KEYS[2])~=ARGV[3] then return redis.error_reply("RELIABLE_OWNER_LOST") end
if redis.call("GET",KEYS[3])~=ARGV[4] then return redis.error_reply("SHARED_GROUP_MODE_LOST") end
local pending=redis.call("XPENDING",KEYS[1],ARGV[1],"-","+",ARGV[6])
local messages={}
local tails={}
for _,entry in ipairs(pending) do
 local rows=redis.call("XRANGE",KEYS[1],entry[1],entry[1],"COUNT",1)
 if #rows~=1 then return redis.error_reply("SHARED_PENDING_BODY_MISSING") end
 local ordering=nil
 for i=1,#rows[1][2],2 do if rows[1][2][i]=="ordering_key" then ordering=rows[1][2][i+1] end end
 if ordering==ARGV[5] then
  if #messages==0 and entry[1]~=ARGV[2] then return redis.error_reply("SHARED_BATCH_HEAD_CHANGED") end
  table.insert(messages,rows[1])
  if entry[1]~=ARGV[2] then table.insert(tails,entry[1]) end
  if #messages>=tonumber(ARGV[7]) then break end
 end
end
if #messages==0 then return redis.error_reply("SHARED_BATCH_HEAD_OUTSIDE_WINDOW") end
if #tails>0 then
 local args={KEYS[1],ARGV[1],ARGV[8],0}
 for _,id in ipairs(tails) do table.insert(args,id) end
 local claimed=redis.call("XCLAIM",unpack(args))
 if #claimed~=#tails then return redis.error_reply("SHARED_PENDING_BODY_MISSING") end
end
return messages
`

// direct-admit 与已知尾 ID 路径只针对明确尾 ID 检查 XPENDING/XCLAIM，避免全窗口 W 次 XRANGE。
var redisSharedBatchDirectClaimTailsScript = redis.NewScript(`
if redis.call("GET",KEYS[2])~=ARGV[2] then return redis.error_reply("RELIABLE_OWNER_LOST") end
if redis.call("GET",KEYS[3])~=ARGV[3] then return redis.error_reply("SHARED_GROUP_MODE_LOST") end
local tails={}
for i=5,#ARGV do
 if #redis.call("XPENDING",KEYS[1],ARGV[1],ARGV[i],ARGV[i],1)~=1 then return redis.error_reply("SHARED_BATCH_PENDING_CHANGED") end
 table.insert(tails,ARGV[i])
end
if #tails>0 then
 local args={KEYS[1],ARGV[1],ARGV[4],0}
 for _,id in ipairs(tails) do table.insert(args,id) end
 local claimed=redis.call("XCLAIM",unpack(args))
 if #claimed~=#tails then return redis.error_reply("SHARED_PENDING_BODY_MISSING") end
end
return #tails
`)

const redisSharedBatchTargetedClaimScript = `
if redis.call("GET",KEYS[2])~=ARGV[2] then return redis.error_reply("RELIABLE_OWNER_LOST") end
if redis.call("GET",KEYS[3])~=ARGV[3] then return redis.error_reply("SHARED_GROUP_MODE_LOST") end
local messages={}
local tails={}
for i=6,#ARGV do
 local id=ARGV[i]
 if #redis.call("XPENDING",KEYS[1],ARGV[1],id,id,1)~=1 then return redis.error_reply("SHARED_BATCH_PENDING_CHANGED") end
 local rows=redis.call("XRANGE",KEYS[1],id,id,"COUNT",1)
 if #rows~=1 then return redis.error_reply("SHARED_PENDING_BODY_MISSING") end
 table.insert(messages,rows[1])
 table.insert(tails,id)
end
if #tails>0 then
 local args={KEYS[1],ARGV[1],ARGV[5],0}
 for _,id in ipairs(tails) do table.insert(args,id) end
 local claimed=redis.call("XCLAIM",unpack(args))
 if #claimed~=#tails then return redis.error_reply("SHARED_PENDING_BODY_MISSING") end
end
return messages
`

var redisSharedBatchAckScript = redis.NewScript(`
if redis.call("GET",KEYS[2])~=ARGV[2] then return redis.error_reply("RELIABLE_OWNER_LOST") end
if redis.call("GET",KEYS[3])~=ARGV[3] then return redis.error_reply("SHARED_GROUP_MODE_LOST") end
for i=4,#ARGV do
 if #redis.call("XPENDING",KEYS[1],ARGV[1],ARGV[i],ARGV[i],1)~=1 then return redis.error_reply("SHARED_BATCH_PENDING_CHANGED") end
end
local ids={}
for i=4,#ARGV do table.insert(ids,ARGV[i]) end
return redis.call("XACK",KEYS[1],ARGV[1],unpack(ids))
`)

var redisSharedBatchAckAndReleaseScript = redis.NewScript(`
if redis.call("GET",KEYS[2])~=ARGV[2] then return redis.error_reply("RELIABLE_OWNER_LOST") end
if redis.call("GET",KEYS[3])~=ARGV[3] then return redis.error_reply("SHARED_GROUP_MODE_LOST") end
for i=4,#ARGV do
 if #redis.call("XPENDING",KEYS[1],ARGV[1],ARGV[i],ARGV[i],1)~=1 then return redis.error_reply("SHARED_BATCH_PENDING_CHANGED") end
end
local ids={}
for i=4,#ARGV do table.insert(ids,ARGV[i]) end
local acked=redis.call("XACK",KEYS[1],ARGV[1],unpack(ids))
redis.call("DEL",KEYS[2])
return acked
`)

// SubscribeSharedKeyBatchReliable复用原固定调度与按键token；有限自动DLQ不能静默用于整批失败。
func (r *RedisStreamProvider) SubscribeSharedKeyBatchReliable(ctx context.Context, subject string, o ReliableSubscribeOptions, maxBatch int, handler func(context.Context, string, []*Message) error) (func(), error) {
	if !o.SharedKeys || o.scopeMarker != "" || maxBatch < 1 || maxBatch > MaxSharedKeyBatchSize || handler == nil {
		return nil, ErrSharedKeyBatchOptions
	}
	if o.lifecycle != nil && o.lifecycle.Retry.MaxDeliveries > 0 {
		return nil, ErrSharedKeyBatchRetryUnsupported
	}
	o.batchLimit = maxBatch
	o.batchHandler = newSharedKeyBatchCallback(handler)
	return r.SubscribeReliable(ctx, subject, o, func(*Message) error { return ErrSharedKeyBatchReliableUnsupported })
}

func newSharedBatchMessage(id, subject string, data []byte) *Message {
	return &Message{
		ID:      id,
		Subject: subject,
		Data:    data,
		Ack:     func() error { return errors.New("redis-stream: reliable batch is acknowledged after handler success") },
	}
}

func buildSharedBatchMessages(subject, ordering string, batchLimit int, headID string, rows []redis.XMessage) ([]*Message, []string, error) {
	if len(rows) == 0 || len(rows) > batchLimit || rows[0].ID != headID {
		return nil, nil, ErrSharedKeyBatchOptions
	}
	messages := make([]*Message, 0, len(rows))
	ids := make([]string, 0, len(rows))
	for _, row := range rows {
		if string(redisMessageData(row.Values["ordering_key"])) != ordering {
			return nil, nil, ErrOrderingKeyRequired
		}
		ids = append(ids, row.ID)
		messages = append(messages, newSharedBatchMessage(row.ID, subject, redisMessageData(row.Values["data"])))
	}
	return messages, ids, nil
}

func (r *RedisStreamProvider) claimDirectSharedBatchTails(ctx context.Context, stream, subject string, o ReliableSubscribeOptions, tailIDs []string) error {
	args := make([]any, 0, 4+len(tailIDs))
	args = append(args, o.Group, o.ownerToken, redisSharedMarker(o), o.Consumer)
	for _, id := range tailIDs {
		args = append(args, id)
	}
	_, err := redisSharedBatchDirectClaimTailsScript.Run(ctx, r.client, []string{stream, o.ownerKey, r.ownerLockKey(subject, o.Group)}, args...).Int64()
	return err
}

func (r *RedisStreamProvider) claimTargetedSharedBatchTails(ctx context.Context, stream, subject, ordering string, o ReliableSubscribeOptions, tailIDs []string) ([]redis.XMessage, error) {
	args := make([]any, 0, 8+len(tailIDs))
	args = append(args, stream, o.ownerKey, r.ownerLockKey(subject, o.Group), o.Group, o.ownerToken, redisSharedMarker(o), ordering, o.Consumer)
	for _, id := range tailIDs {
		args = append(args, id)
	}
	return r.evalXMessageSliceScript(ctx, redisSharedBatchTargetedClaimScript, 3, args...)
}

func (r *RedisStreamProvider) processSharedReliableBatch(ctx context.Context, stream, subject string, o ReliableSubscribeOptions, head redis.XMessage) (result error) {
	ordering := string(redisMessageData(head.Values["ordering_key"]))
	var messages []*Message
	var ids []string
	var err error
	plan := o.batchPlan
	switch {
	case plan != nil && plan.known && len(plan.tailIDs) == 0:
		messages = []*Message{newSharedBatchMessage(head.ID, subject, redisMessageData(head.Values["data"]))}
		ids = []string{head.ID}
	case plan != nil && plan.known && len(plan.tailIDs) > 0:
		if 1+len(plan.tailIDs) > o.batchLimit {
			return ErrSharedKeyBatchOptions
		}
		if len(plan.tailData) == len(plan.tailIDs) {
			if err = r.claimDirectSharedBatchTails(ctx, stream, subject, o, plan.tailIDs); err != nil {
				return err
			}
			messages = make([]*Message, 0, 1+len(plan.tailIDs))
			ids = make([]string, 0, 1+len(plan.tailIDs))
			ids = append(ids, head.ID)
			messages = append(messages, newSharedBatchMessage(head.ID, subject, redisMessageData(head.Values["data"])))
			for i, tailID := range plan.tailIDs {
				ids = append(ids, tailID)
				messages = append(messages, newSharedBatchMessage(tailID, subject, plan.tailData[i]))
			}
		} else {
			var tailRows []redis.XMessage
			tailRows, err = r.claimTargetedSharedBatchTails(ctx, stream, subject, ordering, o, plan.tailIDs)
			if err != nil {
				return err
			}
			rows := make([]redis.XMessage, 0, 1+len(tailRows))
			rows = append(rows, head)
			rows = append(rows, tailRows...)
			messages, ids, err = buildSharedBatchMessages(subject, ordering, o.batchLimit, head.ID, rows)
			if err != nil {
				return err
			}
		}
	default:
		var rows []redis.XMessage
		rows, err = r.evalXMessageSliceScript(ctx, redisSharedBatchClaimScript, 3, stream, o.ownerKey, r.ownerLockKey(subject, o.Group), o.Group, head.ID, o.ownerToken, redisSharedMarker(o), ordering, sharedRedisWindow(o), o.batchLimit, o.Consumer)
		if err != nil {
			return err
		}
		messages, ids, err = buildSharedBatchMessages(subject, ordering, o.batchLimit, head.ID, rows)
		if err != nil {
			return err
		}
	}
	r.deliveryMetrics.batchCalls.Add(1)
	r.deliveryMetrics.batchMessages.Add(int64(len(messages)))
	for old := r.deliveryMetrics.batchPeak.Load(); int64(len(messages)) > old && !r.deliveryMetrics.batchPeak.CompareAndSwap(old, int64(len(messages))); old = r.deliveryMetrics.batchPeak.Load() {
	}
	defer func() {
		if result != nil {
			r.deliveryMetrics.batchFailed.Add(1)
		}
	}()
	work, cancel := context.WithCancel(ctx)
	defer cancel()
	if o.lifecycle != nil && o.lifecycle.Retry.HandlerTimeout > 0 {
		cancel()
		work, cancel = context.WithTimeout(ctx, o.lifecycle.Retry.HandlerTimeout)
		defer cancel()
	}
	err = invokeSharedBatchHandler(work, ordering, messages, o.batchHandler.run)
	if err != nil || work.Err() != nil {
		return errors.Join(err, work.Err())
	}
	useAckRelease := o.releaseSharedOnAck && o.ownerKey != ""
	if !useAckRelease && !redisSkipPreAckRenew() && !r.renewOwner(ctx, subject, o) {
		return errors.New("redis-stream: reliable owner lost before batch ack")
	}
	ackArgs := []any{o.Group, o.ownerToken, redisSharedMarker(o)}
	for _, id := range ids {
		ackArgs = append(ackArgs, id)
	}
	ackScript := redisSharedBatchAckScript
	if useAckRelease {
		ackScript = redisSharedBatchAckAndReleaseScript
	}
	err = r.observeReliableAck(ctx, stream, o.Group, head.ID, func() error {
		count, e := ackScript.Run(ctx, r.client, []string{stream, o.ownerKey, r.ownerLockKey(subject, o.Group)}, ackArgs...).Int64()
		if e != nil {
			return e
		}
		if count != int64(len(ids)) {
			return fmt.Errorf("redis-stream: batch ack count mismatch")
		}
		return nil
	})
	if err == nil {
		if useAckRelease && o.sharedReleased != nil {
			*o.sharedReleased = true
		}
		r.deliveryMetrics.batchAcked.Add(int64(len(ids)))
	}
	return err
}

func invokeSharedBatchHandler(ctx context.Context, key string, messages []*Message, handler func(context.Context, string, []*Message) error) (err error) {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	defer func() {
		if recover() != nil {
			err = errors.New("redis-stream: batch handler panic")
		}
	}()
	return handler(ctx, key, messages)
}
