package mq

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"strings"
	"sync"

	"github.com/redis/go-redis/v9"
)

var redisScriptSHA1Cache sync.Map

func redisScriptSHA1(script string) string {
	if cached, ok := redisScriptSHA1Cache.Load(script); ok {
		return cached.(string)
	}
	sum := sha1.Sum([]byte(script))
	encoded := hex.EncodeToString(sum[:])
	redisScriptSHA1Cache.Store(script, encoded)
	return encoded
}

func isRedisNoScriptError(err error) bool {
	return err != nil && strings.Contains(err.Error(), "NOSCRIPT")
}

func (r *RedisStreamProvider) isScriptCached(script string) bool {
	_, ok := r.scriptCache.Load(script)
	return ok
}

func (r *RedisStreamProvider) markScriptCached(script string, err error) {
	if err == nil {
		r.scriptCache.Store(script, struct{}{})
		return
	}
	// Redis 仅在脚本成功编译并进入运行时才注册进 script cache；应用层 error_reply 仍会保留脚本缓存。
	if !isRedisNoScriptError(err) && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) && !strings.Contains(strings.ToLower(err.Error()), "err compiling script") {
		r.scriptCache.Store(script, struct{}{})
	}
}

func (r *RedisStreamProvider) forgetCachedScript(script string) {
	r.scriptCache.Delete(script)
}

func buildScriptCommandArgs(verb, code string, numKeys int, keysAndArgs []interface{}) []interface{} {
	cmdArgs := make([]interface{}, 0, 3+len(keysAndArgs))
	cmdArgs = append(cmdArgs, verb, code, numKeys)
	cmdArgs = append(cmdArgs, keysAndArgs...)
	return cmdArgs
}

func (r *RedisStreamProvider) evalXAutoClaimScript(ctx context.Context, script string, numKeys int, keysAndArgs ...interface{}) ([]redis.XMessage, string, error) {
	if r.isScriptCached(script) {
		cmd := redis.NewXAutoClaimCmd(ctx, buildScriptCommandArgs("evalsha", redisScriptSHA1(script), numKeys, keysAndArgs)...)
		_ = r.client.Process(ctx, cmd)
		rows, next, err := cmd.Result()
		if !isRedisNoScriptError(err) {
			return rows, next, err
		}
		r.forgetCachedScript(script)
	}
	cmd := redis.NewXAutoClaimCmd(ctx, buildScriptCommandArgs("eval", script, numKeys, keysAndArgs)...)
	_ = r.client.Process(ctx, cmd)
	rows, next, err := cmd.Result()
	r.markScriptCached(script, err)
	return rows, next, err
}

func (r *RedisStreamProvider) evalXStreamSliceScript(ctx context.Context, script string, numKeys int, keysAndArgs ...interface{}) ([]redis.XStream, error) {
	if r.isScriptCached(script) {
		cmd := redis.NewXStreamSliceCmd(ctx, buildScriptCommandArgs("evalsha", redisScriptSHA1(script), numKeys, keysAndArgs)...)
		_ = r.client.Process(ctx, cmd)
		streams, err := cmd.Result()
		if !isRedisNoScriptError(err) {
			return streams, err
		}
		r.forgetCachedScript(script)
	}
	cmd := redis.NewXStreamSliceCmd(ctx, buildScriptCommandArgs("eval", script, numKeys, keysAndArgs)...)
	_ = r.client.Process(ctx, cmd)
	streams, err := cmd.Result()
	r.markScriptCached(script, err)
	return streams, err
}

func (r *RedisStreamProvider) evalXMessageSliceScript(ctx context.Context, script string, numKeys int, keysAndArgs ...interface{}) ([]redis.XMessage, error) {
	if r.isScriptCached(script) {
		cmd := redis.NewXMessageSliceCmd(ctx, buildScriptCommandArgs("evalsha", redisScriptSHA1(script), numKeys, keysAndArgs)...)
		_ = r.client.Process(ctx, cmd)
		rows, err := cmd.Result()
		if !isRedisNoScriptError(err) {
			return rows, err
		}
		r.forgetCachedScript(script)
	}
	cmd := redis.NewXMessageSliceCmd(ctx, buildScriptCommandArgs("eval", script, numKeys, keysAndArgs)...)
	_ = r.client.Process(ctx, cmd)
	rows, err := cmd.Result()
	r.markScriptCached(script, err)
	return rows, err
}

func (r *RedisStreamProvider) evalStringSliceScript(ctx context.Context, script string, numKeys int, keysAndArgs ...interface{}) ([]string, error) {
	if r.isScriptCached(script) {
		cmd := redis.NewStringSliceCmd(ctx, buildScriptCommandArgs("evalsha", redisScriptSHA1(script), numKeys, keysAndArgs)...)
		_ = r.client.Process(ctx, cmd)
		values, err := cmd.Result()
		if !isRedisNoScriptError(err) {
			return values, err
		}
		r.forgetCachedScript(script)
	}
	cmd := redis.NewStringSliceCmd(ctx, buildScriptCommandArgs("eval", script, numKeys, keysAndArgs)...)
	_ = r.client.Process(ctx, cmd)
	values, err := cmd.Result()
	r.markScriptCached(script, err)
	return values, err
}
