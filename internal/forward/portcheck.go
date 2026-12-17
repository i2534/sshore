package forward

import (
	"fmt"
	"net"
	"strconv"
	"strings"

	"sshore/internal/config"
)

// unbracketHost 剥离 IPv6 字面量的外层方括号（H6）：内部表示统一为裸地址
// （"::1"），但旧配置/手工输入可能仍带 "[::1]"，所有拼接点必须对称容忍。
func unbracketHost(h string) string {
	if len(h) >= 2 && h[0] == '[' && h[len(h)-1] == ']' {
		return h[1 : len(h)-1]
	}
	return h
}

// bracketHostForSSH 把含 ':' 的 IPv6 字面量按 ssh 语法补方括号；已带方括号的
// 输入保持原样，IPv4 与空地址逐字不变。
func bracketHostForSSH(h string) string {
	if strings.HasPrefix(h, "[") && strings.HasSuffix(h, "]") {
		return h
	}
	if strings.Contains(h, ":") {
		return "[" + h + "]"
	}
	return h
}

// CheckLocalPort reports whether a TCP port on bind is available (bindable).
// 用 net.JoinHostPort 拼地址：IPv6 字面量（如 ::1）必须带方括号，
// 否则 net.Listen 报 "too many colons in address"，空闲端口也恒判占用。
// H6：bind 先剥离外层方括号再交给 JoinHostPort，避免 "[::1]" 变成 "[[::1]]"。
func CheckLocalPort(bind string, port int) bool {
	bind = unbracketHost(bind)
	ln, err := net.Listen("tcp", net.JoinHostPort(bind, strconv.Itoa(port)))
	if err != nil {
		return false
	}
	_ = ln.Close()
	return true
}

// CheckRemoteConflict dedups remote forward rules by (host, listen_bind, listen_port).
func CheckRemoteConflict(existing []config.Tunnel, candidate config.Tunnel) error {
	for _, e := range existing {
		if e.ID == candidate.ID {
			continue
		}
		if e.Host == candidate.Host && unbracketHost(e.ListenBind) == unbracketHost(candidate.ListenBind) && e.ListenPort == candidate.ListenPort {
			return fmt.Errorf("remote forward port %d on %s already used by rule %q",
				candidate.ListenPort, candidate.Host, e.Name)
		}
	}
	return nil
}
