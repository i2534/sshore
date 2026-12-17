//go:build !windows

package update

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

// Acquire 在 exeDir 上取排他锁（flock LOCK_EX|LOCK_NB），并在拿到 OS 锁后
// 校验 .sshore-update.owner 交接记录：升级脚本存活且未超过 deadline 时冲突；
// 记录已死亡/超时/损坏则清理后成功。
//
// 返回非 nil 的 release 时加锁成功；release 幂等，重复调用安全。
// 进程退出（含被 kill）时内核会自动释放锁。
func Acquire(exeDir string) (func(), error) {
	path := filepath.Join(exeDir, lockFileName)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		// 竞争失败时不能顺手删掉锁文件：持锁方可能正拿着它，删除会引入
		// "新进程锁住新 inode、旧进程仍锁着旧 inode" 的双持锁漏洞。
		_ = f.Close()
		return nil, fmt.Errorf("另一个实例正在升级：%w", err)
	}
	if rec, blocked := ownerBlocks(exeDir, time.Now()); blocked {
		// 交接记录显示上一轮升级脚本仍在运行：必须释放刚取得的 OS 锁，
		// 否则失败调用方会带着锁退出/残留。
		_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
		_ = f.Close()
		return nil, fmt.Errorf("另一个实例正在升级（%s pid=%d）", rec.State, rec.PID)
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			_ = unix.Flock(int(f.Fd()), unix.LOCK_UN)
			_ = f.Close()
		})
	}, nil
}
