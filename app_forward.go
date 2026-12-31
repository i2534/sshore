package main

import (
	"errors"
	"fmt"
	"sshore/internal/config"
	"sshore/internal/forward"
	"sshore/internal/importer"
	"time"
)

func (a *App) ListHosts() []string {
	path, err := config.FindSSHConfigPath()
	if err != nil {
		return []string{}
	}
	hosts, err := config.EnumerateHosts(path)
	if err != nil {
		return []string{}
	}
	out := make([]string, 0, len(hosts))
	for _, h := range hosts {
		out = append(out, h.Alias)
	}
	return out
}

// ListHostsDetailed 返回经 ssh -G 权威富化（hostname/user/port/proxyjump）的
// 主机列表。单个 alias 的 -G 失败/超时静默回退库值；≤8 并发、单次 ≤5s。
func (a *App) ListHostsDetailed() []config.Host {
	path, err := config.FindSSHConfigPath()
	if err != nil {
		return []config.Host{}
	}
	hosts, err := config.EnumerateHostsDetailed(path, nil)
	if err != nil {
		return []config.Host{}
	}
	return hosts
}

func (a *App) ListTunnels() []config.Tunnel {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	if a.cfg == nil {
		return []config.Tunnel{}
	}
	out := make([]config.Tunnel, len(a.cfg.Tunnels))
	copy(out, a.cfg.Tunnels)
	return out
}

// tunnelsSnapshot / syncsSnapshot 在读锁下复制一份 slice（新底层数组），供锁外
// 迭代使用（AutoStartEnabled / OnShutdown）。与 snapshotConfig 的浅拷贝不同，
// 这里连 slice 内容一起拷走：迭代期间发生的任何写入都换的是新数组，互不影响。
func (a *App) tunnelsSnapshot() []config.Tunnel {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	if a.cfg == nil {
		return nil
	}
	out := make([]config.Tunnel, len(a.cfg.Tunnels))
	copy(out, a.cfg.Tunnels)
	return out
}

// 「点了没反应、也没有报错」（2026-09-20 真机定位）。
func (a *App) forwardCtrl() (*forward.Ctrl, error) {
	if a.forward == nil {
		return nil, errors.New("端口转发尚未就绪（应用仍在初始化），请稍后重试")
	}
	return a.forward, nil
}

// TunnelStates 返回各隧道运行态（id → state 字符串），供前端四态圆点渲染。
func (a *App) TunnelStates() map[string]string {
	c, err := a.forwardCtrl()
	if err != nil {
		return map[string]string{}
	}
	return c.States()
}

func (a *App) CreateTunnel(t config.Tunnel) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	if err := forward.ValidateTunnel(t); err != nil {
		return err
	}
	if t.ID == "" {
		t.ID = config.NewTunnelID()
	}
	a.cfgMu.Lock()
	if a.cfg == nil {
		a.cfg = &config.AppConfig{}
	}
	// M7: 接线远端转发端口冲突检查——(host, bind, port) 已被其他规则占用即拒绝，
	// 与 mode 无关（spec §4.5）。纯函数，写锁内基于受保护的当前 slice 查重，
	// 与下面的赋值原子完成（避免查-改间隙被并发创建钻空子）。
	if err := forward.CheckRemoteConflict(a.cfg.Tunnels, t); err != nil {
		a.cfgMu.Unlock()
		return err
	}
	// A1: 构造新数组（拷旧 + 追加）后整字段赋值；绝不原地 append（cap 有余量时
	// 会写进 snapshotConfig 浅拷贝共享的底层数组，与锁外 TOML 编码构成数据竞争）。
	nt := make([]config.Tunnel, 0, len(a.cfg.Tunnels)+1)
	nt = append(nt, a.cfg.Tunnels...)
	nt = append(nt, t)
	a.cfg.Tunnels = nt
	a.cfgMu.Unlock()
	return a.saveConfig()
}

// UpdateTunnel replaces an existing tunnel (matched by ID) with updated fields.
// If the tunnel is running, it is stopped first because the config changed.
func (a *App) UpdateTunnel(t config.Tunnel) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	fc, ferr := a.forwardCtrl()
	if ferr != nil {
		return ferr
	}
	if err := forward.ValidateTunnel(t); err != nil {
		return err
	}
	a.cfgMu.Lock()
	if a.cfg == nil {
		a.cfgMu.Unlock()
		return errors.New("tunnel not found")
	}
	idx := -1
	for i, e := range a.cfg.Tunnels {
		if e.ID == t.ID {
			idx = i
			break
		}
	}
	if idx < 0 {
		a.cfgMu.Unlock()
		return errors.New("tunnel not found")
	}
	// M7: 改动前查重——CheckRemoteConflict 跳过 e.ID==t.ID，保留自身键可放行。
	if err := forward.CheckRemoteConflict(a.cfg.Tunnels, t); err != nil {
		a.cfgMu.Unlock()
		return err
	}
	// 编辑即停用：运行中的隧道会先被停止；即使前端快照里带着旧的 Enabled=true
	// （或并发 Stop 刚把它置 false），也绝不把 Enabled=true 写回成"配置说在跑但进程已停"。
	t.Enabled = false
	// A1: 拷旧数组后替换，整字段赋值；锁内无 IO。
	nt := make([]config.Tunnel, len(a.cfg.Tunnels))
	copy(nt, a.cfg.Tunnels)
	nt[idx] = t
	a.cfg.Tunnels = nt
	a.tunnelRev++
	a.cfgMu.Unlock()
	// 运行中的隧道先停再存：Stop 是进程操作（可能阻塞），必须在解锁之后。
	// H7：无论 wasEnabled 为何值都 Stop —— 否则并发 StartTunnel 基于旧配置
	// 启动后会把新配置误标启用，实际运行的却是旧配置进程。
	_ = fc.Stop(t.ID)
	return a.saveConfig()
}

