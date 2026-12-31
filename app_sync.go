package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sshore/internal/config"
	"sshore/internal/sync"
	"strings"
)

func (a *App) syncsSnapshot() []config.SyncRule {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	if a.cfg == nil {
		return nil
	}
	out := make([]config.SyncRule, len(a.cfg.Syncs))
	copy(out, a.cfg.Syncs)
	return out
}

func (a *App) syncCtrl() (*sync.Ctrl, error) {
	if a.sync == nil {
		return nil, errors.New("文件同步尚未就绪（应用仍在初始化），请稍后重试")
	}
	return a.sync, nil
}

func (a *App) ListSyncRules() []config.SyncRule {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	if a.cfg == nil || a.cfg.Syncs == nil {
		return []config.SyncRule{}
	}
	out := make([]config.SyncRule, len(a.cfg.Syncs))
	copy(out, a.cfg.Syncs)
	return out
}

var syncRuleIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// normalizeOptionalSyncID 归一化可选 ID：空串表示由后端生成；非空必须满足白名单
// [A-Za-z0-9_-]+ 且长度有界（M2：ID 会拼进 sync-<id>.json，绝不允许 ../ 等路径成分）。
func normalizeOptionalSyncID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", nil
	}
	if len(id) > 128 || !syncRuleIDPattern.MatchString(id) {
		return "", fmt.Errorf("同步规则 ID 不合法: %q（只允许字母、数字、下划线和连字符）", id)
	}
	return id, nil
}

// validateSyncRuleID 校验必填的同步规则 ID（Update/Delete 等入口）。
func validateSyncRuleID(id string) (string, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return "", errors.New("同步规则 ID 不能为空")
	}
	if len(id) > 128 || !syncRuleIDPattern.MatchString(id) {
		return "", fmt.Errorf("同步规则 ID 不合法: %q（只允许字母、数字、下划线和连字符）", id)
	}
	return id, nil
}

func (a *App) CreateSyncRule(r config.SyncRule) (config.SyncRule, error) {
	if a.configReadOnly() {
		return r, ErrConfigReadOnly
	}
	id, err := normalizeOptionalSyncID(r.ID)
	if err != nil {
		return r, err
	}
	if id == "" {
		// 后端生成 ID 必须在 ValidateSyncRule 之前：sync.ValidateSyncRule 也校验
		// ID 非空（M2 的纵深防御），空 ID 交给它会被误判为非法请求。
		id = config.NewSyncID()
	}
	r.ID = id
	if err := sync.ValidateSyncRule(r); err != nil {
		return r, err
	}
	r.Normalize()
	a.cfgMu.Lock()
	if a.cfg == nil {
		a.cfg = &config.AppConfig{}
	}
	for _, e := range a.cfg.Syncs {
		if e.Host == r.Host && e.RemotePath == r.RemotePath &&
			e.LocalPath == r.LocalPath && e.Kind == r.Kind {
			a.cfgMu.Unlock()
			return r, errors.New("已存在完全相同的同步规则")
		}
	}
	for _, e := range a.cfg.Syncs {
		if e.ID == r.ID {
			a.cfgMu.Unlock()
			return r, errors.New("同步规则 ID 已存在")
		}
	}
	// A1: 构造新数组（拷旧 + 追加）后整字段赋值；锁内无 IO，解锁后落盘。
	ns := make([]config.SyncRule, 0, len(a.cfg.Syncs)+1)
	ns = append(ns, a.cfg.Syncs...)
	ns = append(ns, r)
	a.cfg.Syncs = ns
	a.cfgMu.Unlock()
	return r, a.saveConfig()
}

