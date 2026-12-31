package sftp

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sshore/internal/localfs"
	"strings"
	"time"
)

// checkLocalTreeLinks 在 GetTree 任何 MkdirAll 之前检查本地根以下已存在分量/目标文件
// 是否为符号链接/联接点（H4）：若是则 fail-fast，绝不跟随链接写到根外或形成递归。
// 按路径前缀缓存「已确认存在且非链接 / 不存在」结果，避免逐文件重复 Lstat 整条路径；
// 根路径自身不在此检查（允许作为合法祖先链接，由调用方选定的落点）。
func checkLocalTreeLinks(root string, subdirs []string, files []treeFile) error {
	const (
		stateExists = 1
		stateAbsent = 2
	)
	cache := map[string]int{}
	root = filepath.Clean(root)
	check := func(rel string) error {
		if rel == "" || rel == "." {
			return nil
		}
		cur := root
		for _, comp := range strings.Split(rel, "/") {
			cur = filepath.Join(cur, filepath.FromSlash(comp))
			if st, ok := cache[cur]; ok {
				if st == stateAbsent {
					return nil
				}
				continue
			}
			info, lerr := os.Lstat(cur)
			if lerr != nil {
				if os.IsNotExist(lerr) {
					cache[cur] = stateAbsent
					return nil
				}
				return lerr
			}
			if localfs.IsLinkLikeMode(info.Mode()) {
				return fmt.Errorf("本地目标路径 %s 是符号链接/联接点，拒绝写入", cur)
			}
			cache[cur] = stateExists
		}
		return nil
	}
	for _, d := range subdirs {
		if err := check(d); err != nil {
			return err
		}
	}
	for _, f := range files {
		if err := check(f.rel); err != nil {
			return err
		}
	}
	return nil
}

