package sftp

import (
	"context"
	"errors"
	"fmt"
	"github.com/pkg/sftp"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"sshore/internal/fsutil"
	"strings"
	"time"
)

// —— Task 17 修复波：目录项重试前的子树 .part 清理（spec §8 目录行 / D10）——
//
// 失败或取消的**目录项只提供「重试」**（整项重传）。spec 要求重试先清理该子树内已知的
// .part；修复前 GetTree/PutTree 只是清空 req.Resume/PartPath，遗留的 .sshore-sftppart-*
// 既不会被下一次传输看到（枚举跳过内部临时文件，D18），也不会被重试删除 —— 只能等优雅
// 退出（CloseAll 的登记表）或本地 7 天陈旧清理（CleanupStaleLocalParts，仅本地）。
//
// 这里做**有界、尽力而为**的清理：只删「名字是内部临时文件，且与本次目标同名或本次 id 的
// 退化短名」的条目，绝不误删同一目录里另一条传输的 .part（isPartForTarget 的判据）。
// 删不掉都只发 warn，绝不让重试失败（清理是补偿动作，不是提交前置）。
// 本地侧（cleanupTreeParts）按整棵本地子树遍历，条目数/深度有硬上限；远端侧
// （cleanupRemoteTreeParts）自 2026-10-10 复核轮 2 起只扫本树会写到的目录集合，不再递归。
//
// 清理的**不是** backup-swap 的 .bak：bak 名后缀是 "bak-" 而非 "<shortID>-"，过不了
// isPartForTarget（见该函数注释；由 TestBakFilesAreNotCleaned 钉住）。
//
// 调用点：GetTree / PutTree 在**扫描成功之后、第一个文件开始传送之前**（此时已知根目录真实
// 存在，也已知本次枚举出的每个目标名）。扫描本身失败时没有已知目标，不做清理。
const (
	// cleanupTreeMaxEntries / cleanupTreeMaxDepth 是**本地**清理遍历（cleanupTreeParts，
	// filepath.WalkDir 整棵本地子树）的硬上限（与 removeMaxEntries 同思路，逐条目计数、
	// 命中即停）。要删的只是本次传输自己的 .part，正常远小于该值。
	//
	// 远端侧（cleanupRemoteTreeParts）自 2026-10-10 复核轮 2 起**不再递归**：它只扫
	// putTreeCleanupDirs 给出的「本树实际会写到的目录集合」，每个目录恰好一次 ReadDir，
	// 因此不需要这两个上限 —— 扫描量与本树写入目录数同阶，而不是与既有子树规模同阶。
	cleanupTreeMaxEntries = 100000
	cleanupTreeMaxDepth   = 64
)

// isPartForTarget 判「basename 是不是**本次传输**留在目标 target 旁边的内部临时文件」。
// 覆盖两种真实命名（partname.go）：<target><marker><shortID(id)>-<rand>，以及过长退化时的
// 同目录短名 <marker><shortID(id)>-<rand>。两个条件缺一不可 —— 只看 target 会误删同一目录
// 里别的 id 的 .part，只看 id 会误删同一传输里别的目标的 .part。
func isPartForTarget(basename, target, id string) bool {
	idx := strings.Index(basename, PartMarker)
	if idx < 0 {
		return false
	}
	// 命名规则（partname.go）：
	//   常规名  <target><marker><shortID(id)>-<rand>   ⇒ marker 不在开头
	//   退化名  <marker><shortID(id)>-<rand>            ⇒ marker 在开头
	// backup-swap 的 bak（<target><marker>bak-<rand> / <marker>bak-<rand>）**两个分支都不命中**：
	// 它的后缀是 "bak-"，不是 "<shortID>-"。也就是说本函数与调用它的清理都**不删 .bak**
	// （2026-10-10 复核轮 2 / Minor-3：旧注释写成「.part/.bak 都清」是与实现不符的误导）。
	// 要清 bak 必须新加判据 —— 那会扩大删除面：bak 名里没有 id，无法区分「我们这次留下的」
	// 与「别人/别的时刻留下的」。故本轮只改注释、加断言，不动实现（不为对齐注释而扩大删除面）。
	// marker 之后必须是本次 id 的短前缀：只比对 <target> 会把同目录里**别的 id** 的
	// 临时文件一并算成自己的（那正是误删风险）。
	suffix := basename[idx+len(PartMarker):]
	if idx > 0 {
		return target != "" &&
			strings.HasPrefix(basename, filepath.Base(target)+PartMarker) &&
			strings.HasPrefix(suffix, shortID(id)+"-")
	}
	return id != "" && strings.HasPrefix(suffix, shortID(id)+"-")
}

