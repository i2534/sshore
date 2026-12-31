package update

import (
	"net/http"
	"runtime"
	"testing"
)

func clearProxyEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HTTP_PROXY", "")
	t.Setenv("HTTPS_PROXY", "")
	t.Setenv("NO_PROXY", "")
	t.Setenv("ALL_PROXY", "")
	// Windows 环境变量大小写不敏感，再设小写 "" 会把上面刚设的大写变量清空。
	if runtime.GOOS != "windows" {
		t.Setenv("http_proxy", "")
		t.Setenv("https_proxy", "")
		t.Setenv("no_proxy", "")
		t.Setenv("all_proxy", "")
	}
}

func TestParseWinProxyServer(t *testing.T) {
	cases := []struct {
		raw, scheme, want string
	}{
		{"127.0.0.1:7890", "https", "http://127.0.0.1:7890"},
		{"http://127.0.0.1:7890", "https", "http://127.0.0.1:7890"},
		{"http=127.0.0.1:1080;https=127.0.0.1:1081", "https", "http://127.0.0.1:1081"},
		{"http=127.0.0.1:1080", "https", "http://127.0.0.1:1080"},
		{"socks=127.0.0.1:10808", "https", "socks5://127.0.0.1:10808"},
		{"socks=socks5://127.0.0.1:10808", "https", "socks5://127.0.0.1:10808"},
		{"", "https", ""},
	}
	for _, tc := range cases {
		u, err := parseWinProxyServer(tc.raw, tc.scheme)
		if err != nil {
			t.Fatalf("parseWinProxyServer(%q, %q) err: %v", tc.raw, tc.scheme, err)
		}
		got := ""
		if u != nil {
			got = u.String()
		}
		if got != tc.want {
			t.Fatalf("parseWinProxyServer(%q, %q) = %q, want %q", tc.raw, tc.scheme, got, tc.want)
		}
	}
}

func TestMatchesProxyBypass(t *testing.T) {
	cases := []struct {
		host, override string
		want           bool
	}{
		{"localhost", "<local>", true},
		{"intranet", "<local>", true},
		{"github.com", "<local>", false},
		{"api.internal.local", "*.internal.local", true},
		{"a.example.com", ".example.com", true},
		{"example.com", ".example.com", true},
		{"a.example.com", "foo.com;example.com", true},
		{"github.com", "foo.com;*.local;<local>", false},
		{"github.com", "*", true},
		{"github.com", "", false},
	}
	for _, tc := range cases {
		if got := matchesProxyBypass(tc.host, tc.override); got != tc.want {
			t.Fatalf("matchesProxyBypass(%q, %q) = %v, want %v", tc.host, tc.override, got, tc.want)
		}
	}
}

func TestSystemProxyEnvAndLoopback(t *testing.T) {
	clearProxyEnv(t)
	t.Setenv("ALL_PROXY", "socks5://127.0.0.1:7890")

	// loopback 绝不走代理
	reqLocal, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8123/releases/latest", nil)
	if u, err := SystemProxy(reqLocal); err != nil || u != nil {
		t.Fatalf("loopback 不应走代理: u=%v err=%v", u, err)
	}

	// ALL_PROXY 生效
	reqRemote, _ := http.NewRequest(http.MethodGet, "https://github.com/i2534/sshore/releases/download/v1.0.1/a.zip", nil)
	u, err := SystemProxy(reqRemote)
	if err != nil {
		t.Fatal(err)
	}
	if u == nil || u.String() != "socks5://127.0.0.1:7890" {
		t.Fatalf("期望 ALL_PROXY socks5://127.0.0.1:7890, 实得 %v", u)
	}

	// NO_PROXY 生效
	t.Setenv("NO_PROXY", "github.com")
	if u, err := SystemProxy(reqRemote); err != nil || u != nil {
		t.Fatalf("命中 NO_PROXY 应直连: u=%v err=%v", u, err)
	}
}

func TestProxyFuncOverrideAndFallback(t *testing.T) {
	clearProxyEnv(t)
	t.Setenv("ALL_PROXY", "socks5://127.0.0.1:7890")

	reqRemote, _ := http.NewRequest(http.MethodGet, "https://github.com/i2534/sshore/releases/latest", nil)
	reqLocal, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1:8123/releases/latest", nil)

	// 显式配置优先于环境变量
	fn := ProxyFunc(func() string { return "socks5://127.0.0.1:10808" })
	u, err := fn(reqRemote)
	if err != nil || u == nil || u.String() != "socks5://127.0.0.1:10808" {
		t.Fatalf("期望手动代理 socks5://127.0.0.1:10808, 实得 u=%v err=%v", u, err)
	}

	// loopback 即使配了手动代理也直连
	if u, err := fn(reqLocal); err != nil || u != nil {
		t.Fatalf("loopback 不应走手动代理: u=%v err=%v", u, err)
	}

	// 裸 host:port 默认按 http:// 解析
	fnBare := ProxyFunc(func() string { return "127.0.0.1:10809" })
	if u, err := fnBare(reqRemote); err != nil || u == nil || u.String() != "http://127.0.0.1:10809" {
		t.Fatalf("裸地址应按 http:// 解析, 实得 u=%v err=%v", u, err)
	}

	// 留空时回退到 SystemProxy（此处命中 ALL_PROXY）
	fnEmpty := ProxyFunc(func() string { return "   " })
	if u, err := fnEmpty(reqRemote); err != nil || u == nil || u.String() != "socks5://127.0.0.1:7890" {
		t.Fatalf("留空应回退 SystemProxy, 实得 u=%v err=%v", u, err)
	}
}