// DeleteTunnel removes a tunnel (matched by ID), stopping it if running.
func (a *App) DeleteTunnel(id string) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	fc, ferr := a.forwardCtrl()
	if ferr != nil {
		return ferr
	}
	a.cfgMu.Lock()
	if a.cfg == nil {
		a.cfgMu.Unlock()
		return errors.New("tunnel not found")
	}
	idx := -1
	for i, e := range a.cfg.Tunnels {
		if e.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		a.cfgMu.Unlock()
		return errors.New("tunnel not found")
	}
	// A1: 构造新数组逐项拷贝（跳过 idx），绝不 `append(x[:idx], x[idx+1:]...)`
	// 原地复用底层数组（与锁外 TOML 编码共享即数据竞争）。
	nt := make([]config.Tunnel, 0, len(a.cfg.Tunnels)-1)
	nt = append(nt, a.cfg.Tunnels[:idx]...)
	nt = append(nt, a.cfg.Tunnels[idx+1:]...)
	a.cfg.Tunnels = nt
	a.cfgMu.Unlock()
	// 删除时无条件 Stop 并清理 forward.Ctrl 中的条目：并发 StartTunnel 可能已占位/spawn
	// 但尚未把 Enabled 写回配置，且不移除条目会在 States() 中残留幽灵状态。
	fc.Remove(id)
	return a.saveConfig()
}

func (a *App) ImportCommand(cmd string) ([]config.Tunnel, error) {
	tunnels, err := importer.Parse(cmd)
	if err != nil {
		return nil, err
	}
	// A2: 逐条收集结果 —— 成功条保留并返回，失败条聚合进错误（列出条目与原因）。
	// 绝不 `_ =` 吞错：那会让冲突/非法条目静默丢失，前端却以为全部导入成功。
	var created []config.Tunnel
	var errs []error
	for _, t := range tunnels {
		if err := a.CreateTunnel(t); err != nil {
			errs = append(errs, fmt.Errorf("导入隧道 %s:%d 失败: %w", t.Host, t.ListenPort, err))
			continue
		}
		created = append(created, t)
	}
	return created, errors.Join(errs...)
}

func (a *App) StartTunnel(id string) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	fc, ferr := a.forwardCtrl()
	if ferr != nil {
		return ferr
	}
	t, rev, ok := a.tunnelSnapshot(id)
	if !ok {
		return errors.New("tunnel not found")
	}
	if err := fc.Start(t); err != nil {
		// H7：spawn 期间被并发 Stop/OnShutdown 取消时直接返回 nil，
		// 绝不调用 setTunnelEnabled(id, true) 把已停止隧道持久化为启用。
		if errors.Is(err, forward.ErrStartCancelled) {
			// 若并发 Delete 已移除规则，仍按 not found 报错（区分删除与停止）。
			if _, _, ok := a.tunnelSnapshot(id); !ok {
				return errors.New("tunnel not found")
			}
			return nil
		}
		return err
	}
	// H7：只按 ID 定点更新 Enabled，绝不用启动前读到的旧结构体整条覆盖
	// （否则会抹掉并发的 UpdateTunnel 新字段）。若规则已被并发删除，则立刻
	// 停掉刚启动的进程并返回错误，避免"配置里没有但进程在跑"的孤儿。
	found, stale := a.setTunnelEnabledChecked(id, true, rev)
	if !found {
		_ = fc.Stop(id)
		return errors.New("tunnel not found")
	}
	if stale {
		// 启动期间配置已被 Update 改写：停掉基于旧快照启动的陈旧进程。
		_ = fc.Stop(id)
		return errors.New("tunnel changed during start")
	}
	return a.saveConfig()
}

func (a *App) StopTunnel(id string) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	fc, ferr := a.forwardCtrl()
	if ferr != nil {
		return ferr
	}
	if err := fc.Stop(id); err != nil {
		return err
	}
	if a.setTunnelEnabled(id, false) {
		return a.saveConfig()
	}
	return nil
}

