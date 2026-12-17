package sftp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// M3：启动恢复探测不得点亮粘性 Connected，也不得把探测会话泄漏在 pool.all 里。
func TestRecoverSwapsProbeDoesNotMarkConnectedOrLeakSession(t *testing.T) {
	root, jdir := t.TempDir(), t.TempDir()
	writeRemote(t, root, "w1.bak", []byte("OLD"))
	writeSwapEntry(t, jdir, swapEntry{Host: "h", User: "u", Target: "w1.txt", Bak: "w1.bak", Part: "w1.part"})
	g := backendForTestServer(t, root)
	g.SetJournalDir(jdir)
	if g.Connected("h") {
		t.Fatal("测试前置：尚未连接时 Connected 必须 false")
	}
	n, err := g.RecoverSwaps()
	if err != nil || n != 1 {
		t.Fatalf("RecoverSwaps 应恢复 1 条: n=%d err=%v", n, err)
	}
	if g.Connected("h") {
		t.Fatal("启动恢复探测不得把主机误点亮成粘性 Connected")
	}
	g.pool.mu.Lock()
	all, idle := len(g.pool.all), len(g.pool.idle)
	g.pool.mu.Unlock()
	if all != 0 || idle != 0 {
		t.Fatalf("恢复探测会话必须从池中彻底清理（all=%d idle=%d）", all, idle)
	}
	if b, rerr := os.ReadFile(filepath.Join(root, "w1.txt")); rerr != nil || string(b) != "OLD" {
		t.Fatalf("W1 仍必须被正确回滚: err=%v content=%q", rerr, b)
	}
}

// M3：正常退出路径下 CloseAll 的 CleanupParts 应复用已有 idle 会话，不重新拨号。
func TestCloseAllCleanupPartsReusesIdleSession(t *testing.T) {
	root := t.TempDir()
	g := backendForTestServer(t, root)
	// 先建立一条真实 idle 会话。
	s, err := g.pool.AcquireList(context.Background(), "h", "")
	if err != nil {
		t.Fatalf("AcquireList: %v", err)
	}
	g.pool.Release(s, true)

	remoteRel := "remote" + PartMarker + "reuse-abcdef"
	remotePart := writeRemote(t, root, remoteRel, []byte("half"))
	g.recordPart("h", "", "m3-reuse", "", remoteRel)

	dialCalls := 0
	g.pool.dial = func(host, user string) (*Session, error) {
		dialCalls++
		return nil, errors.New("cleanup must reuse idle, not dial")
	}
	g.CloseAll()
	if dialCalls != 0 {
		t.Fatalf("CloseAll 清理应复用 idle 会话，不得重新拨号（dials=%d）", dialCalls)
	}
	if _, serr := os.Stat(remotePart); !os.IsNotExist(serr) {
		t.Fatalf("已知远端 .part 必须被删除: stat err=%v", serr)
	}
	g.pool.mu.Lock()
	all, idle := len(g.pool.all), len(g.pool.idle)
	g.pool.mu.Unlock()
	if all != 0 || idle != 0 {
		t.Fatalf("CloseAll 后池必须清空（all=%d idle=%d）", all, idle)
	}
}

// M3：没有 idle 可复用时，退出清理对不可达主机的拨号必须有短超时上界，不能阻塞退出；
// 本地 .part 清理仍要完成。
func TestCloseAllCleanupPartsDialTimeoutIsBounded(t *testing.T) {
	orig := cleanupDialTimeout
	cleanupDialTimeout = 40 * time.Millisecond
	t.Cleanup(func() { cleanupDialTimeout = orig })

	g := NewGoBackend(nil, nil)
	unblock := make(chan struct{})
	dialReturned := make(chan struct{})
	g.pool.dial = func(host, user string) (*Session, error) {
		<-unblock
		close(dialReturned)
		return nil, errors.New("unreachable")
	}
	t.Cleanup(func() {
		select {
		case <-unblock:
		default:
			close(unblock)
		}
	})
	localPart := filepath.Join(t.TempDir(), "local"+PartMarker+"m3-timeout")
	if err := os.WriteFile(localPart, []byte("half"), 0o600); err != nil {
		t.Fatal(err)
	}
	g.recordPart("dead-host", "", "m3-timeout", localPart, "remote"+PartMarker+"m3-timeout")

	start := time.Now()
	closed := make(chan struct{})
	go func() {
		g.CloseAll()
		close(closed)
	}()
	select {
	case <-closed:
	case <-time.After(2 * time.Second):
		t.Fatal("CloseAll 被不可达主机的清理拨号无界阻塞")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("退出清理拨号必须有短超时上界，elapsed=%v", elapsed)
	}
	if _, serr := os.Stat(localPart); !os.IsNotExist(serr) {
		t.Fatalf("拨号超时不得影响本地 .part 清理: stat err=%v", serr)
	}
	// 放行后台 dial，避免 goroutine 泄漏；它返回后不应再进入池或点亮 Connected。
	close(unblock)
	select {
	case <-dialReturned:
	case <-time.After(time.Second):
		t.Fatal("后台 dial 未被释放")
	}
	g.connMu.Lock()
	if len(g.connected) != 0 {
		t.Fatalf("退出后 connected 必须为空: %v", g.connected)
	}
	g.connMu.Unlock()
}