func (a *App) UpdateSyncRule(r config.SyncRule) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	sc, serr := a.syncCtrl()
	if serr != nil {
		return serr
	}
	id, err := validateSyncRuleID(r.ID)
	if err != nil {
		return err
	}
	r.ID = id
	if err := sync.ValidateSyncRule(r); err != nil {
		return err
	}
	r.Normalize()
	a.cfgMu.Lock()
	if a.cfg == nil {
		a.cfgMu.Unlock()
		return errors.New("sync rule not found")
	}
	idx := -1
	for i, e := range a.cfg.Syncs {
		if e.ID == r.ID {
			idx = i
			break
		}
	}
	if idx < 0 {
		a.cfgMu.Unlock()
		return errors.New("sync rule not found")
	}
	// M2：与 Create 相同的去重（排除自身），避免编辑出两条完全相同的规则。
	for i, e := range a.cfg.Syncs {
		if i == idx {
			continue
		}
		if e.Host == r.Host && e.RemotePath == r.RemotePath &&
			e.LocalPath == r.LocalPath && e.Kind == r.Kind {
			a.cfgMu.Unlock()
			return errors.New("已存在完全相同的同步规则")
		}
	}
	r.Enabled = false
	// A1: 拷旧数组后替换，整字段赋值；锁内无 IO。
	ns := make([]config.SyncRule, len(a.cfg.Syncs))
	copy(ns, a.cfg.Syncs)
	ns[idx] = r
	a.cfg.Syncs = ns
	a.syncRev++
	a.cfgMu.Unlock()
	// 运行中的规则先停再存（不做热更新：远端根路径可能整个换掉）。
	// Stop 可能阻塞，必须在解锁之后。
	_ = sc.Stop(r.ID)
	return a.saveConfig()
}

func (a *App) DeleteSyncRule(id string) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	// M2：Delete 会用 id 拼 state 路径，必须先校验白名单，绝不能带 ../ 越界删除。
	id, err := validateSyncRuleID(id)
	if err != nil {
		return err
	}
	sc, serr := a.syncCtrl()
	if serr != nil {
		return serr
	}
	a.cfgMu.Lock()
	if a.cfg == nil {
		a.cfgMu.Unlock()
		return errors.New("sync rule not found")
	}
	idx := -1
	for i, e := range a.cfg.Syncs {
		if e.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		a.cfgMu.Unlock()
		return errors.New("sync rule not found")
	}
	rule := a.cfg.Syncs[idx]
	// A1: 构造新数组逐项拷贝（跳过 idx），绝不原地复用底层数组。
	ns := make([]config.SyncRule, 0, len(a.cfg.Syncs)-1)
	ns = append(ns, a.cfg.Syncs[:idx]...)
	ns = append(ns, a.cfg.Syncs[idx+1:]...)
	a.cfg.Syncs = ns
	a.cfgMu.Unlock()
	_ = sc.Stop(id)
	// 删除规则时一并清理状态文件与本地残留临时文件（IO 一律在锁外）。
	_ = os.Remove(filepath.Join(stateDir(), "sync-"+id+".json"))
	_, _ = sync.CleanupParts(rule.LocalPath, id)
	return a.saveConfig()
}

func (a *App) StartSyncRule(id string) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	sc, serr := a.syncCtrl()
	if serr != nil {
		return serr
	}
	rule, rev, ok := a.syncSnapshot(id)
	if !ok {
		return errors.New("sync rule not found")
	}
	if err := sc.Start(rule); err != nil {
		return err
	}
	// H7：只按 ID 定点更新 Enabled，绝不用启动前的旧结构体覆盖并发的 UpdateSyncRule。
	found, stale := a.setSyncRuleEnabledChecked(id, true, rev)
	if !found {
		// 启动期间规则被并发删除：停掉刚起来的 loop，并清掉它可能重建的状态/临时文件。
		_ = sc.Stop(id)
		_ = os.Remove(filepath.Join(stateDir(), "sync-"+rule.ID+".json"))
		_, _ = sync.CleanupParts(rule.LocalPath, id)
		return errors.New("sync rule not found")
	}
	if stale {
		// 启动期间配置已被 Update 改写：停掉基于旧快照启动的陈旧 loop。
		_ = sc.Stop(id)
		return errors.New("sync rule changed during start")
	}
	return a.saveConfig()
}

func (a *App) StopSyncRule(id string) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	sc, serr := a.syncCtrl()
	if serr != nil {
		return serr
	}
	if err := sc.Stop(id); err != nil {
		return err
	}
	if a.setSyncRuleEnabled(id, false) {
		return a.saveConfig()
	}
	return nil
}

func (a *App) SyncRuleStates() map[string]string {
	c, err := a.syncCtrl()
	if err != nil {
		return map[string]string{}
	}
	return c.States()
}

func (a *App) SyncRuleStats() map[string]sync.SyncRuleStat {
	c, err := a.syncCtrl()
	if err != nil {
		return map[string]sync.SyncRuleStat{}
	}
	return c.Stats()
}

func (a *App) SyncRuleConflicts(id string) []sync.Conflict {
	c, err := a.syncCtrl()
	if err != nil {
		return []sync.Conflict{}
	}
	return c.Conflicts(id)
}

