package importer

import (
	"net"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"sshore/internal/forward"
)

func TestParseLocalMultiple(t *testing.T) {
	cmd := "ssh -N -L 5432:127.0.0.1:5432 -L 8080:127.0.0.1:80 prod-db"
	tunnels, err := Parse(cmd)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(tunnels) != 2 {
		t.Fatalf("want 2 tunnels got %d: %+v", len(tunnels), tunnels)
	}
	if tunnels[0].Mode != "local" || tunnels[0].ListenPort != 5432 || tunnels[0].TargetPort != 5432 || tunnels[0].Host != "prod-db" {
		t.Fatalf("tunnel[0] wrong: %+v", tunnels[0])
	}
	if tunnels[1].ListenPort != 8080 {
		t.Fatalf("tunnel[1] wrong: %+v", tunnels[1])
	}
}

func TestParseDynamicAndJump(t *testing.T) {
	cmd := "ssh -N -D 1080 -J bastion prod-db"
	tunnels, err := Parse(cmd)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(tunnels) != 1 {
		t.Fatalf("want 1 tunnel got %d", len(tunnels))
	}
	if tunnels[0].Mode != "dynamic" || tunnels[0].ListenPort != 1080 || tunnels[0].ProxyJump != "bastion" {
		t.Fatalf("tunnel wrong: %+v", tunnels[0])
	}
}

func TestParseMaliciousHostRejected(t *testing.T) {
	cmd := "ssh -N -L 5432:127.0.0.1:5432 -oProxyCommand=evil prod-db"
	if _, err := Parse(cmd); err == nil {
		t.Fatal("expected error for malicious/unknown flag")
	}
}

func TestParseQuotedSpecToken(t *testing.T) {
	tunnels, err := Parse(`ssh -L "8080:localhost:80" host`)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(tunnels) != 1 {
		t.Fatalf("want 1 tunnel got %d: %+v", len(tunnels), tunnels)
	}
	t0 := tunnels[0]
	if t0.Mode != "local" || t0.ListenPort != 8080 || t0.TargetHost != "localhost" || t0.TargetPort != 80 || t0.Host != "host" {
		t.Fatalf("tunnel wrong: %+v", t0)
	}
}

func TestParseBracketedIPv6Specs(t *testing.T) {
	tunnels, err := Parse(`ssh -D "[::1]:1080" host`)
	if err != nil {
		t.Fatalf("dynamic ipv6: %v", err)
	}
	if len(tunnels) != 1 {
		t.Fatalf("want 1 tunnel got %d: %+v", len(tunnels), tunnels)
	}
	t0 := tunnels[0]
	if t0.Mode != "dynamic" || t0.ListenBind != "::1" || t0.ListenPort != 1080 {
		t.Fatalf("dynamic ipv6 tunnel wrong: %+v", t0)
	}

	tunnels, err = Parse(`ssh -L "[::1]:8080:db:80" host`)
	if err != nil {
		t.Fatalf("local 4-part ipv6: %v", err)
	}
	if len(tunnels) != 1 {
		t.Fatalf("want 1 tunnel got %d: %+v", len(tunnels), tunnels)
	}
	t0 = tunnels[0]
	if t0.Mode != "local" || t0.ListenBind != "::1" || t0.ListenPort != 8080 || t0.TargetHost != "db" || t0.TargetPort != 80 {
		t.Fatalf("local 4-part ipv6 tunnel wrong: %+v", t0)
	}

	tunnels, err = Parse(`ssh -L "8080:[::1]:80" host`)
	if err != nil {
		t.Fatalf("local 3-part ipv6: %v", err)
	}
	if len(tunnels) != 1 {
		t.Fatalf("want 1 tunnel got %d: %+v", len(tunnels), tunnels)
	}
	t0 = tunnels[0]
	if t0.Mode != "local" || t0.ListenPort != 8080 || t0.TargetHost != "::1" || t0.TargetPort != 80 {
		t.Fatalf("local 3-part ipv6 tunnel wrong: %+v", t0)
	}
}

