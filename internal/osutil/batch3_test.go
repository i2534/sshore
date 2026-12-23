package osutil

import (
	"context"
	"runtime"
	"testing"
	"time"
)

// M17：NewCtxRunner 设置 WaitDelay 后，ctx 取消杀直接子进程、孙进程仍持有
// stdout 管道时，Run 必须在 WaitDelay 后返回而非永久阻塞。
func TestNewCtxRunnerWaitDelayUnblocksOnGrandchildPipe(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("sh/sleep 仅 Unix")
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = NewCtxRunner()(ctx, "sh", "-c", "sleep 30 & wait")
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()
	select {
	case <-done:
		// WaitDelay（1s）后应返回；若无 WaitDelay 会阻塞到 sleep 30 结束。
	case <-time.After(10 * time.Second):
		t.Fatal("NewCtxRunner 在 ctx 取消后未返回（WaitDelay 未生效）")
	}
}
