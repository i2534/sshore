package update

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeTestOwner(t *testing.T, dir string, rec ownerRecord) {
	t.Helper()
	if err := writeOwner(dir, rec); err != nil {
		t.Fatalf("写 owner 记录失败: %v", err)
	}
}

func TestAcquireBlocksOnLiveOwnerAndReleasesOSLock(t *testing.T) {
	dir := t.TempDir()
	writeTestOwner(t, dir, ownerRecord{State: ownerStateScript, PID: os.Getpid(), Deadline: time.Now().Add(time.Minute)})
	if _, err := Acquire(dir); err == nil {
		t.Fatal("owner 记录的 PID 存活且未超时，Acquire 必须冲突")
	}
	// 冲突失败路径必须把刚拿到的 OS 锁释放掉：清掉 owner 后应能立即成功。
	if err := os.Remove(ownerPath(dir)); err != nil {
		t.Fatal(err)
	}
	rel, err := Acquire(dir)
	if err != nil {
		t.Fatalf("owner 冲突失败后 OS 锁未释放: %v", err)
	}
	rel()
}

func TestAcquireCleansExpiredOwner(t *testing.T) {
	dir := t.TempDir()
	writeTestOwner(t, dir, ownerRecord{State: ownerStateScript, PID: os.Getpid(), Deadline: time.Now().Add(-time.Second)})
	rel, err := Acquire(dir)
	if err != nil {
		t.Fatalf("超时 owner 记录不得永久阻挡升级: %v", err)
	}
	defer rel()
	if _, err := os.Stat(ownerPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("超时 owner 记录应被清理: %v", err)
	}
}

// handoff 状态同样按 PID 存活 + deadline 判定：存活未超时阻挡，超时清理。
func TestAcquireHandoffOwnerBlocksThenExpires(t *testing.T) {
	dir := t.TempDir()
	writeTestOwner(t, dir, ownerRecord{State: ownerStateHandoff, PID: os.Getpid(), Deadline: time.Now().Add(time.Minute)})
	if _, err := Acquire(dir); err == nil {
		t.Fatal("handoff 记录存活且未超时时 Acquire 必须冲突")
	}
	writeTestOwner(t, dir, ownerRecord{State: ownerStateHandoff, PID: os.Getpid(), Deadline: time.Now().Add(-time.Second)})
	rel, err := Acquire(dir)
	if err != nil {
		t.Fatalf("超时 handoff 记录不得永久阻挡升级: %v", err)
	}
	defer rel()
	if _, err := os.Stat(ownerPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("超时 handoff 记录应被清理: %v", err)
	}
}

func TestAcquireCleansCorruptOwner(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(ownerPath(dir), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	rel, err := Acquire(dir)
	if err != nil {
		t.Fatalf("损坏 owner 记录不得永久死锁: %v", err)
	}
	defer rel()
	if _, err := os.Stat(ownerPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("损坏 owner 记录应被清理: %v", err)
	}
}

func TestAcquireCleansInvalidOwnerFields(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(ownerPath(dir), []byte(`{"state":"script","pid":0,"deadline":"2099-01-01T00:00:00Z"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	rel, err := Acquire(dir)
	if err != nil {
		t.Fatalf("字段非法 owner 记录不得永久死锁: %v", err)
	}
	rel()
}

func TestOwnerAndLockFilesAreSeparate(t *testing.T) {
	dir := t.TempDir()
	rel, err := Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	if ownerFileName == lockFileName {
		t.Fatal("owner 记录必须与 .sshore-update.lock 分离")
	}
	if _, err := os.Stat(filepath.Join(dir, ownerFileName)); !os.IsNotExist(err) {
		t.Fatalf("Acquire 本身不应写 owner 记录: %v", err)
	}
}
