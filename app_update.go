package main

import (
	"errors"
	"github.com/wailsapp/wails/v2/pkg/runtime"
	"sshore/internal/config"
	"sshore/internal/forward"
	"sshore/internal/update"
	"time"
)

// GetUpdateInfo 返回当前更新状态快照（seq 供前端丢弃迟到载荷）。
func (a *App) GetUpdateInfo() update.UpdateInfo {
	if a.updater == nil {
		return update.UpdateInfo{State: update.StateDisabled, Current: Version, Source: update.DefaultSource}
	}
	return a.updater.Info()
}

// CheckUpdate 执行一次检查；manual=true 绕过门卫与调度约束。
func (a *App) CheckUpdate(manual bool) (update.UpdateInfo, error) {
	if a.updater == nil || a.ctx == nil {
		return a.GetUpdateInfo(), errors.New("更新服务未初始化")
	}
	return a.updater.Check(a.ctx, manual)
}

// StartUpdateDownload 在 available/verify-failed/io-failed 上启动下载。
func (a *App) StartUpdateDownload() error {
	if a.updater == nil || a.ctx == nil {
		return errors.New("更新服务未初始化")
	}
	return a.updater.StartDownload(a.ctx)
}

// CancelUpdateDownload 取消在飞下载；没有在飞下载时返回 false（幂等）。
func (a *App) CancelUpdateDownload() bool {
	if a.updater == nil || a.ctx == nil {
		return false
	}
	return a.updater.CancelDownload()
}

// ApplyUpdateAndRestart 拉起替换脚本并退出应用。只有脚本成功启动才退出；
// 失败（锁被占、校验不过等）必须原样返回错误让前端展示，绝不静默退出。
func (a *App) ApplyUpdateAndRestart() error {
	if a.updater == nil || a.ctx == nil {
		return errors.New("更新服务未初始化")
	}
	if err := a.updater.ApplyAndRestart(a.ctx); err != nil {
		return err
	}
	runtime.Quit(a.ctx)
	return nil
}

// DiscardUpdateDownload 删除待安装文件与 sidecar，回到 available / idle。
func (a *App) DiscardUpdateDownload() error {
	if a.updater == nil || a.ctx == nil {
		return errors.New("更新服务未初始化")
	}
	return a.updater.DiscardPending()
}

// SkipUpdateVersion 记录「跳过此版本」，只经 Save 写配置（避免前端快照回写清掉它）。
func (a *App) SkipUpdateVersion(version string) error {
	if a.updater == nil || a.ctx == nil {
		return errors.New("更新服务未初始化")
	}
	return a.updater.SkipVersion(version)
}

// ClearSkippedUpdate 清掉「跳过此版本」并立刻重查。
func (a *App) ClearSkippedUpdate() error {
	if a.updater == nil || a.ctx == nil {
		return errors.New("更新服务未初始化")
	}
	return a.updater.ClearSkipped()
}

// OpenReleasePage 用系统浏览器打开发布页；未启动（ctx 缺失）时返回错误而不是 panic。
func (a *App) OpenReleasePage() error {
	if a.ctx == nil {
		return errors.New("应用未初始化")
	}
	runtime.BrowserOpenURL(a.ctx, Repo+"/releases")
	return nil
}

// appSettings 在读锁下返回 a.cfg.App 的副本；cfg 尚未加载时回退到默认设置。

// updateSettings 经 appSettings 直读配置子集（不经前端快照），供更新服务读取。
func (a *App) updateSettings() update.Settings {
	s := a.appSettings()
	return update.Settings{
		Auto:     s.UpdateCheckAuto,
		Interval: time.Duration(s.UpdateCheckIntervalHours) * time.Hour,
		Source:   s.UpdateSource,
		Skipped:  s.UpdateSkippedVersion,
	}
}

// saveUpdateSettings 只写 UpdateSkippedVersion 并落盘：跳过版本只由后端读写，
// 前端快照全量回写绝不能把它清掉（Task 10 裁定 5）。加锁改字段、解锁后落盘，
// 避免在持锁期间做磁盘 IO。
func (a *App) saveUpdateSettings(s update.Settings) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	a.cfgMu.Lock()
	if a.cfg == nil {
		a.cfg = config.DefaultAppConfig()
	}
	a.cfg.App.UpdateSkippedVersion = s.Skipped
	a.cfgMu.Unlock()
	return a.saveConfig()
}

// logUpdate 把更新服务的诊断信息（门卫原因 / 限流 / 自动检查失败）转发到前端日志面板。
func (a *App) logUpdate(msg string) {
	a.emitEvent(forward.Event{
		SourceType: "system",
		SourceID:   "update",
		TS:         time.Now().Format(time.RFC3339),
		Level:      "info",
		Message:    msg,
	})
}
