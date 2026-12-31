package app

import (
	"context"
	"errors"
	"fmt"
	"github.com/wailsapp/wails/v2/pkg/runtime"
	"net"
	"net/http"
	"os"
	"path/filepath"
	gosruntime "runtime"
	"sshore/internal/clipboard"
	"sshore/internal/config"
	"sshore/internal/forward"
	"sshore/internal/osutil"
	"sshore/internal/preset"
	"sshore/internal/sftp"
	"sshore/internal/sync"
	"sshore/internal/update"
	stdsync "sync"
	"time"
)

type App struct {
	ctx     context.Context
	forward *forward.Ctrl
	sftp    *sftp.Ctrl
	cfg     *config.AppConfig
	cfgPath string
	sync    *sync.Ctrl

	// saveMu 串行化 saveConfig 的「取快照 + 编码 + 写临时文件 + rename」。
	// 仅靠 cfgMu 取快照保证不了落盘顺序：两个并发保存各自取快照后锁外写盘，
	// 先取的旧快照可能后 rename 覆盖新快照（M1 丢更新）。saveMu 必须覆盖整个
	// 落盘过程，且快照也在 saveMu 内取，才能保证最后一次落盘看到最新内存态。
	saveMu stdsync.Mutex

	// 配置加载状态（H5）：由 cfgMu 保护。cfgReadOnly 一旦置真，本次进程生命周期内
	// 所有 saveConfig 一律拒绝，绝不覆盖无法读取/解析的原始配置文件。
	cfgReadOnly   bool
	cfgBackupPath string
	cfgBackupOK   bool

	// cfgMu 保护 cfg.App、cfg.SftpUI、locations 与 Tunnels/Syncs。
	//
	// cfg.App：更新服务 goroutine（Config/Save 回调）读、Wails 调用线程
	// （GetSettings/SetSettings）写。setAppSettings 是**整结构赋值**，因此任何对
	// a.cfg.App 子字段的裸读都会与它构成数据竞争 —— 所有读点都必须经过受锁的
	// appSettings / autoStartOnLaunch / sftpTransport（Task 11 fix round 1；
	// 裸读 sftpTransport / AutoStartOnLaunch 由最终评审 I-3 收口）。
	//
	// cfg.SftpUI 与 locations 三段（Bookmarks/LocalRecent/RemoteRecent）的锁规约
	// （规格 §6.3.4 红线 3 / §6.3.5）：四个写入函数 AddBookmark / RemoveBookmark /
	// AddLocalRecent / AddRemoteRecent（含内部 recordRecentSFTP）一律
	//   ① 写锁内**只构造新值**（新 slice / 新 map 后整结构赋值），锁内绝不做 IO；
	//   ② 解锁后再 saveConfig()；changed == false 时直接 return nil（不写盘）。
	// 为什么必须构造新值：snapshotConfig() 是**浅拷贝**（`cp := *a.cfg`），slice 的
	// 底层数组与 map 的内容会被锁外的 TOML 编码共享 —— 原地复用 `x[:0]` /
	// `append(a.cfg.X, ...)` / 原地写 `LastRemoteDirs[host]` 都与该编码并发，
	// 是真的数据竞争（-race 可复现），裸 `&config.AppConfig{}` 上还是 nil map panic。
	//
	// Tunnels/Syncs 同一规约（A1）：CreateTunnel / UpdateTunnel / DeleteTunnel /
	// CreateSyncRule / UpdateSyncRule / DeleteSyncRule 与内部 setTunnelEnabled /
	// setSyncRuleEnabled 在写锁内**只构造新 slice**（copy 后 append/替换/删除，整字段
	// 赋值），锁内绝不做 IO、绝不调 forward/sync 控制器的 Start/Stop（进程操作可能
	// 阻塞）；Stop 与 saveConfig 一律在解锁之后。读点（ListTunnels / ListSyncRules /
	// findTunnel / findSyncRule / AutoStartEnabled / OnShutdown / ResolveSyncConflict）
	// 一律 RLock 下取快照（新 slice）再在锁外使用。CheckRemoteConflict 是纯函数，
	// 在写锁内基于受保护的当前 slice 做查重，与赋值原子完成（避免查-改间隙）。
	//
	// 铁律：锁内只允许调 *Locked 系列私有 helper，**禁止调公开绑定**
	// （AddRemoteRecent 等）。cfgMu 是不可重入的 RWMutex，同锁重入即死锁 ——
	// 表现是测试 hang 到 timeout，而不是报错。
	cfgMu stdsync.RWMutex
	// tunnelRev/syncRev 由 cfgMu 保护：Update* 每次成功改写时递增，
	// Start* 取快照时记录，启动完成后校验未被改写（H7 TOCTOU）。
	tunnelRev uint64
	syncRev   uint64

	// H2: startup 早于 Init 注入 emit，加载错误先记录于此，Init 时补发事件。
	// emitMu 保护 emit：startup 在 Init 之前就启动了 updater goroutine（它会调
	// logUpdate → 读 emit），而 Init 才写 emit —— 无同步就是数据竞争（M7）。
	emitMu     stdsync.RWMutex
	emit       func(forward.Event)
	cfgLoadErr error

	// 深搜取消表：id → cancel。app.go 已 import "sshore/internal/sync"，
	// 标准库互斥锁必须用 stdsync 别名，否则与 sync.Ctrl 冲突。
	searchMu      stdsync.Mutex
	searchCancels map[string]searchCancelEntry
	searchSeq     uint64

	// H2 同构：startup 阶段发现的预设文件问题（首次生成失败 / 坏文件），
	// Init 时 emit 补发，前端日志面板可见。
	// presetsPath/presetsErr 由 cfgMu 保护（H9）。
	presetsPath string
	presetsErr  error

	// updater 是更新检查/下载状态机。构造在 startup(ctx) 而不是 Init：
	// Init 没有 ctx，且 app_test 直接调用 Init 的路径很多，在那里起后台 goroutine
	// 会污染测试且无人 Shutdown（Task 11 裁定 1）。
	updater *update.Service

	// sftpReady 由 Init 在 a.sftp 装配完成后关闭；startup 的崩溃恢复 goroutine
	// 等它再调 RecoverSwaps（startup 时 a.sftp 尚未初始化，main.go 的顺序是
	// startup → Init）。sftpReadyOnce 保证多次 Init 也只关闭一次。
	sftpReady     chan struct{}
	sftpReadyOnce stdsync.Once
}

