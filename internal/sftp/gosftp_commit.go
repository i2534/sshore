package sftp

import (
	"errors"
	"fmt"
	"github.com/pkg/sftp"
	"os"
	"sort"
)

// commitRemote 把已完整落盘的远端 .part 提交成 target。
//
// 有 posix-rename 且真的成功 → 原子覆盖；否则（扩展缺失 / PosixRename 返回任何非 nil）
// 一律回退 backup-swap（约束 3：Task 0 只在 6 次运行、零次独立失败上观测到覆盖成功，
// 绝不把「扩展可用」当「覆盖必成」）。
//
// backup-swap 的顺序（C1 修复轮 1 重排）：
//  1. 先把 (target,bak,part) 三元组写进 journal —— **intent 必须先于任何破坏性改名落盘**。
//     旧顺序（先 target→bak 再 Begin）中间的崩溃会留下「target 名已消失、journal 仍空」，
//     旧内容只剩在随机 bak 名里，恢复侧无法从 bak 反推 target（长路径退化名更只剩目录）。
//  2. Rename(target,bak)；3. Rename(part,target)；4. Done 并删 bak。
//
// 只有「目标本来就不存在」的 ENOENT 才走直接提交；其它错误（权限/被占用）必须上报。
//
// 错误策略（I3 修复轮 1，逐条明确）：
//   - journal.Begin 失败 → 立刻返回，**绝不动 target**（否则进入无 journal 保护的破坏窗口）。
//   - Rename(target,bak) 非 ENOENT 失败 → 原样返回该错误；顺手尽力清掉刚写的 intent，
//     清不掉只 warn（主错误照报）。
//   - Rename(part,target) 失败 → 回滚 bak→target：回滚成功则**清条目**（I2）并返回原错误；
//     回滚失败则**保留条目**并把回滚错误一并返回（供下次启动按 journal 恢复）。
//   - 提交已成功后的清理失败（Done / Remove(bak)）**不改变「提交成功」这一事实**，
//     只发 warn 日志：这里返回错误会让 Put 报失败，并发布一个已被 rename 掉、不存在的
//     PartPath（假锚点）。warn 不是静默 —— logf 为 nil（纯单测）时才丢弃，与 emit=nil 一致。
func commitRemote(s *Session, hasPosix bool, part, target string, j *swapJournal, logf func(string, ...any)) error {
	warn := func(format string, args ...any) {
		if logf != nil {
			logf(format, args...)
		}
	}
	if hasPosix {
		if err := posixRename(s.Conn, part, target); err == nil {
			return nil
		}
	}
	bak := BakNameRemote(target) // 远端 POSIX 路径：必须用 Remote 家族
	// 1) intent 先落盘；Begin 失败绝不进入破坏性改名。
	if j != nil {
		// S1 守卫：同键 (host,user,target) 旧条目可能处于「target→bak 已成功、part→target
		// 失败、回滚也失败」的待恢复态（commitRemote 失败时明确保留条目），或上次崩溃现场。
		// 旧 bak 是目标旧内容的唯一副本，Begin 的去重会把它顶掉成永久孤儿（RecoverSwaps 只在
		// 退出时跑）。因此 Begin 之前必须先按决策表恢复旧条目：恢复成功才允许覆盖；恢复失败
		// 则中止本次上传（此时尚未动 target、尚未 Begin，旧条目/旧 bak 原样保留）。
		// 探测用本次会话（host/user 与旧条目同键，归属一致，符合 F1）；close 为 no-op，
		// 绝不关掉归传输所有的在飞会话。
		if old, ok := findPendingSwap(j, s.Host, s.User, target); ok {
			if rerr := recoverSwapEntry(connRecoverProbe{c: s.Conn}, j, old, warn); rerr != nil {
				return fmt.Errorf("目标 %s 存在未恢复的 swap 现场，恢复失败，已中止本次上传（旧条目保留）: %w", target, rerr)
			}
		}
		// host/user 取自本次会话：条目自带归属，恢复时只在该主机上探测（修复轮 1 / F1）。
		if err := j.Begin(s.Host, s.User, target, bak, part); err != nil {
			return fmt.Errorf("登记 swap journal 失败，未改动目标: %w", err)
		}
	}
	// 2) target → bak。绝不先删目标：替换物没落位前目标内容始终存在（原名或 bak 名）。
	if err := renameRemote(s.Conn, target, bak); err != nil {
		if !os.IsNotExist(err) {
			// I4：非 ENOENT（权限/被占用）必须上报，绝不当作「目标不存在」直接提交 ——
			// 那会把失败当成功，还会绕过 journal。target 没被动，清掉已无意义的 intent。
			if j != nil {
				if derr := j.Done(s.Host, s.User, target, bak, part); derr != nil {
					warn("清理 swap journal 条目失败（目标改名失败时）: %v", derr)
				}
			}
			return err
		}
		// 目标原本不存在：无旧内容可丢，直接提交；intent 已无意义，先清（清不掉只 warn）。
		if j != nil {
			if derr := j.Done(s.Host, s.User, target, bak, part); derr != nil {
				warn("清理 swap journal 条目失败（目标本不存在时）: %v", derr)
			}
		}
		return renameRemote(s.Conn, part, target)
	}
	// 3) part → target。
	if err := renameRemote(s.Conn, part, target); err != nil {
		// 回滚：替换物没落位，绝不丢目标。回滚成功才清条目；失败必须保留条目并上报。
		if rbErr := renameRemote(s.Conn, bak, target); rbErr != nil {
			return fmt.Errorf("提交失败: %w; 回滚 %s → %s 亦失败（journal 条目已保留，待恢复）: %v",
				err, bak, target, rbErr)
		}
		if j != nil {
			if derr := j.Done(s.Host, s.User, target, bak, part); derr != nil {
				return fmt.Errorf("%w（回滚成功但清理 journal 失败，条目保留）: %v", err, derr)
			}
		}
		return err
	}
	// 4) 提交成功：清理失败只 warn（见函数头错误策略）。
	if j != nil {
		if err := j.Done(s.Host, s.User, target, bak, part); err != nil {
			warn("提交成功但清理 swap journal 条目失败: %v", err)
		}
	}
	if err := removeRemote(s.Conn, bak); err != nil && !os.IsNotExist(err) {
		warn("提交成功但删除备份 %s 失败（残留孤儿 bak；.bak 不在任何清理判据内，只能靠这里删）: %v", bak, err)
	}
	return nil
}

