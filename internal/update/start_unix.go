//go:build !windows

package update

import (
	"os/exec"
	"syscall"
)

// setDetached 让脚本进入新会话，主进程退出后不受影响。
func setDetached(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
}

// StartDetached 分离启动脚本：execve 不经 shell，argv 天然零插值；脚本必须在主进程
// 退出后继续跑，所以 setsid 脱离会话且不 Wait。返回脚本进程 PID，供 owner 交接记录使用。
func StartDetached(_ string, scriptPath string, args, _ []string) (int, error) {
	cmd := exec.Command(scriptPath, args...)
	setDetached(cmd)
	if err := cmd.Start(); err != nil {
		return 0, err
	}
	pid := cmd.Process.Pid
	if err := cmd.Process.Release(); err != nil {
		return 0, err
	}
	return pid, nil
}
