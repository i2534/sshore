package sync

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"

	"sshore/internal/sftp"
)

// Transferer 是 sync 对传输层的依赖抽象。生产实现是 sftp.Ctrl.Get 的适配器
// （internal/sync 不直接依赖 sftp，便于引擎测试完全脱离网络）。
type Transferer interface {
	Get(host, user, remote, local string) error
}

// ContextTransferer 是 Transferer 的可选扩展：能感知取消的底层实现可以检查
// ctx 并尽快中止在飞网络 IO。TransferToContext 会优先使用它；未实现时仍通过
// ctx 门控"是否 rename 到目标"，保证 Stop/删除规则后不会再落盘。
type ContextTransferer interface {
	GetContext(ctx context.Context, host, user, remote, local string) error
}

// PartSuffix 返回本规则的临时文件中缀。**必须含规则 id 与共享的 sftp.PartMarker**：
//   - 含规则 id：同一进程内所有规则与 UI 触发的传输共享同一个 PID，只靠 pid 命名会让
//     两条规则写同一个临时文件，内容交错后 rename，静默损坏本地文件；
//   - 含 sftp.PartMarker：SFTP 面板/前端队列/启动陈旧清理都按该中缀识别内部临时文件，
//     同步的临时文件因此不会暴露为业务文件，也不会在崩溃后成为永久残留。
func PartSuffix(ruleID string) string {
	id := ruleID
	if len(id) > 8 {
		id = id[:8]
	}
	return sftp.PartMarker + "sync-" + id + "-"
}

// legacyPartSuffix 是旧版本同步临时文件的中缀（不含 PartMarker）。规则启动/删除时
// 一并清理自身 id 的旧残留，升级后不会留下孤儿文件。
func legacyPartSuffix(ruleID string) string {
	id := ruleID
	if len(id) > 8 {
		id = id[:8]
	}
	return ".sshore-part-" + id + "-"
}

// TransferTo 把远端文件原子地搬到 target：先写同目录的临时文件，成功后 rename。
// 中断/失败都不会污染目标文件。
func TransferTo(tr Transferer, host, user, remotePath, target, ruleID string, randSuffix func() string) error {
	return TransferToContext(context.Background(), tr, host, user, remotePath, target, ruleID, randSuffix)
}

// TransferToContext 与 TransferTo 相同，但额外支持取消：底层 Get 未实现
// ContextTransferer 时会被放到独立 goroutine 执行，调用方在 ctx 取消后立即返回，
// 且**绝不把已取消的传输 rename 到目标**；底层 Get 结束后清理临时文件。
func TransferToContext(ctx context.Context, tr Transferer, host, user, remotePath, target, ruleID string, randSuffix func() string) error {
	if err := os.MkdirAll(filepath.Dir(target), 0755); err != nil {
		return err
	}
	if randSuffix == nil {
		// 默认必须是**每次调用都不同**的随机串：进程 pid 在整个应用生命周期内
		// 恒定，同一规则的两次传输（引擎一次、UI 触发一次）会写同一个临时文件。
		// randSuffix 参数只用于测试注入确定性后缀。
		randSuffix = func() string {
			var b [8]byte
			_, _ = rand.Read(b[:])
			return hex.EncodeToString(b[:])
		}
	}
	tmp := target + PartSuffix(ruleID) + randSuffix()
	if ctx == nil {
		ctx = context.Background()
	}
	done := make(chan error, 1)
	go func() {
		if ct, ok := tr.(ContextTransferer); ok {
			done <- ct.GetContext(ctx, host, user, remotePath, tmp)
			return
		}
		done <- tr.Get(host, user, remotePath, tmp)
	}()
	select {
	case err := <-done:
		if err != nil {
			_ = os.Remove(tmp)
			return err
		}
		// 即使底层 Get 恰好先返回成功，只要调用方已取消，就绝不 rename 落盘。
		if ctx.Err() != nil {
			_ = os.Remove(tmp)
			return ctx.Err()
		}
	case <-ctx.Done():
		// 不等底层网络 IO：它结束后清理临时文件，绝不 rename 到 target。
		go func() {
			<-done
			_ = os.Remove(tmp)
		}()
		return ctx.Err()
	}
	if err := os.Rename(tmp, target); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// CleanupParts 清理某规则在 localRoot 下遗留的临时文件（含旧版 .sshore-part- 命名），
// 返回清理数量。规则启动与删除时都要调用——否则崩溃或 Stop 之后它们会永远堆积。
func CleanupParts(localRoot, ruleID string) (int, error) {
	suffix := PartSuffix(ruleID)
	legacy := legacyPartSuffix(ruleID)
	n := 0
	err := filepath.WalkDir(localRoot, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // 不可读的目录跳过，不阻断清理
		}
		if d.IsDir() {
			return nil
		}
		base := filepath.Base(path)
		if strings.Contains(base, suffix) || strings.Contains(base, legacy) {
			if rmErr := os.Remove(path); rmErr == nil {
				n++
			}
		}
		return nil
	})
	return n, err
}
