package sync

import (
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"sshore/internal/watch"
	"time"
)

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
