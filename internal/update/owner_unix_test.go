//go:build !windows

package update

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestAcquireBlocksWhileScriptPIDAlive(t *testing.T) {
	dir := t.TempDir()
	child := exec.Command("/bin/sh", "-c", "exec sleep 30")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	pid := child.Process.Pid
	t.Cleanup(func() {
		_ = child.Process.Kill()
		_, _ = child.Process.Wait()
	})
	writeTestOwner(t, dir, ownerRecord{State: ownerStateScript, PID: pid, Deadline: time.Now().Add(time.Minute)})
	if _, err := Acquire(dir); err == nil {
		t.Fatal("升级脚本 PID 仍存活且未超时，新 Acquire 必须冲突")
	}
	// 脚本退出后记录失效：新 Acquire 清理 owner 并成功。
	_ = child.Process.Kill()
	_, _ = child.Process.Wait()
	rel, err := Acquire(dir)
	if err != nil {
		t.Fatalf("脚本死亡后应能重新加锁: %v", err)
	}
	defer rel()
	if _, err := os.Stat(ownerPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("死亡脚本的 owner 记录应被清理: %v", err)
	}
}

func TestAcquireCleansDeadScriptPID(t *testing.T) {
	dir := t.TempDir()
	dead := exitedChild(t)
	writeTestOwner(t, dir, ownerRecord{State: ownerStateScript, PID: dead, Deadline: time.Now().Add(time.Minute)})
	rel, err := Acquire(dir)
	if err != nil {
		t.Fatalf("已死脚本 PID 的 owner 记录不得阻挡升级: %v", err)
	}
	defer rel()
}

// 主进程在 handoff 阶段崩溃（records handoff + PID 已死）时，新 Acquire 必须清理并成功。
func TestAcquireCleansDeadHandoffPID(t *testing.T) {
	dir := t.TempDir()
	dead := exitedChild(t)
	writeTestOwner(t, dir, ownerRecord{State: ownerStateHandoff, PID: dead, Deadline: time.Now().Add(time.Minute)})
	rel, err := Acquire(dir)
	if err != nil {
		t.Fatalf("已死 handoff PID 的 owner 记录不得阻挡升级: %v", err)
	}
	defer rel()
}

func TestStartDetachedReturnsLivePID(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "sleeper.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexec sleep 30\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	pid, err := StartDetached("linux", script, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if pid <= 0 {
		t.Fatalf("StartDetached 必须返回脚本 PID, got %d", pid)
	}
	t.Cleanup(func() { _ = killPID(pid) })
	waitCond(t, func() bool { return processAlive(pid) }, 2*time.Second)
}
