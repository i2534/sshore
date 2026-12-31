package sync

import (
	"context"
	"fmt"
	"path/filepath"
	"sshore/internal/config"
	"sshore/internal/event"
	"sshore/internal/fsutil"
	"sshore/internal/osutil"
	"sshore/internal/watch"
	"sync"
	"time"
)

// 【锁顺序不变式，违反即 ABBA 死锁】
//   - 允许的嵌套只有一种：state.mu → r.mu（align 里在 state.With 回调内加 r.mu）；
//   - **绝不允许先持 r.mu 再进 state.With / state.Flush**；
//   - 传输与任何 IO 都必须在锁外做（ResolveConflict 只入队就是这个原因）。
//
// Deps 是引擎的全部外部依赖，便于测试注入。
type Deps struct {
	Spawner  osutil.Streamer
	Runner   osutil.CtxRunner
	Transfer Transferer
	ListMany watch.ListManyFunc
	// Home 解析远端用户 home 目录；仅 ~ / ~/... 规则需要。生产接线：
	// Home: sync.SftpHome(a.sftp)（见 adapters.go）。Home 失败走重连；返回非法
	// 路径（空/非绝对/控制字符）置 error 不重连。
	Home      HomeFunc
	Emit      event.EmitFunc
	After     func(time.Duration) <-chan struct{}
	StateDir  string
	BackoffFn func(attempt int) time.Duration
}

// SyncRuleStat 是卡片的活跃度数据。首轮对齐进度也在这里（这不属于状态圆点）。
type SyncRuleStat struct {
	Mode          string
	Reason        string
	PollIntervalS int
	Pending       int
	Done          int
	Failed        int
	Conflicts     int
	AlignScanned  int
	AlignTotal    int
	CurrentFile   string
	SourceMissing bool
	DeletePending int
	// DeleteFingerprint 是待确认删除的"轮次 + 路径集合指纹"，UI 必须原样回传
	// 给 ConfirmSyncRuleDeletes —— 否则确认闭环断裂（无法解除挂起状态）。
	DeleteFingerprint string
	DeletePaths       []string
	// DeleteNeedsConfirm 表示最近一次删除闸门的结果是「数量阈值挂起、等待用户确认」。
	// 只有这一条臂允许前端展示「确认删除」；其余硬拒绝臂（镜像关闭/根消失/扫描不完整/
	// 溢出/首轮/远端疑似清空）绝不提供确认入口。SyncRuleStat 无 json tag，运行时键
	// 即 PascalCase 字段名，前端按 DeleteNeedsConfirm 读取。
	DeleteNeedsConfirm bool
}

type ruleRuntime struct {
	rule  config.SyncRule
	state *StateStore

	mu           sync.Mutex
	status       string // stopped|connecting|connected|reconnecting|error
	stats        SyncRuleStat
	cancel       chan struct{}
	cancelFn     context.CancelFunc // 取消规则级 ctx（Stop 时调用）
	ctx          context.Context    // 规则级 ctx：Stop 后 Detect/ScanTree/Transfer 均被取消
	done         chan struct{}      // loop 退出（或 Start 占位被回滚）后关闭
	doneOnce     sync.Once
	stopOnce     sync.Once
	stopStarted  bool // Stop 已被某个调用者接管
	stopping     bool // Stop 已发起，Start 准备阶段不得再启动 loop
	src          watch.Source
	queue        map[string]watch.Kind
	wake         chan struct{}
	pendingDel   []string
	resolved     map[string]Action // UI 裁决、待 loop 执行的下载动作（不重跑 Decide）
	confirmedDel []string          // 用户已确认的删除批次，待 loop 串行执行（ConfirmDeletes 只入队）
	delFP        string
	logCount     map[string]int
	firstRound   bool      // 启动/重连/模式切换后的第一轮：禁止删除
	blockDels    bool      // 收到 root_gone / overflow：暂停删除直到对账确认
	stableAt     time.Time // 最近一次进入 connected 的时刻（防抖基准）
	// resolvedRoot 是 ~ / ~/... 解析后的远端绝对根（运行期唯一使用的根路径）；
	// 配置里的 rule.RemotePath 永不改写。受 r.mu 保护。
	resolvedRoot string
}