// snapshotConfig 在读锁下复制一份 a.cfg 供锁外序列化/落盘使用。
// 锁内只做结构体复制、绝不做 IO；cfg 尚未加载时返回 nil（与旧行为一致）。
// 存在意义：saveConfig 与 setAppSettings/saveUpdateSettings 的整结构写并发时，

// 不做 IO；未命中（并发删除）返回 false 且不改动任何条目。
func (a *App) setTunnelEnabled(id string, enabled bool) bool {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if a.cfg == nil {
		return false
	}
	idx := -1
	for i := range a.cfg.Tunnels {
		if a.cfg.Tunnels[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	// A1: 拷旧数组后仅改匹配项 Enabled，整字段赋值；落盘由调用方在解锁后负责。
	nt := make([]config.Tunnel, len(a.cfg.Tunnels))
	copy(nt, a.cfg.Tunnels)
	nt[idx].Enabled = enabled
	a.cfg.Tunnels = nt
	return true
}

// tunnelSnapshot 在读锁下取隧道快照与当前 tunnelRev。
func (a *App) tunnelSnapshot(id string) (config.Tunnel, uint64, bool) {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	if a.cfg == nil {
		return config.Tunnel{}, 0, false
	}
	for _, t := range a.cfg.Tunnels {
		if t.ID == id {
			return t, a.tunnelRev, true
		}
	}
	return config.Tunnel{}, 0, false
}

// setTunnelEnabledChecked 在 revision 未变时才置 Enabled。
// 返回 (found, stale)：未命中 found=false；命中但 rev 已变 stale=true（不改动）。
func (a *App) setTunnelEnabledChecked(id string, enabled bool, rev uint64) (bool, bool) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if a.cfg == nil || a.tunnelRev != rev {
		if a.cfg == nil {
			return false, false
		}
		// rev 不匹配时先确认条目仍存在，区分"已删除"与"已改写"。
		for _, t := range a.cfg.Tunnels {
			if t.ID == id {
				return true, true
			}
		}
		return false, false
	}
	idx := -1
	for i := range a.cfg.Tunnels {
		if a.cfg.Tunnels[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false, false
	}
	nt := make([]config.Tunnel, len(a.cfg.Tunnels))
	copy(nt, a.cfg.Tunnels)
	nt[idx].Enabled = enabled
	a.cfg.Tunnels = nt
	return true, false
}

// AutoStartEnabled starts all tunnels that were enabled at last run.
// M10: 单个隧道失败不得中止循环——逐项收集失败、经事件管道上报，最后汇总返回。
// 设置中的 AutoStartOnLaunch 关闭时整体跳过（用户选择"启动后不自动连接转发通道"）。
func (a *App) AutoStartEnabled() error {
	if !a.autoStartOnLaunch() {
		return nil
	}
	var errs []error
	// 控制器未装配（app.Init 还没跑）时跳过：auto-start 是尽力而为的启动动作，
	// 绝不因生命周期时序 nil 解引用 panic（同 sftpCtrl 的成因，见其注释）。
	if a.forward != nil {
		// A1: 锁内快照后再迭代——Start 是进程操作，绝不持 cfgMu 执行。
		for _, t := range a.tunnelsSnapshot() {
			if !t.Enabled {
				continue
			}
			if err := a.forward.Start(t); err != nil {
				msg := fmt.Sprintf("自动启动隧道 %s 失败: %v", t.ID, err)
				a.emitEvent(forward.Event{
					SourceType: "tunnel",
					SourceID:   t.ID,
					TS:         time.Now().Format(time.RFC3339),
					Level:      "error",
					Message:    msg,
				})
				errs = append(errs, errors.New(msg))
			}
		}
	}
	if a.sync != nil {
		for _, rule := range a.syncsSnapshot() {
			if !rule.Enabled {
				continue
			}
			if err := a.sync.Start(rule); err != nil {
				msg := fmt.Sprintf("自动启动同步规则 %s 失败: %v", rule.ID, err)
				a.emitEvent(forward.Event{SourceType: "sync", SourceID: rule.ID,
					TS: time.Now().Format(time.RFC3339), Level: "error", Message: msg})
				errs = append(errs, errors.New(msg))
			}
		}
	}
	return errors.Join(errs...)
}

func (a *App) findTunnel(id string) (config.Tunnel, bool) {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	if a.cfg == nil {
		return config.Tunnel{}, false
	}
	for _, t := range a.cfg.Tunnels {
		if t.ID == id {
			return t, true
		}
	}
	return config.Tunnel{}, false
}

// sftpCtrl 返回已装配的 SFTP 门面。应用启动尚未完成（main.go 的 app.Init 还没跑）时
// 返回明确错误：绝不能放任 nil 解引用 panic —— 它会被 Wails dispatcher 的 recover
// 静默吞掉，前端只看到「点了没反应、无报错」（2026-09-20 真机定位：startup 里的陈旧
