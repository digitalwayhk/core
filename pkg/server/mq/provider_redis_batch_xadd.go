package mq

import (
	"context"
	"errors"
	"fmt"

	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
)

// redisBatchXAddSameKeyScript 在 Redis 单线程内对同一 OrderingKey 的多条消息顺序执行 XADD，
// 只要任一条遇到 OOM、WRONGTYPE 等错误立即中止并返回已成功前缀条数与错误信息，杜绝同 key 后继消息越过前驱落入 Stream。
const redisBatchXAddSameKeyScript = `
local ordering = ARGV[1]
local count = 0
for i = 2, #ARGV, 3 do
  local sidx = tonumber(ARGV[i])
  local data = ARGV[i + 1]
  local idem = ARGV[i + 2]
  local res
  if idem ~= "" then
    res = redis.pcall("XADD", KEYS[sidx], "*", "data", data, "idempotency_key", idem, "ordering_key", ordering)
  else
    res = redis.pcall("XADD", KEYS[sidx], "*", "data", data, "ordering_key", ordering)
  end
  if type(res) == "table" and res.err then
    return {count, res.err}
  end
  count = count + 1
end
return {count, ""}
`

type redisKeyedPublishLane struct {
	orderingKey string
	indices     []int
	streams     []string
	args        []interface{}
}

// SupportsAtomicKeyedBatch 声明 RedisStreamProvider 的 PublishBatch 对同 key 多消息提供脚本级前缀原子保障。
func (r *RedisStreamProvider) SupportsAtomicKeyedBatch() bool { return true }

func (r *RedisStreamProvider) buildKeyedPublishLane(orderingKey string, items []BatchPublishItem, indices []int) redisKeyedPublishLane {
	streamIndex := make(map[string]int, 2)
	streams := make([]string, 0, 2)
	args := make([]interface{}, 0, 1+len(indices)*3)
	args = append(args, orderingKey)
	for _, idx := range indices {
		item := items[idx]
		stream := r.streamKey(item.Subject)
		sidx, ok := streamIndex[stream]
		if !ok {
			streams = append(streams, stream)
			sidx = len(streams)
			streamIndex[stream] = sidx
		}
		idem := ""
		if item.Options != nil {
			idem = item.Options.IdempotencyKey
		}
		args = append(args, sidx, item.Data, idem)
	}
	return redisKeyedPublishLane{
		orderingKey: orderingKey,
		indices:     indices,
		streams:     streams,
		args:        args,
	}
}

func (r *RedisStreamProvider) publishBatchOrdered(ctx context.Context, items []BatchPublishItem) []error {
	if len(items) == 0 {
		return nil
	}
	errs := make([]error, len(items))
	if r.client == nil {
		for i := range errs {
			errs[i] = ErrNotConnected
		}
		return errs
	}
	if len(items) == 1 {
		errs[0] = r.Publish(ctx, items[0].Subject, items[0].Data, items[0].Options)
		return errs
	}

	ctx, span := otel.Tracer("github.com/digitalwayhk/core/mq").Start(ctx, "redis.publish_batch")
	span.SetAttributes(attribute.Int("messaging.batch.message_count", len(items)))
	defer span.End()

	singleIndices := make([]int, 0, len(items))
	laneOrder := make([]string, 0)
	laneMap := make(map[string][]int)
	for i, item := range items {
		key := ""
		if item.Options != nil {
			key = item.Options.OrderingKey
		}
		if key == "" {
			singleIndices = append(singleIndices, i)
			continue
		}
		if _, exists := laneMap[key]; !exists {
			laneOrder = append(laneOrder, key)
		}
		laneMap[key] = append(laneMap[key], i)
	}

	lanes := make([]redisKeyedPublishLane, 0, len(laneOrder))
	for _, key := range laneOrder {
		idxs := laneMap[key]
		if len(idxs) == 1 {
			singleIndices = append(singleIndices, idxs[0])
			continue
		}
		lanes = append(lanes, r.buildKeyedPublishLane(key, items, idxs))
	}

	sha := redisScriptSHA1(redisBatchXAddSameKeyScript)
	needScriptLoad := len(lanes) > 0 && !r.isScriptCached(redisBatchXAddSameKeyScript)

	var loadCmd *redis.StringCmd
	singleCmds := make([]*redis.StringCmd, len(singleIndices))
	laneCmds := make([]*redis.Cmd, len(lanes))

	_, pipelineErr := r.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		if needScriptLoad {
			loadCmd = pipe.ScriptLoad(ctx, redisBatchXAddSameKeyScript)
		}
		for i, origIdx := range singleIndices {
			item := items[origIdx]
			singleCmds[i] = pipe.XAdd(ctx, r.xaddArgs(item.Subject, item.Data, item.Options))
		}
		for i, lane := range lanes {
			laneCmds[i] = pipe.EvalSha(ctx, sha, lane.streams, lane.args...)
		}
		return nil
	})
	if loadCmd != nil {
		r.markScriptCached(redisBatchXAddSameKeyScript, loadCmd.Err())
	}

	hasFailure := false
	for i, origIdx := range singleIndices {
		cmd := singleCmds[i]
		err := cmd.Err()
		if err == nil && pipelineErr != nil && cmd.Val() == "" {
			err = pipelineErr
		}
		if err != nil {
			hasFailure = true
		}
		errs[origIdx] = err
	}

	retryLanes := make([]redisKeyedPublishLane, 0)
	for i, lane := range lanes {
		cmd := laneCmds[i]
		err := cmd.Err()
		if err == nil && pipelineErr != nil && cmd.Val() == nil {
			err = pipelineErr
		}
		if isRedisNoScriptError(err) {
			if loadCmd != nil && loadCmd.Err() != nil {
				applyLaneError(errs, lane.indices, loadCmd.Err())
				hasFailure = true
				continue
			}
			retryLanes = append(retryLanes, lane)
			continue
		}
		if applyKeyedLaneCmdResult(errs, lane.indices, cmd, err) {
			hasFailure = true
		}
	}

	if len(retryLanes) > 0 {
		r.forgetCachedScript(redisBatchXAddSameKeyScript)
		retryLoad, retryCmds, retryPipeErr := r.execBatchXAddRetryLanes(ctx, sha, retryLanes)
		if retryLoad != nil {
			r.markScriptCached(redisBatchXAddSameKeyScript, retryLoad.Err())
		}
		for i, lane := range retryLanes {
			cmd := retryCmds[i]
			err := cmd.Err()
			if isRedisNoScriptError(err) && retryLoad != nil && retryLoad.Err() != nil {
				err = retryLoad.Err()
			} else if err == nil && retryPipeErr != nil && cmd.Val() == nil {
				err = retryPipeErr
			}
			if applyKeyedLaneCmdResult(errs, lane.indices, cmd, err) {
				hasFailure = true
			}
		}
	}

	if hasFailure {
		span.SetStatus(codes.Error, "publish_batch_partial_or_failed")
	}
	return errs
}