// cleanupTreeParts 删除本地子树里的目标 .part（下载方向的失败锚点）。
// 返回删除数量；遍历只读目录、不跟随目录符号链接，删除失败只 warn。
func (g *GoBackend) cleanupTreeParts(s *Session, localRoot string, targets []string, id string) int {
	if localRoot == "" || len(targets) == 0 {
		return 0
	}
	target := map[string]bool{}
	for _, s := range targets {
		if s != "" {
			target[s] = true
		}
	}
	removed, entries := 0, 0
	depth := 0
	_ = filepath.WalkDir(localRoot, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			if d != nil && d.IsDir() {
				return fs.SkipDir // 读不了的子树跳过，继续清理其它分支
			}
			return nil
		}
		depth = strings.Count(filepath.ToSlash(p), "/") - strings.Count(filepath.ToSlash(localRoot), "/")
		if d.IsDir() {
			if depth >= cleanupTreeMaxDepth {
				return fs.SkipDir
			}
			return nil
		}
		entries++
		if entries > cleanupTreeMaxEntries {
			return fs.SkipAll
		}
		if !d.Type().IsRegular() {
			return nil
		}
		// 条目名本身带随机后缀，绝不能用「等于某个目标名」判定：必须逐目标做前缀比对。
		matched := false
		for t := range target {
			if isPartForTarget(d.Name(), t, id) {
				matched = true
				break
			}
		}
		if !matched {
			return nil
		}
		if rerr := os.Remove(p); rerr == nil {
			removed++
		} else if !os.IsNotExist(rerr) {
			g.warnf("", "重试前清理本地临时文件 %s 失败: %v", p, rerr)
		}
		return nil
	})
	return removed
}

// cleanupScope 是远端 .part 清理的一个扫描单元：本棵树**实际会写到**的目录，以及
// **该目录里**本树会写的目标 basename（去重、字典序）。
type cleanupScope struct {
	dir     string   // 相对 rootRemote 的 POSIX 相对路径，"." 表示 rootRemote 自身
	targets []string // 该目录里本树会写的文件 basename
}

// putTreeCleanupScope 由本次要传的 files 推导出清理扫描面：每个文件贡献
// { path.Dir(rel) → path.Base(rel) }。顺序稳定（根在前，其余目录字典序），便于断言与复现。
//
// 完备性论证（「收窄扫描面」不会漏清的依据）：本树的 .part 只可能落在**某个待写文件的
// 父目录**里 —— PartNameRemote 把 .part 放在目标同目录（<target><marker>…），名字过长退化时
// 落 path.Dir(target)，也还是同一目录。所以「各文件 rel 的父目录 × 该目录里本树的 basename」
// 就是本树 .part 的完备扫描面；本树不会写到的目录/名字里的 .part 一定不是本树留下的。
//
// 为什么每个目录只带**该目录**的目标（而不是全树 basename 并集）：并集判据下，只要某个
// basename 在本树任意位置出现，本树写到的任何目录里同名 .part 都会被删 —— 于是除了
// 「同一最终目标路径」之外还可能删到别的任务的锚点（配合 shortID 的 8 rune 截断碰撞）。
// 按目录切分后，误删的必要条件是「同一目录 + 8 rune 短 id 前缀碰撞」（常规命名还需 basename
// 相同 = 同一最终路径；退化短名不含 basename，见本函数头注释）。
// 详见 TestGoBackendPutTreeCleanupTargetsArePerDir。
//
// 依据（2026-10-10 复核轮 2 / Important-1）：新语义下 rootRemote 是「用户可能已有内容的最终
// 目录」。改前的递归遍历会随既有子树规模线性增加 SFTP 往返（每个目录一次 ReadDir），并在
// shortID 截断碰撞时扩大到与本树无关的分支。
func putTreeCleanupScope(files []treeFile) []cleanupScope {
	order := []string{"."}
	byDir := map[string]map[string]bool{".": {}}
	for _, f := range files {
		// 守卫（复核轮 3 / Minor）：rel 由 scanLocalTree 唯一生产，实测不产出空/绝对/含 ".."
		// 的路径；这里仍然拒绝它们 —— 推导若出错，宁可不扫（少删）也不能扫到目标树以外的目录。
		if f.rel == "" || path.IsAbs(f.rel) || f.rel == ".." || strings.HasPrefix(f.rel, "../") || strings.Contains(f.rel, "/../") {
			continue
		}
		if b := path.Base(f.rel); b == "." || b == ".." {
			// 例如 rel="a/.."：清理目标名会是 ".."，同样拒绝（宁可不扫）。
			continue
		}
		dir := path.Dir(f.rel) // f.rel 是 POSIX 相对路径，父目录同样用 path 家族
		if dir == "" {
			dir = "."
		}
		name := path.Base(f.rel)
		if name == "" || name == "." || name == "/" {
			continue
		}
		m, ok := byDir[dir]
		if !ok {
			m = map[string]bool{}
			byDir[dir] = m
			order = append(order, dir)
		}
		m[name] = true
	}
	sort.Strings(order) // "." 排最前（'.' < 字母/数字）
	out := make([]cleanupScope, 0, len(order))
	for _, dir := range order {
		names := byDir[dir]
		if len(names) == 0 {
			// 该目录里没有本树会写的文件（例如所有文件都在子目录）：本树的 .part 不可能落在
			// 这里，连 ReadDir 都不必发。
			continue
		}
		ts := make([]string, 0, len(names))
		for n := range names {
			ts = append(ts, n)
		}
		sort.Strings(ts)
		out = append(out, cleanupScope{dir: dir, targets: ts})
	}
	return out
}

