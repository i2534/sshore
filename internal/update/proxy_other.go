//go:build !windows

package update

import (
	"context"
	"net/http"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func gsettingsGet(schema, key string) string {
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	out, err := exec.CommandContext(ctx, "gsettings", "get", schema, key).Output()
	if err != nil {
		return ""
	}
	return strings.Trim(strings.TrimSpace(string(out)), "'")
}

func parseGSettingsList(raw string) string {
	s := strings.TrimSpace(raw)
	s = strings.TrimPrefix(s, "[")
	s = strings.TrimSuffix(s, "]")
	if s == "" || s == "@as" {
		return ""
	}
	parts := strings.Split(s, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.Trim(strings.TrimSpace(p), "'\"")
		if p != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, ",")
}

// osSystemProxy 在 Linux/GNOME 桌面下读取 org.gnome.system.proxy 手动代理设置。
func osSystemProxy(req *http.Request) (*url.URL, error) {
	if _, err := exec.LookPath("gsettings"); err != nil {
		return nil, nil
	}
	if gsettingsGet("org.gnome.system.proxy", "mode") != "manual" {
		return nil, nil
	}
	if ignore := parseGSettingsList(gsettingsGet("org.gnome.system.proxy", "ignore-hosts")); ignore != "" {
		if matchesProxyBypass(req.URL.Hostname(), ignore) {
			return nil, nil
		}
	}

	scheme := strings.ToLower(req.URL.Scheme)
	candidates := []struct {
		sub           string
		defaultScheme string
	}{
		{"https", "http"},
		{"http", "http"},
		{"socks", "socks5"},
	}
	if scheme == "http" {
		candidates = []struct {
			sub           string
			defaultScheme string
		}{
			{"http", "http"},
			{"socks", "socks5"},
		}
	}
	for _, c := range candidates {
		schema := "org.gnome.system.proxy." + c.sub
		host := gsettingsGet(schema, "host")
		if host == "" {
			continue
		}
		portStr := gsettingsGet(schema, "port")
		port, err := strconv.Atoi(portStr)
		if err != nil || port <= 0 || port > 65535 {
			continue
		}
		return parseProxyURL(host+":"+strconv.Itoa(port), c.defaultScheme)
	}
	return nil, nil
}
