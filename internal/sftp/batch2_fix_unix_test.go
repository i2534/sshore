//go:build !windows

package sftp

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// M4：Put 拒绝本地 FIFO（在 AcquireTransfer 之前）。
func TestBatch2PutRejectsLocalFIFO(t *testing.T) {
	g := NewGoBackend(nil, nil)
	dialed := false
	g.pool.dial = func(host, user string) (*Session, error) {
		dialed = true
		return nil, errors.New("不应拨号")
	}
	fifo := filepath.Join(t.TempDir(), "fifo")
	if err := syscall.Mkfifo(fifo, 0600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	if err := g.Put(TransferRequest{ID: "x2", Host: "h", Remote: "dst", Local: fifo, Atomic: true}, nil); err == nil {
		t.Fatal("FIFO 源应被拒绝")
	}
	if dialed {
		t.Fatal("非普通文件应在 AcquireTransfer 之前拒绝")
	}
}

// M4：scanTree/GetTree 跳过远端 FIFO，正常文件照常传输。
func TestBatch2GetTreeSkipsRemoteFIFO(t *testing.T) {
	remoteRoot, localDir := t.TempDir(), t.TempDir()
	writeRemote(t, remoteRoot, "ok.txt", []byte("hello"))
	if err := syscall.Mkfifo(filepath.Join(remoteRoot, "pipe"), 0600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	g := backendForTestServer(t, remoteRoot)
	if err := g.GetTree(TransferRequest{ID: "fifo-tree", Host: "h", Remote: ".", Local: localDir, Atomic: true}, nil); err != nil {
		t.Fatalf("GetTree 应跳过 FIFO 成功: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(localDir, "ok.txt")); err != nil || string(b) != "hello" {
		t.Fatalf("正常文件应传输: err=%v content=%q", err, b)
	}
	if _, err := os.Stat(filepath.Join(localDir, "pipe")); !os.IsNotExist(err) {
		t.Fatalf("FIFO 不应出现在本地: %v", err)
	}
}