// GetTree 下载远端目录树（D8/D11/D16）：先枚举（scanTree）、再逐文件走单文件的
// .part + 本地 rename 提交（copyFileToLocal）。目录项**只重试、不续传**（P3.1）：
// 树内多锚点无法用单值 PartPath 表达，因此 req.Resume/req.PartPath 一律忽略。
//
// 一个会话贯穿整棵树（不像「逐文件调 Get」那样每个文件重新握手 + 重新排队取额度）。
// 取消仍由关会话完成（Task 10）：关会话会让当前 ReadDirContext/copyStream 立刻失败，
// 循环随即带着错误退出 —— 已提交的文件保留，失败项的 .part 保留作续传/重试锚点。
func (g *GoBackend) GetTree(req TransferRequest, report func(Progress)) error {
	const op = "sftp get -r"
	if err := validateHostAlias(req.Host); err != nil {
		return &TransferError{Op: op, Host: req.Host, Path: req.Remote, Err: err}
	}
	if req.Remote == "" || req.Local == "" {
		return &TransferError{Op: op, Host: req.Host, Path: req.Remote, Err: errors.New("目录传输缺少远端或本地路径")}
	}
	release, err := g.acquireInflight(req.Host, req.User, string(DirDownload), req.Local, req.ID)
	if err != nil {
		return err
	}
	defer release()

	s, err := g.pool.AcquireTransfer(g.transferCtx, req.Host, req.User)
	if err != nil {
		return &TransferError{Op: op, Host: req.Host, Path: req.Remote, Err: err}
	}
	reuse := false
	defer func() { g.pool.Release(s, reuse) }()
	// I1（Task 12 修复轮 1）：扫描相取消上下文。GET 方向的 scanTree 两处 ctx.Err() 检查
	// 原先因为传 context.Background() 而是死代码。Cancel(id) 触发的 cancel 让两处检查真正生效。
	// D1（修复轮 2）：父上下文是后端级 g.transferCtx —— CloseAll 宽限期耗尽时取消它，
	// 这条 cancel 让扫描相一并中止（不只是关会话能拦住的 IO 相）。
	ctx, cancel := context.WithCancel(g.transferCtx)
	defer cancel()
	entry := g.register(req.ID, s, cancel)
	defer g.unregister(req.ID, entry)

	// 目录项不接受续传（P3.1）：清空单文件锚点参数。若照搬 req.PartPath，整棵树的所有文件
	// 会共用同一个 .part 路径互相覆盖，最后各自 rename 出别人的内容 —— 静默损坏。
	req.Resume, req.ResumeOffset, req.PartPath = false, 0, ""

	// NEW-1：聚合器与失败收口必须在扫描**之前**就位 —— 扫描相（ReadDirContext 失败或被
	// Cancel 中止）同样是一条「传输已终止」的路径，必须发出末帧并回填诚实计数，否则调用方
	// 无从告诉用户到底发生了什么。扫描前分母未知，先按 -1/-1 占位（与降级帧同形状）。
	tp := newTreeProgress(req.ID, req.Host, DirDownload, req.Remote, -1, -1, report)
	// I4：失败/取消路径也补一发末帧并回填「已提交/剩余」计数 —— 否则调用方无从告诉用户
	// 到底传完了多少（原先 markCommitted/tp.frame 只在成功路径存在）。
	fail := func(te *TransferError) error {
		te.CommittedFiles, te.CommittedBytes, te.RemainingFiles = tp.fail(te.PartPath)
		te.TreeCounts = true
		return te
	}

	// D8：先发 scan 相首帧（「准备中…」），再开始枚举。PhaseScan 的唯一生产点。
	tp.scan()
	files, subdirs, degraded, serr := scanTree(ctx, s, req.Remote, time.Now())
	if serr != nil {
		var remoteMsg string
		var hl *scanHardLimitError
		// 硬上限是本地算法约束，不是远端失败：绝不能因 ssh stderr 有警告噪音而把
		// 「超过硬上限」的明确错误盖成远端原文（TransferError.Error 优先 RemoteMsg）。
		if isRemoteError(serr) && !errors.As(serr, &hl) {
			remoteMsg = s.Proc.StderrText()
		}
		return fail(&TransferError{Op: op, Host: req.Host, Path: req.Remote, Err: serr, RemoteMsg: remoteMsg})
	}
	// S2：消费 scanTree 结果前逐项校验远端相对路径（files 与 subdirs 都要）。POSIX 文件名可
	// 合法含 \ : 控制字符，甚至单个文件名叫 `..\..\evil`；Windows 上 filepath.FromSlash 不处理
	// \，Join 的 Clean 把 .. 当目录跳转 ⇒ 写到目标目录之外。命中危险名整项失败（fail-fast，
	// 与仓库其它「拒绝」风格一致），错误指明问题文件名。此时尚未建任何本地目录/文件。
	for _, d := range subdirs {
		if verr := validateRemoteRel(d, transferGOOS); verr != nil {
			return fail(&TransferError{Op: op, Host: req.Host, Path: path.Join(req.Remote, d),
				Err: fmt.Errorf("拒绝下载危险远端路径 %q: %w", d, verr)})
		}
	}
	for _, f := range files {
		if verr := validateRemoteRel(f.rel, transferGOOS); verr != nil {
			return fail(&TransferError{Op: op, Host: req.Host, Path: path.Join(req.Remote, f.rel),
				Err: fmt.Errorf("拒绝下载危险远端路径 %q: %w", f.rel, verr)})
		}
	}
	// H4：在任何本地 MkdirAll 之前检查本地根以下已存在分量/目标是否为符号链接/联接点。
	// 若是则整项 fail-fast，绝不跟随链接写到根外或形成递归；此时尚未创建任何目录/文件。
	if lerr := checkLocalTreeLinks(req.Local, subdirs, files); lerr != nil {
		return fail(&TransferError{Op: op, Host: req.Host, Path: req.Local, Err: lerr})
	}
	total, filesTotal := int64(0), len(files)
	if degraded {
		// D16：软阈值只让分母未知（-1），传输仍按完整枚举清单继续、Done/FilesDone 真实累加。
		total, filesTotal = -1, -1
	} else {
		for _, f := range files {
			total += f.size
		}
	}
	// 扫描成功：把真实分母写回聚合器；此后的建目录失败也就能报出诚实的「剩余文件数」。
	tp.total, tp.files = total, filesTotal
	// 目录本身（含空目录）按 D11 建出，与 sftp get -r 一致 —— 空目录也必须在本地出现。
	if merr := os.MkdirAll(req.Local, 0o755); merr != nil {
		return fail(&TransferError{Op: op, Path: req.Local, Err: wrapLocalIO(merr)})
	}
	for _, d := range subdirs {
		p := filepath.Join(req.Local, filepath.FromSlash(d))
		if merr := os.MkdirAll(p, 0o755); merr != nil {
			return fail(&TransferError{Op: op, Path: p, Err: wrapLocalIO(merr)})
		}
	}
	// spec §8「失败/取消（目录项）：只提供重试 = 整项重传（先清理该子树内已知 .part）」。
	// 枚举成功后才做：此时根目录已建出（扫描失败时它可能还不存在），且已知本次每个目标的
	// basename —— 清理据此只删本项自己的 .part，不误伤同子树里另一条传输。
	g.cleanupTreeParts(s, req.Local, treeFileTargets(files), req.ID)
	tp.begin()

	for _, f := range files {
		localPath := filepath.Join(req.Local, filepath.FromSlash(f.rel))
		if merr := os.MkdirAll(filepath.Dir(localPath), 0o755); merr != nil {
			return fail(&TransferError{Op: op, Path: filepath.Dir(localPath), Err: wrapLocalIO(merr)})
		}
		freq := req
		freq.Remote = path.Join(req.Remote, f.rel) // 远端 POSIX 路径：path 而非 filepath
		freq.Local = localPath

		if req.Atomic {
			part, _, ftotal, cerr := g.copyFileToLocal(s, freq, freq.Remote, freq.Local, tp.file)
			if cerr != nil {
				// 失败/取消：.part 保留（helper 契约），已提交的文件不回滚（目录项重试 = 整项重传）。
				var remoteMsg string
				if isRemoteError(cerr) {
					remoteMsg = s.Proc.StderrText()
				}
				return fail(&TransferError{Op: op, Host: req.Host, Path: freq.Remote, PartPath: part, Err: cerr, RemoteMsg: remoteMsg})
			}
			if rerr := os.Rename(part, localPath); rerr != nil {
				return fail(&TransferError{Op: op, Path: localPath, PartPath: part, Err: rerr})
			}
			g.forgetResumeAnchor(downloadAnchorKey(req.Host, req.User, part))
			// Task 13：这一项的 .part 已提交成最终名，注销登记（树的 id 全树共用，
			// 键里的目标路径区分每一项 —— 见 partKey）。
			g.forgetPart(req.ID, part)
			// M2/NEW-2：expected 用枚举大小、actual 用已打开句柄的 Stat —— finishFile 据此对账分母。
			tp.finishFile(f.size, ftotal)
			continue
		}
		// legacy 面（Atomic=false）：直写目标，与 Get 的 legacy 分支同一语义与校验。
		n, ftotal, cerr := g.getNonAtomic(s, freq.Remote, localPath)
		if cerr != nil {
			var remoteMsg string
			if isRemoteError(cerr) {
				remoteMsg = s.Proc.StderrText()
			}
			return fail(&TransferError{Op: op, Host: req.Host, Path: freq.Remote, Err: cerr, RemoteMsg: remoteMsg})
		}
		if decideCommit(n, ftotal) != commitOK {
			return fail(&TransferError{Op: op, Path: freq.Remote, Err: shortReadError(n, ftotal, "")})
		}
		tp.finishFile(f.size, ftotal)
	}
	// 与 Get/Put 同一时序：先标 committed（此后 Cancel 只答 false），再发末帧。
	g.markCommitted(entry)
	tp.frame(true)
	reuse = true
	return nil
}

