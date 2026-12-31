package sync

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"sshore/internal/watch"
	"time"
)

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