type Ctrl struct {
	d   Deps
	mu  sync.Mutex
	run map[string]*ruleRuntime
}

func NewCtrl(d Deps) *Ctrl {
	if d.After == nil {
		d.After = fsutil.After
	}
	if d.BackoffFn == nil {
		d.BackoffFn = backoffDelay
	}
	if d.Emit == nil {
		d.Emit = func(event.Event) {}
	}
	return &Ctrl{d: d, run: map[string]*ruleRuntime{}}
}

// retryDelay 是**单文件**下载失败的重试节奏（1s / 4s / 16s），与 §8.2 的
// 连接退避是两套参数，不要合并。
func retryDelay(attempt int) time.Duration {
	switch attempt {
	case 1:
		return time.Second
	case 2:
		return 4 * time.Second
	default:
		return 16 * time.Second
	}
}

// backoffDelay 与 forward 同一序列：1s 起、每次 ×2、30s 封顶。
func backoffDelay(attempt int) time.Duration {
	return fsutil.BackoffDelay(attempt)
}

func (c *Ctrl) emit(ruleID, level, msg string) {
	c.d.Emit(event.Event{
		SourceType: "sync",
		SourceID:   ruleID,
		TS:         time.Now().Format(time.RFC3339),
		Level:      level,
		Message:    msg,
	})
}

func (c *Ctrl) States() map[string]string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]string{}
	for id, r := range c.run {
		r.mu.Lock()
		out[id] = r.status
		r.mu.Unlock()
	}
	return out
}

func (c *Ctrl) Stats() map[string]SyncRuleStat {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := map[string]SyncRuleStat{}
	for id, r := range c.run {
		r.mu.Lock()
		out[id] = r.stats
		r.mu.Unlock()
	}
	return out
}

func (c *Ctrl) Conflicts(id string) []Conflict {
	c.mu.Lock()
	r := c.run[id]
	c.mu.Unlock()
	if r == nil {
		return []Conflict{}
	}
	var out []Conflict
	r.state.With(func(d *StateFile) {
		out = append([]Conflict{}, d.Conflicts...)
	})
	if out == nil {
		return []Conflict{}
	}
	return out
}

func (c *Ctrl) fingerprintOf(rule config.SyncRule) Fingerprint {
	return c.fingerprintForRule(rule, rule.RemotePath)
}

// fingerprintForRule 用运行期实际使用的绝对远端根构造状态指纹：
// ~ 规则必须使用解析后的绝对根，Home 变化时指纹失配 ⇒ 自动重建基线。
func (c *Ctrl) fingerprintForRule(rule config.SyncRule, remoteRoot string) Fingerprint {
	return Fingerprint{
		Host: rule.Host, User: rule.User, Kind: rule.Kind,
		RemoteRoot: remoteRoot, LocalRoot: rule.LocalPath,
		MaxDepth: rule.MaxDepth, Excludes: rule.Excludes,
	}
}

const (
	// stopWaitTimeout 是 Stop 等待 loop 退出的上限。正常路径由 ctx 取消在毫秒级
	// 收敛；极少数卡在不可取消的底层 IO（如单次 ListMany）时，不能无限阻塞 UI。
	stopWaitTimeout = 5 * time.Second
	// watchReadyTimeout 是等待 inotify watch 集合建立的上限：超时后仍继续对账
	// （随后事件/断开路径照常处理），不让建 watch 慢的主机永久停在 connecting。
	watchReadyTimeout = 10 * time.Second
)

func (r *ruleRuntime) closeDone() {
	r.doneOnce.Do(func() {
		if r.done != nil {
			close(r.done)
		}
	})
}

// stopSignals 幂等地关闭 cancel 并取消规则级 ctx。
func (r *ruleRuntime) stopSignals() {
	r.stopOnce.Do(func() {
		r.mu.Lock()
		cancel, cancelFn := r.cancel, r.cancelFn
		r.mu.Unlock()
		if cancel != nil {
			close(cancel)
		}
		if cancelFn != nil {
			cancelFn()
		}
	})
}

func (r *ruleRuntime) isCanceled() bool {
	r.mu.Lock()
	ctx, cancel := r.ctx, r.cancel
	r.mu.Unlock()
	if ctx != nil && ctx.Err() != nil {
		return true
	}
	if cancel != nil {
		select {
		case <-cancel:
			return true
		default:
		}
	}
	return false
}