// PutTree 递归上传本地目录（D8/D11/D16）。
//
// **目标语义（2026-10-10 缺陷修复，本轮钉死）**：`req.Remote` 是**最终目标目录本身**
// （与 GetTree 的 `req.Local`、与前端 `dst` 计算对称），源树内容直接落在它下面：
// `updir`（含 `a.txt`/`sub/c.txt`）传到 `/t` ⇒ `/t/a.txt`、`/t/sub/c.txt`。
// **绝不再**把 `req.Remote` 当父目录、再追加 `filepath.Base(req.Local)` —— 那会让
// 前端按「最终路径」传参时多套一层（`/t/updir/a.txt`）。源目录名与目标目录名是否相同
// 与本契约无关（旧实现恰好只在两者同名时看起来"正确"）。
//
// 合并语义（D11）不变：目标目录同名子目录已存在则**并入**（同名文件被覆盖），
// 也不清理远端独有的旧文件（不做整树替换）。
//
// 与 GetTree 对称：一个会话贯穿整棵树；每一项走远端 .part + commitRemote 原子提交；
// 目录项只重试不续传（P3.1），req.Resume/req.PartPath 一律忽略。
func (g *GoBackend) PutTree(req TransferRequest, report func(Progress)) error {
	const op = "sftp put -r"
	if err := validateHostAlias(req.Host); err != nil {
		return &TransferError{Op: op, Host: req.Host, Path: req.Remote, Err: err}
	}
	if req.Remote == "" || req.Local == "" {
		return &TransferError{Op: op, Path: req.Local, Err: errors.New("目录传输缺少远端或本地路径")}
	}
	st, err := os.Stat(req.Local)
	if err != nil {
		return &TransferError{Op: op, Path: req.Local, Err: err}
	}
	if !st.IsDir() {
		return &TransferError{Op: op, Path: req.Local, Err: errors.New("put -r 的本地源必须是目录")}
	}
	release, err := g.acquireInflight(req.Host, req.User, string(DirUpload), req.Remote, req.ID)
	if err != nil {
		return err
	}
	defer release()

	s, err := g.pool.AcquireTransfer(g.transferCtx, req.Host, req.User)
	if err != nil {
		return &TransferError{Op: op, Host: req.Host, Path: req.Remote, Err: err}
	}
	reuse := false
	defer func() { g.pool.Release(s, reuse) }()

	// I1（Task 12 修复轮 1）：**先登记再枚举**。本地 WalkDir 可能长时间运行，在这个窗口里
	// Cancel(id) 必须已经能命中条目（否则用户的取消被静默吞掉、上传照旧进行）。扫描相不经过
	// 会话 IO，光关会话拦不住 WalkDir；注册一个 Cancel 能触发的 ctx，WalkDir 每步检查它。
	// D1（修复轮 2）：父上下文是后端级 g.transferCtx —— CloseAll 宽限期耗尽时取消它，
	// 扫描相（本地 WalkDir）随之中止。
	ctx, cancel := context.WithCancel(g.transferCtx)
	defer cancel()
	entry := g.register(req.ID, s, cancel)
	defer g.unregister(req.ID, entry)

	// 目录项不接受续传（P3.1）：清空单文件锚点参数，避免同一个 PartPath 被整棵树复用。
	req.Resume, req.ResumeOffset, req.PartPath = false, 0, ""

	hasPosix := false
	if req.Atomic {
		_, hasPosix = s.Conn.HasExtension(posixRenameExt)
	}

	// NEW-1：聚合器与失败收口必须在扫描**之前**就位 —— 本地 WalkDir 失败或被 Cancel 中止
	// 同样是一条「传输已终止」的路径，必须发出末帧并回填诚实计数，否则调用方无从告诉用户
	// 到底发生了什么。扫描前分母未知，先按 -1/-1 占位（与降级帧同形状）。
	tp := newTreeProgress(req.ID, req.Host, DirUpload, req.Remote, -1, -1, report)
	// I4：失败/取消路径也补一发末帧并回填「已提交/剩余」计数（逐文件原语返回 *TransferError）。
	fail := func(err error) error {
		var te *TransferError
		part := ""
		if errors.As(err, &te) {
			part = te.PartPath
		}
		cf, cb, rem := tp.fail(part)
		if te != nil {
			te.CommittedFiles, te.CommittedBytes, te.RemainingFiles = cf, cb, rem
			te.TreeCounts = true
		}
		return err
	}

	// H1/D16 修订：软阈值在本地遍历**过程中**评估，命中后只把分母标记为未知（degraded），
	// **继续完整枚举并传输全量文件/目录**；条目超过硬上限/ReadDir 失败则明确报错，
	// 不创建目标目录/.part。D8：先发 scan 相首帧（「准备中…」），再开始本地枚举。
	tp.scan()
	scanStart := time.Now()
	files, subdirs, total, degraded, werr := scanLocalTree(ctx, req.Local, scanStart)
	if werr != nil {
		return fail(&TransferError{Op: op, Path: req.Local, Err: werr})
	}
	filesTotal := len(files)
	if degraded {
		// 与下载方向同一条 D16 规则：软阈值命中 ⇒ 分母未知（-1），Done/FilesDone 继续累加，
		// 但 files/清单仍是完整枚举结果（不丢条目）。
		total, filesTotal = -1, -1
	}
	// 扫描成功：把真实分母写回聚合器；此后的建远端目录失败也就能报出诚实的「剩余文件数」。
	tp.total, tp.files = total, filesTotal
	// 目标根 = req.Remote 本身（最终目录，见函数头）。用 path（POSIX）家族拼接，绝不碰
	// filepath 的远端语义（Windows 客户端会把 / 变成反斜杠）；path.Clean 只做规范化
	// （去掉尾斜杠、把 "" / "." 统一成 "."），不追加任何源目录名。
	//
	// 下游全部消费同一个 rootRemote，语义因此自洽：
	//   - 建目录：MkdirAll(rootRemote) + 每个子目录；
	//   - 逐文件落点：path.Join(rootRemote, f.rel)（f.rel 是相对**源根**的 POSIX 路径）；
	//   - 重试前清理：cleanupRemoteTreeParts(ctx, s, rootRemote, putTreeCleanupScope(files), id)
	//     —— 只在本树**实际会写到**的目录里，删「本目录里本树目标的 basename + 本次 id」
	//     命中的远端 .part；不递归、不碰本树不会写到的目录/名字，也**不**清 backup-swap
	//     的 .bak（判据见 isPartForTarget / putTreeCleanupScope）。
	rootRemote := path.Clean(req.Remote)
	// 远端目录（含空目录）按 D11 一次性建出：WalkDir 已给出完整子目录清单，绝不逐文件
	// 重复 MkdirAll（那是每文件一次多余往返）。
	if derr := s.Conn.MkdirAll(rootRemote); derr != nil {
		return fail(&TransferError{Op: op, Host: req.Host, Path: rootRemote, Err: derr, RemoteMsg: s.Proc.StderrText()})
	}
	for _, d := range subdirs {
		p := path.Join(rootRemote, d)
		if derr := s.Conn.MkdirAll(p); derr != nil {
			return fail(&TransferError{Op: op, Host: req.Host, Path: p, Err: derr, RemoteMsg: s.Proc.StderrText()})
		}
	}
	// spec §8 目录行的上传侧对称：重试（整项重传）前先清掉本项留在**本树写入目录**里的远端 .part。
	//
	// 清理边界（2026-10-10 复核轮 2，Important-1 + Minor-4）：rootRemote 现在是**最终目标目录**，
	// 可能是用户已有目录（此前它是一个为本棵树新建的 <remote>/<base> 专用目录）。因此扫描面必须是
	// 「本树实际会写到的 目录 × 该目录里本树会写的 basename」（由 files 的 rel 推导，见
	// putTreeCleanupScope）：每个单元各做**一次** ReadDir，绝不递归整棵既有子树。
	// 改前那种递归有两个问题：(a) 往返次数随用户既有子树规模线性增长（每个目录一次 ReadDir）；
	// (b) shortID 只截 8 rune，碰撞时会扫到与本树无关的分支。判据仍是 isPartForTarget 的
	// 双重命中（目标 basename 前缀 + 本次 id 短前缀），再加上「只认本目录自己的目标」。
	// 复核轮 3 实测补充：跨任务误删的**必要条件**是「同一目录 + 8 rune 短 id 前缀碰撞」——
	// 常规命名还需 basename 相同（= 同一最终路径），但退化短名 `.sshore-sftppart-<id>-…`
	// 不含 basename，只要碰撞就可能命中本树写到的目录里的同名 .part。
	// 推导侧另有守卫：rel 为空/绝对/含 ".." 的条目一律不纳入扫描面（见 putTreeCleanupScope）。
	// 清理**不含** backup-swap 的 .bak：bak 从不 recordPart，也不被任何清理判据覆盖。
	g.cleanupRemoteTreeParts(ctx, s, rootRemote, putTreeCleanupScope(files), req.ID)
	tp.begin()

	for _, f := range files {
		localPath := filepath.Join(req.Local, filepath.FromSlash(f.rel))
		remotePath := path.Join(rootRemote, f.rel)
		// 分子用**实际提交的字节数**（原子路径取已打开句柄的 Stat）；同时把枚举大小 f.size
		// 作为 expected 交给 finishFile，让它把分母对账到同一来源（M2/NEW-2）—— 文件在枚举
		// 与打开之间被改写时分母会跟随实际值，不再自相矛盾、也不再静默少报。
		committed := f.size
		if req.Atomic {
			n, perr := g.putFileAtomic(s, req, localPath, remotePath, hasPosix, tp.file)
			if perr != nil {
				return fail(perr)
			}
			committed = n
		} else {
			freq := req
			freq.Local, freq.Remote = localPath, remotePath
			if perr := g.putNonAtomic(s, freq, f.size, tp.file, nil); perr != nil {
				return fail(perr)
			}
		}
		tp.finishFile(f.size, committed)
	}
	g.markCommitted(entry)
	tp.frame(true)
	reuse = true
	return nil
}

