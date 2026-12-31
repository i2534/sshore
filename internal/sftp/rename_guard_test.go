package sftp

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 新 #7：GoBackend 各公开入口在进入会话池前统一拒绝非法 host，绝不触达 dial/会话池。
func TestGoBackendRejectsMaliciousHost(t *testing.T) {
	root := t.TempDir()
	g := backendForTestServer(t, root)
	bad := "-oProxyCommand=evil"
	local := filepath.Join(t.TempDir(), "src.txt")
	_ = os.WriteFile(local, []byte("x"), 0o600)

	checks := []struct {
		name string
		run  func() error
	}{
		{"Capabilities", func() error { _, err := g.Capabilities(bad, ""); return err }},
		{"Home", func() error { _, err := g.Home(bad, ""); return err }},
		{"List", func() error { _, err := g.List(bad, "", "."); return err }},
		{"ListMany", func() error { _, err := g.ListMany(bad, "", []string{"."}); return err }},
		{"Get", func() error { return g.Get(TransferRequest{Host: bad, Remote: "r", Local: local, Atomic: true}, nil) }},
		{"GetTree", func() error {
			return g.GetTree(TransferRequest{Host: bad, Remote: "r", Local: t.TempDir(), Atomic: true}, nil)
		}},
		{"Put", func() error { return g.Put(TransferRequest{Host: bad, Remote: "r", Local: local, Atomic: true}, nil) }},
		{"PutTree", func() error {
			return g.PutTree(TransferRequest{Host: bad, Remote: "r", Local: t.TempDir(), Atomic: true}, nil)
		}},
		{"Remove", func() error { return g.Remove(bad, "", "r") }},
		{"RemoveRecursive", func() error { return g.RemoveRecursive(bad, "", "r") }},
		{"Mkdir", func() error { return g.Mkdir(bad, "", "r") }},
		{"Rename", func() error { return g.Rename(bad, "", "r", "s") }},
		{"Connect", func() error { return g.Connect(bad, "") }},
		{"Search", func() error { _, err := g.Search(context.Background(), bad, "", ".", "*", 1, 10, nil); return err }},
		{"Disconnect", func() error { return g.Disconnect(bad) }},
	}
	for _, c := range checks {
		if err := c.run(); err == nil {
			t.Fatalf("%s 必须拒绝非法 host", c.name)
		} else if !strings.Contains(err.Error(), "非法主机别名") {
			t.Fatalf("%s 错误应说明非法主机别名，got %v", c.name, err)
		}
	}
	if g.Connected(bad) {
		t.Fatal("非法 host 的 Connected 必须 false")
	}
	if g.Probe(context.Background(), bad, "") {
		t.Fatal("非法 host 的 Probe 必须 false")
	}
	g.pool.mu.Lock()
	all, idle := len(g.pool.all), len(g.pool.idle)
	g.pool.mu.Unlock()
	if all != 0 || idle != 0 {
		t.Fatalf("非法 host 不得创建/跟踪任何会话（all=%d idle=%d）", all, idle)
	}
}