var (
	// Version/Repo 由构建注入（-X main.Version=...），未注入时用默认值。
	Version = "dev"
	Repo    = "https://github.com/i2534/sshore"
)

// searchCancelEntry 是深搜取消表的一项：token 唯一标识本次搜索，
// cleanup 只在 token 仍是当前记录时删除，避免误杀复用同 ID 的新搜索（M13）。
type searchCancelEntry struct {
	token  uint64
	cancel context.CancelFunc
}

// appTitle 返回主窗口标题："SSHore <版本>"。版本取自构建注入的 Version
// （未注入时为 dev），使发布包与开发态窗口标题都带版本号（见 Makefile LDFLAGS）。
func appTitle() string { return "SSHore " + Version }

// AppTitle 返回主窗口标题（供根目录 main.go 调用）。
func AppTitle() string { return appTitle() }

// AppInfo 供前端「帮助」展示的应用元信息。
type AppInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
	Repo    string `json:"repo"`
}

func NewApp() *App {
	return &App{}
}

// Startup 初始化 App 运行时上下文、配置与更新服务（供根目录 main.go 调用）。
func (a *App) Startup(ctx context.Context) { a.startup(ctx) }

func (a *App) startup(ctx context.Context) {
	a.ctx = ctx
	p, _ := config.DefaultConfigPath()
	cfg, loadRes := a.loadOrBackupConfig(p)
	// H9：迁移与落盘必须在发布 a.cfg（加 cfgMu）之前完成，全部作用于局部 cfg；
	// 预设路径/错误同样先算好，再在锁内一次性发布，避免无锁写 a.cfg/presetsPath。
	readOnly := loadRes.ReadOnly
	// 迁移落盘放在 startup 而不是 LoadConfig：读函数不写盘（且文件不存在时
	// LoadConfig 会提前 return，迁移根本不会被触发）。internal/config 没有 dirty
	// 机制，所以这里显式保存一次；MigrateLegacyRecents 幂等，后续启动是 no-op。
	// 只读降级时只做内存迁移，绝不写盘（H5）。
	migrated := config.MigrateLegacyRecents(cfg)
	if migrated && !readOnly {
		_ = config.SaveConfig(p, cfg)
	}
	// 预设文件只在"不存在"时生成一次；之后永不改写（用户的注释/顺序必须永久保留）。
	// 判据是**文件存在性**，不是某个标记字段 —— "删条目"与"删文件"语义不同，见 README。
	pp, perr := config.DefaultPresetsPath()
	var presetsErr error
	if perr != nil {
		presetsErr = perr
	} else if _, statErr := os.Stat(pp); errors.Is(statErr, os.ErrNotExist) {
		// 只读降级时跳过默认预设生成写盘（H5：降级态不产生任何配置目录写入）。
		if !readOnly {
			if werr := config.SavePresets(pp, config.PresetsTemplate(toConfigPresets(preset.Defaults()))); werr != nil {
				presetsErr = fmt.Errorf("生成默认预设文件 %s 失败: %w", pp, werr)
			}
		}
	} else if _, lerr := config.LoadPresets(pp); lerr != nil {
		// 坏文件：只记录、只降级，绝不覆盖用户文件
		presetsErr = lerr
	}
	a.cfgMu.Lock()
	a.cfg = cfg
	a.cfgPath = p
	a.cfgReadOnly = loadRes.ReadOnly
	a.cfgLoadErr = loadRes.Err
	a.cfgBackupPath = loadRes.BackupPath
	a.cfgBackupOK = loadRes.BackupOK
	a.presetsPath = pp
	a.presetsErr = presetsErr
	a.cfgMu.Unlock()
	// Task 13（spec D14）：清理 >7 天且名字含 PartMarker 的本地传输临时文件。
	// 进程崩溃后登记的 knownParts 随进程消失，这些 .part 只能靠陈旧清理兜底。
	//
	// ⚠️ 必须后台执行：本清理会递归扫描 cfg.LocalRecent 里的每个历史目录，而那个列表可能
	// 含盘根（C:\ / D:\）与失效网络盘（Z:\）。win10 真机实测（最近位置含 C:\、
	// C:\Windows\system32、C:\Users\lan、Z:\）这一步耗时 **13.9s**。它一旦同步执行，
	// main.go 里紧随 startup() 的 app.Init()（建立 a.sftp 等控制器）就会被拖到十几秒后；
	// 而这段时间内窗口已渲染、按钮可点、a.sftp 仍是 nil —— 绑定调用 nil 解引用 panic，
	// 又被 Wails dispatcher 的 recover 静默吞掉，用户看到的是「点连接毫无反应、不报错、
	// 状态不变」（2026-09-20 真机定位）。清理只是兜底动作，绝不该挡在控制器装配之前。
	// 目录快照在此同步取出：后台 goroutine 不再触碰 a.cfg，避免与后续设置写入竞争。
	go cleanupStaleLocalPartsAt(a.localRecentPaths())
	// 剪贴板临时目录的陈旧清理（>1 小时）。同样必须后台执行，并且必须走包级注入点
	// cleanupClipboardTempDirsAt —— 否则任何调用 a.startup(...) 的测试（含既有
	// TestStartupDoesNotBlockOnStalePartCleanup）都会真去扫删开发机的 /tmp。
	go func() {
		if _, err := cleanupClipboardTempDirsAt(os.TempDir(), time.Hour, time.Now()); err != nil {
			_ = err // 静默：清理只是兜底；startup 期 a.emit 尚未注入，无处记日志
		}
	}()
	// A8: 启动时恢复上次崩溃遗留的 backup-swap journal（OnShutdown 的恢复只覆盖
	// 正常退出路径；崩溃/强杀后的残留 swap 只能靠下次启动收敛）。必须异步：
	// RecoverSwaps 会按条目拨号主机，不可达主机的连接超时会挡住 startup（与上面
	// .part 清理同一成因）。a.sftp 在紧随其后的 Init 里装配，goroutine 等 sftpReady
	// 信号（Init 关闭它，close happens-after a.sftp 写入，读 a.sftp 无竞争）；
	// ctx 取消（应用退出）时放弃等待，绝不 leak 到永久阻塞。
	if a.sftpReady == nil {
		a.sftpReady = make(chan struct{})
	}
	go func() {
		select {
		case <-a.sftpReady:
		case <-ctx.Done():
			return
		}
		n, err := recoverSwapsAtStartup(a.sftp)
		if err != nil {
			a.logf("启动恢复 swap journal 失败: %v", err)
		} else if n > 0 {
			a.logf("启动恢复了 %d 处中断提交", n)
		}
	}()
	// 更新服务：注入全部外部依赖（HTTP/进程/配置读写/事件通道），Init 做残留自检
	// 与轮询调度。必须放在 startup —— 这里才有 ctx，且 Init 会被测试直接调用。
	a.updater = update.New(update.Options{
		Goos: gosruntime.GOOS, Goarch: gosruntime.GOARCH,
		Version: Version, ExePath: exePath(),
		Doer: &http.Client{Transport: &http.Transport{
			Proxy: update.ProxyFunc(func() string { return a.appSettings().UpdateProxy }),
			DialContext: (&net.Dialer{
				Timeout:   15 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   15 * time.Second,
			ResponseHeaderTimeout: 30 * time.Second,
			IdleConnTimeout:       90 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
			ForceAttemptHTTP2:     true,
		}},
		Launch:  update.StartDetached,
		Acquire: update.Acquire,
		Emit:    func(event string, payload any) { runtime.EventsEmit(a.ctx, event, payload) },
		Log:     a.logUpdate,
		Config:  a.updateSettings,
		Save:    a.saveUpdateSettings,
	})
	a.updater.Init(ctx)
}

// localRecentPaths 返回 cfg.LocalRecent 里去重后的本地目录快照。
// 只在 startup 同步调用一次，之后交给后台清理，避免后台 goroutine 读 a.cfg 与

// 不可读/不存在的目录静默跳过，绝不阻断启动。
//
// 声明为包级变量：单测用它注入阻塞实现，钉住「startup 不被这步挡住」这条回归
// （见 TestStartupDoesNotBlockOnStalePartCleanup）。
var cleanupStaleLocalPartsAt = func(roots []string) {
	now := time.Now()
	for _, root := range roots {
		_, _ = sftp.CleanupStaleLocalParts(root, now)
	}
}

// cleanupClipboardTempDirsAt 清理剪贴板临时目录（sshore-clip-*）中超过 minAge 的残留。
//
// 这些目录在写入剪贴板后**不能**立即删除：CF_HDROP 里存的是路径引用，粘贴那一刻
// 资源管理器才去读文件。因此只能靠下一次启动兜底回收（1 小时门槛见设计 §4.3）。
//
// 声明为包级变量：单测注入假实现，钉住「startup 走注入点」这条约束
// （见 TestStartupCleanupIsInjectable）——直接调真函数会让既有的 startup 测试
// 真去扫删开发机的 /tmp。
var cleanupClipboardTempDirsAt = clipboard.CleanStaleTempDirs

// recoverSwapsAtStartup 是启动崩溃恢复的包级注入点（同 cleanupStaleLocalPartsAt
// 风格）：单测注入计数 fake 钉住「startup 接线了 RecoverSwaps」，避免真去拨号
// 主机。生产恒走 Ctrl.RecoverSwaps（internal/sftp 的 journal 恢复门面）。
var recoverSwapsAtStartup = func(c *sftp.Ctrl) (int, error) { return c.RecoverSwaps() }

// Init wires controllers. emit forwards subsystem events to the frontend.
// forward needs a Spawner (long-lived ssh -N); sftp needs a blocking Runner (one-shot ops).
func (a *App) Init(emit func(forward.Event)) {
	a.setEmit(emit)
	a.forward = forward.NewCtrl(osutil.NewSpawner(), emit, nil)
	// 选择器懒解析配置（Task 5）：app_test 直接构造时 a.cfg 可能为 nil，
	// 闭包必须回退内置默认而不是 panic（三审 R11）。
	a.sftp = sftp.NewCtrlWith(osutil.NewRunner(), emit, a.sftpTransport)
	if dir := stateDir(); dir != "" {
		a.sftp.SetJournalDir(dir) // Task 8 的 backup-swap journal（S6）
	}
	// A8: a.sftp 装配完成，通知 startup 的崩溃恢复 goroutine 可以工作了。
	a.sftpReadyOnce.Do(func() {
		if a.sftpReady != nil {
			close(a.sftpReady)
		}
	})
	transfer, lister := sync.NewSftpAdapter(a.sftp)
	a.sync = sync.NewCtrl(sync.Deps{
		Spawner:  osutil.NewStreamer(),
		Runner:   osutil.NewCtxRunner(),
		Transfer: transfer,
		ListMany: lister,
		// M5：~ / ~/... 规则在每次连接尝试开头经 sftp.Ctrl.Home 解析为远端绝对根，
		// 不改配置；未注入 Home 时这类规则会进 error。
		Home:     sync.SftpHome(a.sftp),
		Emit:     emit,
		StateDir: stateDir(),
	})
	a.cfgMu.Lock()
	if a.cfg == nil {
		a.cfg = &config.AppConfig{}
	}
	loadErr := a.cfgLoadErr
	presetsErr := a.presetsErr
	a.cfgMu.Unlock()
	// H2: startup 阶段发现的配置损坏延迟到这里发事件（此时 emit 已可用）。
	// 注意：前端订阅 log 事件可能更晚，该事件属尽力而为；可靠的用户可见保障
	// 是 .bak 备份文件 + 空配置，错误详情同时保留在 cfgLoadErr 中。
	if loadErr != nil {
		a.emitEvent(forward.Event{
			SourceType: "system",
			SourceID:   "app",
			TS:         time.Now().Format(time.RFC3339),
			Level:      "error",
			Message:    loadErr.Error(),
		})
	}
	// 预设文件的问题同样补发（坏文件只降级不覆盖，用户需要看到原因）
	if presetsErr != nil {
		a.emitEvent(forward.Event{
			SourceType: "system",
			SourceID:   "app",
			TS:         time.Now().Format(time.RFC3339),
			Level:      "error",
			Message:    presetsErr.Error(),
		})
	}
}

// setEmit 注入事件出口；与 emitEvent / logf / logUpdate 的读取用 emitMu 同步（M7）。
func (a *App) setEmit(emit func(forward.Event)) {
	a.emitMu.Lock()
	a.emit = emit
	a.emitMu.Unlock()
}

// emitEvent 在锁下取当前 emit 回调后在锁外调用，避免回调反向调用 App 时与 emitMu 互锁。
func (a *App) emitEvent(e forward.Event) {
	a.emitMu.RLock()
	fn := a.emit
	a.emitMu.RUnlock()
	if fn != nil {
		fn(e)
	}
}

// GetAppInfo returns app metadata (name/version/repo) for the help panel.
func (a *App) GetAppInfo() AppInfo {
	return AppInfo{Name: "SSHore", Version: Version, Repo: Repo}
}

// ─── 更新检查与下载（Task 11）──────────────────────────────────────────────
// 契约见 spec §5.2；9 个绑定全部 nil 安全：测试直接构造的 App{} 没走 startup，
// a.updater 与 a.ctx 都可能为 nil，必须返回 disabled 快照或明确错误，绝不 panic。

// exePath 返回当前可执行文件绝对路径；失败返回空串（调用方按空路径降级处理）。
func exePath() string {
	p, err := os.Executable()
	if err != nil {
		return ""
	}
	return p
}

// SyncWindowBackground aligns the native window background with the active theme
// so the light theme doesn't leave a dark window edge. Best-effort: no-op if the

func (a *App) OnShutdown() {
	// OnShutdown 可能早于 Init 被调用（Wails 生命周期边界），此时 cfg 与三个
	// 控制器都可能为 nil，必须逐项守卫而不是直接解引用。
	// 1. 先停同步规则并关闭探测进程
	if a.sync != nil {
		// A1: 锁内快照后再迭代（Stop 可能阻塞，绝不持 cfgMu）。
		for _, rule := range a.syncsSnapshot() {
			_ = a.sync.Stop(rule.ID)
		}
	}
	if a.forward != nil {
		a.forward.OnShutdown()
	}
	// 2. SFTP 生命周期：**顺序是硬约束**（Task 13 / 技术审核 M5，修复轮 1 / F2），
	//    但静默是**有界**的（修复轮 2 / D1）——GoBackend.CloseAll 内部按固定顺序收尾：
	//    先置 closing 拒绝新传输、并在 closeGrace（默认 5s）内等在飞传输自然结束；
	//    宽限期内未结束就强停：取消后端级 transferCtx（中断无界的取额度排队/扫描相）
	//    并关闭全部会话（中断阻塞中的网络 IO）；最后清掉已知 .part（CleanupParts 在关
	//    会话之后自己取新会话）。有界等待是退出 liveness 的硬要求：对端活着但卡死时
	//    传输可能永不返回，无界 Wait 会把退出押在 ssh 的 ServerAlive 超时上。
	//
	//    CloseAll 返回后做 journal 恢复，但**只在正常路径上**才保证没有在飞提交了：
	//    强停路径下某次提交可能恰好停在 rename(target→bak) 与 rename(part→target)
	//    之间，于是恢复探测仍可能撞上这次被强停的提交 —— 这正是有界退出换来的取舍。
	//    RecoverSwaps 因此只按 journal 条目与两端实际存在情况收敛（W0 只删"两端都不
	//    存在/都回滚干净"的条目，能回滚就回滚），绝不把这种条目当成"从未发生"清掉。
	//    顺序颠倒（有传输在飞时先删 .part，或不等静默就恢复）会留下 target 缺失、
	//    bak 残存、journal 条目被清的现场。
	if a.sftp != nil {
		a.sftp.CloseAll()
		// journal 条目自带 host/user；恢复按 (host,user) 分组、只探条目自己的主机。
		// 归属为空的旧条目跳过；主机不可达的那组条目原样保留（下次再试），绝不误清。
		if n, err := a.sftp.RecoverSwaps(); err != nil {
			a.logf("恢复 swap journal 失败: %v", err)
		} else if n > 0 {
			a.logf("恢复了 %d 处中断提交", n)
		}
	}
	// 3. 更新服务：停轮询与在飞下载。OnShutdown 可能早于 startup 被调用，必须守卫。
	if a.updater != nil {
		a.updater.Shutdown()
	}
	if a.cfg != nil && !a.configReadOnly() {
		_ = a.saveConfig()
	}
}

// logf 发一条 system 事件（emit 未接线时静默），供生命周期路径上报不阻断启动/退出的异常。
func (a *App) logf(format string, args ...any) {
	a.emitEvent(forward.Event{
		SourceType: "system",
		SourceID:   "app",
		TS:         time.Now().Format(time.RFC3339),
		Level:      "warn",
		Message:    fmt.Sprintf(format, args...),
	})
}

// 适配器只有一处定义：internal/sync/adapters.go 的 NewSftpAdapter（见 Task 10）。
// 这里不要重复定义，否则 Task 16 的 E2E 测试还要再写一份。

// stateDir 与 DefaultConfigPath 同源：<UserConfigDir>/sshore/state。
func stateDir() string {
	p, err := config.DefaultConfigPath()
	if err != nil {
		return filepath.Join(os.TempDir(), "sshore-state")
	}
	return filepath.Join(filepath.Dir(p), "state")
}
