package sync

import (
	"errors"
	"io/fs"
	"path"
	"sshore/internal/watch"
)

func (c *Ctrl) align(r *ruleRuntime) {
	c.alignWithSnapshot(r, nil)
}

func (c *Ctrl) alignWithSnapshot(r *ruleRuntime, preSnap *watch.Snapshot) {
	if c.d.ListMany == nil {
		return
	}
	if r.rule.Kind == "file" {
		c.alignFile(r)
		return
	}
	ctx := r.ruleContext()
	var snap watch.Snapshot
	var err error
	if preSnap != nil {
		snap = *preSnap
	} else {
		root, rootErr := c.ensureResolvedRoot(r)
		if rootErr != nil {
			c.emitThrottled(r, "root", "warn", "远端根路径解析失败，跳过本轮："+rootErr.Error())
			return
		}
		snap, err = watch.ScanTree(ctx, c.d.ListMany, r.rule.Host, r.rule.User, root, r.rule.MaxDepth, r.rule.Excludes)
	}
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