// 新 #9：GoBackend.Rename 预检目标：目标存在且源/目标任一方为目录时明确中文拒绝覆盖，
// 不删目标；文件→文件保持原子替换；目录→不存在目标允许改名。
func TestGoBackendRenameDirectoryOverwriteGuard(t *testing.T) {
	root := t.TempDir()
	g := backendForTestServer(t, root)
	if err := os.MkdirAll(filepath.Join(root, "dirA"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, "dirB"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeRemote(t, root, "dirA/a.txt", []byte("A"))
	writeRemote(t, root, "dirB/keep.txt", []byte("KEEP"))
	writeRemote(t, root, "f1.txt", []byte("F1"))
	writeRemote(t, root, "f2.txt", []byte("F2"))

	// 1) 文件 → 已存在目录：拒绝，目录内容与源文件均保留。
	if err := g.Rename("h", "", "f1.txt", "dirB"); err == nil {
		t.Fatal("文件覆盖已存在目录必须拒绝")
	} else if !strings.Contains(err.Error(), "目录") || !strings.Contains(err.Error(), "拒绝") {
		t.Fatalf("错误应为明确中文拒绝目录覆盖，got %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(root, "dirB", "keep.txt")); err != nil || string(b) != "KEEP" {
		t.Fatalf("拒绝后目标目录内容不得丢失: err=%v content=%q", err, b)
	}
	if _, err := os.Stat(filepath.Join(root, "f1.txt")); err != nil {
		t.Fatalf("拒绝后源文件必须保留: %v", err)
	}

	// 2) 目录 → 已存在目录：拒绝，双方保留。
	if err := g.Rename("h", "", "dirA", "dirB"); err == nil {
		t.Fatal("目录覆盖已存在目录必须拒绝")
	} else if !strings.Contains(err.Error(), "目录") {
		t.Fatalf("错误应说明目录覆盖，got %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "dirA", "a.txt")); err != nil {
		t.Fatalf("拒绝后源目录必须保留: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "dirB", "keep.txt")); err != nil {
		t.Fatalf("拒绝后目标目录必须保留: %v", err)
	}

	// 3) 目录 → 已存在文件：拒绝，文件与目录均保留。
	if err := g.Rename("h", "", "dirA", "f2.txt"); err == nil {
		t.Fatal("目录覆盖已存在文件必须拒绝")
	}
	if b, _ := os.ReadFile(filepath.Join(root, "f2.txt")); string(b) != "F2" {
		t.Fatalf("拒绝后目标文件不得被删改: %q", b)
	}
	if _, err := os.Stat(filepath.Join(root, "dirA")); err != nil {
		t.Fatalf("拒绝后源目录必须保留: %v", err)
	}

	// 4) 文件 → 已存在文件：保持原子替换。
	if err := g.Rename("h", "", "f1.txt", "f2.txt"); err != nil {
		t.Fatalf("文件→文件覆盖必须成功: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "f2.txt")); string(b) != "F1" {
		t.Fatalf("文件→文件替换后内容应为源内容: %q", b)
	}
	if _, err := os.Stat(filepath.Join(root, "f1.txt")); !os.IsNotExist(err) {
		t.Fatalf("替换后源文件应消失: %v", err)
	}

	// 5) 目录 → 不存在目标：允许目录改名。
	if err := g.Rename("h", "", "dirA", "dirNew"); err != nil {
		t.Fatalf("目录改名到不存在目标应成功: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(root, "dirNew", "a.txt")); string(b) != "A" {
		t.Fatalf("目录改名后内容应保留: %q", b)
	}
	if _, err := os.Stat(filepath.Join(root, "dirA")); !os.IsNotExist(err) {
		t.Fatalf("目录改名后旧路径应消失: %v", err)
	}
}

// P0.1: Rename 在 Lstat 遇到底层传输错误时，必须将死会话从池中丢弃（reusable=false），
// 不得归还到 idle。
func TestGoBackendRenameDiscardsDeadSessionOnLstatTransportError(t *testing.T) {
	root := t.TempDir()
	g := backendForTestServer(t, root)
	writeRemote(t, root, "a.txt", []byte("A"))

	// 先建立一个真实会话并确认其可用性；随后直接关闭底层 Conn，使 Lstat 返回连接已断开错误
	// （但 Session.Closed() 仍为 false，模拟运行中突发断线）。
	s, err := g.pool.AcquireList(context.Background(), "h", "")
	if err != nil {
		t.Fatalf("AcquireList: %v", err)
	}
	_ = s.Conn.Close()
	g.pool.Release(s, true)

	if err := g.Rename("h", "", "a.txt", "b.txt"); err == nil {
		t.Fatal("已断线会话上 Rename 必须失败")
	}
	g.pool.mu.Lock()
	idle := len(g.pool.idle)
	g.pool.mu.Unlock()
	if idle != 0 {
		t.Fatalf("Lstat 传输错误后不得将死会话归还 idle，got idle=%d", idle)
	}
}
