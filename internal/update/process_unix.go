//go:build !windows

package update

import (
	"errors"

	"golang.org/x/sys/unix"
)

// processAlive 判断 pid 是否仍存活（kill(pid, 0)）。
// EPERM 说明进程存在但无权限发信号，按存活处理。
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := unix.Kill(pid, 0)
	return err == nil || errors.Is(err, unix.EPERM)
}

// killPID 终止进程（失败路径清理已启动的升级脚本）。
func killPID(pid int) error {
	if pid <= 0 {
		return nil
	}
	return unix.Kill(pid, unix.SIGKILL)
}
