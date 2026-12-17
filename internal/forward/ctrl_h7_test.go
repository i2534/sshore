package forward

import (
	"errors"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sshore/internal/osutil"
)

// spawnAlive 不依赖 *testing.T 的存活进程（供并发 startFunc 使用，避免在
// 非测试 goroutine 里调 t.Fatalf）。
func spawnAlive() (*osutil.Process, error) {
	// 用 exec 让 sh 直接替换成 sleep：否则 dash 可能先 fork 子进程，Stop 杀掉
	// sh 后 sleep 仍持有继承的 stdout/stderr 管道，p.Wait() 会等到 sleep 结束，
	// 在 -race/慢调度下表现为「Stop 后 3 秒未回收」的假失败。
	name, args := "sh", []string{"-c", "exec sleep 30"}
	if runtime.GOOS == "windows" {
		name, args = "ping", []string{"-n", "31", "127.0.0.1"}
	}
	return osutil.NewSpawner().Start(name, args, nil)
}

// H7 回归：并发 Start 同一隧道只允许一个成功；检查+占位若不在首个临界区完成，
// 多个 Start 都会通过检查并互相覆盖 entry，造成前者的 ssh 进程成为不可 Stop 的孤儿。
func TestStartConcurrentOnlyOneWins(t *testing.T) {
	var spawns int32
	var procsMu sync.Mutex
	var procs []*osutil.Process
	ctrl := NewCtrl(&fakeSpawner{startFunc: func(name string, args ...string) (*osutil.Process, error) {
		atomic.AddInt32(&spawns, 1)
		p, err := spawnAlive()
		if err != nil {
			return nil, err
		}
		procsMu.Lock()
		procs = append(procs, p)
		procsMu.Unlock()
		return p, nil
	}}, func(Event) {}, nil)

	tr := base()
	tr.ID = "race1"
	tr.ListenPort = freePort(t)

	const n = 8
	var wg sync.WaitGroup
	var okCount int32
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := ctrl.Start(tr); err == nil {
				atomic.AddInt32(&okCount, 1)
			}
		}()
	}
	close(start)
	wg.Wait()

	if got := atomic.LoadInt32(&okCount); got != 1 {
		t.Fatalf("并发 Start 必须恰好一个成功，got %d", got)
	}
	if got := atomic.LoadInt32(&spawns); got != 1 {
		t.Fatalf("并发 Start 只应 spawn 一次，got %d", got)
	}
	if got := ctrl.State(tr.ID); got != StateConnected {
		t.Fatalf("state = %s, want connected", got)
	}
	// map 里保存的 entry 必须指向唯一存活进程；Stop 必须能杀掉它（不是孤儿）。
	procsMu.Lock()
	p := procs[0]
	procsMu.Unlock()
	if err := ctrl.Stop(tr.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	done := make(chan struct{})
	go func() { p.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Stop 未能杀掉唯一被占位的进程（可能被并发 Start 覆盖成孤儿）")
	}
}

