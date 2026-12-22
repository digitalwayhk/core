// 本文件配置 go-zero 进程级强制退出超时与 ServiceContext 停机预算，避免默认 5.5s 强杀中断优雅排空。
package run

import (
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/zeromicro/go-zero/core/logx"
	"github.com/zeromicro/go-zero/core/proc"
)

// EnvShutdownForceQuitTimeout 允许通过环境变量覆盖 go-zero 强制退出超时（例如 "50s"）。
const EnvShutdownForceQuitTimeout = "CORE_SHUTDOWN_FORCE_QUIT_TIMEOUT"

const (
	// defaultShutdownForceQuitTimeout 默认 25s，严格小于常见的 30s Docker stop_grace_period，预留 5s 安全余量。
	defaultShutdownForceQuitTimeout = 25 * time.Second
	// minShutdownForceQuitTimeout 必须严格大于 go-zero 默认 wrapUpTime (1s)，避免剩余等待时间为零或负数导致立即强杀。
	minShutdownForceQuitTimeout = 2 * time.Second
	maxShutdownForceQuitTimeout = 5 * time.Minute
	// shutdownBudgetReserve 为 go-zero wrapUpTime (1s) + ReleaseBoot (3s) + 进程收尾 (1s) 预留时间。
	shutdownBudgetReserve = 5 * time.Second
)

var setProcTimeToForceQuit = proc.SetTimeToForceQuit

func resolveShutdownForceQuitTimeout(override time.Duration, envLookup func(string) string) (time.Duration, error) {
	if override != 0 {
		return clampShutdownForceQuitTimeout(override, "WebServer.ShutdownForceQuitTimeout")
	}
	if envLookup != nil {
		if raw := strings.TrimSpace(envLookup(EnvShutdownForceQuitTimeout)); raw != "" {
			parsed, err := time.ParseDuration(raw)
			if err != nil {
				return defaultShutdownForceQuitTimeout, fmt.Errorf("%s=%q invalid duration: %w", EnvShutdownForceQuitTimeout, raw, err)
			}
			return clampShutdownForceQuitTimeout(parsed, EnvShutdownForceQuitTimeout)
		}
	}
	return defaultShutdownForceQuitTimeout, nil
}

func clampShutdownForceQuitTimeout(value time.Duration, source string) (time.Duration, error) {
	if value < minShutdownForceQuitTimeout {
		return defaultShutdownForceQuitTimeout, fmt.Errorf("%s=%s must be >= %s; falling back to %s", source, value, minShutdownForceQuitTimeout, defaultShutdownForceQuitTimeout)
	}
	if value > maxShutdownForceQuitTimeout {
		return maxShutdownForceQuitTimeout, fmt.Errorf("%s=%s exceeds max %s; clamping to %s", source, value, maxShutdownForceQuitTimeout, maxShutdownForceQuitTimeout)
	}
	return value, nil
}

func serviceContextShutdownBudget(forceQuit time.Duration) time.Duration {
	if forceQuit > shutdownBudgetReserve+time.Second {
		return forceQuit - shutdownBudgetReserve
	}
	if budget := forceQuit - time.Second; budget > time.Second {
		return budget
	}
	return time.Second
}

func (own *WebServer) applyShutdownForceQuitTimeout() time.Duration {
	timeout, err := resolveShutdownForceQuitTimeout(own.ShutdownForceQuitTimeout, os.Getenv)
	if err != nil {
		logx.Errorw("shutdown_force_quit_timeout_invalid",
			logx.Field("error", err),
			logx.Field("effective_timeout", timeout.String()),
		)
	}
	setProcTimeToForceQuit(timeout)
	own.forceQuitLogOnce.Do(func() {
		logx.Infow("shutdown_force_quit_timeout_configured",
			logx.Field("timeout", timeout.String()),
		)
	})
	budget := serviceContextShutdownBudget(timeout)
	for _, sc := range own.serviceContextSnapshot() {
		if sc != nil {
			sc.SetShutdownBudget(budget)
		}
	}
	return timeout
}
