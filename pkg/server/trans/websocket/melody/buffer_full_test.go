// 本文件验证 MelodyManager.handleBufferFullError 对同一 session 并发触发时的日志与关闭协程原子去重。
package melody

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/digitalwayhk/core/pkg/server/config"
	"github.com/digitalwayhk/core/pkg/server/router"
	"github.com/digitalwayhk/core/pkg/server/types"
	"github.com/gorilla/websocket"
	"github.com/olahol/melody"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/zeromicro/go-zero/core/logx"
)

type melodyLockedLogBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *melodyLockedLogBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *melodyLockedLogBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// TestMelodyManagerHandleBufferFullErrorDeduplicates 验证同 session 并发触发缓冲满处理时，
// 错误日志与强制关闭协程均最多执行一次。
func TestMelodyManagerHandleBufferFullErrorDeduplicates(t *testing.T) {
	logBuf := &melodyLockedLogBuffer{}
	prev := logx.Reset()
	logx.SetWriter(logx.NewWriter(logBuf))
	defer func() {
		logx.Reset()
		if prev != nil {
			logx.SetWriter(prev)
		}
	}()

	cfg := config.NewServiceDefaultConfig("melody-buffer-full-test", 0)
	sc := &router.ServiceContext{Config: cfg, Service: &types.Service{Name: "melody-buffer-full-test"}}
	sc.Router = &router.ServiceRouter{Service: sc}
	manager := NewMelodyManager(sc)
	defer func() { _ = manager.Close() }()

	server := httptest.NewServer(http.HandlerFunc(manager.ServeWS))
	defer server.Close()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/ws", nil)
	require.NoError(t, err)
	defer conn.Close()

	var sess *melody.Session
	require.Eventually(t, func() bool {
		manager.subscriptionsMu.RLock()
		for s := range manager.subscriptions {
			sess = s
			break
		}
		manager.subscriptionsMu.RUnlock()
		return sess != nil
	}, 2*time.Second, 10*time.Millisecond)

	const callers = 20
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(callers)
	for i := 0; i < callers; i++ {
		go func() {
			defer wg.Done()
			<-start
			manager.handleBufferFullError(sess)
		}()
	}
	close(start)
	wg.Wait()

	require.Eventually(t, sess.IsClosed, 2*time.Second, 10*time.Millisecond)
	time.Sleep(120 * time.Millisecond)

	logs := logBuf.String()
	bufFullLogs := strings.Count(logs, "WebSocket缓冲区满，强制断开连接")
	closeLogs := strings.Count(logs, "WebSocket连接已强制关闭") + strings.Count(logs, "强制关闭WebSocket连接失败")
	assert.Equal(t, 1, bufFullLogs, "同 session 缓冲满错误日志应仅打印 1 次，实际=%d", bufFullLogs)
	assert.Equal(t, 1, closeLogs, "同 session 强制关闭协程应仅执行 1 次，实际=%d", closeLogs)
}
