// 本文件仅保留有限PEL身份提示；正文准入时从原Stream读取，绝不以提示确认消息。
package mq

import (
	"context"
	"errors"
	"github.com/redis/go-redis/v9"
)

// 已知项仍返回原PEL ID，供调用方删除消失提示；占位仅存在本次命令响应，不写Broker。
const redisPendingHintMaxKeyBytes = 4096

const redisSharedPendingHintScript = `
if redis.call("GET",KEYS[2])~=ARGV[4] then return redis.error_reply("SHARED_GROUP_MODE_LOST") end
local start="-"
if ARGV[2]~="0-0" then start="("..ARGV[2] end
local pending=redis.call("XPENDING",KEYS[1],ARGV[1],start,"+",ARGV[3])
local messages={};local skip={};local skipCount=tonumber(ARGV[5]) or 0
for i=1,skipCount do skip[ARGV[5+i]]=true end
for _,entry in ipairs(pending) do
 if skip[entry[1]] then table.insert(messages,{entry[1],{"__core_pending_hint","1"}})
 else
  local rows=redis.call("XRANGE",KEYS[1],entry[1],entry[1],"COUNT",1)
  if #rows==0 then return redis.error_reply("SHARED_PENDING_BODY_MISSING") end
  table.insert(messages,rows[1])
 end
end
local next="0-0"
if #pending==tonumber(ARGV[3]) then next=pending[#pending][1] end
return {next,messages,{}}
`

// redisSharedPendingOrderingScript 与上一脚本相同，但对本次未持有的新PEL项只返回身份提示(ordering_key)而非完整正文。
// 正文只在该项真正成为准入候选时由 pendingBodies 取回，积压期 PEL 扫描的出站流量因此与正文大小无关。
const redisSharedPendingOrderingScript = `
if redis.call("GET",KEYS[2])~=ARGV[4] then return redis.error_reply("SHARED_GROUP_MODE_LOST") end
local start="-"
if ARGV[2]~="0-0" then start="("..ARGV[2] end
local pending=redis.call("XPENDING",KEYS[1],ARGV[1],start,"+",ARGV[3])
local messages={};local skip={};local skipCount=tonumber(ARGV[5]) or 0
for i=1,skipCount do skip[ARGV[5+i]]=true end
for _,entry in ipairs(pending) do
 if skip[entry[1]] then table.insert(messages,{entry[1],{"__core_pending_hint","1"}})
 else
  local rows=redis.call("XRANGE",KEYS[1],entry[1],entry[1],"COUNT",1)
  if #rows==0 then return redis.error_reply("SHARED_PENDING_BODY_MISSING") end
  local values=rows[1][2];local ordering=false
  for i=1,#values,2 do if values[i]=="ordering_key" then ordering=values[i+1];break end end
  if ordering then table.insert(messages,{entry[1],{"__core_pending_hint","1","ordering_key",ordering}})
  else table.insert(messages,{entry[1],{"__core_pending_hint","1"}}) end
 end
end
local next="0-0"
if #pending==tonumber(ARGV[3]) then next=pending[#pending][1] end
return {next,messages,{}}
`