func (r *RedisStreamProvider) execBatchXAddRetryLanes(ctx context.Context, sha string, lanes []redisKeyedPublishLane) (*redis.StringCmd, []*redis.Cmd, error) {
	var loadCmd *redis.StringCmd
	cmds := make([]*redis.Cmd, len(lanes))
	_, pipeErr := r.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		loadCmd = pipe.ScriptLoad(ctx, redisBatchXAddSameKeyScript)
		for i, lane := range lanes {
			cmds[i] = pipe.EvalSha(ctx, sha, lane.streams, lane.args...)
		}
		return nil
	})
	return loadCmd, cmds, pipeErr
}

func applyLaneError(errs []error, indices []int, err error) {
	if len(indices) == 0 {
		return
	}
	errs[indices[0]] = err
	for _, idx := range indices[1:] {
		errs[idx] = fmt.Errorf("mq: same-key prior item failed: %w", err)
	}
}

func applyKeyedLaneCmdResult(errs []error, indices []int, cmd *redis.Cmd, cmdErr error) bool {
	if cmdErr != nil {
		applyLaneError(errs, indices, cmdErr)
		return true
	}
	vals, sliceErr := cmd.Slice()
	if sliceErr != nil {
		applyLaneError(errs, indices, sliceErr)
		return true
	}
	if len(vals) < 2 {
		applyLaneError(errs, indices, errors.New("mq: unexpected batch xadd script response"))
		return true
	}
	okCount := 0
	switch v := vals[0].(type) {
	case int64:
		okCount = int(v)
	case int:
		okCount = v
	default:
		applyLaneError(errs, indices, fmt.Errorf("mq: unexpected batch xadd count type %T", vals[0]))
		return true
	}
	errMsg, _ := vals[1].(string)
	if okCount < 0 {
		okCount = 0
	}
	if okCount > len(indices) {
		okCount = len(indices)
	}
	for k := 0; k < okCount; k++ {
		errs[indices[k]] = nil
	}
	if errMsg == "" && okCount == len(indices) {
		return false
	}
	if okCount >= len(indices) {
		okCount = len(indices) - 1
	}
	if errMsg == "" {
		errMsg = "mq: incomplete same-key batch xadd"
	}
	failErr := errors.New(errMsg)
	errs[indices[okCount]] = failErr
	for k := okCount + 1; k < len(indices); k++ {
		errs[indices[k]] = fmt.Errorf("mq: same-key prior item failed: %w", failErr)
	}
	return true
}
