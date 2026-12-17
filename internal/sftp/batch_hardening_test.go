package sftp

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"sshore/internal/osutil"
)

// M4：单文件操作统一拒绝 glob 元字符（* ? [），与 RemoveRecursive 一致；本地路径不受影响。
func TestBatchRejectsGlobInSingleFileOperations(t *testing.T) {
	c := NewBatchBackend(nil, nil)
	bad := []struct{ op, remote, local string }{
		{"ls", "/r/*", ""},
		{"ls", "/r/a?b", ""},
		{"ls", "/r/[ab]", ""},
		{"get", "/r/*", "/local/ok"},
		{"getr", "/r/[ab]", "/local/ok"},
		{"put", "/r/a?b", "/local/ok"},
		{"rm", "/r/*", ""},
		{"mkdir", "/r/a*", ""},
		{"rename", "/r/*", "/r/ok"},
		{"rename", "/r/ok", "/r/[ab]"},
		{"putr", "/r/*", ""},
	}
	for _, b := range bad {
		if _, err := c.buildBatch(b.op, b.remote, b.local); err == nil {
			t.Fatalf("%s 远端路径含通配符 %q 必须拒绝", b.op, b.remote)
		} else if !strings.Contains(err.Error(), "通配符") {
			t.Fatalf("%s 错误应说明通配符，got %v", b.op, err)
		}
	}
	// 本地路径里的 [ ] 是合法字符（sftp 不对本地参数做 glob）。
	if _, err := c.buildBatch("get", "/remote/ok", "/local/a[1].txt"); err != nil {
		t.Fatalf("本地路径含 [ 不应被拒: %v", err)
	}
	if _, err := c.buildBatch("put", "/remote/ok", "/local/a[1].txt"); err != nil {
		t.Fatalf("本地路径含 [ 不应被拒: %v", err)
	}
}