// redisSharedPendingOrderingWithOwnerScript 在 redisSharedPendingOrderingScript 基础上附加当前 PEL 归属 consumer 与空闲毫秒数，
// 仅在启用 CORE_MQ_SHARED_STEAL_IDLE_MS > 0 时使用，避免默认路径的额外字段传输与解析开销。
const redisSharedPendingOrderingWithOwnerScript = `
if redis.call("GET",KEYS[2])~=ARGV[4] then return redis.error_reply("SHARED_GROUP_MODE_LOST") end
local start="-"
if ARGV[2]~="0-0" then start="("..ARGV[2] end
local pending=redis.call("XPENDING",KEYS[1],ARGV[1],start,"+",ARGV[3])
local messages={};local skip={};local skipCount=tonumber(ARGV[5]) or 0
for i=1,skipCount do skip[ARGV[5+i]]=true end
for _,entry in ipairs(pending) do
 if skip[entry[1]] then table.insert(messages,{entry[1],{"__core_pending_hint","1","__core_pending_owner",entry[2],"__core_pending_idle",tostring(entry[3])}})
 else
  local rows=redis.call("XRANGE",KEYS[1],entry[1],entry[1],"COUNT",1)
  if #rows==0 then return redis.error_reply("SHARED_PENDING_BODY_MISSING") end
  local values=rows[1][2];local ordering=false
  for i=1,#values,2 do if values[i]=="ordering_key" then ordering=values[i+1];break end end
  if ordering then table.insert(messages,{entry[1],{"__core_pending_hint","1","ordering_key",ordering,"__core_pending_owner",entry[2],"__core_pending_idle",tostring(entry[3])}})
  else table.insert(messages,{entry[1],{"__core_pending_hint","1","__core_pending_owner",entry[2],"__core_pending_idle",tostring(entry[3])}}) end
 end
end
local next="0-0"
if #pending==tonumber(ARGV[3]) then next=pending[#pending][1] end
return {next,messages,{}}
`

// redisSharedPendingOrderingFlatScript 返回扁平字符串数组 [next, id, ordering, ...]，避免 go-redis 为每条提示分配 map[string]interface{}。
const redisSharedPendingOrderingFlatScript = `
if redis.call("GET",KEYS[2])~=ARGV[4] then return redis.error_reply("SHARED_GROUP_MODE_LOST") end
local start="-"
if ARGV[2]~="0-0" then start="("..ARGV[2] end
local pending=redis.call("XPENDING",KEYS[1],ARGV[1],start,"+",ARGV[3])
local next="0-0"
if #pending==tonumber(ARGV[3]) then next=pending[#pending][1] end
local skip={};local skipCount=tonumber(ARGV[5]) or 0
for i=1,skipCount do skip[ARGV[5+i]]=true end
local out={next};local idx=1
for _,entry in ipairs(pending) do
 local ordering=""
 if not skip[entry[1]] then
  local rows=redis.call("XRANGE",KEYS[1],entry[1],entry[1],"COUNT",1)
  if #rows==0 then return redis.error_reply("SHARED_PENDING_BODY_MISSING") end
  local values=rows[1][2]
  for i=1,#values,2 do if values[i]=="ordering_key" then ordering=values[i+1];break end end
 end
 idx=idx+1;out[idx]=entry[1]
 idx=idx+1;out[idx]=ordering
end
return out
`

// redisSharedPendingOrderingWithOwnerFlatScript 返回扁平字符串数组 [next, id, ordering, owner, idleMs, ...]，仅在 CORE_MQ_SHARED_STEAL_IDLE_MS > 0 时启用。
const redisSharedPendingOrderingWithOwnerFlatScript = `
if redis.call("GET",KEYS[2])~=ARGV[4] then return redis.error_reply("SHARED_GROUP_MODE_LOST") end
local start="-"
if ARGV[2]~="0-0" then start="("..ARGV[2] end
local pending=redis.call("XPENDING",KEYS[1],ARGV[1],start,"+",ARGV[3])
local next="0-0"
if #pending==tonumber(ARGV[3]) then next=pending[#pending][1] end
local skip={};local skipCount=tonumber(ARGV[5]) or 0
for i=1,skipCount do skip[ARGV[5+i]]=true end
local out={next};local idx=1
for _,entry in ipairs(pending) do
 local ordering=""
 if not skip[entry[1]] then
  local rows=redis.call("XRANGE",KEYS[1],entry[1],entry[1],"COUNT",1)
  if #rows==0 then return redis.error_reply("SHARED_PENDING_BODY_MISSING") end
  local values=rows[1][2]
  for i=1,#values,2 do if values[i]=="ordering_key" then ordering=values[i+1];break end end
 end
 idx=idx+1;out[idx]=entry[1]
 idx=idx+1;out[idx]=ordering
 idx=idx+1;out[idx]=entry[2]
 idx=idx+1;out[idx]=tostring(entry[3])
end
return out
`

type redisPendingHintRow struct {
	id       string
	ordering string
	owner    string
	idleRaw  string
}

