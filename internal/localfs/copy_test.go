package localfs

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestCopyFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "sub", "b.txt")
	if err := Copy(src, dst); err != nil {
		t.Fatalf("copy: %v", err)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "hello" {
		t.Fatalf("content = %q", got)
	}
}

func TestCopyTree(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "tree")
	if err := os.MkdirAll(filepath.Join(src, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(src, "inner", "x.txt"), []byte("x"), 0o644)
	dst := filepath.Join(dir, "out")
	if err := Copy(src, dst); err != nil {
		t.Fatalf("copy tree: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "inner", "x.txt")); err != nil {
		t.Fatalf("nested file missing: %v", err)
	}
}

func TestCopySkipsSymlink(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "tree")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(src, "keep.txt"), []byte("k"), 0o644)
	if err := os.Symlink(t.TempDir(), filepath.Join(src, "link")); err != nil {
		t.Skip("symlink not supported")
	}
	dst := filepath.Join(dir, "out")
	if err := Copy(src, dst); err != nil {
		t.Fatalf("copy must not fail on symlinked dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dst, "keep.txt")); err != nil {
		t.Fatalf("regular file must be copied: %v", err)
	}
}

func TestCopyOverwritesExistingFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.txt")
	dst := filepath.Join(dir, "b.txt")
	_ = os.WriteFile(src, []byte("new"), 0o644)
	_ = os.WriteFile(dst, []byte("old"), 0o644)
	if err := Copy(src, dst); err != nil {
		t.Fatalf("copy: %v", err)
	}
	got, _ := os.ReadFile(dst)
	if string(got) != "new" {
		t.Fatalf("overwrite failed: %q", got)
	}
}

// A5: copyFile 必须透出 out.Close() 的错误 —— 写满盘/NFS 写回失败恰恰发生在
// Close 时刻，忽略它就是「假成功」。注入点 closeFileOut 仅测试用。
func TestCopyFileSurfacesCloseError(t *testing.T) {
	old := closeFileOut
	t.Cleanup(func() { closeFileOut = old })
	sentinel := errors.New("close: no space left on device")
	closeFileOut = func(f *os.File) error { return sentinel }

	dir := t.TempDir()
	src := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "b.txt")
	err := Copy(src, dst)
	if !errors.Is(err, sentinel) {
		t.Fatalf("Close 错误必须被透出: got %v", err)
	}
	if _, serr := os.Stat(dst); !os.IsNotExist(serr) {
		t.Fatalf("Close 失败时不得发布目标文件: stat err=%v", serr)
	}
	assertNoCopyTemp(t, dir)
}