// readRemoteDir 是清理列举远端目录的注入点（与 removeRemote / copyStream / scanCheckpoint
// 同一手法）：单测用它**计数 ReadDir 调用次数**，钉住「扫描目录数 = 本树写入目录集合大小」，
// 而不是「既有目标子树规模」。
var readRemoteDir = func(c *sftp.Client, ctx context.Context, dir string) ([]os.FileInfo, error) {
	return c.ReadDirContext(ctx, dir)
}

// cleanupRemoteTreeParts 删除远端**本树会写到的目录里、本树会写的目标**的 .part（上传方向的
// 失败锚点）。
//
// 扫描面由 scope 显式给定（生产调用点传 putTreeCleanupScope(files)）：对每个扫描单元恰好做
// **一次** ReadDir，**不递归** —— 因此目录数/往返次数只跟本树写入目录集合同阶，绝不随既有
// 目标子树规模增长；每个目录只用自己的目标集合判定，因此跨任务误删的必要条件收敛为
// 「同一目录 + 同一 basename（+ 8 rune 短 id 碰撞）」= 同一最终目标路径（见 putTreeCleanupScope）。
// scope 里的目录可能还不存在（根目录建失败等）：os.IsNotExist 是正常路径，不 warn。
// 其它错误（目录不可读等）都只 warn —— 尽力而为，绝不让重试失败。
func (g *GoBackend) cleanupRemoteTreeParts(ctx context.Context, s *Session, remoteRoot string, scope []cleanupScope, id string) int {
	if s.Conn == nil || remoteRoot == "" || len(scope) == 0 {
		return 0
	}
	removed := 0
	for _, unit := range scope {
		target := map[string]bool{}
		for _, x := range unit.targets {
			if x != "" {
				target[path.Base(x)] = true
			}
		}
		if len(target) == 0 {
			continue
		}
		dir := path.Join(remoteRoot, unit.dir)
		infos, rerr := readRemoteDir(s.Conn, ctx, dir)
		if rerr != nil {
			// 目录不存在（还没建出来 / 本树没写到）是正常路径，不 warn。
			if !os.IsNotExist(rerr) {
				g.warnf(s.Host, "重试前清理远端临时文件：列目录 %s 失败: %v", dir, rerr)
			}
			continue
		}
		for _, fi := range infos {
			name := fi.Name()
			if name == "." || name == ".." || fi.IsDir() {
				continue
			}
			// 条目名带随机后缀：逐目标做前缀比对，绝不用「等于目标名」判定。
			matched := false
			for t := range target {
				if isPartForTarget(name, t, id) {
					matched = true
					break
				}
			}
			if !matched {
				continue
			}
			full := path.Join(dir, name)
			if derr := removeRemote(s.Conn, full); derr == nil {
				removed++
			} else if !os.IsNotExist(derr) {
				g.warnf(s.Host, "重试前清理远端临时文件 %s 失败: %v", full, derr)
			}
		}
	}
	return removed
}

// —— Task 13：已知 .part 登记与退出清理 ——
//
// knownParts 是「本进程正在使用 / 失败后保留」的临时文件登记表：Get/Put 生成 .part 时登记，
// 提交成功后注销。它的**唯一**用途是优雅退出时 best-effort 删除已知残留；崩溃退出后登记表
// 随进程消失，只能靠 journal 恢复与 7 天陈旧清理兜底（见 CleanupStaleLocalParts）。

type partRecord struct {
	host   string
	user   string
	local  string
	remote string
}

