//go:build !windows

package update

import (
	"context"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"
)

// 启动脚本成功后若写 script owner 记录失败：必须杀掉已启动脚本、清 owner、
// 释放锁并返回错误（H10 失败路径）。用「启动时把 owner 路径替换成目录」制造失败。
func TestApplyScriptOwnerWriteFailureKillsScriptAndReleasesLock(t *testing.T) {
	dir, plan := writeApplyFixture(t, "v0.6.0")
	sleeper := exec.Command("/bin/sh", "-c", "exec sleep 30")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	sleeperPID := sleeper.Process.Pid
	waitDone := make(chan struct{})
	go func() {
		_, _ = sleeper.Process.Wait()
		close(waitDone)
	}()
	t.Cleanup(func() {
		_ = sleeper.Process.Kill()
		<-waitDone
		_ = os.RemoveAll(ownerPath(dir))
	})
	var releaseCalls int32
	var releaseFn func()
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.ExePath = plan.Target
		o.Acquire = func(d string) (func(), error) {
			rel, err := Acquire(d)
			if err != nil {
				return nil, err
			}
			releaseFn = func() {
				atomic.AddInt32(&releaseCalls, 1)
				rel()
			}
			return releaseFn, nil
		}
		o.Launch = func(string, string, []string, []string) (int, error) {
			// 模拟「handoff 已写成功、启动后 owner 路径变为不可 rename 的目录」。
			_ = os.Remove(ownerPath(dir))
			if err := os.Mkdir(ownerPath(dir), 0o755); err != nil {
				return 0, err
			}
			return sleeperPID, nil
		}
	})
	svc.mu.Lock()
	svc.info.State = StateReady
	svc.info.ReadyPath = plan.Pending
	svc.pending = plan
	svc.mu.Unlock()

	if err := svc.ApplyAndRestart(context.Background()); err == nil {
		t.Fatal("写 script owner 失败必须返回错误")
	}
	if got := svc.Info().State; got != StateIOFailed {
		t.Fatalf("state = %s, want io-failed", got)
	}
	if n := atomic.LoadInt32(&releaseCalls); n != 1 {
		t.Fatalf("失败路径必须释放一次 OS 锁, release 次数=%d", n)
	}
	// 脚本进程必须被终止（Wait 回收后 kill(0) 才不再把它当存活；僵尸态由 Wait 收尾）。
	select {
	case <-waitDone:
	case <-time.After(3 * time.Second):
		t.Fatal("失败路径未杀掉已启动的升级脚本")
	}
	if processAlive(sleeperPID) {
		t.Fatal("升级脚本进程仍存活")
	}
	// 锁已释放：可重新 Acquire（先确认 owner 目录已被 clearOwner 删除）。
	if _, err := os.Stat(ownerPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("失败路径必须清理 owner: %v", err)
	}
	rel, err := Acquire(dir)
	if err != nil {
		t.Fatalf("失败路径释放锁后应可重新 Acquire: %v", err)
	}
	rel()
}
