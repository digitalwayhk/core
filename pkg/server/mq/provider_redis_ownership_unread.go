// 本文件在Broker端限制纯未读观测的正文大小，观测不建立PEL或推进游标。
package mq

import (
	"context"
	"strconv"
	"strings"

	"github.com/digitalwayhk/core/pkg/server/ownership"
	"github.com/redis/go-redis/v9"
)

const redisOwnershipUnreadScript = `
local rows=redis.call("XRANGE",KEYS[1],ARGV[1],"+","COUNT",ARGV[2])
local limit=tonumber(ARGV[3])
for _,row in ipairs(rows) do
 for i=1,#row[2],2 do if row[2][i]=="data" and string.len(row[2][i+1])>limit then return redis.error_reply("OWNER_CAPACITY") end end
end
return rows`

// inspectScript 将 XPENDING + XINFO GROUPS + 限界 XRANGE 合并为单次 Lua 往返。
const redisOwnershipInspectScript = `
local pending=redis.call("XPENDING",KEYS[1],ARGV[1])
local count=tonumber(pending[1]) or 0
local expected=tonumber(ARGV[4])
local cap=tonumber(ARGV[5])
if expected>=0 and (count~=expected or count>=cap) then
 return {"0-0:"..tostring(count)..":skip",{},{}}
end
local last=nil
for _,group in ipairs(redis.call("XINFO","GROUPS",KEYS[1])) do
 local name=nil;local delivered=nil
 for i=1,#group,2 do if group[i]=="name" then name=group[i+1] elseif group[i]=="last-delivered-id" then delivered=group[i+1] end end
 if name==ARGV[1] then last=delivered break end
end
if not last then return redis.error_reply("OWNER_UNKNOWN") end
local rows=redis.call("XRANGE",KEYS[1],"("..last,"+","COUNT",ARGV[2])
local limit=tonumber(ARGV[3])
for _,row in ipairs(rows) do
 for i=1,#row[2],2 do if row[2][i]=="data" and string.len(row[2][i+1])>limit then return redis.error_reply("OWNER_CAPACITY") end end
end
return {last..":"..tostring(count)..":ok",rows,{}}`

func (r *redisOwnedReader) unread(ctx context.Context, subject, last string) ([]redis.XMessage, error) {
	m := r.options.Manifest
	rows, err := r.provider.evalXMessageSliceScript(ctx, redisOwnershipUnreadScript, 1, r.provider.streamKey(subject), "("+last, m.PendingWindow()+1, m.MaxMessageBytes)
	return rows, ownershipRedisError(err)
}

func (r *redisOwnedReader) inspectSubject(ctx context.Context, subject string, expectedPending, maxPending int64) (string, int64, []redis.XMessage, bool, error) {
	m := r.options.Manifest
	rows, meta, err := r.provider.evalXAutoClaimScript(ctx, redisOwnershipInspectScript, 1, r.provider.streamKey(subject), m.Group, m.PendingWindow()+1, m.MaxMessageBytes, expectedPending, maxPending)
	if err != nil {
		return "", 0, nil, false, ownershipRedisError(err)
	}
	parts := strings.Split(meta, ":")
	if len(parts) != 3 {
		return "", 0, nil, false, ownership.ErrUnknown
	}
	count, parseErr := strconv.ParseInt(parts[1], 10, 64)
	if parseErr != nil {
		return "", 0, nil, false, ownership.ErrUnknown
	}
	if parts[2] == "skip" {
		return parts[0], count, nil, true, nil
	}
	if parts[0] == "" {
		return "", 0, nil, false, ownership.ErrUnknown
	}
	return parts[0], count, rows, false, nil
}