// scanLocalTree 递归枚举本地目录：普通文件 + **子目录**（后者供 PutTree 建出空目录，
// 与 sftp put -r 一致）。rel 统一转成 POSIX 相对路径，便于 path.Join 拼远端路径
// （Windows 客户端的反斜杠绝不能进远端路径）。文件软链跟随（与远端枚举及现状一致），
// 目录软链/Windows junction 不递归；我方临时/备份文件（本地 .part）不进清单（D18）。
//
// H1/D16 修订后的语义：
//   - 接受取消上下文与枚举起点时间（WalkDir 非 ctx 感知，靠 scanCheckpoint + ctx 检查）；
//   - 软阈值命中（文件数 > 20000 或耗时 > 5s）⇒ 只置 degraded=true 并**继续完整枚举**，
//     绝不返回 fs.SkipAll 丢弃剩余条目；
//   - 条目总数（文件+子目录）超过硬上限 ⇒ 返回 *scanHardLimitError 中止整项传输；
//   - 内部临时目录（名字含 PartMarker）命中时 return fs.SkipDir，绝不递归进去；
//   - 目录软链/junction 不递归、也不作为子目录（PutTree 不跟随目录链接）。
func scanLocalTree(ctx context.Context, root string, start time.Time) (files []treeFile, subdirs []string, total int64, degraded bool, err error) {
	// 源目录本身若是软链/junction，WalkDir 不会跟随根：先解析成真实目录。
	// 常规路径走 filepath.EvalSymlinks；Windows junction 不是 ModeSymlink、EvalSymlinks
	// 不解析，故根是链接类时用 localfs.ResolveRealPath 兜底。
	if resolved, rerr := filepath.EvalSymlinks(root); rerr == nil {
		root = resolved
	}
	if link, lerr := localfs.IsLinkLike(root); lerr == nil && link {
		if resolved, rerr := localfs.ResolveRealPath(root); rerr == nil {
			root = resolved
		}
	}
	entries := 0
	err = filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
		}
		// I1：扫描相取消的确定性注入点（先钩子、后 ctx 检查）。
		scanCheckpoint()
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if p == root {
			return nil
		}
		info, ierr := d.Info()
		if ierr != nil {
			return ierr
		}
		rel, rerr := filepath.Rel(root, p)
		if rerr != nil {
			return rerr
		}
		base := filepath.Base(rel)
		if localfs.IsLinkLikeMode(info.Mode()) {
			// 目录链接（Unix 软链 / Windows junction）一律不递归；即使 d.IsDir() 为真也跳过整棵子树。
			if d.IsDir() {
				return fs.SkipDir
			}
			if IsInternalTemp(base) {
				return nil
			}
			st, serr := os.Stat(p)
			if serr != nil {
				return serr
			}
			if st.IsDir() || !st.Mode().IsRegular() {
				return nil
			}
			info = st
		} else if d.IsDir() {
			if IsInternalTemp(base) {
				// M4：内部临时目录必须整棵跳过，不能只跳过目录名再钻进去枚举子项。
				return fs.SkipDir
			}
			entries++
			if entries > scanHardMaxEntries {
				return &scanHardLimitError{Limit: scanHardMaxEntries, Seen: entries}
			}
			subdirs = append(subdirs, filepath.ToSlash(rel))
			if scanLimit(len(files), time.Since(start)) {
				degraded = true
			}
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if IsInternalTemp(base) {
			return nil
		}
		entries++
		if entries > scanHardMaxEntries {
			return &scanHardLimitError{Limit: scanHardMaxEntries, Seen: entries}
		}
		files = append(files, treeFile{rel: filepath.ToSlash(rel), size: info.Size()})
		total += info.Size()
		if scanLimit(len(files), time.Since(start)) {
			degraded = true
		}
		return nil
	})
	return files, subdirs, total, degraded, err
}

