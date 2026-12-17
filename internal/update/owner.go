package update

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// 自升级交接记录（与 .sshore-update.lock 分离，不改变锁文件契约）。
//
// 主进程在 ApplyAndRestart 成功后**不**提前释放 OS 排他锁（由进程退出时内核
// 自动释放），并在 ExeDir 写下 .sshore-update.owner：
//   - handoff：主进程正在准备/启动脚本，PID 是主进程；
//   - script：脚本已分离启动，PID 是脚本进程；
//
// 新实例 Acquire 取得 OS 锁后校验该记录：PID 存活且未过 deadline 则视为冲突；
// 已死亡/超时/损坏则清理后成功，避免升级脚本运行窗口内的双实例替换，也避免
// 崩溃留下永久死锁。升级脚本本身不读写该文件。
const (
	ownerFileName     = ".sshore-update.owner"
	ownerStateHandoff = "handoff"
	ownerStateScript  = "script"
	// ownerGrace 是在脚本等待旧进程退出的上限之外，给替换/启动/存活探测预留的宽限。
	ownerGrace = 30 * time.Second
)

type ownerRecord struct {
	State    string    `json:"state"`
	PID      int       `json:"pid"`
	Deadline time.Time `json:"deadline"`
}

func ownerPath(exeDir string) string {
	return filepath.Join(exeDir, ownerFileName)
}

// writeOwner 原子写入 owner 记录（同目录临时文件 + rename）。
func writeOwner(exeDir string, rec ownerRecord) error {
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return writeFileAtomic(ownerPath(exeDir), data, 0o600)
}

var errOwnerCorrupt = errors.New("升级交接记录损坏")

func readOwner(exeDir string) (ownerRecord, error) {
	raw, err := os.ReadFile(ownerPath(exeDir))
	if err != nil {
		return ownerRecord{}, err
	}
	var rec ownerRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return ownerRecord{}, fmt.Errorf("%w: %v", errOwnerCorrupt, err)
	}
	if rec.PID <= 0 || rec.Deadline.IsZero() || (rec.State != ownerStateHandoff && rec.State != ownerStateScript) {
		return ownerRecord{}, fmt.Errorf("%w: 字段非法", errOwnerCorrupt)
	}
	return rec, nil
}

// clearOwner 删除 owner 记录（不存在时静默成功）。
func clearOwner(exeDir string) {
	_ = os.Remove(ownerPath(exeDir))
}

// ownerBlocks 报告 owner 记录是否仍阻挡新的升级：存活且未超过 deadline。
// 已死亡、超时或损坏的记录会被清理并返回 false，保证不会永久死锁。
func ownerBlocks(exeDir string, now time.Time) (ownerRecord, bool) {
	rec, err := readOwner(exeDir)
	if err != nil {
		if !os.IsNotExist(err) {
			// 损坏/不可读：清理掉，避免永久卡住后续升级。
			_ = os.Remove(ownerPath(exeDir))
		}
		return ownerRecord{}, false
	}
	if now.Before(rec.Deadline) && processAlive(rec.PID) {
		return rec, true
	}
	_ = os.Remove(ownerPath(exeDir))
	return ownerRecord{}, false
}
