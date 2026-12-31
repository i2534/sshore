package main

import (
	"bytes"
	"errors"
	"fmt"
	"github.com/wailsapp/wails/v2/pkg/runtime"
	"io/fs"
	"os"
	"path/filepath"
	"sshore/internal/config"
	"time"
)

// ErrConfigReadOnly 表示配置处于只读降级状态：原配置无法读取或解析，为保护原文件，
// 本次进程内拒绝一切落盘（H5）。
var ErrConfigReadOnly = errors.New("配置处于只读降级状态，为保护原配置文件已禁止写入")

// ConfigStatus 是配置加载状态的前端契约（GetConfigStatus）。
type ConfigStatus struct {
	ReadOnly   bool   `json:"read_only"`
	Error      string `json:"error"`
	ConfigPath string `json:"config_path"`
	BackupPath string `json:"backup_path"`
	BackupOK   bool   `json:"backup_ok"`
}

// configLoadResult 是 loadOrBackupConfig 的结构化结果：调用方据此决定是否降级只读、
// 是否把错误补发给前端、以及备份文件位置（H5）。
type configLoadResult struct {
	ReadOnly   bool
	Err        error
	BackupPath string
	BackupOK   bool
}

// loadOrBackupConfig loads the config. 任何 LoadConfig 失败（文件存在但不可读/解析失败）
// 都进入只读降级；只有 os.ErrNotExist 保持原语义（首次运行时按默认配置启动）。
// 解析失败时先尝试把原文件字节级备份到 <path>.bak-<unix-ts>[-n]（O_EXCL 唯一、0600、
// 写后回读校验）；无论备份成功与否，原文件都不会被自动覆盖或改写（H5）。
func (a *App) loadOrBackupConfig(path string) (*config.AppConfig, configLoadResult) {
	cfg, err := config.LoadConfig(path)
	if err == nil {
		return cfg, configLoadResult{}
	}
	if errors.Is(err, fs.ErrNotExist) {
		// 配置缺失不是失败：保持原有「默认配置 + 正常迁移/落盘」行为。
		return config.DefaultAppConfig(), configLoadResult{}
	}
	res := configLoadResult{ReadOnly: true, Err: err}
	data, rerr := os.ReadFile(path)
	if rerr != nil {
		// 不可读：没有内容可备份，但仍必须只读降级，绝不落盘覆盖原文件。
		res.Err = fmt.Errorf("配置文件 %s 无法读取或解析（%v），本次以只读方式启动（不会覆盖原文件）: %w", path, rerr, err)
		return config.DefaultAppConfig(), res
	}
	bak, berr := writeConfigBackup(path, data)
	if berr != nil {
		res.Err = fmt.Errorf("配置文件 %s 解析失败且备份失败（%v），本次以只读方式启动（不会覆盖原文件）: %w", path, berr, err)
		return config.DefaultAppConfig(), res
	}
	res.BackupPath = bak
	res.BackupOK = true
	res.Err = fmt.Errorf("配置文件 %s 解析失败，已备份到 %s，本次以只读方式启动（不会覆盖原文件）: %w", path, bak, err)
	return config.DefaultAppConfig(), res
}

// writeConfigBackup 是备份写入的包级注入点（单测可替换以模拟备份失败，不依赖 chmod）。
var writeConfigBackup = writeConfigBackupUnique

// writeConfigBackupUnique 以 O_EXCL + 唯一后缀写 0600 备份；写后回读逐字节校验，
// 并尽力 fsync 文件与父目录。失败时清理本次半成品，绝不触碰原文件。
func writeConfigBackupUnique(path string, data []byte) (string, error) {
	base := fmt.Sprintf("%s.bak-%d", path, time.Now().Unix())
	var lastErr error
	for i := 0; i < 1000; i++ {
		cand := base
		if i > 0 {
			cand = fmt.Sprintf("%s-%d", base, i)
		}
		f, err := os.OpenFile(cand, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			if errors.Is(err, fs.ErrExist) {
				lastErr = err
				continue
			}
			return "", err
		}
		if _, werr := f.Write(data); werr != nil {
			_ = f.Close()
			_ = os.Remove(cand)
			return "", werr
		}
		_ = f.Sync() // 尽量 fsync；即使平台不支持也不影响下面的写后校验
		if cerr := f.Close(); cerr != nil {
			_ = os.Remove(cand)
			return "", cerr
		}
		got, rerr := os.ReadFile(cand)
		if rerr != nil {
			_ = os.Remove(cand)
			return "", rerr
		}
		if !bytes.Equal(got, data) {
			_ = os.Remove(cand)
			return "", errors.New("备份文件写后校验不一致")
		}
		if d, derr := os.Open(filepath.Dir(cand)); derr == nil {
			_ = d.Sync()
			_ = d.Close()
		}
		return cand, nil
	}
	return "", fmt.Errorf("无法生成唯一备份文件名: %w", lastErr)
}

