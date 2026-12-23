package sync

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"sshore/internal/config"
	"sshore/internal/forward"
	"sshore/internal/osutil"
	"sshore/internal/sshconn"
	"sshore/internal/watch"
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
	Emit      forward.EmitFunc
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
		d.After = func(dur time.Duration) <-chan struct{} {
			ch := make(chan struct{})
			go func() { time.Sleep(dur); close(ch) }()
			return ch
		}
	}
	if d.BackoffFn == nil {
		d.BackoffFn = backoffDelay
	}
	if d.Emit == nil {
		d.Emit = func(forward.Event) {}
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
	d := time.Second
	for i := 1; i < attempt && d < 30*time.Second; i++ {
		d *= 2
	}
	if d > 30*time.Second {
		d = 30 * time.Second
	}
	return d
}

func (c *Ctrl) emit(ruleID, level, msg string) {
	c.d.Emit(forward.Event{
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
		_ = src.Close()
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

// loop 是规则的主 goroutine：建立探测 → 对齐 → 消费事件 → 断开后按 §8.2 退避。
// 所有传输都在本 goroutine 内串行执行。
func (c *Ctrl) loop(r *ruleRuntime) {
	ctx := r.ruleContext()
	r.mu.Lock()
	cancelFn := r.cancelFn
	r.mu.Unlock()
	defer func() {
		if cancelFn != nil {
			cancelFn()
		}
	}()
	attempt := 0
	for {
		if ctx.Err() != nil || r.isCanceled() {
			return
		}
		// 每次连接尝试都清空上一代连接残留的事件/UI 裁决/挂起删除：随后建立
		// 基线并跑全量对账，旧事件继续消费会与新快照错配（H3）。
		r.resetForConnection()
		// spec §4.3：规则启动时确保 ControlMaster 存在。sftp 的 run() 用的是
		// ControlMaster=no（只复用不建立），不在这里建的话所有连接各自建连，
		// "探测与传输共用一条连接"这个设计前提就不成立。
		if c.d.Runner != nil {
			mctx, mcancel := context.WithTimeout(ctx, 10*time.Second)
			err := sshconn.EnsureMaster(mctx, c.d.Runner, r.rule.Host, r.rule.User)
			mcancel()
			if ctx.Err() != nil || r.isCanceled() {
				return
			}
			if err != nil {
				// 降级而非失败：功能正确，只是每条命令各自建连。
				c.emitThrottled(r, "master", "warn", "无法建立复用的 SSH 连接，将按命令独立连接："+err.Error())
			}
		}
		// M5：~ / ~/... 在每次连接尝试开头解析远端 home。Home 调用失败走重连；
		// Home 返回非法路径（空/非绝对/控制字符）是配置/环境错误，置 error 不重连。
		root, herr := c.resolveRoot(r)
		if herr != nil {
			if ctx.Err() != nil || r.isCanceled() {
				return
			}
			if errors.Is(herr, errHomeInvalid) {
				r.mu.Lock()
				r.status = "error"
				r.mu.Unlock()
				c.emit(r.rule.ID, "error", herr.Error())
				return
			}
			attempt++
			delay := c.d.BackoffFn(attempt)
			r.mu.Lock()
			r.status = "reconnecting"
			r.mu.Unlock()
			c.emit(r.rule.ID, "warn", fmt.Sprintf("解析远端 home 失败，%s 后进行第 %d 次重连：%v", delay, attempt, herr))
			select {
			case <-ctx.Done():
				return
			case <-r.cancel:
				return
			case <-c.d.After(delay):
			}
			continue
		}
		if ctx.Err() != nil || r.isCanceled() {
			return
		}
		// 绑定解析后的绝对根与状态指纹（Home 变化 ⇒ 自动重建基线；首次解析前
		// 延迟绑定的 StateStore 在此期间不会落盘覆盖旧状态）。
		c.bindResolvedRoot(r, root)
		info := watch.Detect(ctx, c.d.Runner, watch.DetectOpts{
			Host: r.rule.Host, User: r.rule.User, RemotePath: root,
			ForcePoll: r.rule.ForcePoll, PollInterval: time.Duration(r.rule.PollIntervalS) * time.Second,
		})
		if ctx.Err() != nil || r.isCanceled() {
			return
		}
		src, err := c.newSource(r, info)
		if err != nil {
			r.mu.Lock()
			r.status = "error"
			r.mu.Unlock()
			c.emit(r.rule.ID, "error", "无法启动探测："+err.Error())
			return
		}
		// kind=file 恒定走轮询（newSource 里 inotify 分支显式排除单文件），
		// 所以即使远端装了 inotifywait，也必须如实报告 poll —— 否则卡片徽章
		// 会谎报“实时”，而实际是每 N 秒轮询。
		effMode, effReason := info.Mode, info.Reason
		if r.rule.Kind == "file" {
			effMode = "poll"
			if effReason == "" {
				effReason = "单文件规则使用轮询探测"
			}
		}
		r.mu.Lock()
		r.status = "connected"
		r.stableAt = time.Now()
		r.stats.Mode = effMode
		r.stats.Reason = effReason
		r.stats.PollIntervalS = r.rule.PollIntervalS
		r.mu.Unlock()
		if effMode == "poll" {
			c.emit(r.rule.ID, "warn", "已降级为轮询："+effReason)
		} else {
			c.emit(r.rule.ID, "info", "监控已启动：inotify")
		}

		// 新发现 #4：先建立 watch/轮询基线，再全量对账，消除"对账完成 → watch
		// 建立"之间的事件空窗。poll 的 Start 会同步跑首轮建立 prev；inotify
		// 则等 "Watches established." 后再扫，扫描期间到达的事件在 channel 缓冲。
		ch, err := src.Start(ctx)
		if err != nil {
			r.mu.Lock()
			r.status = "error"
			r.mu.Unlock()
			c.emit(r.rule.ID, "error", "探测进程启动失败："+err.Error())
			return
		}
		if ctx.Err() != nil || r.isCanceled() {
			_ = src.Close()
			return
		}
		r.mu.Lock()
		r.src = src
		r.mu.Unlock()
		if is, ok := src.(*watch.InotifySource); ok {
			wctx, wcancel := context.WithTimeout(ctx, watchReadyTimeout)
			werr := is.WaitReady(wctx)
			wcancel()
			if ctx.Err() != nil || r.isCanceled() {
				r.clearSrc(src)
				_ = src.Close()
				return
			}
			if e := is.Err(); e != nil {
				r.clearSrc(src)
				_ = src.Close()
				r.mu.Lock()
				r.status = "error"
				r.mu.Unlock()
				c.emit(r.rule.ID, "error", e.Error())
				return
			}
			if werr != nil {
				c.emit(r.rule.ID, "warn", "等待 watch 建立未完成，继续对账："+werr.Error())
			}
		}
		// 首轮全量对账（含重连后的对账：以 entries 的 remote_* 为基线）。
		r.mu.Lock()
		r.firstRound = true
		r.mu.Unlock()
		c.align(r)
		if ctx.Err() != nil || r.isCanceled() {
			r.clearSrc(src)
			_ = src.Close()
			return
		}
		dropped := c.consume(r, ch)
		r.clearSrc(src)
		_ = src.Close()
		if ctx.Err() != nil || r.isCanceled() {
			return
		}
		if dropped {
			// 轮询连续失败达到阈值 ⇒ 配置/权限类问题，进 error 而不是无限重连。
			// 启动期致命错误（远端路径不存在 / watch 配额耗尽）：配置错，进 error
			// 且不重连——无限重试只会掩盖问题并刷屏。
			if is, ok := src.(*watch.InotifySource); ok {
				if e := is.Err(); e != nil {
					r.mu.Lock()
					r.status = "error"
					r.mu.Unlock()
					c.emit(r.rule.ID, "error", e.Error())
					return
				}
			}
			if ps, ok := src.(*watch.PollSource); ok && ps.Failures() >= 5 {
				r.mu.Lock()
				r.status = "error"
				r.mu.Unlock()
				c.emit(r.rule.ID, "error", "连续多轮扫描失败，已停止")
				return
			}
			// 通道关闭 = 探测断开。启动失败不重连，运行中断开才重连。
			r.mu.Lock()
			noReconnect := !r.rule.Reconnect()
			r.status = "reconnecting"
			if noReconnect {
				r.status = "error"
			}
			r.mu.Unlock()
			if noReconnect {
				c.emit(r.rule.ID, "error", "监控连接断开，且未开启自动重连")
				return
			}
			// 连续稳定在线满 60s 就清零计数（对齐 forward 的 stableThreshold 语义），
			// 否则多次独立抖动会让退避永久停在 30s。
			r.mu.Lock()
			stable := time.Since(r.stableAt) >= 60*time.Second
			r.mu.Unlock()
			if stable {
				attempt = 0
			}
			attempt++
			delay := c.d.BackoffFn(attempt)
			c.emit(r.rule.ID, "warn", fmt.Sprintf("监控连接断开，%s 后进行第 %d 次重连", delay, attempt))
			select {
			case <-ctx.Done():
				return
			case <-r.cancel:
				return
			case <-c.d.After(delay):
			}
			continue
		}
		return
	}
}

func (c *Ctrl) newSource(r *ruleRuntime, info watch.Info) (watch.Source, error) {
	opts := watch.DetectOpts{
		Host: r.rule.Host, User: r.rule.User, RemotePath: r.remoteRoot(),
		ForcePoll: r.rule.ForcePoll, PollInterval: time.Duration(r.rule.PollIntervalS) * time.Second,
		FileRoot: r.rule.Kind == "file",
	}
	logf := func(level, msg string) { c.emit(r.rule.ID, level, msg) }
	// kind=file 强制轮询：inotify 下根路径就是那个文件，%w%f 的 rel 恒为空串，
	// CLOSE_WRITE/MODIFY 会被当作根目录噪声丢弃 —— 写事件永远拿不到。
	if info.Mode == "inotify" && c.d.Spawner != nil && r.rule.Kind != "file" {
		return watch.NewInotifySource(c.d.Spawner, opts, logf), nil
	}
	if info.Mode == "inotify" && r.rule.Kind == "file" {
		c.emit(r.rule.ID, "warn", "单文件规则使用轮询探测（inotify 无法提供该文件的写事件）")
	}
	if c.d.ListMany == nil {
		return nil, fmt.Errorf("缺少 ListMany 依赖")
	}
	return watch.NewPollSource(c.d.ListMany, opts, r.rule.MaxDepth, r.rule.Excludes, nil, logf), nil
}

// consume 消费事件直到通道关闭，返回 true 表示"断开"（需要重连）。
// 它同时承担 300ms 去抖与批量处理；解析侧只做入队，不做 IO。
func (c *Ctrl) consume(r *ruleRuntime, ch <-chan watch.Event) bool {
	timer := time.NewTimer(300 * time.Millisecond)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	dirty := false
	for {
		select {
		case <-r.cancel:
			return false
		case ev, ok := <-ch:
			if !ok {
				return true
			}
			r.mu.Lock()
			if ev.Kind == watch.KindOverflow || ev.Kind == watch.KindRootGone {
				// 强制对账：把整棵远端树重新比一遍，并暂停删除直到确认。
				r.stats.SourceMissing = ev.Kind == watch.KindRootGone
				r.blockDels = true
				// 远端视图已不可信：残留的事件/裁决/挂起删除立即作废，随后由全量
				// 对账重建清单；若对账也失败，闸门保持暂停且绝不留可点的确认。
				r.queue = map[string]watch.Kind{}
				r.resolved = map[string]Action{}
				r.pendingDel = nil
				r.refreshDeleteFingerprint()
				r.mu.Unlock()
				c.align(r)
				continue
			}
			if ev.Kind == watch.KindDirAdded || ev.Kind == watch.KindDirGone {
				// 目录事件必须触发子树对账（mv 进来的目录内文件是零事件的）。
				r.mu.Unlock()
				c.align(r)
				continue
			}
			// 文件事件在入队前按规则过滤：不在处理范围（被 exclude 命中或超出
			// max_depth）的路径绝不能进入队列。否则它会被下载、被登记进基线，
			// 随后又被对账当成"远端已删"而删掉本地文件。目录事件不在此过滤：
			// align 已处理整棵子树，丢掉目录事件会破坏子树对账。
			if !inScope(r.rule, ev.RelPath) {
				r.mu.Unlock()
				continue
			}
			r.queue[ev.RelPath] = ev.Kind
			// 收到范围内的文件事件 ⇒ 远端源可读，源缺失标记必须复位
			// （单文件规则靠它从"源缺失"恢复）。
			r.stats.SourceMissing = false
			overflowed := len(r.queue) > maxQueuePaths
			if overflowed {
				r.queue = map[string]watch.Kind{}
				r.resolved = map[string]Action{}
			}
			r.mu.Unlock()
			if overflowed {
				c.emit(r.rule.ID, "warn", "待处理路径过多，转为全量对账")
				c.align(r)
				continue
			}
			if !dirty {
				timer.Reset(300 * time.Millisecond)
				dirty = true
			}
		case <-r.wake:
			// UI 裁决 take_remote/save_as 后唤醒：走同一条去抖路径，不另开传输
			// （传输只能在规则 goroutine 内串行发生）。
			// 用户确认的删除也只在此串行执行，绝不在 ConfirmDeletes 的调用方 goroutine 执行。
			c.drainConfirmedDeletes(r)
			if !dirty {
				timer.Reset(300 * time.Millisecond)
				dirty = true
			}
		case <-timer.C:
			dirty = false
			if c.drainQueue(r) {
				// 元信息补齐失败：保持定时重试，事件仍在 r.queue 里，不会丢。
				timer.Reset(eventRetryDelay)
				dirty = true
			}
		}
	}
}

const eventRetryDelay = 500 * time.Millisecond

// drainQueue 取出去抖后的路径集合，补齐远端元信息，逐条决策并串行传输。
// 返回 true 表示本批因远端元信息补齐失败而未完成，调用方应稍后重试。
func (c *Ctrl) drainQueue(r *ruleRuntime) bool {
	// 已确认删除优先在 loop 内串行执行（队列为空时也要处理）。
	c.drainConfirmedDeletes(r)
	r.mu.Lock()
	batch := r.queue
	r.queue = map[string]watch.Kind{}
	// 取出与本批对应的用户裁决，并从 map 中摘除（每批只消费一次）。
	resolved := map[string]Action{}
	pending := map[string]watch.Kind{}
	for rel, kind := range batch {
		if act, ok := r.resolved[rel]; ok {
			resolved[rel] = act
			delete(r.resolved, rel)
		} else {
			pending[rel] = kind
		}
	}
	priorPending := len(r.pendingDel)
	suspended := r.stats.DeleteNeedsConfirm
	r.mu.Unlock()
	if len(batch) == 0 {
		return false
	}
	// UI 裁决不依赖远端元信息，先执行：即使随后补齐元信息失败也不会丢用户的决定。
	for rel, act := range resolved {
		r.mu.Lock()
		r.stats.CurrentFile = rel
		r.mu.Unlock()
		c.applyResolved(r, rel, act)
		r.mu.Lock()
		r.stats.CurrentFile = ""
		r.mu.Unlock()
	}
	if len(resolved) > 0 {
		_ = r.state.Flush()
	}
	if len(pending) > 0 {
		metas, metaErr := c.fetchMeta(r, pending)
		if metaErr != nil {
			c.emitThrottled(r, "fetchmeta", "warn", "远端元信息补齐失败，本批稍后重试："+metaErr.Error())
			// 先用全量对账兜底（align 会清空旧队列），再把本批事件放回队列；
			// 即使 align 也失败，事件仍保留，下一轮重试继续处理，绝不永久丢失。
			c.align(r)
			r.mu.Lock()
			for rel, kind := range pending {
				if _, exists := r.queue[rel]; !exists {
					r.queue[rel] = kind
				}
			}
			r.mu.Unlock()
			return true
		}
		for rel, kind := range pending {
			if r.isCanceled() {
				return false
			}
			r.mu.Lock()
			r.stats.CurrentFile = rel
			r.mu.Unlock()
			c.applyOne(r, rel, kind, metas[rel])
			r.mu.Lock()
			r.stats.CurrentFile = ""
			r.mu.Unlock()
		}
	}
	_ = r.state.Flush()
	// 事件路径的删除也必须过闸门，但有两条硬边界（H2 / 新发现 #5）：
	//   1. 只评估**本批事件新产生**的删除；批前遗留的 pendingDel 一律不碰；
	//   2. 已挂起等待确认的批次（DeleteNeedsConfirm）绝不能在事件路径用
	//      CountKnown=false 放行，必须等用户确认或下一轮完整 align 重评。
	r.mu.Lock()
	newDels := len(r.pendingDel) - priorPending
	canEval := newDels > 0 && priorPending == 0 && !suspended && !r.stats.DeleteNeedsConfirm
	if suspended && len(r.pendingDel) > 0 {
		// 本批又追加了删除：指纹已随集合刷新，但旧批次仍处于挂起状态；
		// 恢复可确认标记，让 UI 能确认合并后的清单，绝不自动放行。
		r.stats.DeleteNeedsConfirm = true
	}
	r.mu.Unlock()
	if canEval {
		c.maybeDelete(r, -1) // -1：本轮远端条目数未知（事件路径）
	}
	return false
}

// inScope 判定一个相对路径是否属于本规则的处理范围：未被 excludes 命中，
// 且不超过 max_depth（MaxDepth<0 表示不限深）。
//
// 这是**唯一**的"路径要不要管"判定，consume 的事件入队过滤与 align 的删除候选
// 过滤都必须调用它。两处一旦各写一份就会漂移，而漂移的代价是把被排除路径当成
// "远端已删"并删掉本地文件（C2）。
func inScope(rule config.SyncRule, rel string) bool {
	// D18 内置忽略：sshore 自己的传输临时文件（中缀 .sshore-sftppart-）永远不属于本规则。
	// 这里**不再**单独调 watch.IsInternalTemp：MatchExclude 内部已经先判它（唯一的判定
	// 实现），重复一层只会制造「测试打红这一行」的假象 —— 关掉它测试照样绿（修复轮 1 /
	// F4 的变异 A2）。内置忽略由 watch 层的 TestMatchExcludeAlwaysDropsInternalTemp 与
	// 本包的引擎级用例独立覆盖。
	if watch.MatchExclude(rel, rule.Excludes) {
		return false
	}
	if rule.MaxDepth >= 0 && strings.Count(rel, "/") > rule.MaxDepth {
		return false
	}
	return true
}

// remotePathFor 把规则内的相对路径映射成远端绝对路径。
//
// kind=file 时 RemotePath 本身就是那个文件（事件/对齐传入的 rel 只是它的
// basename），不能再 Join——否则会向服务器请求 /srv/conf/a.conf/a.conf。
func remotePathFor(rule config.SyncRule, rel string) string {
	return remotePathForRoot(rule, rule.RemotePath, rel)
}

// remotePathForRoot 与 remotePathFor 相同，但使用运行期解析后的绝对根（M5）。
func remotePathForRoot(rule config.SyncRule, root, rel string) string {
	if rule.Kind == "file" {
		return root
	}
	return path.Join(root, rel)
}

// remotePathFor 读取 r.remoteRoot()（受 r.mu 保护）后再映射，保证 Detect /
// ListMany / ScanTree / TransferTo / fetchMeta 全部使用同一个解析后的绝对根。
func (r *ruleRuntime) remotePathFor(rel string) string {
	return remotePathForRoot(r.rule, r.remoteRoot(), rel)
}

func (c *Ctrl) fetchMeta(r *ruleRuntime, batch map[string]watch.Kind) (map[string]*Entry, error) {
	out := map[string]*Entry{}
	if c.d.ListMany == nil {
		return out, nil
	}
	// 注意：不做批量路径拼接的猜测——逐个文件 ls 由 ListMany 承担，
	// 它内部仍是一个 sftp 批处理（约定见 Task 3）。
	paths := make([]string, 0, len(batch))
	for rel := range batch {
		paths = append(paths, r.remotePathFor(rel))
	}
	res, err := c.d.ListMany(r.rule.Host, r.rule.User, paths)
	if err != nil {
		return out, err
	}
	for rel := range batch {
		items, ok := res[r.remotePathFor(rel)]
		if !ok || len(items) == 0 {
			continue // 未知：Decide 会保守下载
		}
		out[rel] = &Entry{RemoteSize: items[0].Size, RemoteMTime: items[0].ModTime}
	}
	return out, nil
}

// align 做一次全量对账：扫描远端，与 entries 的 remote_* 比对（含删除）。
// 首轮（无 entries）时按决策表逐条走"下载/采纳/冲突"。
// maxQueuePaths 是去重队列的上限。超过就退化为"需要全量对账"，而不是继续堆积
// 或阻塞解析侧——解析侧一旦阻塞，本地 ssh 的 stdout 管道写满会反过来阻塞远端
// inotifywait，最终导致内核队列溢出、事件被静默丢弃。
const maxQueuePaths = 5000

// emitThrottled 抑制重复刷屏：同一 key 的同类消息每 5 次才记一条（spec §8.3）。
func (c *Ctrl) emitThrottled(r *ruleRuntime, key, level, msg string) {
	r.mu.Lock()
	if r.logCount == nil {
		r.logCount = map[string]int{}
	}
	r.logCount[key]++
	n := r.logCount[key]
	r.mu.Unlock()
	if n == 1 || n%5 == 0 {
		c.emit(r.rule.ID, level, msg)
	}
}

// refreshDeleteFingerprint 从**当前** r.pendingDel 重新计算删除指纹与统计。
// **必须在持有 r.mu 时调用**。
//
// 非空集合的指纹格式与旧 align 内联实现**完全一致**（轮次时间戳 + 路径集合 FNV），
// 因此 ConfirmDeletes 的等值校验无需改动。**空集合是有意的例外**：旧实现即使
// pendingDel 为空也会写一个非空指纹（DeletePaths 为空 slice），本 helper 改为
// delFP="" / DeleteFingerprint="" / DeletePaths=nil ——「当前没有任何挂起删除」
// 本就不该被表示成一个可被确认的指纹。
//
// 统一收口的原因：事件路径（applyOne 的 ActionDelete）也会往 pendingDel 追加，
// 若只有 align 写指纹，事件路径挂起的删除永远无法确认；且 pendingDel 变大后
// 旧指纹不刷新，用户会确认一批与 UI 所示不符的删除。
func (r *ruleRuntime) refreshDeleteFingerprint() {
	// 任何一次清单/指纹重算都作废"可确认"状态：集合一变，先前闸门的 NeedsConfirm
	// 结论就不再适用于新集合，必须由 maybeDelete 重新过闸门后才可再次确认（FIX 2）。
	r.stats.DeleteNeedsConfirm = false
	if len(r.pendingDel) == 0 {
		r.delFP = ""
		r.stats.DeletePending = 0
		r.stats.DeleteFingerprint = ""
		r.stats.DeletePaths = nil
		return
	}
	h := fnv.New64a()
	for _, rel := range r.pendingDel {
		_, _ = h.Write([]byte(rel))
		_, _ = h.Write([]byte{0})
	}
	r.delFP = fmt.Sprintf("%d-%x", time.Now().UnixNano(), h.Sum64())
	r.stats.DeletePending = len(r.pendingDel)
	r.stats.DeleteFingerprint = r.delFP
	r.stats.DeletePaths = append([]string{}, r.pendingDel...)
}

// invalidateDeleteConfirm 仅作废"可确认"标记（保留给需要只清标记的调用方）。
// H2 / 新发现 #5 之后，远端视图不可信的路径统一改用 refreshDeleteFingerprint：
// 同时清空 pendingDel / 指纹 / 可确认标记，避免陈旧批次被事件路径绕过。
// **必须在持有 r.mu 时调用**；本 helper 内不得再取 state.mu。
func (r *ruleRuntime) invalidateDeleteConfirm() {
	r.stats.DeleteNeedsConfirm = false
}

func (c *Ctrl) align(r *ruleRuntime) {
	if c.d.ListMany == nil {
		return
	}
	if r.rule.Kind == "file" {
		c.alignFile(r)
		return
	}
	ctx := r.ruleContext()
	root, rootErr := c.ensureResolvedRoot(r)
	if rootErr != nil {
		c.emitThrottled(r, "root", "warn", "远端根路径解析失败，跳过本轮："+rootErr.Error())
		return
	}
	snap, err := watch.ScanTree(ctx, c.d.ListMany, r.rule.Host, r.rule.User, root, r.rule.MaxDepth, r.rule.Excludes)
	if ctx.Err() != nil || r.isCanceled() {
		return
	}
	if err != nil || !snap.Complete {
		// 本轮不重算清单、也不跑闸门：远端视图不可信。清空挂起删除并作废指纹/
		// 可确认标记（H2 / 新发现 #5），同时冻结删除直到下一轮完整对账确认——
		// 否则上一轮遗留的 pendingDel 会被任意文件事件以 CountKnown=false 放行。
		// 注意：不清空 r.queue / r.resolved —— 尚未消费的用户裁决必须保留到
		// 下一轮完整对账或 drainQueue 消费（H1）。
		r.mu.Lock()
		r.pendingDel = nil
		r.refreshDeleteFingerprint()
		r.blockDels = true
		r.mu.Unlock()
		c.emit(r.rule.ID, "warn", "对账扫描未完成，跳过本轮")
		return
	}
	r.mu.Lock()
	r.stats.AlignTotal = len(snap.Entries)
	r.stats.AlignScanned = 0 // 每轮重置：否则第二轮起 scanned>total，前端对齐进度永不显示
	r.mu.Unlock()
	var dels []string
	var changed []string
	r.state.With(func(d *StateFile) {
		// 只计算 changed，不预写 Remote*：下载失败/中断时若已把新远端元信息
		// 落盘，下轮对账会误判"未变"而永久漏同步（C1）。本轮快照经 applyOne
		// 传入，成功后才由 applyAction 原子提交基线。
		inConflict := map[string]bool{}
		for _, cf := range d.Conflicts {
			inConflict[cf.RelPath] = true
		}
		for rel, meta := range snap.Entries {
			ent := d.Entries[rel]
			switch {
			case ent == nil:
				changed = append(changed, rel)
			case ent.RemoteSize != meta.Size || ent.RemoteMTime != meta.ModTime:
				// 只在远端真的变了时才处理：Decide 的"有基线且本地未改"分支恒返回
				// GET，无条件处理全部条目会让每次对账都重下整棵树。
				changed = append(changed, rel)
			case !ent.HasLocal && !inConflict[rel]:
				// 未完成条目（此前下载/采纳未成功建立本地基线）：即使远端元信息
				// 与登记值一致也必须重试；冲突中的条目等用户裁决，不重复处理。
				changed = append(changed, rel)
			}
			r.mu.Lock()
			r.stats.AlignScanned++
			r.mu.Unlock()
		}
		for rel, ent := range d.Entries {
			// 不在处理范围的路径（被 exclude 命中 / 超出 max_depth）本轮快照
			// 本就不会包含它，绝不能因此判成"远端已删"而登记删除。只有真正
			// 在范围内、又缺席于快照的条目才是删除候选。
			if !inScope(r.rule, rel) {
				continue
			}
			if _, ok := snap.Entries[rel]; !ok && ent.HasLocal {
				dels = append(dels, rel)
			}
		}
	})
	// 远端与本地都已不存在的条目（both-gone）不是待确认删除：清理基线，避免它
	// 每轮对账都作为待删候选反复触发阈值挂起（小集合下会永远要求确认一个不存在的文件）。
	var bothGone []string
	liveDels := make([]string, 0, len(dels))
	for _, rel := range dels {
		local, lerr := LocalTarget(r.rule.LocalPath, rel)
		if lerr != nil {
			continue
		}
		st, serr := osStat(local)
		if errors.Is(serr, fs.ErrNotExist) || (serr == nil && !st.Exists) {
			bothGone = append(bothGone, rel)
			continue
		}
		liveDels = append(liveDels, rel)
	}
	if len(bothGone) > 0 {
		r.state.With(func(d *StateFile) {
			for _, rel := range bothGone {
				delete(d.Entries, rel)
				r.clearPathIssues(d, rel)
			}
		})
	}
	r.mu.Lock()
	r.pendingDel = liveDels
	r.refreshDeleteFingerprint()
	r.logCount = map[string]int{} // 每轮对账后重置节流计数
	// 完整扫描成功即视为已完成对账，主动解除删除暂停。因此 RootGone/Overflow
	// 两个闸门臂只在事件路径（blockDels 仍可能为真、且没有全量扫描背书）上生效。
	r.blockDels = false
	r.stats.Pending = len(snap.Entries)
	r.mu.Unlock()
	// 只处理新增/变化/未完成条目；本轮远端快照随 applyOne 传入，下载成功后
	// 才提交 Remote*/Local* 基线。下载前不 Flush，避免中断后误判已同步（C1）。
	// r.queue / r.resolved 刻意保留：尚未消费的用户裁决由 drainQueue 后续执行。
	for _, rel := range changed {
		if r.isCanceled() {
			return
		}
		meta := snap.Entries[rel]
		c.applyOne(r, rel, watch.KindWrite, &Entry{RemoteSize: meta.Size, RemoteMTime: meta.ModTime})
	}
	_ = r.state.Flush()
	if r.isCanceled() {
		return
	}
	c.maybeDelete(r, len(snap.Entries), snap.Complete)
}

// alignFile 处理 kind=file：不做目录 BFS，只盯着那一个文件。
// 远端源文件消失时**本地保留不动、规则不进 error**（文件很可能稍后回来），
// 且**不受 mirror_delete 影响**——"源消失"更可能是路径配错或文件被临时挪走。
func (c *Ctrl) alignFile(r *ruleRuntime) {
	if c.d.ListMany == nil {
		return
	}
	root, rootErr := c.ensureResolvedRoot(r)
	if rootErr != nil {
		c.emitThrottled(r, "root", "warn", "远端根路径解析失败，跳过本轮："+rootErr.Error())
		return
	}
	// 不清空 r.queue / r.resolved：尚未消费的用户裁决须保留到 drainQueue（H1）。
	// 单文件规则无镜像删除，pendingDel 恒为空，仍作防御性清理。
	r.mu.Lock()
	r.pendingDel = nil
	r.refreshDeleteFingerprint()
	r.mu.Unlock()
	res, err := c.d.ListMany(r.rule.Host, r.rule.User, []string{root})
	if r.isCanceled() {
		return
	}
	if err != nil {
		c.emitThrottled(r, "meta", "warn", "远端元信息读取失败："+err.Error())
		return
	}
	items, ok := res[root]
	if !ok || len(items) == 0 {
		r.mu.Lock()
		r.stats.SourceMissing = true
		r.mu.Unlock()
		c.emitThrottled(r, "missing", "warn", "远端源文件缺失，本地保留不动")
		return
	}
	r.mu.Lock()
	r.stats.SourceMissing = false
	r.mu.Unlock()
	rel := path.Base(root)
	meta := &Entry{RemoteSize: items[0].Size, RemoteMTime: items[0].ModTime}
	// 与 dir align 对齐：只在条目缺失或远端真的变了时才处理。Decide 的
	// "有基线且本地未改"分支恒返回 GET，无条件 applyOne 会让远端没变的文件
	// 每轮对账都被重下载（本地改过则刷假冲突）。单文件没有 snap.Entries 预登记，
	// diff 依据就是 d.Entries[rel] 与本轮取回的远端元信息。
	changed := true
	r.state.With(func(d *StateFile) {
		if ent := d.Entries[rel]; ent != nil && ent.RemoteSize == meta.RemoteSize && ent.RemoteMTime == meta.RemoteMTime {
			// 远端未变且已建立本地基线 ⇒ 跳过；未完成（!HasLocal）且不在冲突
			// 中的条目仍须重试，否则下载失败后会永久漏同步（C1）。
			if ent.HasLocal {
				changed = false
			} else {
				for _, cf := range d.Conflicts {
					if cf.RelPath == rel {
						changed = false
						break
					}
				}
			}
		}
	})
	if changed {
		c.applyOne(r, rel, watch.KindWrite, meta)
		_ = r.state.Flush()
	}
}

// applyOne 走决策表并执行动作。全程在规则 goroutine 内 ⇒ 传输天然串行。
func (c *Ctrl) applyOne(r *ruleRuntime, rel string, kind watch.Kind, remote *Entry) {
	c.applyAction(r, rel, kind, remote, ActionSkip, false)
}

// applyResolved 执行用户在冲突卡片上裁决的动作，**不重跑 Decide**：
// Decide 是纯决策表、没有"用户意图"输入，对同一个冲突状态只会再次返回 Conflict，
// 会让 take_remote / save_as 永远无法落地。
func (c *Ctrl) applyResolved(r *ruleRuntime, rel string, action Action) {
	c.applyAction(r, rel, watch.KindWrite, nil, action, true)
}

// applyAction 是 applyOne / applyResolved 的共同实现：hasForced 为真时直接执行
// forced（用户裁决），否则才走 Decide。
func (c *Ctrl) applyAction(r *ruleRuntime, rel string, kind watch.Kind, remote *Entry, forced Action, hasForced bool) {
	local, err := LocalTarget(r.rule.LocalPath, rel)
	if err != nil {
		c.emit(r.rule.ID, "error", "拒绝非法路径："+rel)
		return
	}
	st, statErr := osStat(local)
	if statErr != nil && !errors.Is(statErr, fs.ErrNotExist) {
		// "读不到本地状态" ≠ "本地不存在"：不能落进 Decide 的 re-download 分支
		// 去覆盖一个只是暂时不可读（权限、符号链接环等）的本地文件。本轮跳过。
		c.emitThrottled(r, "stat:"+rel, "warn", "读取本地文件状态失败，本轮跳过 "+rel+"："+statErr.Error())
		return
	}
	// 在 state 锁内复制条目快照。**绝不把 *Entry 指针带出锁外**：UI 的
	// ResolveConflict(keep_local) 会在 With 内改同一 *Entry 的 Remote*/Local*，
	// 引擎锁外读字段会构成数据竞争（-race 可复现）。
	// C1：绝不在此预写 d.Entries[rel].Remote*。snap 是局部副本（已登记条目叠加
	// 本轮远端元信息）仅供 Decide 使用；只有 ActionGet / ActionAdopt 成功后才
	// 在各自分支原子提交 Remote* 与 Local* 基线，下载失败/中断不留假基线。
	var orig, snap Entry
	hadEntry := false
	r.state.With(func(d *StateFile) {
		if e, ok := d.Entries[rel]; ok {
			orig = *e
			hadEntry = true
			snap = *e
		}
		if remote != nil {
			snap.RemoteSize, snap.RemoteMTime = remote.RemoteSize, remote.RemoteMTime
		}
	})
	// H3：远端元信息仍存在时，删除事件必须按写入处理（删除后立即重建、
	// 或延迟到达的 delete 都不能删掉远端仍活着的本地文件）。
	effectiveKind := kind
	if kind == watch.KindDelete && remote != nil {
		effectiveKind = watch.KindWrite
	}
	// H3：非删除事件且远端元信息与已登记基线完全一致（且已有本地基线）⇒ 重复/
	// 延迟事件，直接跳过。否则 keep_local 之后的同路径事件会再次 Decide 出
	// ActionGet，用远端旧内容覆盖用户刚保留的本地文件。
	if !hasForced && effectiveKind != watch.KindDelete && remote != nil && hadEntry &&
		orig.HasBaseline() && orig.RemoteSize == remote.RemoteSize && orig.RemoteMTime == remote.RemoteMTime {
		return
	}
	var ent *Entry
	if hadEntry || remote != nil {
		ent = &snap
	}
	var action Action
	var reason string
	if hasForced {
		action, reason = forced, "用户裁决"
	} else {
		action, reason = Decide(effectiveKind, ent, st, r.rule.MirrorDelete)
	}
	switch action {
	case ActionGet, ActionSaveAs:
		remotePath := r.remotePathFor(rel)
		target := local
		saveAs := action == ActionSaveAs
		if saveAs {
			// 另存为：远端版本写到 <name>.remote-<ts>，**本地原文件保留**，
			// 且**不更新基线**（原文件根本没有变化）。
			target = local + ".remote-" + time.Now().Format("20060102-150405")
		}
		// 单文件失败退避重试 3 次（1s/4s/16s）；仍失败则标记并**继续处理其它文件**，
		// 一个权限错误的文件不该让整条规则停摆。
		ctx := r.ruleContext()
		var lastErr error
		for attempt := 0; attempt < 3; attempt++ {
			if attempt > 0 {
				select {
				case <-ctx.Done():
					return
				case <-r.cancel:
					return
				case <-c.d.After(retryDelay(attempt)):
				}
			}
			if ctx.Err() != nil || r.isCanceled() {
				return
			}
			if lastErr = TransferToContext(ctx, c.d.Transfer, r.rule.Host, r.rule.User, remotePath, target, r.rule.ID, nil); lastErr == nil {
				break
			}
			// 规则停止/删除导致的取消不是下载失败：不记失败、不重试、不落盘。
			if ctx.Err() != nil || r.isCanceled() {
				return
			}
		}
		if lastErr != nil {
			c.emit(r.rule.ID, "error", "下载 "+rel+" 失败（已重试 3 次）："+lastErr.Error())
			r.mu.Lock()
			r.stats.Failed++
			r.mu.Unlock()
			r.state.With(func(d *StateFile) {
				d.Failed = append(d.Failed, FailedItem{RelPath: rel, Err: lastErr.Error(),
					At: time.Now().Format(time.RFC3339), Action: action, Forced: hasForced})
			})
			return
		}
		if saveAs {
			r.state.With(func(d *StateFile) {
				r.clearPathIssues(d, rel)
			})
			c.emit(r.rule.ID, "info", "远端副本已另存为 "+filepath.Base(target))
			return
		}
		now := time.Now().UTC().Format(time.RFC3339)
		after, statErr := osStat(local)
		if statErr != nil {
			// 不能把零值当成"基线"写进去：那会让下一次比对恒不等，刷出假冲突。
			c.emit(r.rule.ID, "warn", "下载后无法读取本地状态，本条暂不登记基线："+rel)
			return
		}
		r.state.With(func(d *StateFile) {
			e := d.Entries[rel]
			if e == nil {
				e = &Entry{}
				d.Entries[rel] = e
			}
			e.LocalSize, e.LocalMTime, e.HasLocal, e.WrittenAt = after.Size, after.ModTime, true, now
			if hadEntry || remote != nil {
				// 同批刚取回的远端元信息必须一并登记：只写 Local*/HasLocal 会让
				// 下一次对账看到 Remote*=0 而判成"远端变化"，再下载一次。
				e.RemoteSize, e.RemoteMTime = snap.RemoteSize, snap.RemoteMTime
			}
			r.clearPathIssues(d, rel)
		})
		r.mu.Lock()
		r.stats.Done++
		r.mu.Unlock()
		c.emit(r.rule.ID, "info", "下载 "+rel+"（"+reason+"）")
	case ActionAdopt:
		r.state.With(func(d *StateFile) {
			e := d.Entries[rel]
			if e == nil {
				e = &Entry{}
				d.Entries[rel] = e
			}
			e.LocalSize, e.LocalMTime, e.HasLocal, e.Adopted = st.Size, st.ModTime, st.Exists, true
			if hadEntry || remote != nil {
				// 与 Get 分支对齐：本轮取回的远端元信息必须一并登记，否则下一次
				// 对账看到 Remote*=0 会判成"远端变化"，再下载一次（本地改过则假冲突）。
				e.RemoteSize, e.RemoteMTime = snap.RemoteSize, snap.RemoteMTime
			}
			// M6：采纳成功后清除同路径遗留的冲突/失败记录，否则卡片计数与清单
			// 永远清不干净。
			r.clearPathIssues(d, rel)
		})
		c.emit(r.rule.ID, "info", rel+" 本地已存在且大小一致，未下载（未校验内容）")
	case ActionConflict:
		// ent 可能为 nil（"远端元信息未知但本地已存在"，见 Decide）；此时远端
		// 字段保持零值。
		remoteSize, remoteMTime := int64(0), ""
		if ent != nil {
			remoteSize, remoteMTime = ent.RemoteSize, ent.RemoteMTime
		}
		r.state.With(func(d *StateFile) {
			UpsertConflict(d, Conflict{RelPath: rel, RemoteSize: remoteSize, RemoteMTime: remoteMTime,
				LocalSize: st.Size, LocalMTime: st.ModTime, DetectedAt: time.Now().Format(time.RFC3339)})
			r.refreshConflicts(d)
		})
		c.emit(r.rule.ID, "warn", rel+" 本地已修改，未覆盖")
	case ActionDelete:
		// 绝不在 applyOne 里直接删：删除必须统一过六重闸门。这里只登记，
		// 由 maybeDelete 在闸门放行后才真正执行。
		r.mu.Lock()
		r.addPendingDeleteLocked(rel)
		r.mu.Unlock()
		c.emit(r.rule.ID, "info", "待删除本地 "+rel+"（"+reason+"）")
	}
}

// maybeDelete 在删除闸门放行时才删本地文件。批次在 r.mu 下取好快照后交给
// executeDeletes —— 后者不再回读 r.pendingDel，避免并发对账换掉清单。
//
// curCount<0 表示事件路径（远端条目数未知，CountKnown=false）；scanComplete 由
// 调用方传入（align 传扫描完整性；事件路径是文件级事件，默认 true），不在此处硬编码。
func (c *Ctrl) maybeDelete(r *ruleRuntime, curCount int, scanComplete ...bool) {
	complete := true
	if len(scanComplete) > 0 {
		complete = scanComplete[0]
	}
	r.mu.Lock()
	batch := append([]string{}, r.pendingDel...)
	pending := len(batch)
	first, blocked := r.firstRound, r.blockDels
	r.firstRound = false // 第一轮只放行一次
	r.mu.Unlock()
	countKnown := curCount >= 0
	prev := 0
	if countKnown {
		prev = curCount + pending
	}
	res := EvaluateDeleteGate(DeleteGateInput{
		MirrorDelete: r.rule.MirrorDelete, Complete: complete,
		FirstRound: first, RootGone: blocked, Overflow: blocked,
		CountKnown: countKnown, PrevCount: prev, CurCount: curCount, PendingCount: pending,
	})
	if !res.Allowed {
		r.mu.Lock()
		if !res.NeedsConfirm {
			// 硬拒绝：清空 pendingDel 并刷新指纹（H2）。否则 pendingDel 残留会让
			// drainQueue 的 priorPending 恒 >=1，事件路径删除永久卡死。
			r.pendingDel = nil
			r.refreshDeleteFingerprint()
		} else {
			// 只有"数量阈值挂起"才是用户可确认的批次，保留清单与指纹等待确认。
			r.stats.DeleteNeedsConfirm = true
		}
		r.mu.Unlock()
		if res.NeedsConfirm {
			c.emit(r.rule.ID, "warn", fmt.Sprintf("本轮待删 %d 个文件，已挂起等待确认", pending))
		} else if pending > 0 {
			c.emit(r.rule.ID, "warn", "已禁止删除："+res.Reason)
		}
		return
	}
	// 闸门放行：清空清单与确认指纹（批次已快照），再执行这一批。
	// refreshDeleteFingerprint 会把 DeleteNeedsConfirm 清回 false。
	r.mu.Lock()
	r.pendingDel = nil
	r.refreshDeleteFingerprint()
	r.mu.Unlock()
	c.executeDeletes(r, batch)
}

// executeDeletes 是两条删除路径（对账/事件、用户确认）的**唯一**收口点。
// batch 必须由调用方在 r.mu 下快照，本方法不回读 r.pendingDel：并发 align 换掉
// 清单时回读会删掉用户从未确认的那一批。每个文件删除前都要重新比对本地与基线，
// 本地被改过的一律保留（与事件路径 Decide 的语义对齐）。
func (c *Ctrl) executeDeletes(r *ruleRuntime, batch []string) {
	for _, rel := range batch {
		// 每次删除前检查取消：Stop / 重连后已确认批次不得继续删本地文件（H3）。
		if r.isCanceled() {
			return
		}
		local, err := LocalTarget(r.rule.LocalPath, rel)
		if err != nil {
			continue
		}
		// 本地状态必须在锁外读取：StateStore.With 的回调里禁止任何 IO。
		st, statErr := osStat(local)
		if statErr != nil || !st.Exists {
			// 本地也已不存在（both-gone）：清掉基线条目，避免每轮对账反复把它列为待删。
			// 仅对“确实不存在”清理；权限等不可读错误保留条目，等待后续可读时再判定。
			if statErr == nil || errors.Is(statErr, fs.ErrNotExist) {
				r.state.With(func(d *StateFile) {
					delete(d.Entries, rel)
					r.clearPathIssues(d, rel)
				})
			}
			continue
		}
		keep := false
		r.state.With(func(d *StateFile) {
			e := d.Entries[rel]
			if e != nil && e.HasLocal && (st.Size != e.LocalSize || st.ModTime != e.LocalMTime) {
				keep = true
			}
		})
		if keep {
			c.emit(r.rule.ID, "warn", "本地文件已被修改，保留不删："+rel)
			continue
		}
		if err := osRemove(local); err != nil {
			// 删除失败绝不能顺手删条目：否则该文件成为永久孤儿，再也不会被对账到。
			c.emit(r.rule.ID, "warn", "删除本地文件失败："+rel+" "+err.Error())
			continue
		}
		r.state.With(func(d *StateFile) {
			delete(d.Entries, rel)
			r.clearPathIssues(d, rel)
		})
	}
	_ = r.state.Flush()
}

// ResolveConflict 只写队列并唤醒规则 goroutine，**绝不自己传输**。
func (c *Ctrl) ResolveConflict(id, rel string, action ConflictAction, local LocalState) error {
	c.mu.Lock()
	r := c.run[id]
	c.mu.Unlock()
	if r == nil {
		return fmt.Errorf("规则未在运行: %s", id)
	}
	var req TransferOrDelete
	var err error
	r.state.With(func(d *StateFile) {
		req, err = ResolveConflict(d, rel, action, local, time.Now().Format(time.RFC3339))
		if err == nil {
			// 裁决即移除一条冲突：计数必须同步下降，卡片上的「冲突」按钮才会消失。
			r.refreshConflicts(d)
		}
	})
	if err != nil {
		return err
	}
	_ = r.state.Flush()
	if req.Action == ActionGet || req.Action == ActionSaveAs {
		// 记下用户裁决：loop 在 drainQueue 里直接执行它，而不是让 Decide 重判
		//（Decide 对同一冲突状态只会再次返回 Conflict，take_remote/save_as 永不落地）。
		r.mu.Lock()
		if r.resolved == nil {
			r.resolved = map[string]Action{}
		}
		r.resolved[rel] = req.Action
		r.queue[rel] = watch.KindWrite
		r.mu.Unlock()
		select {
		case r.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

// ConfirmDeletes 执行挂起的删除；执行前**逐条重新校验**远端仍不存在，
// 任何一条已恢复即整批作废（挂载点恢复后用户在陈旧卡片上点确认，
// 语义上就是删一批本不该删的文件）。
func (c *Ctrl) ConfirmDeletes(id, fingerprint string) error {
	c.mu.Lock()
	r := c.run[id]
	c.mu.Unlock()
	if r == nil {
		return fmt.Errorf("规则未在运行: %s", id)
	}
	r.mu.Lock()
	// FIX 2b 纵深防御：只有闸门以"数量阈值"臂挂起的批次才允许确认。硬拒绝臂
	// （镜像关闭/根消失/扫描不完整/溢出/首轮/远端疑似清空）绝不提供确认入口；
	// 没有该标记时即使指纹碰巧匹配也必须拒绝。
	if !r.stats.DeleteNeedsConfirm {
		r.mu.Unlock()
		return fmt.Errorf("没有等待确认的删除批次：删除闸门未以数量阈值挂起本批")
	}
	if r.delFP != fingerprint {
		r.mu.Unlock()
		return fmt.Errorf("确认已过期：删除清单已变化，请重新查看")
	}
	batch := append([]string{}, r.pendingDel...)
	r.mu.Unlock()
	metas, err := c.fetchMeta(r, func() map[string]watch.Kind {
		m := map[string]watch.Kind{}
		for _, rel := range batch {
			m[rel] = watch.KindDelete
		}
		return m
	}())
	if err != nil {
		// 无法确认远端状态时**绝不删**：一次瞬时 sftp 故障就会删掉远端其实仍在的文件。
		return fmt.Errorf("无法确认远端状态，已取消本批删除: %w", err)
	}
	for rel := range metas {
		if metas[rel] != nil {
			c.emit(r.rule.ID, "warn", "远端文件已恢复，取消整批删除："+rel)
			return nil
		}
	}
	// fetchMeta 是锁外网络往返，期间并发 align 可能换掉清单。删除前**重新**校验
	// 指纹与可确认标记并取最后一份快照，保证删掉的正是用户确认过的那一批。
	r.mu.Lock()
	if !r.stats.DeleteNeedsConfirm {
		r.mu.Unlock()
		return fmt.Errorf("没有等待确认的删除批次：删除闸门未以数量阈值挂起本批")
	}
	if r.delFP != fingerprint {
		r.mu.Unlock()
		return fmt.Errorf("确认已过期：删除清单已变化，请重新查看")
	}
	final := append([]string{}, r.pendingDel...)
	r.pendingDel = nil
	r.refreshDeleteFingerprint()
	// H3：只把确认批次挂到运行时并唤醒 loop 串行执行，绝不在调用方 goroutine
	// 直接执行 executeDeletes（与 loop 传输 / Stop 并发竞争）。
	r.confirmedDel = append(r.confirmedDel, final...)
	r.mu.Unlock()
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return nil
}

// drainConfirmedDeletes 在 loop goroutine 内取出并执行已确认的删除批次。
// 每次删除前 executeDeletes 都会检查 r.isCanceled()。
func (c *Ctrl) drainConfirmedDeletes(r *ruleRuntime) {
	r.mu.Lock()
	if len(r.confirmedDel) == 0 {
		r.mu.Unlock()
		return
	}
	batch := append([]string{}, r.confirmedDel...)
	r.confirmedDel = nil
	r.mu.Unlock()
	c.executeDeletes(r, batch)
}

// RetryFailed 把状态文件里记录的失败项重新入队并唤醒 loop goroutine。
// 与 ResolveConflict 同一约束：**只入队与唤醒，绝不自己传输** —— UI 线程持状态锁
// 去下载会与引擎的串行传输形成 ABBA 死锁。
func (c *Ctrl) RetryFailed(id string) (int, error) {
	c.mu.Lock()
	r := c.run[id]
	c.mu.Unlock()
	if r == nil {
		return 0, fmt.Errorf("规则未在运行: %s", id)
	}
	type retryItem struct {
		rel    string
		action Action
		forced bool
	}
	var items []retryItem
	r.state.With(func(d *StateFile) {
		if len(d.Failed) == 0 {
			return
		}
		items = make([]retryItem, 0, len(d.Failed))
		for _, f := range d.Failed {
			if f.RelPath != "" {
				items = append(items, retryItem{rel: f.RelPath, action: f.Action, forced: f.Forced})
			}
		}
		d.Failed = nil
	})
	r.mu.Lock()
	for _, it := range items {
		r.queue[it.rel] = watch.KindWrite
		if it.forced {
			// 重放用户当初的裁决（take_remote→ActionGet、save_as→ActionSaveAs），走引擎
			// 已有的强制动作通道。绝不能重跑 Decide：对同一冲突状态它只会再判一次
			// Conflict，用户点过的「用远端覆盖」会被一张全新的冲突卡片顶掉。
			// 判据必须是 Forced 而不是 Action —— Decide 推导的普通下载同样是 ActionGet，
			// 按 Action 特判会把普通下载误当成用户裁决。
			if r.resolved == nil {
				r.resolved = map[string]Action{}
			}
			r.resolved[it.rel] = it.action
		}
	}
	// 只减去本次真正重排的条数，**不能直接清零**：r.state.With 摘除 d.Failed 之后、
	// 这里更新 stats 之前，引擎 goroutine 可能又记下一个新失败（r.stats.Failed++ 并
	// append 到 d.Failed）。硬清零会把这个新失败的计数抹掉、又不会重新入队，卡片于是
	// 显示「失败 0」而失败清单里仍有条目（-race 看不到这种逻辑竞态）。
	if r.stats.Failed > len(items) {
		r.stats.Failed -= len(items)
	} else {
		r.stats.Failed = 0
	}
	r.mu.Unlock()
	// FIX 4：即使 items 为空（Failed 里全是空 RelPath 被过滤掉），也必须 Flush，
	// 否则刚清空的 d.Failed 不落盘，重启后又冒出来。
	_ = r.state.Flush()
	if len(items) == 0 {
		return 0, nil
	}
	select {
	case r.wake <- struct{}{}:
	default:
	}
	return len(items), nil
}

// refreshConflicts 让 r.stats.Conflicts 等于状态文件里**当前仍挂起**的冲突数。
// 必须在 r.state.With 的回调内调用（此时已持 state.mu）：内部只加 r.mu，维持
// state.mu → r.mu 的锁顺序。所有改动 d.Conflicts 的分支都要经它刷新，否则计数会
// 与清单漂移 —— 按钮该消失时不消失，或显示一个背后没有任何冲突的计数。
func (r *ruleRuntime) refreshConflicts(d *StateFile) {
	r.mu.Lock()
	r.stats.Conflicts = len(d.Conflicts)
	r.mu.Unlock()
}

// clearPathIssues 在一次成功的动作落地后清除同路径遗留的冲突与失败记录，
// 并同步刷新统计（M6）。必须在 r.state.With 的回调内调用。
func (r *ruleRuntime) clearPathIssues(d *StateFile, rel string) {
	removeConflict(d, rel)
	removed := removeFailed(d, rel)
	if removed > 0 {
		r.mu.Lock()
		r.stats.Failed -= removed
		if r.stats.Failed < 0 {
			r.stats.Failed = 0
		}
		r.mu.Unlock()
	}
	r.refreshConflicts(d)
}

// addPendingDeleteLocked 追加一条待删路径（去重）并刷新指纹。必须在 r.mu 下调用。
func (r *ruleRuntime) addPendingDeleteLocked(rel string) {
	for _, p := range r.pendingDel {
		if p == rel {
			return
		}
	}
	r.pendingDel = append(r.pendingDel, rel)
	r.refreshDeleteFingerprint()
}

func removeConflict(d *StateFile, rel string) {
	for i := range d.Conflicts {
		if d.Conflicts[i].RelPath == rel {
			d.Conflicts = append(d.Conflicts[:i], d.Conflicts[i+1:]...)
			return
		}
	}
}

// removeFailed 删除失败清单中同路径的条目，返回删除条数。
func removeFailed(d *StateFile, rel string) int {
	if len(d.Failed) == 0 {
		return 0
	}
	kept := d.Failed[:0]
	removed := 0
	for _, f := range d.Failed {
		if f.RelPath == rel {
			removed++
			continue
		}
		kept = append(kept, f)
	}
	d.Failed = kept
	return removed
}
