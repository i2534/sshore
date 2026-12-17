//go:build windows

package update

import (
	"errors"

	"golang.org/x/sys/windows"
)

// processAlive 判断 pid 是否仍存活（OpenProcess + WaitForSingleObject）。
// WaitForSingleObject 返回 WAIT_TIMEOUT 表示进程仍在运行；已退出返回 WAIT_OBJECT_0。
func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		// 进程存在但无权限打开时按存活处理，交由 deadline 兜底，避免并发替换。
		return errors.Is(err, windows.ERROR_ACCESS_DENIED)
	}
	defer windows.CloseHandle(h)
	event, err := windows.WaitForSingleObject(h, 0)
	if err != nil {
		return true
	}
	return event == uint32(windows.WAIT_TIMEOUT)
}

// killPID 终止进程（失败路径清理已启动的升级脚本）。
func killPID(pid int) error {
	if pid <= 0 {
		return nil
	}
	h, err := windows.OpenProcess(windows.PROCESS_TERMINATE, false, uint32(pid))
	if err != nil {
		return err
	}
	defer windows.CloseHandle(h)
	return windows.TerminateProcess(h, 1)
}
