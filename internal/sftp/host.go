package sftp

import (
	"fmt"

	"sshore/internal/sshconn"
)

// validateHostAlias 校验 SFTP 入口的 host 参数：只允许合法 SSH 别名（字母/数字/._-，
// 且不能以 - 开头），防止 "-oProxyCommand=..." 之类的 alias 被 ssh/sftp 当成选项注入。
func validateHostAlias(host string) error {
	if !sshconn.ValidateHost(host) {
		return fmt.Errorf("非法主机别名 %q：不能以 - 开头，只允许字母、数字、点、下划线和连字符", host)
	}
	return nil
}
