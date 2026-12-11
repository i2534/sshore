package sftp

import (
	"os"
	"path/filepath"
	"testing"
)

// 单文件规则契约：ListMany 对**文件路径**必须返回文件自身的单条元信息。
// OPENDIR 对文件必败（ENOTDIR），旧实现把失败当「缺席」continue ⇒ 单文件同步规则
// 永远误判「远端源文件缺失」（2026-12-11 用户真机报告）。修复 = ReadDir 失败回退 Stat。
func TestListManySingleFilePath(t *testing.T) {
	root := t.TempDir()
	src := filepath.Join(root, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	const content = "single-file-payload"
	fpLocal := filepath.Join(src, "a.txt")
	if err := os.WriteFile(fpLocal, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	g := backendForTestServer(t, root)

	// 远端路径用**相对测试服务器工作目录**的 POSIX 斜杠形式（既有绿用例同约定）：
	// 内存服务端在 Windows 上会把绝对路径（C:/…）当 POSIX 拼到工作目录后变成非法形态
	// （见 TestGoBackendHome 注释）；绝对路径语义由真 sshd e2e 与真机验收覆盖。
	fp := "src/a.txt"
	res, err := g.ListMany("h", "", []string{fp})
	if err != nil {
		t.Fatal(err)
	}
	items, ok := res[fp]
	if !ok || len(items) != 1 {
		t.Fatalf("文件路径必须返回单条条目（单文件同步契约）: ok=%v items=%+v", ok, items)
	}
	it := items[0]
	if it.Name != "a.txt" || it.Size != int64(len(content)) || it.IsDir {
		t.Fatalf("文件元信息错误: %+v", it)
	}
	if it.ModTime == "" {
		t.Fatalf("mtime 不得为空: %+v", it)
	}

	// 真缺失路径仍缺席（不得把 Stat 回退变成「什么都返回」）。
	missing := "src/nope.txt"
	res2, err := g.ListMany("h", "", []string{missing})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := res2[missing]; ok {
		t.Fatal("不存在的路径必须保持缺席")
	}

	// 目录语义回归守卫：ReadDir 成功路径逐字不变。
	srcRemote := "src"
	res3, err := g.ListMany("h", "", []string{srcRemote})
	if err != nil {
		t.Fatal(err)
	}
	if len(res3[srcRemote]) != 1 || res3[srcRemote][0].Name != "a.txt" {
		t.Fatalf("目录列表回归: %+v", res3[srcRemote])
	}
}
