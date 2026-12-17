//go:build windows

package sftp

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Windows 上目录 junction（IO_REPARSE_TAG_MOUNT_POINT）不是 ModeSymlink；
// scanLocalTree/PutTree 必须把它当目录链接跳过、不递归（PutTree 不跟随）。
func TestScanLocalTreeSkipsWindowsJunction(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "real"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "real", "keep.txt"), []byte("KEEK"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("SECRET"), 0o600); err != nil {
		t.Fatal(err)
	}
	junc := filepath.Join(root, "junc")
	if err := exec.Command("cmd", "/c", "mklink", "/J", junc, outside).Run(); err != nil {
		t.Skipf("无法创建 junction: %v", err)
	}
	files, subdirs, _, degraded, err := scanLocalTree(context.Background(), root, time.Now())
	if err != nil || degraded {
		t.Fatalf("scanLocalTree err=%v degraded=%v", err, degraded)
	}
	for _, f := range files {
		if strings.Contains(f.rel, "junc") || strings.Contains(f.rel, "secret.txt") {
			t.Fatalf("junction 目标子树不得被枚举: %v", files)
		}
	}
	for _, d := range subdirs {
		if strings.Contains(d, "junc") {
			t.Fatalf("junction 不得作为子目录: %v", subdirs)
		}
	}
	if len(files) != 1 || files[0].rel != "real/keep.txt" {
		t.Fatalf("只应枚举真实文件，got %v", files)
	}
}
