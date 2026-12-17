//go:build !windows

package localfs

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

// H4/#8: FIFO 不能阻塞 os.Open；Copy 必须在打开前按类型拒绝并报错。
func TestCopyRejectsFIFO(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Skipf("mkfifo not supported: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- Copy(fifo, filepath.Join(dir, "out")) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO 源必须报错")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Copy 在 FIFO 上阻塞（必须在打开前按文件类型拒绝）")
	}
}

func TestCopyRejectsNestedFIFO(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "tree")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(src, "fifo"), 0o600); err != nil {
		t.Skipf("mkfifo not supported: %v", err)
	}
	err := Copy(src, filepath.Join(dir, "out"))
	if err == nil {
		t.Fatal("目录树里的 FIFO 必须报错，不能静默跳过或阻塞")
	}
}

// 目录环守卫本身：同一身份重复出现必须被识别（bind mount/junction 环的底层判据）。
func TestDirIdentityGuardDetectsDuplicates(t *testing.T) {
	d1, d2 := t.TempDir(), t.TempDir()
	s1, err := os.Stat(d1)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := os.Stat(d2)
	if err != nil {
		t.Fatal(err)
	}
	g := &dirIdentityGuard{}
	if g.contains(s1) {
		t.Fatal("空守卫不应命中")
	}
	g.add(s1)
	if !g.contains(s1) {
		t.Fatal("同一目录身份重复出现必须命中")
	}
	if g.contains(s2) {
		t.Fatal("不同目录不应误判为重复")
	}
	_ = errors.Is
}