// A5 + 新 #8: io.Copy 与 Close 都失败时优先返回 Copy 错误（Close 错误不得覆盖首因），
// 且既有目标保持原内容（绝不先 O_TRUNC 截断）。
func TestCopyFilePrefersCopyErrorOverCloseError(t *testing.T) {
	oldClose := closeFileOut
	t.Cleanup(func() { closeFileOut = oldClose })
	closeSentinel := errors.New("close sentinel")
	copySentinel := errors.New("copy sentinel")
	closeFileOut = func(f *os.File) error { return closeSentinel }

	orig := copyFileData
	t.Cleanup(func() { copyFileData = orig })
	copyFileData = func(dst io.Writer, src io.Reader) (int64, error) {
		return 0, copySentinel
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(src, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(dst, []byte("OLD"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := Copy(src, dst)
	if !errors.Is(err, copySentinel) {
		t.Fatalf("必须优先返回 Copy 错误: got %v", err)
	}
	if errors.Is(err, closeSentinel) {
		t.Fatalf("Close 错误不得覆盖首因: %v", err)
	}
	if b, rerr := os.ReadFile(dst); rerr != nil || string(b) != "OLD" {
		t.Fatalf("失败后既有目标必须保持原内容: err=%v content=%q", rerr, b)
	}
	assertNoCopyTemp(t, dir)
}

// 新 #8: 写到一半失败（例如磁盘满/读错误/中断）绝不截断既有目标，也不留临时文件。
func TestCopyAtomicOverwriteSurvivesMidWriteFailure(t *testing.T) {
	orig := copyFileData
	t.Cleanup(func() { copyFileData = orig })
	copySentinel := errors.New("disk full mid copy")
	copyFileData = func(dst io.Writer, src io.Reader) (int64, error) {
		// 模拟已写出一部分后失败：旧实现此时目标已被截断成半截。
		n, _ := dst.Write([]byte("PARTIAL"))
		return int64(n), copySentinel
	}

	dir := t.TempDir()
	src := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(src, []byte("NEW-CONTENT"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(dst, []byte("OLD-COMPLETE"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Copy(src, dst); !errors.Is(err, copySentinel) {
		t.Fatalf("期望 copy 错误, got %v", err)
	}
	if b, _ := os.ReadFile(dst); string(b) != "OLD-COMPLETE" {
		t.Fatalf("中途失败后既有目标必须完整保留，got %q", b)
	}
	assertNoCopyTemp(t, dir)
}

func assertNoCopyTemp(t *testing.T, dir string) {
	t.Helper()
	ents, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range ents {
		if strings.Contains(e.Name(), ".sshore-copy-") {
			t.Fatalf("失败后不得残留复制临时文件: %s", e.Name())
		}
	}
}

// H4: 顶层源路径是符号链接时必须明确报错，不能静默返回成功却什么都没复制。
func TestCopyTopLevelSymlinkErrors(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.txt")
	if err := os.WriteFile(real, []byte("X"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	dst := filepath.Join(dir, "out.txt")
	if err := Copy(link, dst); err == nil {
		t.Fatal("顶层源链接必须报错，不得静默假成功")
	}
	if _, serr := os.Stat(dst); !os.IsNotExist(serr) {
		t.Fatalf("顶层源链接报错时不得创建目标: stat err=%v", serr)
	}
}

// H4: 嵌套符号链接保持跳过，但 CopyWithReport 必须准确报告跳过项。
func TestCopyWithReportSkipsNestedSymlinks(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "tree")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "keep.txt"), []byte("K"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dir, "outside.txt")
	_ = os.WriteFile(outside, []byte("O"), 0o644)
	if err := os.Symlink(outside, filepath.Join(src, "filelink")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if err := os.Symlink(filepath.Join(dir, "outdir"), filepath.Join(src, "dirlink")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	dst := filepath.Join(dir, "out")
	rep, err := CopyWithReport(src, dst)
	if err != nil {
		t.Fatalf("CopyWithReport: %v", err)
	}
	if rep.FilesCopied != 1 {
		t.Fatalf("FilesCopied = %d, want 1", rep.FilesCopied)
	}
	if len(rep.SkippedSymlinks) != 2 {
		t.Fatalf("必须准确报告 2 个跳过的嵌套链接，got %v", rep.SkippedSymlinks)
	}
	// 报告记录的是解析后的真实源树路径（Windows 下 TempDir 可能是短路径或与
	// GetFinalPathNameByHandle 返回的大小写/展开形式不同），比较前先解析同一基准。
	srcReal, rerr := ResolveRealPath(src)
	if rerr != nil {
		t.Fatalf("ResolveRealPath(src): %v", rerr)
	}
	for _, p := range rep.SkippedSymlinks {
		rel, rerr := filepath.Rel(srcReal, p)
		isInside := rerr == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
		if !isInside {
			t.Fatalf("SkippedSymlinks 应记录源树内真实路径，got %q", p)
		}
	}
	if _, serr := os.Stat(filepath.Join(dst, "filelink")); !os.IsNotExist(serr) {
		t.Fatal("嵌套文件链接不得被复制")
	}
}

// H4: 目标根以下已存在的链接分量必须拒绝跟随；链接目标不能被写入。
func TestCopyRejectsTourSymlinkBelowTargetRoot(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(src, "sub", "evil.txt"), []byte("EVIL"), 0o644)
	outside := filepath.Join(dir, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "dst")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dst, "sub")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if err := Copy(src, dst); err == nil {
		t.Fatal("目标根以下存在链接分量时必须拒绝")
	}
	if _, serr := os.Stat(filepath.Join(outside, "evil.txt")); !os.IsNotExist(serr) {
		t.Fatalf("不得沿目标链接写出到根目录之外: stat err=%v", serr)
	}
}

// H4: 目标文件已存在且是符号链接时拒绝覆盖（不跟随链接覆盖其目标）。
func TestCopyRejectsExistingTargetFileSymlink(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src.txt")
	_ = os.WriteFile(src, []byte("NEW"), 0o644)
	outside := filepath.Join(dir, "outside.txt")
	_ = os.WriteFile(outside, []byte("SECRET"), 0o644)
	dst := filepath.Join(dir, "dst.txt")
	if err := os.Symlink(outside, dst); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if err := Copy(src, dst); err == nil {
		t.Fatal("目标为符号链接时必须拒绝")
	}
	if b, _ := os.ReadFile(outside); string(b) != "SECRET" {
		t.Fatalf("链接目标不得被覆盖: %q", b)
	}
}

// H4: 目标经符号链接指向源自身/源内部时必须拒绝（自我递归场景，绝不建目录/写文件）。
func TestCopyRejectsSelfSubtreeViaSymlink(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(filepath.Join(src, "keep.txt"), []byte("K"), 0o644)
	out := filepath.Join(dir, "out")
	if err := os.MkdirAll(out, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(out, "link")
	if err := os.Symlink(src, link); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	err := Copy(src, link)
	if err == nil {
		t.Fatal("dst 经链接指向源自身时必须拒绝")
	}
	if !errors.Is(err, ErrCopyIntoSubtree) {
		t.Fatalf("应返回 ErrCopyIntoSubtree，got %v", err)
	}
	ents, _ := os.ReadDir(src)
	if len(ents) != 1 || ents[0].Name() != "keep.txt" {
		t.Fatalf("拒绝后源树不得被改动: %v", ents)
	}
}

// H4: 直接复制到源子树内必须拒绝。
func TestCopyRejectsDirectSubtree(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Copy(src, filepath.Join(src, "sub", "copy")); !errors.Is(err, ErrCopyIntoSubtree) {
		t.Fatalf("应拒绝复制到自身子树，got %v", err)
	}
}

// H4: 目标为源祖先 + 源内同名子目录映射回源根时，必须由目录身份/子树守卫拦住，
// 不能无限递归或覆盖源。
func TestCopyRejectsRecursiveTargetMappingBackToSource(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a", "b")
	if err := os.MkdirAll(filepath.Join(src, "b"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "b", "leaf.txt"), []byte("L"), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "a")
	if err := Copy(src, dst); err == nil {
		t.Fatal("目标子项映射回源根时必须报错（防无限递归）")
	}
	if b, err := os.ReadFile(filepath.Join(src, "b", "leaf.txt")); err != nil || string(b) != "L" {
		t.Fatalf("源文件不得被破坏: err=%v content=%q", err, b)
	}
}

// H4: 合法的祖先链接（目标父目录是链接）不能被一刀切禁止。
func TestCopyAllowsLegalAncestorSymlink(t *testing.T) {
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(dir, "alias")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	src := filepath.Join(dir, "src.txt")
	_ = os.WriteFile(src, []byte("DATA"), 0o644)
	dst := filepath.Join(linkDir, "sub", "out.txt")
	if err := Copy(src, dst); err != nil {
		t.Fatalf("合法祖先链接下的复制应成功: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(realDir, "sub", "out.txt")); err != nil || string(b) != "DATA" {
		t.Fatalf("必须落到真实目录: err=%v content=%q", err, b)
	}
}

// H4: 复制**目录**到符号链接指向的目录（合法目标根链接）应按解析后的真实目录落盘；
// 若链接指向源自身/源子树则仍由 ErrCopyIntoSubtree 拒绝。
func TestCopyDirectoryIntoSymlinkedDestinationRoot(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "a.txt"), []byte("A"), 0o644); err != nil {
		t.Fatal(err)
	}
	realDst := filepath.Join(dir, "real-dst")
	if err := os.MkdirAll(realDst, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDst := filepath.Join(dir, "link-dst")
	if err := os.Symlink(realDst, linkDst); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if err := Copy(src, linkDst); err != nil {
		t.Fatalf("复制目录到符号链接目标根应成功: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(realDst, "sub", "a.txt")); err != nil || string(b) != "A" {
		t.Fatalf("必须落到解析后的真实目录: err=%v content=%q", err, b)
	}
}

// 源与目标字面路径相同时是 no-op（不能像旧实现那样把自己截断成 0 字节）。
func TestCopySamePathIsNoop(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a.txt")
	_ = os.WriteFile(src, []byte("KEEP"), 0o644)
	if err := Copy(src, src); err != nil {
		t.Fatalf("Copy(src, src) 应为 no-op: %v", err)
	}
	if b, _ := os.ReadFile(src); string(b) != "KEEP" {
		t.Fatalf("源文件不得被截断: %q", b)
	}
}

func TestCheckCopyPathsErrors(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := CheckCopyPaths(src, src); !errors.Is(err, ErrSamePath) {
		t.Fatalf("同路径应返回 ErrSamePath，got %v", err)
	}
	if _, _, err := CheckCopyPaths(src, filepath.Join(src, "child")); !errors.Is(err, ErrCopyIntoSubtree) {
		t.Fatalf("子树应返回 ErrCopyIntoSubtree，got %v", err)
	}
	if _, err := ResolveRealPath(filepath.Join(dir, "not-exist", "deep", "file.txt")); err != nil {
		t.Fatalf("最近存在祖先解析不应失败: %v", err)
	}
}

func TestResolveRealPathThroughAncestorSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 符号链接需额外权限；junction 见 copy_windows_test.go")
	}
	dir := t.TempDir()
	realDir := filepath.Join(dir, "real")
	if err := os.MkdirAll(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	linkDir := filepath.Join(dir, "alias")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	got, err := ResolveRealPath(filepath.Join(linkDir, "new", "sub", "file.txt"))
	if err != nil {
		t.Fatalf("ResolveRealPath: %v", err)
	}
	want, err := ResolveRealPath(filepath.Join(realDir, "new", "sub", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("ResolveRealPath 未解析最近存在祖先链接: got %q want %q", got, want)
	}
}

func TestIsSubPath(t *testing.T) {
	cases := []struct {
		parent, child string
		want          bool
	}{
		{"/a", "/a/b", true},
		{"/a", "/a", true},
		{"/a", "/ab", false},
		{"/a/", "/a/b", true},
	}
	for _, c := range cases {
		if got := IsSubPath(c.parent, c.child); got != c.want {
			t.Fatalf("IsSubPath(%q,%q) = %v, want %v", c.parent, c.child, got, c.want)
		}
	}
}

// A6: goos=windows 大小写不敏感 + 分隔符统一；goos=linux 保持 POSIX 大小写敏感。
func TestIsSubPathGOOS(t *testing.T) {
	cases := []struct {
		parent, child, goos string
		want                bool
	}{
		{`C:\Data`, `c:\data\sub`, "windows", true},
		{`C:\Data`, `C:\DATA`, "windows", true},             // 相等（忽略大小写）
		{`C:\Data`, `C:\Database`, "windows", false},        // 兄弟目录不是子树
		{`C:\Data`, `c:/data/sub`, "windows", true},         // 分隔符统一
		{`C:\Data\`, `c:\data\sub`, "windows", true},        // 尾部分隔符
		{`\\srv\share`, `\\SRV\Share\sub`, "windows", true}, // UNC
		{"/a", "/A/b", "linux", false},
		{"/a", "/a/b", "linux", true},
		{"/a", "/a", "linux", true},
		{"/a", "/ab", "linux", false},
	}
	for _, c := range cases {
		if got := isSubPathGOOS(c.parent, c.child, c.goos); got != c.want {
			t.Fatalf("isSubPathGOOS(%q,%q,%q) = %v, want %v", c.parent, c.child, c.goos, got, c.want)
		}
	}
}