// partKey 是登记表的键：传输 id + 接收侧目标路径。
// 为什么必须带目标：目录传输的**整棵树共用一个 req.ID**（GetTree/PutTree），只按 id 登记会让
// 后一个文件覆盖前一个的条目 —— 树里失败保留下来的 .part 就再也清理不到。
func partKey(id, target string) string { return id + "\x00" + target }

// recordPart 登记一个已知 .part（local/remote 任一侧为空表示该侧不存在）。
// host/user 必须一起登记：远端 .part 只能用原 host+user 的会话删 —— 凭 remote 路径既反推
// 不出 host，相对路径也无法在另一个用户的家目录下解析。
func (g *GoBackend) recordPart(host, user, id, local, remote string) {
	if id == "" || (local == "" && remote == "") {
		return
	}
	g.partsMu.Lock()
	if g.knownParts == nil {
		g.knownParts = map[string]partRecord{}
	}
	g.knownParts[partKey(id, local+remote)] = partRecord{host: host, user: user, local: local, remote: remote}
	g.partsMu.Unlock()
}

// forgetPart 注销一个已提交（或被主动清掉）的 .part。target 传登记时用的同一个
// local+remote 拼接；空 id 是 no-op。
func (g *GoBackend) forgetPart(id, target string) {
	if id == "" {
		return
	}
	g.partsMu.Lock()
	delete(g.knownParts, partKey(id, target))
	g.partsMu.Unlock()
}

// takeParts 取出并清空登记表（关闭路径在关会话之前调用，绝不在持锁时做 IO）。
func (g *GoBackend) takeParts() []partRecord {
	g.partsMu.Lock()
	defer g.partsMu.Unlock()
	out := make([]partRecord, 0, len(g.knownParts))
	for _, p := range g.knownParts {
		out = append(out, p)
	}
	g.knownParts = map[string]partRecord{}
	return out
}

// cleanupDialTimeout 是退出清理为「没有 idle 会话可复用」的主机重新拨号的硬上限（M3）。
// 不可达主机的 ssh ConnectTimeout=10s，串行等待会无界阻塞退出；这里到点即放弃该主机，
// 后台拨号若稍后成功会在完成时立刻关闭会话，不泄漏子进程/池条目。
var cleanupDialTimeout = 1500 * time.Millisecond