// M4：公开单文件操作在 glob 路径下必须不启动 sftp 子进程。
func TestBatchGlobPublicOpsDoNotSpawn(t *testing.T) {
	local := filepath.Join(t.TempDir(), "src.txt")
	if err := os.WriteFile(local, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	ops := []struct {
		name string
		run  func(c *BatchBackend, host, user string) error
	}{
		{"List", func(c *BatchBackend, h, u string) error { _, err := c.List(h, u, "/r/*"); return err }},
		{"ListMany", func(c *BatchBackend, h, u string) error { _, err := c.ListMany(h, u, []string{"/r/*"}); return err }},
		{"Get", func(c *BatchBackend, h, u string) error { return c.Get(h, u, "/r/*", local) }},
		{"Put", func(c *BatchBackend, h, u string) error { return c.Put(h, u, local, "/r/*") }},
		{"Remove", func(c *BatchBackend, h, u string) error { return c.Remove(h, u, "/r/*") }},
		{"Mkdir", func(c *BatchBackend, h, u string) error { return c.Mkdir(h, u, "/r/*") }},
		{"Rename", func(c *BatchBackend, h, u string) error { return c.Rename(h, u, "/r/ok", "/r/*") }},
		{"RemoveRecursive", func(c *BatchBackend, h, u string) error { return c.RemoveRecursive(h, u, "/r/*") }},
	}
	for _, op := range ops {
		fr := &fakeRunner{}
		c := NewBatchBackend(fr.run, nil)
		if err := op.run(c, "h", ""); err == nil {
			t.Fatalf("%s 含 glob 路径必须报错", op.name)
		}
		if len(fr.calls) != 0 {
			t.Fatalf("%s 含 glob 路径不得启动 sftp（calls=%d）", op.name, len(fr.calls))
		}
	}
}

// M4：RemoveRecursive 必须先 path.Clean 并拒绝空/./../规范化后的根。
func TestBatchRemoveRecursiveRejectsCleanedRoots(t *testing.T) {
	for _, p := range []string{"", "/", "//", "/.", "/..", "/tmp/..", ".", "..", "../x", "./..", "/a/..", "/../x"} {
		fr := &fakeRunner{}
		c := NewBatchBackend(fr.run, nil)
		if err := c.RemoveRecursive("h", "", p); err == nil {
			t.Fatalf("必须拒绝规范化后为根的路径 %q", p)
		}
		if len(fr.calls) != 0 {
			t.Fatalf("拒绝路径 %q 时不得启动 sftp", p)
		}
	}
}

// M4：-mkdir 被抑制失败时，空目录树不得因 EXIT=0 假成功；上传后目录校验必须报错。
func TestBatchPutRecursiveEmptyDirTreeVerifiesDirs(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	fr := &fakeRunner{}
	// 上传批 EXIT=0（-mkdir 失败被抑制）；校验批只回显 /remote 与 /remote/dir，缺少 empty。
	fr.push(osutil.Outcome{ExitCode: 0})
	fr.push(osutil.Outcome{ExitCode: 0, Stdout: mockLs("/remote") + mockLs("/remote/dir")})
	c := NewBatchBackend(fr.run, nil)
	err := c.PutRecursive("h", "", src, "/remote/dir")
	if err == nil {
		t.Fatal("空目录树缺目录时必须报错，不能因 EXIT=0 假成功")
	}
	if !strings.Contains(err.Error(), "目录校验失败") || !strings.Contains(err.Error(), "empty") {
		t.Fatalf("错误应明确指向未创建的目录，got %v", err)
	}
	fr.mu.Lock()
	firstBatch := ""
	if len(fr.batches) > 0 {
		firstBatch = string(fr.batches[0])
	}
	fr.mu.Unlock()
	if strings.Contains(firstBatch, "put ") {
		t.Fatalf("空目录树的上传批不应含 put: %q", firstBatch)
	}
}

// M4：目录校验通过时空目录树应成功（校验批为每个应建目录返回回显块）。
func TestBatchPutRecursiveEmptyDirTreeVerifiesSuccess(t *testing.T) {
	src := t.TempDir()
	if err := os.MkdirAll(filepath.Join(src, "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	fr := &fakeRunner{}
	fr.push(osutil.Outcome{ExitCode: 0})
	fr.push(osutil.Outcome{ExitCode: 0, Stdout: mockLs("/remote") + mockLs("/remote/dir") + mockLs("/remote/dir/empty")})
	c := NewBatchBackend(fr.run, nil)
	if err := c.PutRecursive("h", "", src, "/remote/dir"); err != nil {
		t.Fatalf("全部目录存在时 PutRecursive 应成功: %v", err)
	}
}

// M4：校验发现目标路径其实是一个文件（ls -l <file> 返回 Name==请求路径）也必须报错。
func TestBatchPutRecursiveVerifyRejectsFileAtDirPath(t *testing.T) {
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "x.txt"), []byte("X"), 0o600); err != nil {
		t.Fatal(err)
	}
	fr := &fakeRunner{}
	fr.push(osutil.Outcome{ExitCode: 0})
	fr.push(osutil.Outcome{ExitCode: 0, Stdout: mockLs("/remote") + mockLs("/remote/dir", lsLine("/remote/dir", false, 1))})
	c := NewBatchBackend(fr.run, nil)
	if err := c.PutRecursive("h", "", src, "/remote/dir"); err == nil || !strings.Contains(err.Error(), "不是目录") {
		t.Fatalf("目标路径被文件占据时必须报错，got %v", err)
	}
}

// M4：内部临时目录命中必须 return fs.SkipDir（递归上传脚本不得包含其任何子项）。
func TestBatchPutTreeSkipsInternalTempDirectoryTree(t *testing.T) {
	src := t.TempDir()
	tmpDir := "junk" + PartMarker + "dir"
	makeLocalTree(t, src, map[string]string{
		"real.txt":                  "R",
		tmpDir + "/nested/evil.txt": "E",
	})
	c := NewBatchBackend(nil, nil)
	b, err := c.buildBatch("putr", "/remote/dir", src)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if strings.Contains(s, "junk") || strings.Contains(s, "nested") || strings.Contains(s, "evil.txt") {
		t.Fatalf("内部临时目录子树不得进入上传批: %q", s)
	}
	if !strings.Contains(s, "real.txt") {
		t.Fatalf("真实文件必须照常上传: %q", s)
	}
}

// M4：目录软链不递归/不作为远端目录创建（与 GoBackend.PutTree 对称）。
func TestBatchPutTreeSkipsDirSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 创建软链需要额外权限")
	}
	src := t.TempDir()
	makeLocalTree(t, src, map[string]string{"real/keep.txt": "K"})
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret.txt"), []byte("S"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(src, "linkdir")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	c := NewBatchBackend(nil, nil)
	b, err := c.buildBatch("putr", "/remote/dir", src)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	if strings.Contains(s, "linkdir") || strings.Contains(s, "secret.txt") {
		t.Fatalf("目录软链及其目标不得进入上传批: %q", s)
	}
	if !strings.Contains(s, "keep.txt") {
		t.Fatalf("真实文件必须上传: %q", s)
	}
}

