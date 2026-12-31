//go:build windows

package update

import (
	"net/http"
	"net/url"

	"golang.org/x/sys/windows/registry"
)

const winInternetSettingsKey = `Software\Microsoft\Windows\CurrentVersion\Internet Settings`

// osSystemProxy 读取 Windows 系统代理设置（注册表 HKCU Internet Settings）。
func osSystemProxy(req *http.Request) (*url.URL, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, winInternetSettingsKey, registry.QUERY_VALUE)
	if err != nil {
		return nil, nil
	}
	defer k.Close()

	enabled, _, err := k.GetIntegerValue("ProxyEnable")
	if err != nil || enabled != 1 {
		return nil, nil
	}
	server, _, err := k.GetStringValue("ProxyServer")
	if err != nil || server == "" {
		return nil, nil
	}
	if override, _, oerr := k.GetStringValue("ProxyOverride"); oerr == nil && override != "" {
		if matchesProxyBypass(req.URL.Hostname(), override) {
			return nil, nil
		}
	}
	return parseWinProxyServer(server, req.URL.Scheme)
}