func TestParseUserAtHost(t *testing.T) {
	tunnels, err := Parse("ssh -L 8080:localhost:80 bob@myhost")
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(tunnels) != 1 {
		t.Fatalf("want 1 tunnel got %d: %+v", len(tunnels), tunnels)
	}
	t0 := tunnels[0]
	if t0.Host != "myhost" || t0.User != "bob" {
		t.Fatalf("user@host split wrong: %+v", t0)
	}
}

func TestParseCombinedQuotedIPv6UserAtHost(t *testing.T) {
	tunnels, err := Parse(`ssh -L "8080:[::1]:80" alice@myhost`)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(tunnels) != 1 {
		t.Fatalf("want 1 tunnel got %d: %+v", len(tunnels), tunnels)
	}
	t0 := tunnels[0]
	if t0.Mode != "local" || t0.ListenPort != 8080 || t0.TargetHost != "::1" || t0.TargetPort != 80 || t0.Host != "myhost" || t0.User != "alice" {
		t.Fatalf("combined tunnel wrong: %+v", t0)
	}
}

// M7 配套：导入的隧道默认开启自动重连，与前端 newTunnel() 默认一致。
func TestParseSetsAutoReconnectDefault(t *testing.T) {
	tunnels, err := Parse(`ssh -L 8080:localhost:80 myhost`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(tunnels) != 1 || !tunnels[0].AutoReconnect {
		t.Fatalf("imported tunnel must default AutoReconnect=true, got %+v", tunnels)
	}
}

// A2: shell 粘贴常见的**单引号** spec 也必须剥掉一层引号（原来只剥双引号，
// 单引号会留在 token 里导致 Atoi 失败 → 端口静默变 0）。
func TestParseSingleQuotedSpecToken(t *testing.T) {
	tunnels, err := Parse(`ssh -L '8080:localhost:80' host`)
	if err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(tunnels) != 1 {
		t.Fatalf("want 1 tunnel got %d: %+v", len(tunnels), tunnels)
	}
	t0 := tunnels[0]
	if t0.Mode != "local" || t0.ListenPort != 8080 || t0.TargetHost != "localhost" || t0.TargetPort != 80 || t0.Host != "host" {
		t.Fatalf("tunnel wrong: %+v", t0)
	}
}

// A2: 端口 Atoi 失败必须返回含非法 token 的明确错误，绝不 `_` 吞错静默产出端口 0。
func TestParseInvalidPortReturnsError(t *testing.T) {
	cases := []struct{ cmd, token string }{
		{`ssh -L abc:localhost:80 host`, "abc"},
		{`ssh -L 8080:localhost:def host`, "def"},
		{`ssh -L 127.0.0.1:abc:localhost:80 host`, "abc"},
		{`ssh -L 8080:localhost:80 -p xyz host`, "xyz"},
		{`ssh -D notaport host`, "notaport"},
	}
	for _, c := range cases {
		_, err := Parse(c.cmd)
		if err == nil {
			t.Fatalf("Parse(%q) 对非法端口 %q 必须返回错误", c.cmd, c.token)
		}
		if !strings.Contains(err.Error(), c.token) {
			t.Fatalf("Parse(%q) 错误必须含非法 token %q，得到: %v", c.cmd, c.token, err)
		}
	}
}

// L3：端口范围 1-65535；-D 仅允许 1 或 2 个分段。
func TestParsePortRangeAndDynamicSegments(t *testing.T) {
	bad := []string{
		`ssh -L 0:localhost:80 host`,
		`ssh -L 65536:localhost:80 host`,
		`ssh -L 8080:localhost:0 host`,
		`ssh -L 8080:localhost:80 -p 0 host`,
		`ssh -L 8080:localhost:80 -p 70000 host`,
		`ssh -D 0 host`,
		`ssh -D 127.0.0.1:1080:extra host`,
		`ssh -D 127.0.0.1:1080:extra:more host`,
	}
	for _, cmd := range bad {
		if _, err := Parse(cmd); err == nil {
			t.Fatalf("Parse(%q) 必须返回错误", cmd)
		}
	}
	if _, err := Parse(`ssh -D 127.0.0.1:1080 host`); err != nil {
		t.Fatalf("-D 两分段应允许: %v", err)
	}
}

// 空目标主机(`-L 23080::3080`)必须拒绝导入——它是历史坏规则的根源:
// ssh 解析空主机名失败 → 连接即 RST 而进程不退出 → 界面误报 connected。
func TestParseRejectsEmptyTargetHost(t *testing.T) {
	if _, err := Parse("ssh -N -L 23080::3080 ai"); err == nil {
		t.Fatal("3-part spec with empty target host must be rejected")
	}
	if _, err := Parse("ssh -N -L 127.0.0.1:23080::3080 ai"); err == nil {
		t.Fatal("4-part spec with empty target host must be rejected")
	}
}

// H6 交叉回归：导入的带方括号 IPv6 隧道 → 存裸地址 → 启动预检与 ssh 参数
// 构造必须全链路一致（CheckLocalPort 可绑定、BuildArgs 产出合法方括号 spec）。
func TestImportedIPv6TunnelWorksWithForwardPrecheckAndBuildArgs(t *testing.T) {
	ln, err := net.Listen("tcp", "[::1]:0")
	if err != nil {
		t.Skipf("本机无 IPv6 回环，跳过: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	ln.Close()

	cmd := "ssh -N -L \"[::1]:" + strconv.Itoa(port) + ":db:80\" host"
	tunnels, err := Parse(cmd)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	if len(tunnels) != 1 {
		t.Fatalf("want 1 tunnel got %d: %+v", len(tunnels), tunnels)
	}
	tr := tunnels[0]
	if tr.ListenBind != "::1" {
		t.Fatalf("ListenBind 必须存裸地址 ::1，got %q", tr.ListenBind)
	}
	if !forward.CheckLocalPort(tr.ListenBind, tr.ListenPort) {
		t.Fatalf("导入后 CheckLocalPort(%q, %d) 必须为 true（IPv6 方括号已归一化）", tr.ListenBind, tr.ListenPort)
	}
	args := forward.BuildArgs(tr)
	wantSpec := "[" + tr.ListenBind + "]:" + strconv.Itoa(port) + ":db:80"
	found := false
	for i := 0; i+1 < len(args); i++ {
		if args[i] == "-L" && args[i+1] == wantSpec {
			found = true
		}
	}
	if !found {
		t.Fatalf("BuildArgs 缺少期望 spec %q，got %v", wantSpec, args)
	}
}

// H6 交叉回归：目标侧 IPv6 方括号导入后存裸地址；BuildArgs 对称补回方括号。
func TestImportedIPv6TargetHostBuildArgs(t *testing.T) {
	tunnels, err := Parse(`ssh -N -L "127.0.0.1:18080:[::1]:8080" host`)
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	tr := tunnels[0]
	if tr.TargetHost != "::1" || tr.ListenBind != "127.0.0.1" {
		t.Fatalf("IPv6 目标主机必须存裸地址，got bind=%q target=%q", tr.ListenBind, tr.TargetHost)
	}
	args := forward.BuildArgs(tr)
	wantSpec := "127.0.0.1:18080:[::1]:8080"
	idx := -1
	for i := range args {
		if args[i] == "-L" {
			idx = i
			break
		}
	}
	if idx < 0 || idx+1 >= len(args) {
		t.Fatalf("BuildArgs 未产出 -L: %v", args)
	}
	if !reflect.DeepEqual(args[idx:idx+2], []string{"-L", wantSpec}) {
		t.Fatalf("BuildArgs -L spec = %v, want %q", args[idx:idx+2], wantSpec)
	}
	// 远端模式同理。
	tr.Mode = "remote"
	argsR := forward.BuildArgs(tr)
	found := false
	for i := 0; i+1 < len(argsR); i++ {
		if argsR[i] == "-R" && argsR[i+1] == wantSpec {
			found = true
		}
	}
	if !found {
		t.Fatalf("remote BuildArgs 缺少期望 spec %q，got %v", wantSpec, argsR)
	}
}