// 更新服务 goroutine 与 Wails 调用线程共用此入口，避免无同步读写 cfg.App。
func (a *App) appSettings() config.AppSettings {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	if a.cfg == nil {
		return config.DefaultAppConfig().App
	}
	return a.cfg.App
}

// sftpTransport 在读锁下读 a.cfg.App.SftpTransport（cfg 未加载时回退空串 = 内置默认）。
// 供选择器懒解析配置，避免对 a.cfg.App 的裸读（最终评审 I-3）。
func (a *App) sftpTransport() string {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	if a.cfg == nil {
		return ""
	}
	return a.cfg.App.SftpTransport
}

// autoStartOnLaunch 在读锁下读 a.cfg.App.AutoStartOnLaunch（cfg 未加载时回退 false）。
// AutoStartEnabled 由 main.go 的延迟 goroutine 调用，必须与 setAppSettings 的整结构写同步
// （最终评审 I-3）。
func (a *App) autoStartOnLaunch() bool {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	if a.cfg == nil {
		return false
	}
	return a.cfg.App.AutoStartOnLaunch
}

// setAppSettings 在写锁下整体替换 a.cfg.App；锁内不做 IO，落盘由调用方在解锁后完成。
func (a *App) setAppSettings(s config.AppSettings) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if a.cfg == nil {
		a.cfg = &config.AppConfig{}
	}
	a.cfg.App = s
}

// startup context is missing (e.g. before OnStartup runs).
func (a *App) SyncWindowBackground(theme string) {
	if a.ctx == nil {
		return
	}
	if theme == "light" {
		runtime.WindowSetBackgroundColour(a.ctx, 238, 242, 247, 255) // #eef2f7 (light --bg)
	} else {
		runtime.WindowSetBackgroundColour(a.ctx, 27, 38, 54, 255) // #1b2636 (dark --bg)
	}
}

// GetSettings returns the persisted app settings (theme/font/auto-start),
// normalized so callers never receive empty/invalid values. 经 appSettings 读锁读取，
// 因为更新服务 goroutine 会写 a.cfg.App.UpdateSkippedVersion。
func (a *App) GetSettings() config.AppSettings {
	return a.appSettings()
}

// SetSettings validates and persists app settings. Invalid theme falls back to
// "system"; fontScale is clamped by AppSettings.Normalize().
func (a *App) SetSettings(s config.AppSettings) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	s.Normalize()
	if s.Theme != "dark" && s.Theme != "light" {
		s.Theme = "system"
	}
	a.mergeFrontendSettings(s)
	// 落盘在锁外：避免在持锁期间做磁盘 IO。
	if err := a.saveConfig(); err != nil {
		return err
	}
	// 保存成功后重建调度：间隔/开关/更新源的改动立即生效（Task 11 裁定 2）。
	if a.updater != nil {
		a.updater.Reconfigure()
	}
	return nil
}

// mergeFrontendSettings 用前端提交的设置更新 a.cfg.App，但保留后端归属字段
// UpdateSkippedVersion（只能由 update 服务经 saveUpdateSettings 修改）。整结构覆盖
// 会让前端旧快照把刚跳过的版本清掉（M1）。
func (a *App) mergeFrontendSettings(s config.AppSettings) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if a.cfg == nil {
		a.cfg = &config.AppConfig{}
	}
	s.UpdateSkippedVersion = a.cfg.App.UpdateSkippedVersion
	a.cfg.App = s
}

// GetConfigStatus 返回配置加载状态（H5）：前端在挂载后拉取，以只读持久提示替代
// 早于订阅丢失的 Init 日志事件。字段名是前后端契约。
func (a *App) GetConfigStatus() ConfigStatus {
	a.cfgMu.RLock()
	st := ConfigStatus{
		ReadOnly:   a.cfgReadOnly,
		ConfigPath: a.cfgPath,
		BackupPath: a.cfgBackupPath,
		BackupOK:   a.cfgBackupOK,
	}
	if a.cfgLoadErr != nil {
		st.Error = a.cfgLoadErr.Error()
	}
	a.cfgMu.RUnlock()
	if st.ConfigPath == "" {
		if p, err := config.DefaultConfigPath(); err == nil {
			st.ConfigPath = p
		}
	}
	return st
}

// configReadOnly 在读锁下返回当前进程是否处于只读降级状态。所有会改动配置的绑定
// 在入口先调用它：只读降级下不仅不落盘，也不产生内存态变更与进程/状态文件副作用。
func (a *App) configReadOnly() bool {
	a.cfgMu.RLock()
	ro := a.cfgReadOnly
	a.cfgMu.RUnlock()
	return ro
}