// probeRecoverSession 是恢复探测会话的唯一注入点（生产：池 + 真实会话）。
// 返回的 reopenSession 由调用方 defer Close：恢复可能与磁盘状态不一致，做完直接关掉，
// 绝不把这条会话放回 idle 供后续操作复用。
var probeRecoverSession = func(g *GoBackend, host, user string) (reopenSession, error) {
	// M3：走 AcquireRecover（不是 AcquireList）—— 启动恢复探测不点亮粘性 Connected，
	// 新建会话也不加入 pool.all；关闭时经 pool.Release(s,false) 从池里彻底摘除。
	s, err := g.pool.AcquireRecover(host, user)
	if err != nil {
		return nil, err
	}
	if s.Conn == nil {
		g.pool.Release(s, false)
		return nil, errors.New("会话没有 SFTP 连接")
	}
	return &sessionReopener{s: s, pool: g.pool}, nil
}

// sessionReopener 把 *Session 适配成 reopenSession：close 经 pool.Release(s,false)
// （摘出 pool.all + 有界关闭，回收 ssh 子进程），而不是只 s.close() 把死会话留在池里。
// pool 为 nil 时退回直接 close（仅供单测构造）。
type sessionReopener struct {
	s    *Session
	pool *Pool
}

func (r *sessionReopener) exists(p string) (bool, error) {
	if _, err := r.s.Conn.Stat(p); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
func (r *sessionReopener) remove(p string) error    { return r.s.Conn.Remove(p) }
func (r *sessionReopener) rename(o, n string) error { return r.s.Conn.Rename(o, n) }
func (r *sessionReopener) close() {
	if r.pool != nil {
		r.pool.Release(r.s, false)
		return
	}
	r.s.close()
}

// reopenSession 是恢复探测所需的最小远端能力（单测可注入内存替身，见 gosftp_test.go）。
type reopenSession interface {
	exists(path string) (bool, error)
	remove(path string) error
	rename(oldname, newname string) error
	close()
}

// recoverSwapEntry 对**单条** swap 条目执行 RecoverSwaps 的决策表（S1：从组内循环体抽出，
// 供 commitRemote 在 Begin 覆盖同键旧条目前复用，保证两处恢复语义逐字一致）：
//
//	bak 不存在            → W0：清条目（没有破坏性改动需要撤销）；
//	bak 在、target 不在   → W1：回滚 bak→target（旧内容只在这个随机名里）；
//	bak 在、target 也在   → W2：保留 target（新内容已成功提交）、删掉 bak 孤儿。
//
// 成功处理并清掉条目返回 nil；任何一步失败（探测/改名/删除/清条目）返回错误且**条目原样
// 保留**（绝不动作、绝不删除），错误说明原因。warnf 记录「保留条目」的日志，语义与
// RecoverSwaps 完全一致。调用方据此决定：RecoverSwaps 跳过该条继续下一条；commitRemote
// 中止本次上传（绝不静默顶掉旧条目）。
func recoverSwapEntry(sess reopenSession, j *swapJournal, e swapEntry, warnf func(format string, args ...any)) error {
	bakExists, bakErr := sess.exists(e.Bak)
	if bakErr != nil {
		warnf("恢复 swap：探测备份 %s 失败，保留条目待下次启动: %v", e.Bak, bakErr)
		return fmt.Errorf("探测备份 %s 失败: %w", e.Bak, bakErr)
	}
	// 步骤 1：bak 不存在 ⇒ rename 尚未发生（或已被人工清理），条目已无意义。
	if !bakExists {
		if derr := j.Done(e.Host, e.User, e.Target, e.Bak, e.Part); derr != nil {
			warnf("恢复 swap：清理条目 %s 失败: %v", e.Target, derr)
			return fmt.Errorf("清理条目 %s 失败: %w", e.Target, derr)
		}
		return nil
	}
	// bak 在：探测 target。
	targetExists, tErr := sess.exists(e.Target)
	if tErr != nil {
		warnf("恢复 swap：探测目标 %s 失败，保留条目待下次启动: %v", e.Target, tErr)
		return fmt.Errorf("探测目标 %s 失败: %w", e.Target, tErr)
	}
	// 步骤 2：bak 在、target 不在 ⇒ 回滚。
	if !targetExists {
		if rerr := sess.rename(e.Bak, e.Target); rerr != nil {
			warnf("恢复 swap：回滚 %s → %s 失败，保留条目待下次启动: %v", e.Bak, e.Target, rerr)
			return fmt.Errorf("回滚 %s → %s 失败: %w", e.Bak, e.Target, rerr)
		}
		if derr := j.Done(e.Host, e.User, e.Target, e.Bak, e.Part); derr != nil {
			warnf("恢复 swap：回滚成功但清理条目 %s 失败，保留条目: %v", e.Target, derr)
			return fmt.Errorf("回滚成功但清理条目 %s 失败: %w", e.Target, derr)
		}
		return nil
	}
	// 步骤 3：bak 在、target 也在 ⇒ W2（新内容已成功提交）。保留 target，删掉孤儿 bak。
	if rerr := sess.remove(e.Bak); rerr != nil {
		warnf("恢复 swap：删除孤儿备份 %s 失败，保留条目待下次启动: %v", e.Bak, rerr)
		return fmt.Errorf("删除孤儿备份 %s 失败: %w", e.Bak, rerr)
	}
	if derr := j.Done(e.Host, e.User, e.Target, e.Bak, e.Part); derr != nil {
		warnf("恢复 swap：删备份成功但清理条目 %s 失败，保留条目: %v", e.Target, derr)
		return fmt.Errorf("删备份成功但清理条目 %s 失败: %w", e.Target, derr)
	}
	return nil
}

// findPendingSwap 在 journal 里查同键 (host,user,target) 的未完成条目（S1 守卫用）。
// 只读，不改 journal。找不到（含 journal 损坏时 Recover 返回 nil）返回 false。
func findPendingSwap(j *swapJournal, host, user, target string) (swapEntry, bool) {
	for _, e := range j.Recover() {
		if e.Host == host && e.User == user && e.Target == target {
			return e, true
		}
	}
	return swapEntry{}, false
}

// connRecoverProbe 把**在飞传输会话**适配成恢复探测能力（commitRemote 的 S1 守卫用）。
// 与 sessionReopener 的区别：close 是 no-op —— 会话归传输调用方所有（Put 结束才 Release），
// 恢复绝不关它。rename/remove 走 renameRemote/removeRemote 注入点（与 backup-swap 同源），
// 便于单测确定性构造「恢复失败」。exists 用 Conn.Stat，ENOENT 判为不存在。
type connRecoverProbe struct{ c *sftp.Client }

func (p connRecoverProbe) exists(path string) (bool, error) {
	if _, err := p.c.Stat(path); err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return true, nil
}
func (p connRecoverProbe) remove(path string) error { return removeRemote(p.c, path) }
func (p connRecoverProbe) rename(o, n string) error { return renameRemote(p.c, o, n) }
func (p connRecoverProbe) close()                   {}

// RecoverSwaps 按决策表恢复 backup-swap 的中断现场，返回实际处理的条目数。
//
// 为什么单凭 journal 条目不够（Task 8 重审 D1）：条目没有 phase 字段，而
// 「W0 rename 尚未发生」「W1 target 已改名、替换物未落位」「W2 替换物已落位、新内容已提交」
// 三种状态在 journal 里字节完全相同。必须用文件系统探测区分：
//
//	bak 不存在            → W0：清条目（没有破坏性改动需要撤销）；
//	bak 在、target 不在   → W1：回滚 bak→target（旧内容只在这个随机名里）；
//	bak 在、target 也在   → W2：保留 target（新内容已成功提交）、删掉 bak 孤儿。
//
// 探测失败（Stat 非 ENOENT 错误）或会话不可用 ⇒ **不动作、不删条目**（尽力而为，
// 下次启动再试）。把 Recover 当自足契约「见条目就回滚」会在 W2 静默回退一个已提交成功的
// 新文件 —— 这是本函数刻意用探测避免的 Critical 场景。
//
// 归属（修复轮 1 / F1）：条目自带 host/user，恢复**按 (host,user) 分组**，每组只用自己的
// 凭据建会话探测。绝不再拿「最近一次成功握手」的 host 去探所有条目 —— 用错误主机的会话
// 探测会走到「bak 不存在 ⇒ 清条目」，把别的主机上的中断现场静默丢掉（reviewer 的只读
// overlay 复现：B 的条目被 A 的会话清掉，target 名永久缺失、旧内容只剩随机 bak）。
//
//	Host 为空的旧条目（升级前写入）归属未知 ⇒ 跳过，不动作、不删除；
//	某组会话不可用 ⇒ 只跳过该组，其条目原样保留，其它可达主机照常恢复。
//
// 强停竞态（Task 13 重审 B1）：CloseAll 的强制停止路径下，卡在不可中断本地写的传输可能
// 晚于 CloseAll 返回并恰好停在 rename(target→bak)/rename(part→target) 之间，本函数于是可能
// 与这次在飞提交竞争。下面的文件系统探测（而不是「见条目就回滚」）正是在这种竞态下把破坏面
// 压到最小的收敛规则，但它**不能消除**竞态 —— 消除它就得放弃有界退出，取舍见 CloseAll 注释。
func (g *GoBackend) RecoverSwaps() (int, error) {
	j := g.journal.Load()
	if j == nil {
		return 0, nil
	}
	entries := j.Recover()
	if len(entries) == 0 {
		return 0, nil
	}
	// 分组键必须含 user：同一主机不同用户看到的是不同家目录，用错用户探测同样会
	// 把「看不见 bak」误判成 W0 而清条目。
	groups := map[string][]swapEntry{}
	var keys []string
	for _, e := range entries {
		if e.Host == "" {
			// 归属未知（升级前写入的旧条目）：绝不动作、绝不删除，留给用户手工处理。
			continue
		}
		k := e.Host + "\x00" + e.User
		if _, ok := groups[k]; !ok {
			keys = append(keys, k)
		}
		groups[k] = append(groups[k], e)
	}
	sort.Strings(keys) // 多主机的处理顺序稳定，便于排查

	n := 0
	for _, k := range keys {
		group := groups[k]
		host, user := group[0].Host, group[0].User
		if verr := validateHostAlias(host); verr != nil {
			g.warnf("", "恢复 swap：journal 条目的主机别名非法，保留 %d 条条目待人工处理: %v", len(group), verr)
			continue
		}
		// 组内顺序固定（journal 是 append 语义，这里显式排序）。
		sort.Slice(group, func(i, j int) bool { return group[i].Target < group[j].Target })
		sess, err := probeRecoverSession(g, host, user)
		if err != nil {
			// 只跳过该主机：它的条目原样保留，其它可达主机照常恢复。
			g.warnf(host, "恢复 swap：主机会话不可用，保留 %d 条条目待下次启动: %v", len(group), err)
			continue
		}
		for _, e := range group {
			// 单条目决策表抽成 recoverSwapEntry（S1：commitRemote 的 Begin 前守卫复用同一逻辑）。
			// 失败已在 helper 内 warn 并保留条目，这里只跳过；成功才计数。
			if err := recoverSwapEntry(sess, j, e, func(f string, a ...any) { g.warnf(host, f, a...) }); err != nil {
				continue
			}
			n++
		}
		// 每个分组跑完即关掉这条探测会话：恢复可能与磁盘状态不一致，绝不把它放回 idle。
		sess.close()
	}
	return n, nil
}