// acquireCleanupSession 为退出清理取一条会话：先复用已有 idle（不拨号、不点亮 Connected），
// 没有时再用 cleanupDialTimeout 有界拨号。返回的会话必须由调用方 Release(s, false) 关闭。
func (g *GoBackend) acquireCleanupSession(host, user string) (*Session, error) {
	if err := validateHostAlias(host); err != nil {
		return nil, err
	}
	if s := g.pool.TakeIdle(host, user); s != nil {
		return s, nil
	}
	timeout := cleanupDialTimeout
	if timeout <= 0 {
		timeout = 1500 * time.Millisecond
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	type dialRes struct {
		s   *Session
		err error
	}
	ch := make(chan dialRes, 1)
	go func() {
		// Pass a detached context when returning a live session; cancel only on timeout
		// so exec.CommandContext does not kill the ssh process as soon as this function returns.
		s, err := g.pool.dialWithCtx(context.Background(), host, user)
		ch <- dialRes{s: s, err: err}
	}()
	select {
	case r := <-ch:
		cancel()
		if r.err != nil {
			return nil, r.err
		}
		if r.s == nil {
			return nil, errors.New("会话为空")
		}
		r.s.setState(sessBusy)
		return r.s, nil
	case <-ctx.Done():
		cancel()
		// 底层若忽略 ctx，等其结束后立刻关闭，绝不留下孤儿会话/子进程，
		// 也不让它加入 pool.all 或点亮 Connected。
		go func() {
			r := <-ch
			if r.s != nil {
				r.s.close()
			}
		}()
		return nil, fmt.Errorf("连接超时（%s）", timeout)
	}
}

// CleanupParts 删除登记表里所有已知 .part（本地 os.Remove、远端 Remove），best-effort：
// 单个失败只发 warn，绝不让清理阻断退出。
//
// M3：远端删除优先复用 idle 会话（正常退出路径在 pool.CloseAll 之前调用即可复用），
// 没有 idle 时才短超时拨号（cleanupDialTimeout）；绝不对不可达主机无界串行重拨。
func (g *GoBackend) CleanupParts() {
	parts := g.takeParts()
	if len(parts) == 0 {
		return
	}
	// 本地删除不需要会话；ENOENT 不算失败（文件可能已被提交重命名或用户清掉）。
	remoteByKey := map[string][]string{}
	keyHostUser := map[string][2]string{}
	for _, p := range parts {
		host, user, local, remote := p.host, p.user, p.local, p.remote
		if local != "" {
			if err := os.Remove(local); err != nil && !os.IsNotExist(err) {
				g.warnf(host, "退出清理本地临时文件 %s 失败: %v", local, err)
			}
		}
		if remote != "" {
			k := host + "\x00" + user
			remoteByKey[k] = append(remoteByKey[k], remote)
			keyHostUser[k] = [2]string{host, user}
		}
	}
	keys := make([]string, 0, len(remoteByKey))
	for k := range remoteByKey {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		remotes := remoteByKey[k]
		host, user := keyHostUser[k][0], keyHostUser[k][1]
		s, err := g.acquireCleanupSession(host, user)
		if err != nil {
			g.warnf(host, "退出清理远端临时文件失败（会话不可用）: %v", err)
			continue
		}
		// F7：与其它能力方法一致，先判 Conn 再解引用（测试替身/异常会话可能没有连接）。
		if s.Conn == nil {
			g.warnf(host, "退出清理远端临时文件失败（会话没有 SFTP 连接）")
			g.pool.Release(s, false)
			continue
		}
		for _, rp := range remotes {
			if rerr := s.Conn.Remove(rp); rerr != nil && !os.IsNotExist(rerr) {
				g.warnf(host, "退出清理远端临时文件 %s 失败: %v", rp, rerr)
			}
		}
		// 关闭而不归还 idle：这是退出路径，留下 idle 会话会在进程退出后变成孤儿 ssh。
		g.pool.Release(s, false)
	}
}

// CleanupStaleLocalParts 是启动时的陈旧临时文件清理：在 root 下递归找名字含 PartMarker
// 且修改时间早于 now-olderThan 的普通文件并删除，返回删除数量。
//
// 为什么需要它：进程崩溃退出时 knownParts 随进程消失，那些 .part 永远不会被优雅清理；
// 只靠登记表会让它们无限堆积。root 不存在/不可读一律静默 no-op（尽力而为，绝不阻断启动）。
func CleanupStaleLocalParts(root string, now time.Time) (int, error) {
	if root == "" {
		return 0, nil
	}
	// 盘根（C: / D:/ / \hostshare / /）永不扫描：整盘递归既没有收益（.part 只会落在
	// 具体目标目录里），在失效网络盘上还会把一次兜底清理变成长时间 IO 探测。真机实测：
	// 最近位置里的 C:、C:Userslan 与一个失效的 Z: 让整轮扫描花 13.9s。
	if isVolumeRootDir(root) {
		return 0, nil
	}
	cutoff := now.Add(-stalePartAge)
	deadline := time.Now().Add(cleanupStaleBudget)
	n := 0
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		// 超预算立刻放弃枚举剩余目录树（WalkDir 收到 SkipAll 后返回 nil，不报错）。
		// 注意：这只能打断「还在推进」的扫描；单个卡死的网络文件系统调用打断不了，
		// 但调用方已在后台 goroutine 里执行，不挡 UI（见 app.go startup）。
		if !time.Now().Before(deadline) {
			return fs.SkipAll
		}
		if werr != nil {
			// 不可读的子树跳过，不阻断其它清理（与 internal/sync.CleanupParts 同策略）。
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		if !IsInternalTemp(d.Name()) {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil || !info.Mode().IsRegular() {
			return nil
		}
		if !info.ModTime().Before(cutoff) {
			return nil
		}
		if rerr := os.Remove(p); rerr == nil {
			n++
		}
		return nil
	})
	if err != nil {
		if os.IsNotExist(err) {
			return n, nil
		}
		return n, err
	}
	return n, nil
}

// stalePartAge 是启动时清理本地临时文件的年龄阈值（spec D14 / 计划 Task 13）。
const stalePartAge = 7 * 24 * time.Hour

// cleanupStaleBudget 是单次清理的时间预算。清理只是兜底动作，走的是配置里记录过的历史
// 目录（可能含大盘或失效网络盘）；某个目录异常慢时宁可这一轮放弃，也不让它长时间占着
// 磁盘 IO。声明为变量：单测把它调成 0/负数即可确定性地验证「超预算立即放弃」分支。
var cleanupStaleBudget = 2 * time.Second

// isVolumeRootDir 报告 p 是不是「盘根」——该卷/该共享的顶层目录。
// Windows："C:"、"D:/"、"\\host\share"；Unix："/"。这类目录绝不递归扫描。
func isVolumeRootDir(p string) bool {
	return fsutil.IsVolumeRoot(p)
}

// —— Task 13：journal 恢复决策表（Task 8 重审 D1）——
