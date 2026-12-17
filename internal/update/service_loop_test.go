package update

import (
	"context"
	"net/http"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func currentGen(t *testing.T, svc *Service) *loopGeneration {
	t.Helper()
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.gen == nil {
		t.Fatal("调度代未创建")
	}
	return svc.gen
}

func waitGenDone(t *testing.T, g *loopGeneration, timeout time.Duration) {
	t.Helper()
	select {
	case <-g.done:
	case <-time.After(timeout):
		t.Fatal("旧调度代未退出（协程泄漏）")
	}
}

func waitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatalf("等待 %s 超时", what)
	}
}

// H10 回归：Reconfigure 发生在首轮 5s 等待期间时，旧代必须立即响应取消退出，
// 新代按新配置运行（此处关闭自动检查，故不得再发任何请求）。
func TestReconfigureDuringInitialWaitStopsOldGeneration(t *testing.T) {
	var mu sync.Mutex
	cfg := Settings{Auto: true, Interval: time.Hour}
	var calls int32
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.Config = func() Settings {
			mu.Lock()
			defer mu.Unlock()
			return cfg
		}
		o.Doer = doerFunc(func(*http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			return latestOKResponse("v0.7.0"), nil
		})
	})
	// 首延迟设得远大于 Reconfigure 的调度窗口，确保取消发生在等待期间。
	svc.firstDelay = 2 * time.Second
	svc.Init(context.Background())
	defer svc.Shutdown()
	old := currentGen(t, svc)

	mu.Lock()
	cfg.Auto = false
	mu.Unlock()
	svc.Reconfigure()
	waitGenDone(t, old, time.Second)
	// 观察一段时间，确认旧代没有任何泄漏请求。
	time.Sleep(150 * time.Millisecond)
	if n := atomic.LoadInt32(&calls); n != 0 {
		t.Fatalf("旧代已被取消却仍发出 %d 次检查请求", n)
	}
	if got := svc.Info().State; got == StateChecking {
		t.Fatalf("状态不得停在 checking, got %s", got)
	}
}

// H10 核心回归：Reconfigure 发生在 autoCheck 在飞期间。旧实现中旧 loop 在检查
// 返回后重读 currentStop 拿到新 stopCh，于是带着旧 ticker 永久泄漏并重复请求；
// 新实现要求：在飞检查被代 ctx 取消、不落误导性 check-failed/checking、旧代退出、
// 后续无任何重复请求。
func TestReconfigureDuringAutoCheckCancelsOldGeneration(t *testing.T) {
	var mu sync.Mutex
	cfg := Settings{Auto: true, Interval: 40 * time.Millisecond}
	entered := make(chan struct{})
	var enteredOnce sync.Once
	var calls int32
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.Config = func() Settings {
			mu.Lock()
			defer mu.Unlock()
			return cfg
		}
		o.Doer = doerFunc(func(r *http.Request) (*http.Response, error) {
			n := atomic.AddInt32(&calls, 1)
			if n == 1 {
				enteredOnce.Do(func() { close(entered) })
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			return latestOKResponse("v0.7.0"), nil
		})
	})
	svc.firstDelay = 0
	svc.Init(context.Background())
	defer svc.Shutdown()
	waitSignal(t, entered, "首个自动检查请求")
	old := currentGen(t, svc)

	mu.Lock()
	cfg.Auto = false
	mu.Unlock()
	svc.Reconfigure()
	waitGenDone(t, old, time.Second)
	waitCond(t, func() bool { return svc.Info().State != StateChecking }, time.Second)
	time.Sleep(250 * time.Millisecond)
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("旧代泄漏：取消后仍发出额外请求，calls=%d（应保持 1）", n)
	}
	info := svc.Info()
	if info.State == StateCheckFailed {
		t.Fatalf("代取消不得写成 check-failed: state=%s error=%q", info.State, info.Error)
	}
	if info.State == StateChecking {
		t.Fatalf("代取消后不得把状态留在 checking")
	}
}

// H10 回归：Reconfigure 发生在 ticker 等待期间时旧代必须退出，且新间隔生效。
func TestReconfigureDuringTickerWaitAppliesNewInterval(t *testing.T) {
	var mu sync.Mutex
	cfg := Settings{Auto: true, Interval: 5 * time.Second}
	var calls int32
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.Config = func() Settings {
			mu.Lock()
			defer mu.Unlock()
			return cfg
		}
		o.Doer = doerFunc(func(*http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			return latestOKResponse("v0.7.0"), nil
		})
	})
	svc.firstDelay = 0
	svc.Init(context.Background())
	defer svc.Shutdown()
	waitCond(t, func() bool { return atomic.LoadInt32(&calls) >= 1 }, 2*time.Second)
	old := currentGen(t, svc)

	mu.Lock()
	cfg.Interval = 40 * time.Millisecond
	mu.Unlock()
	svc.Reconfigure()
	waitGenDone(t, old, time.Second)
	// 新代立即首查一次，随后按 40ms 间隔轮询；旧 5s 间隔必须被替换。
	waitCond(t, func() bool { return atomic.LoadInt32(&calls) >= 3 }, 3*time.Second)

	// 停掉当前代后再观察一段时间：不得再有旧代重复请求。
	newGen := currentGen(t, svc)
	mu.Lock()
	cfg.Auto = false
	mu.Unlock()
	svc.Reconfigure()
	waitGenDone(t, newGen, time.Second)
	before := atomic.LoadInt32(&calls)
	time.Sleep(200 * time.Millisecond)
	if after := atomic.LoadInt32(&calls); after != before {
		t.Fatalf("停止后仍有请求（旧代未退出）: %d -> %d", before, after)
	}
}

// Shutdown 取消在飞检查时：同样不得写 check-failed/checking，且旧代退出。
func TestShutdownCancelsInFlightAutoCheck(t *testing.T) {
	entered := make(chan struct{})
	var enteredOnce sync.Once
	var calls int32
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.Config = func() Settings { return Settings{Auto: true, Interval: time.Hour} }
		o.Doer = doerFunc(func(r *http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			enteredOnce.Do(func() { close(entered) })
			<-r.Context().Done()
			return nil, r.Context().Err()
		})
	})
	svc.firstDelay = 0
	svc.Init(context.Background())
	waitSignal(t, entered, "首个自动检查请求")
	old := currentGen(t, svc)
	svc.Shutdown()
	waitGenDone(t, old, time.Second)
	waitCond(t, func() bool { return svc.Info().State != StateChecking }, time.Second)
	info := svc.Info()
	if info.State == StateCheckFailed {
		t.Fatalf("Shutdown 取消失败检查不得落 check-failed: %q", info.Error)
	}
	if n := atomic.LoadInt32(&calls); n != 1 {
		t.Fatalf("Shutdown 后不得再发检查请求, calls=%d", n)
	}
}