func (a *App) ResolveSyncConflict(id, relPath, action string) error {
	c, cerr := a.syncCtrl()
	if cerr != nil {
		return cerr
	}
	// A1: 基于读锁快照读 Syncs，绝不把共享的 a.cfg 直接交给锁外迭代。
	snap := a.snapshotConfig()
	if snap == nil {
		return errors.New("sync rule not found")
	}
	local, err := localStateOf(snap, id, relPath)
	if err != nil {
		return err
	}
	return c.ResolveConflict(id, relPath, sync.ConflictAction(action), local)
}

func (a *App) ConfirmSyncRuleDeletes(id, fingerprint string) error {
	c, err := a.syncCtrl()
	if err != nil {
		return err
	}
	return c.ConfirmDeletes(id, fingerprint)
}

// RetrySyncRuleFailures 让引擎重试该规则记录在案的失败项。只入队，不在这里传输。
func (a *App) RetrySyncRuleFailures(id string) error {
	c, cerr := a.syncCtrl()
	if cerr != nil {
		return cerr
	}
	_, err := c.RetryFailed(id)
	return err
}

func (a *App) findSyncRule(id string) (config.SyncRule, bool) {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	if a.cfg == nil {
		return config.SyncRule{}, false
	}
	for _, e := range a.cfg.Syncs {
		if e.ID == id {
			return e, true
		}
	}
	return config.SyncRule{}, false
}

// setSyncRuleEnabled 按 ID 定点更新同步规则 Enabled（H7），返回是否命中。
func (a *App) setSyncRuleEnabled(id string, enabled bool) bool {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if a.cfg == nil {
		return false
	}
	idx := -1
	for i := range a.cfg.Syncs {
		if a.cfg.Syncs[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false
	}
	// A1: 拷旧数组后仅改匹配项 Enabled，整字段赋值；落盘由调用方在解锁后负责。
	ns := make([]config.SyncRule, len(a.cfg.Syncs))
	copy(ns, a.cfg.Syncs)
	ns[idx].Enabled = enabled
	a.cfg.Syncs = ns
	return true
}

// syncSnapshot 在读锁下取同步规则快照与当前 syncRev。
func (a *App) syncSnapshot(id string) (config.SyncRule, uint64, bool) {
	a.cfgMu.RLock()
	defer a.cfgMu.RUnlock()
	if a.cfg == nil {
		return config.SyncRule{}, 0, false
	}
	for _, e := range a.cfg.Syncs {
		if e.ID == id {
			return e, a.syncRev, true
		}
	}
	return config.SyncRule{}, 0, false
}

// setSyncRuleEnabledChecked 在 revision 未变时才置 Enabled。
func (a *App) setSyncRuleEnabledChecked(id string, enabled bool, rev uint64) (bool, bool) {
	a.cfgMu.Lock()
	defer a.cfgMu.Unlock()
	if a.cfg == nil {
		return false, false
	}
	if a.syncRev != rev {
		for _, e := range a.cfg.Syncs {
			if e.ID == id {
				return true, true
			}
		}
		return false, false
	}
	idx := -1
	for i := range a.cfg.Syncs {
		if a.cfg.Syncs[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false, false
	}
	ns := make([]config.SyncRule, len(a.cfg.Syncs))
	copy(ns, a.cfg.Syncs)
	ns[idx].Enabled = enabled
	a.cfg.Syncs = ns
	return true, false
}

// localStateOf 读取本地文件现状，供冲突裁决使用（只读，不做传输）。
func localStateOf(cfg *config.AppConfig, id, rel string) (sync.LocalState, error) {
	for _, e := range cfg.Syncs {
		if e.ID != id {
			continue
		}
		target, err := sync.LocalTarget(e.LocalPath, rel)
		if err != nil {
			return sync.LocalState{}, err
		}
		st, err := os.Stat(target)
		if err != nil {
			// 只有"确实不存在"才是 Exists=false；权限/符号链接环等错误必须
			// 上抛，否则冲突裁决会把不可读的本地文件当成不存在。
			if errors.Is(err, fs.ErrNotExist) {
				return sync.LocalState{Exists: false}, nil
			}
			return sync.LocalState{}, err
		}
		return sync.LocalState{Exists: true, Size: st.Size(),
			ModTime: sync.FormatModTime(st.ModTime())}, nil
	}
	return sync.LocalState{}, errors.New("sync rule not found")
}
