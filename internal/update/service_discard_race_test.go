package update

import (
	"context"
	"errors"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// 新发现 #1：下载中丢弃必须被状态机拒绝，且不得删除文件或把状态覆盖回 available。
func TestDiscardRejectedWhileDownloading(t *testing.T) {
	dir, plan := writeApplyFixture(t, "v0.6.0")
	_ = dir
	block := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	var calls int32
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.Config = func() Settings { return Settings{} }
		o.Doer = doerFunc(func(*http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			return nil, nil
		})
	})
	svc.tempBase = t.TempDir()
	svc.beforeDownload = func() {
		once.Do(func() { close(entered) })
		<-block
	}
	svc.mu.Lock()
	svc.rel = Release{Tag: "v0.7.0", Assets: []Asset{
		{Name: "sshore-v0.7.0-linux-amd64.tar.gz", URL: "https://github.com/x/y/releases/download/v0.7.0/a.tar.gz"},
		{Name: "checksums.txt", URL: "https://github.com/x/y/releases/download/v0.7.0/checksums.txt"},
	}}
	svc.info.State = StateAvailable
	svc.info.Latest = "v0.7.0"
	svc.pending = plan
	svc.mu.Unlock()

	if err := svc.StartDownload(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitSignal(t, entered, "下载 goroutine 启动")
	if got := svc.Info().State; got != StateDownloading {
		t.Fatalf("state = %s, want downloading", got)
	}
	if err := svc.DiscardPending(); !errors.Is(err, ErrBusy) {
		t.Fatalf("downloading 中丢弃必须 ErrBusy, got %v", err)
	}
	if _, err := os.Stat(plan.Pending); err != nil {
		t.Fatalf("downloading 中丢弃不得删除 pending: %v", err)
	}
	if got := svc.Info().State; got != StateDownloading {
		t.Fatalf("丢弃被拒后状态不得被覆盖，got %s", got)
	}
	// 清理：立刻取消（cancelDL 已在持锁时建立），再放行 hook。
	if !svc.CancelDownload() {
		t.Fatal("在飞下载应可取消")
	}
	close(block)
	waitState(t, svc, StateAvailable, 2*time.Second)
	if n := atomic.LoadInt32(&calls); n != 0 {
		t.Fatalf("取消后不应发起网络请求, calls=%d", n)
	}
}

// checking 中丢弃必须被拒绝，且不得覆盖 checking 状态。
func TestDiscardRejectedWhileChecking(t *testing.T) {
	dir, plan := writeApplyFixture(t, "v0.6.0")
	_ = dir
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.Config = func() Settings { return Settings{Auto: true, Interval: time.Hour} }
		o.Doer = doerFunc(func(*http.Request) (*http.Response, error) {
			once.Do(func() { close(entered) })
			<-release
			return latestOKResponse("v0.7.0"), nil
		})
	})
	svc.pending = plan

	done := make(chan error, 1)
	go func() {
		_, err := svc.Check(context.Background(), true)
		done <- err
	}()
	waitSignal(t, entered, "检查请求在飞")
	if got := svc.Info().State; got != StateChecking {
		t.Fatalf("state = %s, want checking", got)
	}
	if err := svc.DiscardPending(); !errors.Is(err, ErrBusy) {
		t.Fatalf("checking 中丢弃必须 ErrBusy, got %v", err)
	}
	if got := svc.Info().State; got != StateChecking {
		t.Fatalf("丢弃被拒后状态不得被覆盖，got %s", got)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(plan.Pending); err != nil {
		t.Fatalf("checking 中丢弃不得删除 pending: %v", err)
	}
	waitState(t, svc, StateAvailable, 2*time.Second)
}

