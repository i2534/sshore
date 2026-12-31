package sync

import (
	"context"
	"errors"
	"fmt"
	"path"
	"sshore/internal/config"
	"sshore/internal/sshconn"
	"sshore/internal/watch"
	"strings"
	"time"
)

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
		// PollSource 首轮已完成一次 ScanTree，直接复用其基线快照避免连续两次全量扫描。
		r.mu.Lock()
		r.firstRound = true
		r.mu.Unlock()
		if ps, ok := src.(*watch.PollSource); ok {
			if snap, ok := ps.TakeInitialSnapshot(); ok {
				c.alignWithSnapshot(r, &snap)
			} else {
				c.align(r)
			}
		} else {
			c.align(r)
		}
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
