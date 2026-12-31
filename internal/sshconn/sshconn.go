// Package sshconn 是 ControlMaster socket 路径与 SSH 连接参数的唯一来源。
// sftp 与 watch 必须共用同一份路径计算——两个包各自算一遍必然漂移。
package sshconn

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync"

	"sshore/internal/osutil"
)

// controlDirName 沿用既有目录名，保证 sftp.Ctrl.CloseAll 的清理语义不变。
const controlDirName = "sshore-sftp-ctrl"

// masterMu 串行化 EnsureMaster：并发调用不得误删对方刚建好的 live socket。
var masterMu sync.Mutex

func uidSuffix() string {
	if uid := os.Getuid(); uid >= 0 {
		return fmt.Sprintf("%d", uid)
	}
	return "nouser"
}

// controlDirCandidates 按优先级列候选：XDG_RUNTIME_DIR 优先，否则 TempDir。
func controlDirCandidates() []string {
	name := controlDirName + "-" + uidSuffix()
	if xdg := os.Getenv("XDG_RUNTIME_DIR"); xdg != "" {
		return []string{filepath.Join(xdg, name), filepath.Join(os.TempDir(), name)}
	}
	return []string{filepath.Join(os.TempDir(), name)}
}

// validateControlDir 创建并校验单个候选目录：0700 权限与当前用户属主（Unix）。
func validateControlDir(dir string) error {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return fmt.Errorf("创建 ControlMaster 目录失败: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("校验 ControlMaster 目录失败: %w", err)
	}
	if !info.IsDir() {
		return fmt.Errorf("ControlMaster 路径不是目录: %s", dir)
	}
	if runtime.GOOS != "windows" {
		if info.Mode().Perm()&077 != 0 {
			return fmt.Errorf("ControlMaster 目录权限过宽（需 0700）: %s (%v)", dir, info.Mode().Perm())
		}
		// 属主校验用反射读 Stat_t.Uid（Windows 无 syscall.Stat_t，编译期不可直引）。
		if sys := info.Sys(); sys != nil {
			if v := reflect.ValueOf(sys); v.Kind() == reflect.Struct {
				if f := v.FieldByName("Uid"); f.IsValid() && f.Kind() == reflect.Uint32 && int(f.Uint()) != os.Getuid() {
					return fmt.Errorf("ControlMaster 目录属主不是当前用户: %s", dir)
				}
			}
		}
	}
	return nil
}

// ControlDir 按用户隔离：优先 XDG_RUNTIME_DIR（不可用/不可写时回退 TempDir）。
func ControlDir() string {
	dir, err := ensureControlDir()
	if err == nil {
		return dir
	}
	cands := controlDirCandidates()
	return cands[len(cands)-1]
}

// ensureControlDir 严格校验并返回首个可用的 ControlDir（EnsureMaster 用）。
func ensureControlDir() (string, error) {
	var lastErr error
	for _, dir := range controlDirCandidates() {
		if err := validateControlDir(dir); err == nil {
			return dir, nil
		} else {
			lastErr = err
		}
	}
	return "", lastErr
}

// ControlPath 的 key 必须包含 user：同一 host 上不同 user 的规则若共用
// 一个 master，ssh 要么拒绝复用、要么用错身份读写远端文件。
// H8：socket 名用定长 cm-<sha256 前 16 位 hex>.sock，彻底消除 OpenSSH % 令牌
// 展开与 AF_UNIX sun_path 长度溢出；best-effort 建目录（EnsureMaster 严格校验）。
func ControlPath(host, user string) string {
	sum := sha256.Sum256([]byte(host + "\x00" + user))
	return filepath.Join(ControlDir(), "cm-"+hex.EncodeToString(sum[:])[:16]+".sock")
}

// EnsureMaster 幂等建立 ControlMaster。
// 判活必须用 ssh -O check 的退出码，不能用 os.Stat：kill -9 残留的 socket
// 文件会一直 stat 成功，此后所有连接静默退化成各自建连。
func EnsureMaster(ctx context.Context, r osutil.CtxRunner, host, user string) error {
	masterMu.Lock()
	defer masterMu.Unlock()
	if _, err := ensureControlDir(); err != nil {
		return err
	}
	cp := ControlPath(host, user)
	if masterAlive(ctx, r, cp, host) {
		return nil
	}
	// 判活失败可能只是 master 崩溃留下的陈旧 socket 文件（kill -9 后文件仍在）。
	// ssh -o ControlMaster=yes 遇到已存在的 socket 会打印 "ControlSocket ...
	// already exists, disabling multiplexing" 并以 rc=0 退出——既不建 master
	// 也不报错，因此必须先删掉残留文件，否则会静默失败。
	if err := os.Remove(cp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("清理残留 ControlMaster socket 失败: %w", err)
	}
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "IdentitiesOnly=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ControlMaster=yes",
		"-o", "ControlPersist=30",
		"-o", "ControlPath=" + cp,
		"-N", "-f",
	}
	if user != "" {
		args = append(args, "-o", "User="+user)
	}
	args = append(args, "--", host)
	out, err := r(ctx, "ssh", args...)
	if err != nil {
		return fmt.Errorf("建立 ControlMaster 失败: %w (%s)", err, strings.TrimSpace(out.Stderr))
	}
	if out.ExitCode != 0 {
		return fmt.Errorf("建立 ControlMaster 失败: %s", strings.TrimSpace(out.Stderr))
	}
	// rc=0 不是 master 真的起来的证据（残留 socket 场景下正是 rc=0 却没建成），
	// 必须再用 ssh -O check 复核，否则会把静默退化当成功返回。
	if !masterAlive(ctx, r, cp, host) {
		return fmt.Errorf("建立 ControlMaster 失败: 重建后 ssh -O check 仍报告不可用")
	}
	return nil
}

// masterAlive 用 ssh -O check 的退出码判断 ControlMaster 是否存活。不能用
// os.Stat：kill -9 残留的 socket 文件会一直 stat 成功。
func masterAlive(ctx context.Context, r osutil.CtxRunner, cp, host string) bool {
	out, err := r(ctx, "ssh", "-O", "check", "-o", "ControlPath="+cp, "--", host)
	return err == nil && out.ExitCode == 0
}

// Exec 执行一次性远端命令（降级探测等）。remoteCmd 原样交给远端 shell；
// 调用方必须用 QuoteRemote 包住任何外部来源的路径。
func Exec(ctx context.Context, r osutil.CtxRunner, host, user, remoteCmd string) (osutil.Outcome, error) {
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "IdentitiesOnly=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ControlPath=" + ControlPath(host, user),
	}
	if user != "" {
		args = append(args, "-o", "User="+user)
	}
	args = append(args, "--", host, remoteCmd)
	return r(ctx, "ssh", args...)
}

// QuoteRemote 用单引号包住字符串供远端 shell 使用；内部单引号按 POSIX 规则转义。
func QuoteRemote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}