// applying 中丢弃必须返回 ErrBusy，且不得删除 pending / 覆盖状态。
func TestDiscardRejectedWhileApplying(t *testing.T) {
	dir, plan := writeApplyFixture(t, "v0.6.0")
	launched := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.ExePath = plan.Target
		o.Launch = func(string, string, []string, []string) (int, error) {
			once.Do(func() { close(launched) })
			<-release
			return 4242, nil
		}
	})
	svc.mu.Lock()
	svc.info.State = StateReady
	svc.info.ReadyPath = plan.Pending
	svc.pending = plan
	svc.mu.Unlock()

	done := make(chan error, 1)
	go func() { done <- svc.ApplyAndRestart(context.Background()) }()
	waitSignal(t, launched, "升级脚本启动")
	if got := svc.Info().State; got != StateApplying {
		t.Fatalf("state = %s, want applying", got)
	}
	if err := svc.DiscardPending(); !errors.Is(err, ErrBusy) {
		t.Fatalf("applying 中丢弃必须 ErrBusy, got %v", err)
	}
	if _, err := os.Stat(plan.Pending); err != nil {
		t.Fatalf("applying 中丢弃不得删除 pending: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatalf("ApplyAndRestart: %v", err)
	}
	if got := svc.Info().State; got != StateApplying {
		t.Fatalf("state = %s, want applying", got)
	}
	if _, err := os.Stat(ownerPath(dir)); err != nil {
		t.Fatalf("apply 成功后 owner 记录必须存在: %v", err)
	}
}

// Discard 与 Apply 在同一临界区串行化：Discard 删除期间 Apply 必须等待，
// 最终恰好一方成功；若 Discard 成功，Apply 不得启动脚本也不得看到半删状态。
func TestDiscardSerializesWithApply(t *testing.T) {
	dir, plan := writeApplyFixture(t, "v0.6.0")
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	launched := false
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.ExePath = plan.Target
		o.Launch = func(string, string, []string, []string) (int, error) {
			launched = true
			return 4242, nil
		}
	})
	svc.mu.Lock()
	svc.rel = Release{Tag: "v0.7.0"}
	svc.info.State = StateReady
	svc.info.Latest = "v0.7.0"
	svc.info.ReadyPath = plan.Pending
	svc.pending = plan
	svc.mu.Unlock()
	svc.discardHook = func() {
		once.Do(func() { close(entered) })
		<-release
	}

	discardDone := make(chan error, 1)
	go func() { discardDone <- svc.DiscardPending() }()
	waitSignal(t, entered, "Discard 进入临界区")
	applyDone := make(chan error, 1)
	go func() { applyDone <- svc.ApplyAndRestart(context.Background()) }()
	time.Sleep(30 * time.Millisecond)
	close(release)

	if err := <-discardDone; err != nil {
		t.Fatalf("DiscardPending: %v", err)
	}
	if err := <-applyDone; !errors.Is(err, ErrBusy) {
		t.Fatalf("Discard 已移除 pending 时 Apply 必须 ErrBusy, got %v", err)
	}
	if launched {
		t.Fatal("Discard 成功时不得启动升级脚本")
	}
	if _, err := os.Stat(plan.Pending); !os.IsNotExist(err) {
		t.Fatalf("pending 应已被删除: %v", err)
	}
	if got := svc.Info().State; got != StateAvailable {
		t.Fatalf("state = %s, want available", got)
	}
	if _, err := os.Stat(ownerPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("未进入 apply 不得写 owner 记录: %v", err)
	}
}

// available 态（无待安装语义）丢弃必须被拒绝，避免覆盖状态或误删同名残留。
func TestDiscardRejectedInAvailable(t *testing.T) {
	_, plan := writeApplyFixture(t, "v0.6.0")
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {})
	svc.mu.Lock()
	svc.rel = Release{Tag: "v0.7.0"}
	svc.info.State = StateAvailable
	svc.info.Latest = "v0.7.0"
	svc.pending = plan
	svc.mu.Unlock()

	if err := svc.DiscardPending(); !errors.Is(err, ErrBusy) {
		t.Fatalf("available 态丢弃必须 ErrBusy, got %v", err)
	}
	if _, err := os.Stat(plan.Pending); err != nil {
		t.Fatalf("被拒的丢弃不得删除 pending: %v", err)
	}
	if got := svc.Info().State; got != StateAvailable {
		t.Fatalf("state 被覆盖为 %s", got)
	}
}