func parseRedisPendingHintRows(raw []string, includeOwner bool) ([]redisPendingHintRow, string, error) {
	if len(raw) == 0 {
		return nil, "0-0", errors.New("redis-stream: empty flat pending hint response")
	}
	next := raw[0]
	if next == "" {
		next = "0-0"
	}
	stride := 2
	if includeOwner {
		stride = 4
	}
	rest := raw[1:]
	if len(rest)%stride != 0 {
		return nil, "0-0", errors.New("redis-stream: malformed flat pending hint response")
	}
	rows := make([]redisPendingHintRow, len(rest)/stride)
	for i := 0; i < len(rows); i++ {
		base := i * stride
		row := redisPendingHintRow{
			id:       rest[base],
			ordering: rest[base+1],
		}
		if includeOwner {
			row.owner = rest[base+2]
			row.idleRaw = rest[base+3]
		}
		rows[i] = row
	}
	return rows, next, nil
}

func redisPendingHint(row redis.XMessage) bool {
	_, body := row.Values["data"]
	return !body && row.Values["__core_pending_hint"] == "1"
}

const redisPendingBodyScript = `local rows=redis.call("XRANGE",KEYS[1],ARGV[1],ARGV[1],"COUNT",1)
 if #rows~=1 then return redis.error_reply("SHARED_PENDING_BODY_MISSING") end
 return {"0-0",rows,{}}`

// pendingBody保留归属reader原单项读取和错误，不改变PEL。
func (r *RedisStreamProvider) pendingBody(ctx context.Context, stream, id string) (redis.XMessage, error) {
	rows, _, err := r.evalXAutoClaimScript(ctx, redisPendingBodyScript, 1, stream, id)
	if err != nil {
		return redis.XMessage{}, err
	}
	if len(rows) != 1 || rows[0].ID != id {
		return redis.XMessage{}, errors.New("SHARED_PENDING_BODY_MISSING")
	}
	return rows[0], nil
}

func pipelineHasNoScript(commands []*redis.XAutoClaimCmd, pipelineErr error) bool {
	if isRedisNoScriptError(pipelineErr) {
		return true
	}
	for _, cmd := range commands {
		if isRedisNoScriptError(cmd.Err()) {
			return true
		}
	}
	return false
}

// pendingBodies仅合并当前原PEL页已选候选的正文读取；数量不超过原window，无第二队列或缓存。
func (r *RedisStreamProvider) pendingBodies(ctx context.Context, stream string, ids []string) ([]redis.XMessage, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	runPipeline := func(verb, code string) ([]*redis.XAutoClaimCmd, error) {
		commands := make([]*redis.XAutoClaimCmd, 0, len(ids))
		_, pipelineErr := r.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
			for _, id := range ids {
				cmd := redis.NewXAutoClaimCmd(ctx, verb, code, 1, stream, id)
				commands = append(commands, cmd)
				if err := pipe.Process(ctx, cmd); err != nil {
					return err
				}
			}
			return nil
		})
		return commands, pipelineErr
	}
	verb, code := "eval", redisPendingBodyScript
	usedSHA := r.isScriptCached(redisPendingBodyScript)
	if usedSHA {
		verb, code = "evalsha", redisScriptSHA1(redisPendingBodyScript)
	}
	commands, pipelineErr := runPipeline(verb, code)
	if usedSHA && pipelineHasNoScript(commands, pipelineErr) {
		r.forgetCachedScript(redisPendingBodyScript)
		commands, pipelineErr = runPipeline("eval", redisPendingBodyScript)
		usedSHA = false
	}
	if !usedSHA {
		r.markScriptCached(redisPendingBodyScript, pipelineErr)
	}
	rows := make([]redis.XMessage, 0, len(ids))
	for i, cmd := range commands {
		result, _, err := cmd.Result()
		if err != nil {
			return rows, err
		}
		if len(result) != 1 || result[0].ID != ids[i] {
			return rows, errors.New("SHARED_PENDING_BODY_MISSING")
		}
		rows = append(rows, result[0])
	}
	return rows, pipelineErr
}