// ruleContext 返回规则级 context：优先用 Start 创建的 ctx；手工构造的运行时
// （测试）退化为监听 r.cancel 的 context，保证 Stop 也能取消在飞传输。
func (r *ruleRuntime) ruleContext() context.Context {
	r.mu.Lock()
	if r.ctx != nil {
		ctx := r.ctx
		r.mu.Unlock()
		return ctx
	}
	// 手工构造的运行时（测试）没有在 Start 里建 ctx：首次使用时创建并缓存，
	// 同时监听 r.cancel，保证 Stop 仍能取消在飞传输。
	cancelCh := r.cancel
	ctx, cf := context.WithCancel(context.Background())
	r.ctx, r.cancelFn = ctx, cf
	r.mu.Unlock()
	if cancelCh != nil {
		go func() {
			select {
			case <-cancelCh:
				cf()
			case <-ctx.Done():
			}
		}()
	}
	return ctx
}

// remoteRoot 在 r.mu 保护下读取当前解析后的远端绝对根；未解析（手工构造的
// 测试运行时）时回退到规则原始 RemotePath。
func (r *ruleRuntime) remoteRoot() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resolvedRoot != "" {
		return r.resolvedRoot
	}
	return r.rule.RemotePath
}

func (r *ruleRuntime) clearSrc(src watch.Source) {
	r.mu.Lock()
	if r.src == src {
		r.src = nil
	}
	r.mu.Unlock()
}

// resetForConnection 清空上一代连接残留的事件与挂起删除，但**保留尚未执行的
// 用户裁决**（r.resolved 及其对应的 r.queue 键）：重连期间用户点过的
// take_remote/save_as 若被这里丢掉，将永远无法落地（H1 延伸）。
func (r *ruleRuntime) resetForConnection() {
	r.mu.Lock()
	kept := map[string]watch.Kind{}
	for rel := range r.resolved {
		if kind, ok := r.queue[rel]; ok {
			kept[rel] = kind
		} else {
			kept[rel] = watch.KindWrite
		}
	}
	r.queue = kept
	r.pendingDel = nil
	r.refreshDeleteFingerprint()
	r.mu.Unlock()
}

func (c *Ctrl) Start(rule config.SyncRule) error {
	if err := ValidateSyncRule(rule); err != nil {
		return err
	}
	// 状态存储对象先构造（无 IO），但真正的槽位占用必须在**首次临界区**完成：
	// 否则两个并发 Start 会同时通过存在性检查，后写者覆盖前者的 runtime 并泄漏
	// 前者的 loop。
	statePath := filepath.Join(c.d.StateDir, "sync-"+rule.ID+".json")
	var st *StateStore
	if RemotePathNeedsHome(rule.RemotePath) {
		// ~ 规则：远端绝对根要等连接尝试开头调用 Home 才能确定，指纹延迟绑定；
		// 解析完成前 Flush 为 no-op，绝不能用空状态覆盖磁盘上的旧基线。
		st = NewDeferredStateStore(statePath)
	} else {
		st = NewStateStore(statePath, c.fingerprintForRule(rule, rule.RemotePath))
	}
	ctx, cancelFn := context.WithCancel(context.Background())
	r := &ruleRuntime{
		rule: rule, state: st, status: "connecting",
		cancel: make(chan struct{}), cancelFn: cancelFn, ctx: ctx,
		done: make(chan struct{}), queue: map[string]watch.Kind{}, wake: make(chan struct{}, 1),
	}
	c.mu.Lock()
	if _, exists := c.run[rule.ID]; exists {
		c.mu.Unlock()
		cancelFn()
		return fmt.Errorf("规则已在运行: %s", rule.ID)
	}
	c.run[rule.ID] = r
	c.mu.Unlock()

	rollback := func() {
		c.mu.Lock()
		if c.run[rule.ID] == r {
			delete(c.run, rule.ID)
		}
		c.mu.Unlock()
		r.closeDone()
		cancelFn()
	}
	if err := st.Load(); err != nil {
		rollback()
		return err
	}
	n, _ := CleanupParts(rule.LocalPath, rule.ID)
	if n > 0 {
		c.emit(rule.ID, "info", fmt.Sprintf("清理了 %d 个残留临时文件", n))
	}
	// 重启后卡片必须能看到持久化的失败/冲突：统计从状态文件播种，而不是从零开始。
	// 否则失败清单还躺在盘上、Failed 却显示 0，重试按钮被隐藏，用户无从触发。
	st.With(func(d *StateFile) {
		r.refreshConflicts(d)
		r.mu.Lock()
		r.stats.Failed = len(d.Failed)
		r.mu.Unlock()
	})
	// Stop 可能在 Load/CleanupParts 期间已经发起：此时绝不能启动 loop，
	// 直接关 done 让 Stop 的等待返回。
	r.mu.Lock()
	stopped := r.stopping
	r.mu.Unlock()
	if stopped {
		r.closeDone()
		return nil
	}
	c.emit(rule.ID, "info", "监控启动中")
	go func() {
		defer func() {
			r.closeDone()
			// Stop 超时保留 c.run[id] 时，loop 延迟退出后须自清理占用态：
			// 否则旧 loop 已退出但登记永不摘除，直到再次调用 Stop 才恢复。
			// 正常 Stop 路径已在 waitLoopDone 后摘除，这里靠 == r 守卫幂等。
			r.mu.Lock()
			stopping := r.stopping
			r.mu.Unlock()
			if !stopping {
				return
			}
			c.mu.Lock()
			if c.run[rule.ID] == r {
				delete(c.run, rule.ID)
			}
			c.mu.Unlock()
		}()
		c.loop(r)
	}()
	return nil
}

