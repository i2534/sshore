package sftp

import (
	"strings"
	"testing"

	"sshore/internal/osutil"
)

func TestValidateHostAlias(t *testing.T) {
	for _, h := range []string{"prod-db", "10.0.0.5", "a.b.c", "host_1", "A1"} {
		if err := validateHostAlias(h); err != nil {
			t.Fatalf("合法 host %q 不应被拒: %v", h, err)
		}
	}
	for _, h := range []string{"", "-oProxyCommand=evil", "-host", "host with space", "h;rm", "h/x", "h\\x", "h\n", "-"} {
		if err := validateHostAlias(h); err == nil {
			t.Fatalf("非法 host %q 必须被拒", h)
		}
	}
}

// 新 #7：dial 参数构造与真实 dial 都拒绝以 - 开头的 alias，绝不把选项传给 ssh。
func TestSftpDialRejectsMaliciousHost(t *testing.T) {
	if got := sftpDialArgs("-oProxyCommand=evil", ""); got != nil {
		t.Fatalf("非法 host 的 dial args 必须为 nil，got %q", got)
	}
	orig := startSFTPPipes
	called := false
	startSFTPPipes = func(string, ...string) (*osutil.PipedProcess, error) {
		called = true
		return nil, nil
	}
	t.Cleanup(func() { startSFTPPipes = orig })
	g := NewGoBackend(nil, nil)
	defer g.CloseAll()
	_, err := g.dial("-oProxyCommand=evil", "")
	if err == nil {
		t.Fatal("dial 必须拒绝非法 host")
	}
	if called {
		t.Fatal("非法 host 不得启动 ssh 子进程")
	}
	if !strings.Contains(err.Error(), "非法主机别名") {
		t.Fatalf("错误应说明非法主机别名，got %v", err)
	}
}