// H7 回归：首个 Start 的 spawn 尚未返回（connecting 占位）时再次 Start 必须被拒，
// 且不得覆盖 entry 或遗留孤儿进程。
func TestStartSecondDuringSlowSpawnRejected(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	var spawns int32
	ctrl := NewCtrl(&fakeSpawner{startFunc: func(name string, args ...string) (*osutil.Process, error) {
		atomic.AddInt32(&spawns, 1)
		close(entered)
		<-release
		return spawnAlive()
	}}, func(Event) {}, nil)

	tr := base()
	tr.ID = "slow1"
	tr.ListenPort = freePort(t)

	errCh := make(chan error, 1)
	go func() { errCh <- ctrl.Start(tr) }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("first Start 未进入 spawn")
	}
	if err := ctrl.Start(tr); err == nil {
		t.Fatal("connecting 占位期间重复 Start 必须被拒")
	}
	if got := ctrl.State(tr.ID); got != StateConnecting {
		t.Fatalf("重复 Start 不得覆盖已有 entry，state = %s", got)
	}
	close(release)
	select {
	case err := <-errCh:
		if err != nil {
			t.Fatalf("first start: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("first Start 未返回")
	}
	if got := atomic.LoadInt32(&spawns); got != 1 {
		t.Fatalf("重复 Start 不得触发第二次 spawn，got %d", got)
	}
	if got := ctrl.State(tr.ID); got != StateConnected {
		t.Fatalf("state = %s, want connected", got)
	}
	// 取 entry 进程并 Stop，验证确实可被杀（无孤儿）。
	ctrl.mu.Lock()
	entry := ctrl.procs[tr.ID]
	ctrl.mu.Unlock()
	entry.mu.Lock()
	p := entry.proc
	entry.mu.Unlock()
	if err := ctrl.Stop(tr.ID); err != nil {
		t.Fatal(err)
	}
	if p == nil {
		t.Fatal("entry 缺少进程句柄")
	}
	done := make(chan struct{})
	go func() { p.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("进程无法被 Stop 回收")
	}
}

// H7 回归：spawn 失败时若 entry 已被外部替换，错误路径不得覆盖新 entry。
func TestStartSpawnFailureDoesNotOverwriteReplacedEntry(t *testing.T) {
	replacement := &process{state: StateError}
	var ctrl *Ctrl
	ctrl = NewCtrl(&fakeSpawner{startFunc: func(name string, args ...string) (*osutil.Process, error) {
		ctrl.mu.Lock()
		ctrl.procs["f1"] = replacement
		ctrl.mu.Unlock()
		return nil, errors.New("spawn boom")
	}}, func(Event) {}, nil)

	tr := base()
	tr.ID = "f1"
	tr.ListenPort = freePort(t)
	if err := ctrl.Start(tr); err == nil {
		t.Fatal("spawn 失败必须返回错误")
	}
	ctrl.mu.Lock()
	cur := ctrl.procs["f1"]
	ctrl.mu.Unlock()
	if cur != replacement {
		t.Fatal("失败路径覆盖了已被替换的 entry")
	}
}

// H7 回归：已有存活 entry 时，带非法配置的重复 Start 必须返回错误且不覆盖 entry。
func TestStartInvalidConfigDoesNotClobberRunningEntry(t *testing.T) {
	var procsMu sync.Mutex
	var proc *osutil.Process
	ctrl := NewCtrl(&fakeSpawner{startFunc: func(name string, args ...string) (*osutil.Process, error) {
		p, err := spawnAlive()
		if err == nil {
			procsMu.Lock()
			proc = p
			procsMu.Unlock()
		}
		return p, err
	}}, func(Event) {}, nil)

	tr := base()
	tr.ID = "live1"
	tr.ListenPort = freePort(t)
	if err := ctrl.Start(tr); err != nil {
		t.Fatalf("start: %v", err)
	}
	bad := tr
	bad.Host = "-oProxyCommand=evil"
	if err := ctrl.Start(bad); err == nil {
		t.Fatal("非法配置的重复 Start 必须报错")
	}
	if got := ctrl.State(tr.ID); got != StateConnected {
		t.Fatalf("运行中的 entry 被非法 Start 覆盖，state = %s", got)
	}
	if err := ctrl.Stop(tr.ID); err != nil {
		t.Fatal(err)
	}
	procsMu.Lock()
	p := proc
	procsMu.Unlock()
	done := make(chan struct{})
	go func() { p.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("运行中的进程未能被 Stop 回收")
	}
}

// H7 回归：spawn 失败后状态为 error 且可再次 Start 恢复（占位/取消路径不残留死锁）。
func TestStartSpawnFailureThenRetrySucceeds(t *testing.T) {
	var calls int32
	ctrl := NewCtrl(&fakeSpawner{startFunc: func(name string, args ...string) (*osutil.Process, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			return nil, errors.New("boom")
		}
		return spawnAlive()
	}}, func(Event) {}, nil)

	tr := base()
	tr.ID = "retry1"
	tr.ListenPort = freePort(t)
	if err := ctrl.Start(tr); err == nil {
		t.Fatal("首次 spawn 失败必须返回错误")
	}
	if got := ctrl.State(tr.ID); got != StateError {
		t.Fatalf("失败后 state = %s, want error", got)
	}
	if err := ctrl.Start(tr); err != nil {
		t.Fatalf("失败后重试 Start 应成功: %v", err)
	}
	if got := ctrl.State(tr.ID); got != StateConnected {
		t.Fatalf("重试后 state = %s, want connected", got)
	}
	_ = ctrl.Stop(tr.ID)
}

// H7 回归：spawn 期间被 Stop 且随后 spawn 失败时，不得把 stopped 改回 error（复活语义）。
func TestStartSpawnFailureAfterStopStaysStopped(t *testing.T) {
	entered := make(chan struct{})
	release := make(chan struct{})
	ctrl := NewCtrl(&fakeSpawner{startFunc: func(name string, args ...string) (*osutil.Process, error) {
		close(entered)
		<-release
		return nil, errors.New("boom after stop")
	}}, func(Event) {}, nil)

	tr := base()
	tr.ID = "stopfail1"
	tr.ListenPort = freePort(t)
	errCh := make(chan error, 1)
	go func() { errCh <- ctrl.Start(tr) }()
	<-entered
	if err := ctrl.Stop(tr.ID); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-errCh; err == nil {
		t.Fatal("spawn 失败仍应返回错误")
	}
	if got := ctrl.State(tr.ID); got != StateStopped {
		t.Fatalf("spawn 期间已 Stop，失败后 state 必须保持 stopped，got %s", got)
	}
}
