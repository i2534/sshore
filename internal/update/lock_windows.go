//go:build windows

package update

import (
	"crypto/sha1"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/windows"
)

// Acquire 在 exeDir 上取排他锁（命名互斥体），并在拿到 OS 锁后校验
// .sshore-update.owner 交接记录（同 Unix 侧）。
//
// 返回非 nil 的 release 时加锁成功；release 幂等，重复调用安全。
// 互斥体句柄随进程关闭，进程退出时锁自动释放，脚本不需要参与。
func Acquire(exeDir string) (func(), error) {
	sum := sha1.Sum([]byte(strings.ToLower(exeDir)))
	name, err := windows.UTF16PtrFromString("Global\\sshore-update-" + hex.EncodeToString(sum[:8]))
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateMutex(nil, false, name)
	// CreateMutex 返回的 err 已携带 ERROR_ALREADY_EXISTS，无需再调
	// windows.GetLastError()（那会在未锁 OS 线程时读取不可靠的 last-error）。
	if h != 0 && errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
		// 两种冲突路径都要关掉 CreateMutex 返回的句柄，否则句柄外泄、
		// 进程存活期间会一直把自己挡在锁外。
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("另一个实例正在升级")
	}
	if err != nil {
		return nil, fmt.Errorf("创建互斥体失败：%w", err)
	}
	if rec, blocked := ownerBlocks(exeDir, time.Now()); blocked {
		_ = windows.CloseHandle(h)
		return nil, fmt.Errorf("另一个实例正在升级（%s pid=%d）", rec.State, rec.PID)
	}
	var once sync.Once
	return func() {
		once.Do(func() { _ = windows.CloseHandle(h) })
	}, nil
}