// GetSftpUI 返回 SFTP 视图状态（最后路径 + 双侧排序），非法值已归一：排序键只认
// name|size|modTime，方向恒为 ±1，LastRemoteDirs 保证非 nil（前端不能拿到 null）。
//
// 并发红线（规格 §6.3.4 红线 2）：读锁内**只做值拷贝**，Normalize() 在解锁
// **之后**调用。Normalize 会给 nil map 赋新 map 头 —— 一旦经共享结构原地归一
// （`a.cfg.SftpUI.Normalize()`），那是对共享结构的原地写：与同时持 RLock 的
// snapshotConfig（`cp := *a.cfg` 会读该字段）以及锁外正在跑的 TOML 编码构成数据
// 竞争（实测：该形状下 -race 报 8 处 DATA RACE）。值拷贝 + 解锁后归一是零成本且
// 更耐改的形状（将来把 `s := a.cfg.SftpUI` 换成指针读也不会引入原地写）。
// a.cfg == nil（App 尚未 Init / startup）时返回归一化零值，绝不 panic。
func (a *App) GetSftpUI() config.SftpUIState {
	a.cfgMu.RLock()
	if a.cfg == nil {
		a.cfgMu.RUnlock()
		s := config.SftpUIState{}
		s.Normalize()
		return s
	}
	s := a.cfg.SftpUI
	a.cfgMu.RUnlock()
	s.Normalize()
	return s
}

// SaveSftpUI 归一并落盘 SFTP 视图状态（规格 §9 / §6.3.5）。
//
// 锁与 IO 规约：Normalize() 在加写锁**之前**完成（同 GetSftpUI 的理由，锁内绝不碰
// map 头）；写锁内只做「nil 守卫 + 整结构赋值」，绝不做 IO；落盘在解锁之后。
// 锁内的 nil 守卫照 setAppSettings —— App 未 Init 时 a.cfg 为 nil，少了它这里就是
// 空指针，而 Wails dispatcher 会把 panic 静默 recover，前端只看到「点了没反应、
// 也不报错」（规格 §6.3.4 BF13）。
//
// 语义是**整结构覆盖**：只给 sort 四字段的 state 会把路径字段清零。前端
// saveSnapshot() 必须先 GetSftpUI 读回、只覆盖 sort 四字段再整结构写回（§6.3.3）；
// 由 TestSaveSftpUIWholeStructOverwriteIsPinned 固化，改动此处须同步改前端契约。
func (a *App) SaveSftpUI(s config.SftpUIState) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	s.Normalize()
	a.cfgMu.Lock()
	if a.cfg == nil {
		a.cfg = &config.AppConfig{}
	}
	a.cfg.SftpUI = s
	a.cfgMu.Unlock()
	return a.saveConfig()
}

// forwardCtrl / syncCtrl 返回已装配的控制器。与 sftpCtrl 同一成因与同一条铁律：
// 应用启动尚未完成（main.go 的 app.Init 还没跑）时必须返回明确错误 / 空值，绝不能
// nil 解引用 panic —— 它会被 Wails dispatcher 的 recover 静默吞掉，前端只看到

// 若直接序列化 a.cfg，toml 编码器会与另一侧的写竞争（Task 11 fix round 2）。
func (a *App) snapshotConfig() *config.AppConfig {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	if a.cfg == nil {
		return nil
	}
	cp := *a.cfg
	return &cp
}

func (a *App) saveConfig() error {
	// M1：saveMu 覆盖「快照 + 编码 + 写盘 rename」全过程；快照也在锁内取，
	// 保证并发保存时磁盘最终态一定是最后一次稳定内存态，旧快照不可能后写覆盖新快照。
	// 锁序固定为 saveMu → cfgMu（其它路径不得在持有 cfgMu 时调 saveConfig）。
	a.saveMu.Lock()
	defer a.saveMu.Unlock()
	a.cfgMu.RLock()
	readOnly := a.cfgReadOnly
	p := a.cfgPath
	a.cfgMu.RUnlock()
	if readOnly {
		return ErrConfigReadOnly
	}
	if p == "" {
		dp, err := config.DefaultConfigPath()
		if err != nil {
			return err
		}
		p = dp
		a.cfgMu.Lock()
		if a.cfgPath == "" {
			a.cfgPath = p
		}
		a.cfgMu.Unlock()
	}
	// 先在读锁下取快照，再用副本落盘：避免与 setAppSettings/saveUpdateSettings
	// 的整结构写并发读写 a.cfg（Task 11 fix round 2）。锁内不做 IO。
	snap := a.snapshotConfig()
	if snap == nil {
		return errors.New("配置尚未加载，无法保存")
	}
	return saveConfigToDisk(p, snap)
}

// saveConfigToDisk 是落盘调用的包级注入点：生产恒为 config.SaveConfig；单测用它
// 制造"首个保存已取快照但尚未写完"的窗口，确定性地验证 saveMu 串行化（M1）。
var saveConfigToDisk = config.SaveConfig

// setTunnelEnabled 按 ID 定点更新 Enabled（H7），返回是否命中。写锁内只构造新切片，