// 新 #7：BatchBackend 入口同样拒绝以 - 开头的非法 host，且不启动 runner。
func TestBatchRejectsMaliciousHost(t *testing.T) {
	local := filepath.Join(t.TempDir(), "src.txt")
	if err := os.WriteFile(local, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	bad := "-oProxyCommand=evil"
	ops := []struct {
		name string
		run  func(fr *fakeRunner, c *BatchBackend) error
	}{
		{"List", func(fr *fakeRunner, c *BatchBackend) error { _, err := c.List(bad, "", "."); return err }},
		{"ListMany", func(fr *fakeRunner, c *BatchBackend) error { _, err := c.ListMany(bad, "", []string{"."}); return err }},
		{"Home", func(fr *fakeRunner, c *BatchBackend) error { _, err := c.Home(bad, ""); return err }},
		{"Get", func(fr *fakeRunner, c *BatchBackend) error { return c.Get(bad, "", "r", local) }},
		{"Put", func(fr *fakeRunner, c *BatchBackend) error { return c.Put(bad, "", local, "r") }},
		{"Remove", func(fr *fakeRunner, c *BatchBackend) error { return c.Remove(bad, "", "r") }},
		{"RemoveRecursive", func(fr *fakeRunner, c *BatchBackend) error { return c.RemoveRecursive(bad, "", "r") }},
		{"Mkdir", func(fr *fakeRunner, c *BatchBackend) error { return c.Mkdir(bad, "", "r") }},
		{"Rename", func(fr *fakeRunner, c *BatchBackend) error { return c.Rename(bad, "", "r", "s") }},
		{"Connect", func(fr *fakeRunner, c *BatchBackend) error { return c.Connect(bad, "") }},
		{"Disconnect", func(fr *fakeRunner, c *BatchBackend) error { return c.Disconnect(bad) }},
	}
	for _, op := range ops {
		fr := &fakeRunner{}
		c := NewBatchBackend(fr.run, nil)
		if err := op.run(fr, c); err == nil {
			t.Fatalf("%s 必须拒绝非法 host", op.name)
		}
		if len(fr.calls) != 0 {
			t.Fatalf("%s 非法 host 不得调用 runner（calls=%d）", op.name, len(fr.calls))
		}
	}
	fr := &fakeRunner{}
	c := NewBatchBackend(fr.run, nil)
	if c.Connected(bad) {
		t.Fatal("非法 host 的 Connected 必须为 false")
	}
	if len(fr.calls) != 0 {
		t.Fatal("非法 host 的 Connected 不得调用 runner")
	}
}
