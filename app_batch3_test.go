package main

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

// M13：trackSearch 的 cleanup 只删除自己的令牌记录，复用同 ID 的新搜索不受影响。
func TestTrackSearchCleanupOnlyOwnToken(t *testing.T) {
	a := &App{}
	_, cleanup1 := a.trackSearch("s1")
	ctx2, cleanup2 := a.trackSearch("s1") // 复用同 ID：应取消第一条并登记第二条
	cleanup1()                            // 迟到的第一条 cleanup 不得删掉第二条
	a.searchMu.Lock()
	_, ok := a.searchCancels["s1"]
	a.searchMu.Unlock()
	if !ok {
		t.Fatal("第一条 cleanup 误删了复用同 ID 的新搜索记录")
	}
	select {
	case <-ctx2.Done():
		t.Fatal("第二条搜索被第一条 cleanup 误取消")
	default:
	}
	cleanup2()
	a.searchMu.Lock()
	_, ok = a.searchCancels["s1"]
	a.searchMu.Unlock()
	if ok {
		t.Fatal("第二条 cleanup 后记录应被删除")
	}
}

// M16：大小写不敏感文件系统上仅改大小写的目录重命名应放行。
func TestRenameLocalCaseOnlyDirRename(t *testing.T) {
	if runtime.GOOS != "windows" && runtime.GOOS != "darwin" {
		t.Skip("仅大小写不敏感文件系统命中 SameFile 分支")
	}
	a := &App{}
	dir := t.TempDir()
	src := filepath.Join(dir, "MyDir")
	if err := os.MkdirAll(src, 0755); err != nil {
		t.Fatal(err)
	}
	if err := a.RenameLocal(src, filepath.Join(dir, "mydir")); err != nil {
		t.Fatalf("仅改大小写目录重命名应放行: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "mydir")); err != nil {
		t.Fatalf("重命名后目标应存在: %v", err)
	}
}
