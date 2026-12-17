package update

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// writeApplyFixture 造出 ready 状态的待安装夹具：旧二进制 + pending + sidecar。
func writeApplyFixture(t *testing.T, version string) (string, Plan) {
	t.Helper()
	dir := t.TempDir()
	exe := filepath.Join(dir, "sshore")
	if err := os.WriteFile(exe, []byte("OLD\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	plan := PlanFor("linux", exe, version, "v0.7.0", 0, DefaultWait)
	if err := os.WriteFile(plan.Pending, []byte("NEW\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	hash, err := FileSHA256(plan.Pending)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(plan.Sidecar, []byte(hash+"  "+filepath.Base(plan.Pending)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(plan.Pending)
	if err != nil {
		t.Fatal(err)
	}
	plan.Size = st.Size()
	return dir, plan
}

// H10 决策：ApplyAndRestart 成功后不提前释放 OS 排他锁（由进程退出自动释放），
// 而是在 owner 记录里写入 script 状态与脚本 PID；脚本运行期间不会放行新实例。
func TestApplySuccessKeepsLockAndWritesScriptOwner(t *testing.T) {
	dir, plan := writeApplyFixture(t, "v0.6.0")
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
		o.Launch = func(goos, path string, args, env []string) (int, error) {
			return 424242, nil
		}
	})
	t.Cleanup(func() {
		if releaseFn != nil {
			releaseFn()
		}
		_ = os.Remove(ownerPath(dir))
	})
	svc.mu.Lock()
	svc.info.State = StateReady
	svc.info.ReadyPath = plan.Pending
	svc.pending = plan
	svc.mu.Unlock()

	if err := svc.ApplyAndRestart(context.Background()); err != nil {
		t.Fatalf("ApplyAndRestart: %v", err)
	}
	if got := svc.Info().State; got != StateApplying {
		t.Fatalf("state = %s, want applying", got)
	}
	if n := atomic.LoadInt32(&releaseCalls); n != 0 {
		t.Fatalf("成功路径不得提前释放 OS 锁，release 被调用 %d 次", n)
	}
	rec, err := readOwner(dir)
	if err != nil {
		t.Fatalf("owner 记录应存在且可读: %v", err)
	}
	if rec.State != ownerStateScript || rec.PID != 424242 {
		t.Fatalf("owner 记录不符: %+v", rec)
	}
	if !rec.Deadline.After(time.Now()) {
		t.Fatalf("owner deadline 应在未来: %v", rec.Deadline)
	}
	if _, err := os.Stat(plan.Pending); err != nil {
		t.Fatalf("主进程不得消费 pending（由脚本替换）: %v", err)
	}
	// OS 锁仍被主进程持有：同目录新 Acquire 必须失败。
	if _, err := Acquire(dir); err == nil {
		t.Fatal("Apply 成功后 OS 锁必须仍被持有，直到进程退出")
	}
}

// 失败路径（启动脚本失败）：必须清 owner、释放 OS 锁并返回错误，且 pending 保留。
func TestApplyLaunchFailureReleasesLockAndClearsOwner(t *testing.T) {
	dir, plan := writeApplyFixture(t, "v0.6.0")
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
			return 0, errors.New("spawn script failed")
		}
	})
	svc.mu.Lock()
	svc.info.State = StateReady
	svc.info.ReadyPath = plan.Pending
	svc.pending = plan
	svc.mu.Unlock()

	if err := svc.ApplyAndRestart(context.Background()); err == nil {
		t.Fatal("启动脚本失败必须返回错误")
	}
	if got := svc.Info().State; got != StateIOFailed {
		t.Fatalf("state = %s, want io-failed", got)
	}
	if n := atomic.LoadInt32(&releaseCalls); n != 1 {
		t.Fatalf("失败路径必须释放一次 OS 锁, release 次数=%d", n)
	}
	if _, err := os.Stat(ownerPath(dir)); !os.IsNotExist(err) {
		t.Fatalf("失败路径必须清理 owner 记录: %v", err)
	}
	if _, err := os.Stat(plan.Pending); err != nil {
		t.Fatalf("失败路径不得删除 pending: %v", err)
	}
	rel, err := Acquire(dir)
	if err != nil {
		t.Fatalf("失败路径释放锁后应可重新 Acquire: %v", err)
	}
	rel()
}

// Acquire 因 owner 冲突失败时，Apply 不得启动脚本、必须落 io-failed 且保留 pending。
func TestApplyOwnerConflictDoesNotLaunch(t *testing.T) {
	dir, plan := writeApplyFixture(t, "v0.6.0")
	writeTestOwner(t, dir, ownerRecord{State: ownerStateScript, PID: os.Getpid(), Deadline: time.Now().Add(time.Minute)})
	launched := false
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.ExePath = plan.Target
		o.Acquire = Acquire
		o.Launch = func(string, string, []string, []string) (int, error) {
			launched = true
			return 4242, nil
		}
	})
	svc.mu.Lock()
	svc.info.State = StateReady
	svc.info.ReadyPath = plan.Pending
	svc.pending = plan
	svc.mu.Unlock()

	err := svc.ApplyAndRestart(context.Background())
	if err == nil {
		t.Fatal("owner 交接进行中时 Apply 必须失败")
	}
	if launched {
		t.Fatal("owner 冲突时不得启动升级脚本")
	}
	info := svc.Info()
	if info.State != StateIOFailed || !errors.Is(err, ErrLocked) {
		t.Fatalf("应落 io-failed + ErrLocked, state=%s err=%v", info.State, err)
	}
	if _, err := os.Stat(plan.Pending); err != nil {
		t.Fatalf("owner 冲突失败不得删 pending: %v", err)
	}
}