// putFileAtomic 把一个本地文件原子上传到远端目标：写远端同目录 .part → done==total →
// commitRemote（posix-rename 或 backup-swap + journal）。
//
// 目录上传专用：调用方已持有一个可用的 .part 锚点时会**复用它**（见 part 的取值），但
// PutTree 在进入本函数前已清空 req.PartPath/Resume（目录项只重试，P3.1），因此生产路径
// 每一项都各自新建 .part。这里的取值与下载方向 copyFileToLocal 的 part 处理**对称**，
// 使 PutTree 的清空成为可被观测、可被变异杀死的真实守卫（I2 修复轮 2），而不是死代码。
// 提交仍复用唯一的 commitRemote —— 目录传输不新增第二条提交路径。total 取**已打开句柄**
// 的 Stat，避免「枚举 size 与打开之间被改写」的窗口；done==total 仍是唯一提交前置。
func (g *GoBackend) putFileAtomic(s *Session, req TransferRequest, local, remote string, hasPosix bool, report func(Progress)) (int64, error) {
	const op = "sftp put -r"
	// 远端 POSIX 路径：必须用 Remote 家族（Task 2 评审 Important-2）。与 copyFileToLocal
	// 同一契约：调用方给了锚点就用它（PutTree 必须已清空，否则整棵树会共用一个 .part）。
	part := req.PartPath
	if part == "" {
		part = PartNameRemote(remote, req.ID)
	}
	wf, err := s.Conn.OpenFile(part, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		// .part 根本没建出来 ⇒ PartPath 必须为空（绝不发布假锚点）。
		return 0, &TransferError{Op: op, Host: req.Host, Path: part, Err: err, RemoteMsg: s.Proc.StderrText()}
	}
	// Task 13：远端 .part 已真实建出 ⇒ 登记（键含目标路径，树内每一项各自一条）。
	g.recordPart(req.Host, req.User, req.ID, "", part)
	// I3/NEW-2 注入点：单测在「枚举完成、本地源尚未打开」的窗口里把文件改大，构造分母/分子
	// 的真实分叉（与 Put 的续传复核共用同一注入点，语义一致）。
	beforeOpenLocalSource(local)
	lf, err := os.Open(local)
	if err != nil {
		_ = wf.Close()
		// 远端 .part 已建出：如实带上作重试锚点；本地错误不附远端 stderr。
		return 0, &TransferError{Op: op, Path: local, PartPath: part, Err: wrapLocalIO(err)}
	}
	lst, lerr := lf.Stat()
	if lerr != nil {
		_ = wf.Close()
		_ = lf.Close()
		return 0, &TransferError{Op: op, Path: local, PartPath: part, Err: wrapLocalIO(lerr)}
	}
	total := lst.Size()
	em := newProgressEmitter(req.ID, report)
	cr := &countingReader{r: lf, e: em, p: Progress{Host: req.Host, Direction: DirUpload, Name: remote, PartPath: part, Total: total, Phase: PhaseTransfer}}
	em.send(cr.p, true)
	n, cerr := copyStream(wf, cr)
	// H4：远端目标 Close 错误不得静默放行提交。
	wfCloseErr := wf.Close()
	_ = lf.Close()
	if cerr != nil {
		var remoteMsg string
		if isRemoteError(cerr) {
			remoteMsg = s.Proc.StderrText()
		}
		return total, &TransferError{Op: op, Host: req.Host, Path: remote, PartPath: part, Err: cerr, RemoteMsg: remoteMsg}
	}
	if wfCloseErr != nil {
		return total, &TransferError{Op: op, Host: req.Host, Path: remote, PartPath: part, Err: wfCloseErr, RemoteMsg: s.Proc.StderrText()}
	}
	if decideCommit(n, total) != commitOK {
		// 唯一提交前置：少传/多传都保留 .part、绝不提交（R13/约束 4）。
		return total, &TransferError{Op: op, Path: remote, PartPath: part, Err: shortReadError(n, total, part)}
	}
	if err := commitRemote(s, hasPosix, part, remote, g.journal.Load(), func(f string, a ...any) { g.warnf(s.Host, f, a...) }); err != nil {
		var remoteMsg string
		if isRemoteError(err) {
			remoteMsg = s.Proc.StderrText()
		}
		return total, &TransferError{Op: op, Host: req.Host, Path: remote, PartPath: part, Err: err, RemoteMsg: remoteMsg}
	}
	// Task 13：这一项的 .part 已提交成最终名，注销登记。
	g.forgetPart(req.ID, part)
	// 末帧：提交成功后才发，PartPath 指向已提交的最终目标（与 Put 同一 PartPath 语义）。
	em.send(Progress{Host: req.Host, Direction: DirUpload, Name: remote, PartPath: remote, Done: total, Total: total, Phase: PhaseTransfer}, true)
	return total, nil
}
