package sync

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"

	"sshore/internal/config"
	"sshore/internal/forward"
)

// syncIDPattern 是同步规则 ID 的白名单：ID 会被拼进状态文件名 sync-<id>.json，
// 含路径分隔符或 .. 的 ID 可让 Remove/写盘越界，因此创建/编辑/启动/删除都必须
// 先过同一份校验（app.go 的 CRUD 也只调用本函数）。
var syncIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// ValidateSyncID 校验规则 ID（白名单 ^[A-Za-z0-9_-]+$）。app.go 的 CRUD
// （Create/Update/Delete/Start/Stop）在拼状态文件名 sync-<id>.json 前应调用它，
// 避免含 ../ 的 ID 越界读写/误删。
func ValidateSyncID(id string) error {
	if strings.TrimSpace(id) == "" {
		return fmt.Errorf("规则 ID 不能为空")
	}
	if !syncIDPattern.MatchString(id) {
		return fmt.Errorf("规则 ID 只能包含字母、数字、下划线和连字符: %q", id)
	}
	return nil
}

// ValidateSyncRule 在创建/编辑时即拒绝坏规则（对齐 forward.ValidateTunnel 的做法），
// 而不是拖到启动时才报错。
//
// 注意 host 的校验复用 forward.ValidateHost，其正则实际是
// ^[A-Za-z0-9][A-Za-z0-9._-]*$（不只是"禁止前导 -"）。
func ValidateSyncRule(r config.SyncRule) error {
	if err := ValidateSyncID(r.ID); err != nil {
		return err
	}
	if !forward.ValidateHost(r.Host) {
		return fmt.Errorf("主机名不合法: %q", r.Host)
	}
	// User 会拼进 ssh -o User= 与 ControlPath：空表示用默认用户；非空时禁止
	// 空白/控制字符（注入）、%（OpenSSH 令牌展开）、路径分隔符与 - 前缀（选项注入）。
	if r.User != "" {
		if strings.HasPrefix(r.User, "-") {
			return fmt.Errorf("用户名不得以 - 开头: %q", r.User)
		}
		for _, ru := range r.User {
			if unicode.IsSpace(ru) || unicode.IsControl(ru) || ru == '%' || ru == '/' || ru == '\\' {
				return fmt.Errorf("用户名含非法字符: %q", r.User)
			}
		}
	}
	if r.Kind != "dir" && r.Kind != "file" {
		return fmt.Errorf("kind 必须是 dir 或 file，得到 %q", r.Kind)
	}
	if strings.TrimSpace(r.RemotePath) == "" {
		return fmt.Errorf("远端路径不能为空")
	}
	for _, ru := range r.RemotePath {
		if unicode.IsControl(ru) {
			return fmt.Errorf("远端路径含控制字符")
		}
	}
	// 决策 A：只支持 /...、~、~/...；~user / ~foo 没有可移植的展开方式，
	// 必须在校验层拒绝，而不是把字面量交给 SFTP/轮询/inotify 让它必败。
	if strings.HasPrefix(r.RemotePath, "~") {
		if r.RemotePath != "~" && !strings.HasPrefix(r.RemotePath, "~/") {
			return fmt.Errorf("远端路径只支持 ~ 或 ~/...（不支持 ~user）: %q", r.RemotePath)
		}
	} else if !strings.HasPrefix(r.RemotePath, "/") {
		return fmt.Errorf("远端路径必须是绝对路径或以 ~ 开头")
	}
	if strings.TrimSpace(r.LocalPath) == "" {
		return fmt.Errorf("本地路径不能为空")
	}
	if r.MaxDepth < -1 || r.MaxDepth > 64 {
		return fmt.Errorf("max_depth 必须在 -1 或 [0,64] 之间，得到 %d", r.MaxDepth)
	}
	if r.PollIntervalS < 1 || r.PollIntervalS > 3600 {
		return fmt.Errorf("poll_interval_s 必须在 [1,3600] 之间，得到 %d", r.PollIntervalS)
	}
	if r.Kind == "file" && r.MirrorDelete {
		return fmt.Errorf("kind=file 时 mirror_delete 无意义（源消失一律不删本地）")
	}
	return nil
}