func (c *Ctrl) Stop(id string) error {
	c.mu.Lock()
	r := c.run[id]
	c.mu.Unlock()
	if r == nil {
		// 幂等契约：规则未运行不算失败，返回 nil，与 forward.Ctrl.Stop 对齐
		// （进程不存在时同样 return nil）。上层 StopSyncRule 依赖它来清 Enabled，
		// 请不要改回错误——否则"引擎未运行但 Enabled=true"的规则将无法关闭。
		return nil
	}
	r.mu.Lock()
	r.stopping = true
	if r.stopStarted {
		// 另一个 Stop 正在执行：等它把 loop 收干净即可（幂等、不重复 emit）。
		// loop 确认退出后摘除登记；仍超时则保留占用态，避免并发 Start 拉起第二个 loop。
		r.mu.Unlock()
		if !c.waitLoopDone(r) {
			c.mu.Lock()
			if c.run[id] == r {
				delete(c.run, id)
			}
			c.mu.Unlock()
		}
		return nil
	}
	r.stopStarted = true
	r.mu.Unlock()

	r.stopSignals()
	// 关闭当前探测源以立刻打断 consume 的等待；**绝不在持有 r.mu 时调用 Close**
	// （Close 可能等待进程退出/背压释放）。
	r.mu.Lock()
	src := r.src
	r.mu.Unlock()
	if src != nil {
		// 异步关闭探测源：PollSource.Close() 会等待当前 round() 结束，若 ListMany 卡住，
		// 同步 Close 会让 Stop 永久死锁在 waitLoopDone 之前。
		go func(s watch.Source) { _ = s.Close() }(src)
	}
	timedOut := c.waitLoopDone(r)
	if r.state != nil {
		_ = r.state.Flush()
	}
	// 只有 loop 确认退出才摘除运行表登记；超时则保留 c.run[id]（保持 stopping
	// 占用态），避免后续 Start 拉起第二个并发 loop 与仍在退出的旧 loop 竞争。
	if !timedOut {
		c.mu.Lock()
		if c.run[id] == r {
			delete(c.run, id)
		}
		c.mu.Unlock()
	}
	if timedOut {
		c.emit(id, "warn", "停止超时，后台协程仍在退出")
	} else {
		c.emit(id, "info", "监控已停止")
	}
	return nil
}

// waitLoopDone 有界等待 loop 退出，返回是否超时。
func (c *Ctrl) waitLoopDone(r *ruleRuntime) bool {
	if r.done == nil {
		return false
	}
	timer := time.NewTimer(stopWaitTimeout)
	defer timer.Stop()
	select {
	case <-r.done:
		return false
	case <-timer.C:
		return true
	}
}
