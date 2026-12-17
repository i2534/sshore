package sync

import (
	"errors"
	"fmt"
	"path"
	"strings"
	"unicode"
)

// HomeFunc 解析远端用户 home 目录。生产实现见 adapters.go 的 SftpHome
// （透传 sftp.Ctrl.Home）；测试可注入任意 fake。
type HomeFunc = func(host, user string) (string, error)

// errHomeInvalid 表示远端 home 本身不可用（非绝对路径、空、控制字符，或缺少
// Home 注入）。这类错误不是瞬时网络故障，重连也不会自愈，应直接置 error。
var errHomeInvalid = errors.New("远端 home 路径非法")

// RemotePathNeedsHome 报告远端路径是否需要先解析 ~。
func RemotePathNeedsHome(remotePath string) bool {
	return remotePath == "~" || strings.HasPrefix(remotePath, "~/")
}

// validateHomeDir 校验 Home 返回值必须是可用的绝对远端路径。
func validateHomeDir(home string) error {
	if home == "" {
		return fmt.Errorf("%w: 为空", errHomeInvalid)
	}
	if !strings.HasPrefix(home, "/") {
		return fmt.Errorf("%w: 不是绝对路径 %q", errHomeInvalid, home)
	}
	for _, ru := range home {
		if ru == 0 || unicode.IsControl(ru) {
			return fmt.Errorf("%w: 含控制字符", errHomeInvalid)
		}
	}
	return nil
}

// resolveRemoteRootFor 把规则里的远端路径展开成运行期使用的绝对根：
//   - /... 原样使用；
//   - ~ 展开为 home；
//   - ~/... 展开为 path.Join(home, ...)。
//
// 规则配置本身（config.SyncRule.RemotePath）不被修改：解析结果只存在于运行时。
// Home 调用失败返回原始错误（由引擎走重连）；Home 返回非法路径返回 errHomeInvalid
// （由引擎置 error、不重连）。
func resolveRemoteRootFor(remotePath string, home HomeFunc, host, user string) (string, error) {
	if !RemotePathNeedsHome(remotePath) {
		return remotePath, nil
	}
	if home == nil {
		return "", fmt.Errorf("%w: 缺少 Home 解析依赖", errHomeInvalid)
	}
	h, err := home(host, user)
	if err != nil {
		return "", fmt.Errorf("解析远端 home 失败: %w", err)
	}
	if err := validateHomeDir(h); err != nil {
		return "", err
	}
	h = path.Clean(h)
	if remotePath == "~" {
		return h, nil
	}
	rest := strings.TrimPrefix(remotePath, "~/")
	if rest == "" {
		return h, nil
	}
	return path.Join(h, rest), nil
}

// resolveRoot 按当前规则与注入的 Home 解析运行期远端绝对根。
func (c *Ctrl) resolveRoot(r *ruleRuntime) (string, error) {
	return resolveRemoteRootFor(r.rule.RemotePath, c.d.Home, r.rule.Host, r.rule.User)
}

// bindResolvedRoot 把解析后的绝对根写入运行时并绑定状态指纹。若指纹变化
// （首次运行 / 状态损坏 / Home 变化）则重建基线并重播由状态派生的统计。
func (c *Ctrl) bindResolvedRoot(r *ruleRuntime, root string) bool {
	r.mu.Lock()
	r.resolvedRoot = root
	r.mu.Unlock()
	reset := r.state.BindFingerprint(c.fingerprintForRule(r.rule, root))
	if reset {
		r.state.With(func(d *StateFile) {
			r.refreshConflicts(d)
			r.mu.Lock()
			r.stats.Failed = len(d.Failed)
			r.stats.Pending = 0
			r.mu.Unlock()
		})
		_ = r.state.Flush()
	}
	return reset
}

// ensureResolvedRoot 供手工驱动 align（未走 loop 的测试/内部调用）使用：
// 绝对路径直接返回；~ 规则在尚未解析时调用 Home 并绑定指纹（失败返回错误）。
func (c *Ctrl) ensureResolvedRoot(r *ruleRuntime) (string, error) {
	r.mu.Lock()
	root := r.resolvedRoot
	r.mu.Unlock()
	if root != "" {
		return root, nil
	}
	root, err := c.resolveRoot(r)
	if err != nil {
		return "", err
	}
	c.bindResolvedRoot(r, root)
	return root, nil
}
