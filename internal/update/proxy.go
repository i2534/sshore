package update

import (
	"net/http"
	"net/url"
	"os"
	"path"
	"strings"
)

// ProxyFunc 返回带可选手动覆盖的代理函数：
//   - loopback 目标（127.0.0.1 / localhost / ::1）始终直连；
//   - 若 configured 返回非空代理地址，优先使用该地址（省略协议时默认 http://）；
//   - 否则回退到 SystemProxy（环境变量 → 操作系统代理）。
func ProxyFunc(configured func() string) func(*http.Request) (*url.URL, error) {
	return func(req *http.Request) (*url.URL, error) {
		if req == nil || req.URL == nil {
			return nil, nil
		}
		if isLoopbackHost(req.URL.Hostname()) {
			return nil, nil
		}
		if configured != nil {
			if raw := strings.TrimSpace(configured()); raw != "" {
				return parseProxyURL(raw, "http")
			}
		}
		return SystemProxy(req)
	}
}

// SystemProxy 为自动更新 HTTP 请求解析代理，优先级：
//  1. 本机 loopback 目标（127.0.0.1 / localhost / ::1）直连，不走代理；
//  2. 环境变量 HTTP_PROXY / HTTPS_PROXY / NO_PROXY（http.ProxyFromEnvironment）；
//  3. 环境变量 ALL_PROXY / all_proxy（同样遵守 NO_PROXY）；
//  4. 操作系统级代理设置（Windows 注册表 Internet Settings / Linux GNOME gsettings）。
func SystemProxy(req *http.Request) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	host := req.URL.Hostname()
	if isLoopbackHost(host) {
		return nil, nil
	}
	if u, err := http.ProxyFromEnvironment(req); err != nil {
		return nil, err
	} else if u != nil {
		return u, nil
	}
	if u := allProxyFromEnv(req); u != nil {
		return u, nil
	}
	return osSystemProxy(req)
}

func allProxyFromEnv(req *http.Request) *url.URL {
	noProxy := firstNonEmpty(os.Getenv("NO_PROXY"), os.Getenv("no_proxy"))
	if noProxy != "" && matchesProxyBypass(req.URL.Hostname(), noProxy) {
		return nil
	}
	raw := firstNonEmpty(os.Getenv("ALL_PROXY"), os.Getenv("all_proxy"))
	if raw == "" {
		return nil
	}
	u, err := parseProxyURL(raw, "http")
	if err != nil {
		return nil
	}
	return u
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// parseProxyURL 解析代理地址（兼容 bare host:port、http://、https://、socks5://、socks5h:// 与 Windows 的 socks=）。
func parseProxyURL(raw, defaultScheme string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if !strings.Contains(s, "://") {
		if defaultScheme == "" {
			defaultScheme = "http"
		}
		s = defaultScheme + "://" + s
	}
	u, err := url.Parse(s)
	if err != nil || u.Host == "" {
		return nil, err
	}
	return u, nil
}

// parseWinProxyServer 解析 Windows 注册表 ProxyServer 字段：
//   - 单一形式："127.0.0.1:7890" 或 "http://127.0.0.1:7890"
//   - 分协议形式："http=127.0.0.1:7890;https=127.0.0.1:7890;socks=127.0.0.1:7891"
func parseWinProxyServer(raw, scheme string) (*url.URL, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return nil, nil
	}
	if !strings.Contains(s, "=") {
		return parseProxyURL(s, "http")
	}
	entries := map[string]string{}
	for _, part := range strings.Split(s, ";") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		k, v, ok := strings.Cut(part, "=")
		if !ok {
			continue
		}
		k = strings.ToLower(strings.TrimSpace(k))
		v = strings.TrimSpace(v)
		if k != "" && v != "" {
			entries[k] = v
		}
	}
	want := strings.ToLower(strings.TrimSpace(scheme))
	if want == "" {
		want = "https"
	}
	if v, ok := entries[want]; ok {
		return parseProxyURL(v, "http")
	}
	if want == "https" {
		if v, ok := entries["http"]; ok {
			return parseProxyURL(v, "http")
		}
	}
	if v, ok := entries["socks"]; ok {
		return parseProxyURL(v, "socks5")
	}
	if v, ok := entries["socks5"]; ok {
		return parseProxyURL(v, "socks5")
	}
	return nil, nil
}

// matchesProxyBypass 判断 host 是否命中 ProxyOverride / NO_PROXY 列表。
// 支持 ';'/',' 分隔、'*' 通配符、'<local>'（无点号短主机名）和 '.domain' / 'domain' 后缀。
func matchesProxyBypass(host, override string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" || strings.TrimSpace(override) == "" {
		return false
	}
	for _, raw := range strings.FieldsFunc(override, func(r rune) bool { return r == ';' || r == ',' }) {
		pat := strings.ToLower(strings.TrimSpace(raw))
		if pat == "" {
			continue
		}
		if pat == "*" {
			return true
		}
		if pat == "<local>" {
			if !strings.Contains(h, ".") && !strings.Contains(h, ":") {
				return true
			}
			continue
		}
		// 去掉可选端口（保留 IPv6 bracket 情形不做误切）
		if !strings.HasPrefix(pat, "[") && strings.Count(pat, ":") == 1 {
			if i := strings.IndexByte(pat, ':'); i > 0 {
				pat = pat[:i]
			}
		}
		if strings.ContainsAny(pat, "*?") {
			if ok, _ := path.Match(pat, h); ok {
				return true
			}
			continue
		}
		if h == pat {
			return true
		}
		if strings.HasPrefix(pat, ".") {
			if strings.HasSuffix(h, pat) || h == pat[1:] {
				return true
			}
		} else if strings.HasSuffix(h, "."+pat) {
			return true
		}
	}
	return false
}
