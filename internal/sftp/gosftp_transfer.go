package sftp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
)

// Get/GetTree/Put/PutTree 是 GoBackend 的正文方法（后续 task 填充）。
// 接口方法 Transfer* 是薄适配层 —— 门面通过 Backend 接口只看到 Transfer*，
// 与 BatchBackend（legacy 四参 Get/Put 保留、Transfer* 包一层）方向相反。
// Get 下载远端单个文件（spec D15：.part 原子提交）。
//
// 提交前置只有一个：done == total。pkg/sftp 的 WriteTo/ReadFrom 对 EOF 返回 (n, nil)，
// 「源被截断」不会报错 —— 必须靠字节数兜住（技术审核 R13），否则半截文件会被改名成最终名。
//
// 失败与取消一律保留 .part（Task 11 的续传锚点），只有 done==total 才 os.Rename 提交；
// os.Rename 在 Linux 与 Windows 上都覆盖已存在目标。
//
// 取消由调用方关会话完成（库无逐请求 ctx，spec §2.3）：关会话会让 copyStream 立刻返回错误，
// 此时 .part 及其已落盘字节保留，reuse=false 走会话关闭路径。
func (g *GoBackend) Get(req TransferRequest, report func(Progress)) error {
	if err := validateHostAlias(req.Host); err != nil {
		return &TransferError{Op: "sftp get", Host: req.Host, Path: req.Remote, Err: err}
	}
	// M2：调用方传入的 PartPath 必须是本目标的内部 .part（同目录 + 匹配 basename + 含
	// PartMarker），否则拒绝 —— 防止任意路径被当成 .part 打开/改名/续写。
	if req.PartPath != "" {
		if verr := validatePartPathForTarget(req.PartPath, req.Local, false); verr != nil {
			return &TransferError{Op: "sftp get", Host: req.Host, Path: req.PartPath, Err: verr}
		}
	}
	// M2：Resume=true 但没有锚点（PartPath 为空）时不存在可续的 .part，按全新下载处理，
	// 不信任调用方可能残留的 ResumeOffset（否则可能无锚点地 Seek 续写）。
	if !req.Resume || req.PartPath == "" {
		req.Resume, req.ResumeOffset = false, 0
	}
	// Task 11 去重：同一 (host, 方向, 目标) 只允许一条在飞传输。放在取会话之前 ——
	// 重复触发必须立刻被拒，而不是排队等额度（排队会让「同目标并发」变成隐式串行）。
	release, err := g.acquireInflight(req.Host, req.User, string(DirDownload), req.Local, req.ID)
	if err != nil {
		return err
	}
	defer release()

	s, err := g.pool.AcquireTransfer(g.transferCtx, req.Host, req.User)
	if err != nil {
		return &TransferError{Op: "sftp get", Host: req.Host, Path: req.Remote, Err: err}
	}
	reuse := false
	defer func() { g.pool.Release(s, reuse) }()
	// Task 10：会话一取到就登记进取消表（defer 的注销先于 Release 执行 —— LIFO）。
	// 单文件传输无扫描相，不需要可取消 ctx（取消靠关会话让在飞 IO 立刻失败）。
	entry := g.register(req.ID, s, nil)
	defer g.unregister(req.ID, entry)

	if !req.Atomic {
		// legacy 面（internal/sync）：直写目标，原子性由 sync 自己的 .part+rename 保证。
		n, total, err := g.getNonAtomic(s, req.Remote, req.Local)
		if err != nil {
			// 错误归属（M4）：legacy 分支与原子路径同一判据 —— 只有真正的远端失败才附
			// s.Proc.StderrText()。本地目标文件建不出来（errLocalPart）保留自身 error，
			// 否则 sshd stderr 非空就会在 api.go 的 Error() 里盖掉本地权限/磁盘真因。
			var remoteMsg string
			if isRemoteError(err) {
				remoteMsg = s.Proc.StderrText()
			}
			return &TransferError{Op: "sftp get", Host: req.Host, Path: req.Remote, Err: err, RemoteMsg: remoteMsg}
		}
		if decideCommit(n, total) != commitOK {
			return &TransferError{Op: "sftp get", Path: req.Local, Err: shortReadError(n, total, "")}
		}
		// legacy 面没有独立的提交步骤：字节全部落盘即视为已完成。先标记 committed 再置
		// reuse，Cancel 不会在这个收尾窗口里假装取消成功（I2）。
		g.markCommitted(entry)
		reuse = true
		return nil
	}

	// —— Task 11 双向续传：先判定这份 .part 能不能续 ——
	// req.Resume 但无 PartPath（没有锚点）时不进入判定，直接走全新流程。
	if req.Resume && req.PartPath != "" {
		kind, off, derr := g.decideDownloadResume(s, req)
		if derr != nil {
			// M4：判定失败时远端源不可用，但本地 .part 可能仍在磁盘上 —— 如实带上 PartPath，
			// 否则调用方会丢掉 Task 7/8 契约里的续传锚点（本地不存在时仍为空）。
			return &TransferError{Op: "sftp get", Host: req.Host, Path: req.Remote,
				PartPath: localPartIfExists(req.PartPath), Err: derr, RemoteMsg: s.Proc.StderrText()}
		}
		switch kind {
		case resumeFull:
			// 源已变/不可验证：旧 .part 只会污染结果，删掉再走全新流程。
			g.forgetResumeAnchor(downloadAnchorKey(req.Host, req.User, req.PartPath))
			g.forgetPart(req.ID, req.PartPath)
			_ = os.Remove(req.PartPath)
			req.Resume, req.ResumeOffset = false, 0
		case resumeCommit:
			// .part 已完整（== 源大小且指纹相符）：直接提交，绝不「续传 0 字节」。
			// 提交前先登记（提交失败时它是可续传锚点，退出清理必须能删掉它）。
			g.recordPart(req.Host, req.User, req.ID, req.PartPath, "")
			if err := os.Rename(req.PartPath, req.Local); err != nil {
				return &TransferError{Op: "sftp get", Path: req.Local, PartPath: req.PartPath, Err: err}
			}
			g.forgetResumeAnchor(downloadAnchorKey(req.Host, req.User, req.PartPath))
			g.forgetPart(req.ID, req.PartPath)
			g.markCommitted(entry)
			newProgressEmitter(req.ID, report).send(Progress{
				Host: req.Host, Direction: DirDownload, Name: req.Remote, PartPath: req.Local,
				Done: off, Total: off, Phase: PhaseTransfer,
			}, true)
			reuse = true
			return nil
		case resumeAppend:
			req.ResumeOffset = off
		}
	}

	// 远端 → 本地 .part（Task 12 的目录传输复用同一个 helper，避免逐文件重建会话）。
	// helper 内部已执行唯一提交前置 done==total：远端被截断（库对 EOF 返回 nil）时
	// 返回 shortReadError，绝不能把半截文件改名成最终名（R13）。
	part, done, total, err := g.copyFileToLocal(s, req, req.Remote, req.Local, report)
	if err != nil {
		// 错误归属（Task 7 评审 M4）：只有**真正的远端失败**才附 s.Proc.StderrText()。
		// 本地文件系统错误（如 .part 建不出来）保留自己的 error —— 否则 api.go 的 Error()
		// 会优先打印 RemoteMsg，生产上 stderr 非空就把本地原因盖掉了。
		var remoteMsg string
		if isRemoteError(err) {
			remoteMsg = s.Proc.StderrText()
		}
		// I4（Task 17 修复波）：单文件失败/取消路径也必须补发一发强制末帧，带**诚实计数**
		// （Done=已落盘字节、Total=远端源大小），与目录失败路径 tp.fail 对称。
		//
		// PartPath 契约（Task 7 M1 + Task 17 修复轮 2）：**只有成功末帧**才填已提交的目标
		// req.Local；失败帧必须填**保留下来、可续传的 .part**（与 te.PartPath、目录路径
		// tp.fail(te.PartPath) 同一语义）。原因不是外观：前端 applyProgress 会用非空
		// partPath 覆盖 rec.partPath，失败行随即提供 clean —— 填最终目标会让「清理」去删
		// 用户已有的目标文件（下载）或远端已有文件（上传）。
		//
		// part 为空表示 .part 根本没建出来（远端 Stat/Open 失败或本地 OpenFile 失败）：
		// PartPath 必须为空（前端据此只给重试，不给续传/清理），同时 Done/Total 归零 ——
		// 绝不用一个非零 Total 暗示存在可续传的 .part（helper 对本地 OpenFile 失败返回的
		// total 只对错误诊断有意义）。帧仍要发（终态必达，D7）。
		lastPart, lastDone, lastTotal := part, done, total
		if part == "" {
			lastDone, lastTotal = 0, 0
		}
		newProgressEmitter(req.ID, report).send(Progress{
			Host: req.Host, Direction: DirDownload, Name: req.Remote, PartPath: lastPart,
			Done: lastDone, Total: lastTotal, Phase: PhaseTransfer,
		}, true)
		// part 非空 ⇔ .part 已真实存在（helper 契约）：失败/取消保留它作 Task 11 续传锚点。
		// part 为空且错误是远端 Stat/Open → 没建任何本地文件；错误是本地 OpenFile 失败 →
		// 同样不给 PartPath，绝不发布一个 ENOENT 的假锚点（评审 I2）。
		return &TransferError{Op: "sftp get", Host: req.Host, Path: req.Remote, PartPath: part, Err: err, RemoteMsg: remoteMsg}
	}
	if err := os.Rename(part, req.Local); err != nil {
		return &TransferError{Op: "sftp get", Path: req.Local, PartPath: part, Err: err}
	}
	// 提交成功后 .part 已不存在（被 rename 成目标），锚点与登记随之失效。
	g.forgetResumeAnchor(downloadAnchorKey(req.Host, req.User, part))
	g.forgetPart(req.ID, part)
	// I2：提交已完成，先标记 committed 再发末帧 —— 末帧经 UI 同步回调，无论它多慢，
	// Cancel 都只会看到 false（绝不出现「文件已落地却答应用户取消」）。
	g.markCommitted(entry)
	// 末帧强制：终值必须达（D7）。done==total 已成立，补发带完整计数的终态。
	// 时序：**rename 成功之后**才发，保证「末帧 = 提交完成」而不是「字节到齐」——否则
	// rename 失败时 UI 已经收下 done==total 的成功终态，随后却拿到错误。
	// PartPath 语义（Task 7 评审 M1）：这里填**已提交的最终目标路径**，因为发出的这一帧
	// 描述的是「传输已结束、内容在 req.Local」；绝不填已经被 rename 掉的旧 .part，
	// 那是探针实测 STALE 的假路径。失败路径上 PartPath 仍只是保留的 .part（可续传）。
	newProgressEmitter(req.ID, report).send(Progress{
		Host: req.Host, Direction: DirDownload, Name: req.Remote, PartPath: req.Local,
		Done: total, Total: total, Phase: PhaseTransfer,
	}, true)
	reuse = true
	return nil
}

// Put 上传本地单个文件到远端（新面：.part + 原子提交）。
//
// 提交前置同样只有 done == total：短传/截断绝不提交（R13/约束 4）。远端临时名一律用
// Remote 家族（path.Dir）—— Windows 客户端的 filepath 会把远端 / 变成 \，临时文件会落到
// 别的目录（Task 2 评审 Important-2）。失败/取消保留远端 .part 作为 Task 11 续传锚点。
//
// 续传（Task 11 负责 offset 判定与去重）：req.Resume 时远端 .part 用 O_WRONLY
// （**严禁 O_TRUNC**）并 Seek(offset)，**本地源也必须 Seek 到同一 offset** ——
// 只 Seek 远端而本地从 0 读，会把源的第 0 字节写到远端 offset 处，拼出损坏文件。
func (g *GoBackend) Put(req TransferRequest, report func(Progress)) error {
	if err := validateHostAlias(req.Host); err != nil {
		return &TransferError{Op: "sftp put", Host: req.Host, Path: req.Remote, Err: err}
	}
	// M2：远端 PartPath 必须是本目标的内部 .part（同目录 + 匹配 basename + 含 PartMarker）。
	if req.PartPath != "" {
		if verr := validatePartPathForTarget(req.PartPath, req.Remote, true); verr != nil {
			return &TransferError{Op: "sftp put", Host: req.Host, Path: req.PartPath, Err: verr}
		}
	}
	// M2：Resume=true 且 PartPath=="" 时没有可续锚点；旧实现仍以不带 O_CREATE 的
	// OpenFile(part) 打开必报 ENOENT。这里明确降级为全新上传（带 O_CREATE|O_TRUNC）。
	if !req.Resume || req.PartPath == "" {
		req.Resume, req.ResumeOffset = false, 0
	}
	// Task 11 去重：与 Get 对称，键里的目标是远端目标路径。
	release, err := g.acquireInflight(req.Host, req.User, string(DirUpload), req.Remote, req.ID)
	if err != nil {
		return err
	}
	defer release()

	st, err := os.Stat(req.Local)
	if err != nil {
		// 本地源不存在/不可读：在建会话之前失败，且是本地错误（不附远端 stderr）。
		return &TransferError{Op: "sftp put", Path: req.Local, Err: err}
	}
	// M4：拒绝本地非普通文件（FIFO/目录/设备），在 AcquireTransfer 之前失败。
	if !st.Mode().IsRegular() {
		return &TransferError{Op: "sftp put", Path: req.Local, Err: wrapLocalIO(fmt.Errorf("本地源不是普通文件: %q", req.Local))}
	}
	total := st.Size()
	// 本地源指纹（Task 11 续传用）：与 total 一起记录在远端 .part 上。
	srcMtime := st.ModTime()

	s, err := g.pool.AcquireTransfer(g.transferCtx, req.Host, req.User)
	if err != nil {
		return &TransferError{Op: "sftp put", Host: req.Host, Path: req.Remote, Err: err}
	}
	reuse := false
	defer func() { g.pool.Release(s, reuse) }()
	// Task 10：同 Get —— 会话一取到就登记，函数返回时注销。单文件传输无扫描相，ctx 为 nil。
	entry := g.register(req.ID, s, nil)
	defer g.unregister(req.ID, entry)

	if !req.Atomic {
		// legacy 面（internal/sync / app.SftpPut）：直写目标，不建我方 .part、不提交、不登记 journal。
		// I2：直写路径的末帧在 putNonAtomic 内部发出，这里把 committed 标记传进去，
		// 保证末帧（同步回调）之前就已置位。
		if err := g.putNonAtomic(s, req, total, report, func() { g.markCommitted(entry) }); err != nil {
			return err
		}
		reuse = true
		return nil
	}

	// 能力探测：HasExtension 返回 (string, bool)（spec §2.3）。
	_, hasPosix := s.Conn.HasExtension(posixRenameExt)
	part := req.PartPath
	if part == "" {
		part = PartNameRemote(req.Remote, req.ID) // 远端 POSIX 路径：必须用 Remote 家族（Task 2 评审 Important-2）
	}
	// —— Task 11 双向续传：先判定远端 .part 能不能续 ——
	if req.Resume && req.PartPath != "" {
		kind, off, derr := g.decideUploadResume(s, req, total, srcMtime)
		if derr != nil {
			// Task 12 加固（上传 M4）：与下载方向的 localPartIfExists 对齐 —— 只上报**已核实
			// 存在**的锚点。原先乐观地直接回 req.PartPath，会把一次 Stat 抖动变成发布一个
			// ENOENT 的假锚点（下次续传拿到 ENOENT 才降级为整份，但调用方已经先相信了它）。
			// 注意：这里再 Stat 一次仍是远端操作，失败就如实返回空串（宁可丢锚点也不撒谎）。
			return &TransferError{Op: "sftp put", Host: req.Host, Path: req.PartPath,
				PartPath: remotePartIfExists(s, req.PartPath), Err: derr, RemoteMsg: s.Proc.StderrText()}
		}
		switch kind {
		case resumeFull:
			// 源已变/不可验证：旧 .part 只会污染结果，删掉再走全新流程。
			g.forgetResumeAnchor(uploadAnchorKey(req.Host, req.User, req.Remote, req.PartPath))
			if rerr := removeRemote(s.Conn, req.PartPath); rerr != nil && !os.IsNotExist(rerr) {
				return &TransferError{Op: "sftp put", Host: req.Host, Path: req.PartPath, Err: rerr, RemoteMsg: s.Proc.StderrText()}
			}
			req.Resume, req.ResumeOffset = false, 0
		case resumeCommit:
			// 远端 .part 已完整（== 本地源大小且指纹相符）：直接提交，绝不「续传 0 字节」。
			if err := commitRemote(s, hasPosix, req.PartPath, req.Remote, g.journal.Load(), func(f string, a ...any) { g.warnf(s.Host, f, a...) }); err != nil {
				var remoteMsg string
				if isRemoteError(err) {
					remoteMsg = s.Proc.StderrText()
				}
				return &TransferError{Op: "sftp put", Host: req.Host, Path: req.Remote, PartPath: req.PartPath, Err: err, RemoteMsg: remoteMsg}
			}
			g.forgetResumeAnchor(uploadAnchorKey(req.Host, req.User, req.Remote, req.PartPath))
			g.markCommitted(entry)
			newProgressEmitter(req.ID, report).send(Progress{
				Host: req.Host, Direction: DirUpload, Name: req.Remote, PartPath: req.Remote,
				Done: total, Total: total, Phase: PhaseTransfer,
			}, true)
			reuse = true
			return nil
		case resumeAppend:
			req.ResumeOffset = off
			// 事实 4：Seek 越过 EOF 会零填充出洞，所以续写前必须把远端 .part 的长度对齐到
			// offset（长于则截断丢弃陈旧尾部）；短于 offset 无法凭空补齐 —— 退回整份重传，
			// 绝不 Truncate(offset) 把缺口补成零洞。
			ok, aerr := g.alignRemotePart(s, req.PartPath, off)
			if aerr != nil {
				return &TransferError{Op: "sftp put", Host: req.Host, Path: req.PartPath, Err: aerr, RemoteMsg: s.Proc.StderrText()}
			}
			if !ok {
				g.forgetResumeAnchor(uploadAnchorKey(req.Host, req.User, req.Remote, req.PartPath))
				if rerr := removeRemote(s.Conn, req.PartPath); rerr != nil && !os.IsNotExist(rerr) {
					return &TransferError{Op: "sftp put", Host: req.Host, Path: req.PartPath, Err: rerr, RemoteMsg: s.Proc.StderrText()}
				}
				req.Resume, req.ResumeOffset = false, 0
			}
		}
	}
	// 新建：O_WRONLY|O_CREATE|O_TRUNC；续传（Task 11）：O_WRONLY（严禁 O_TRUNC）+ Seek(partSize)。
	flags := os.O_WRONLY | os.O_CREATE | os.O_TRUNC
	var offset int64
	if req.Resume {
		flags = os.O_WRONLY
		offset = req.ResumeOffset
	}
	wf, err := s.Conn.OpenFile(part, flags)
	if err != nil {
		// .part 根本没建出来 ⇒ PartPath 必须为空（约束 5：绝不发布假锚点）。
		return &TransferError{Op: "sftp put", Host: req.Host, Path: part, Err: err, RemoteMsg: s.Proc.StderrText()}
	}
	// Task 13：远端 .part 已真实建出 ⇒ 登记进已知表（提交成功后注销），退出清理据此删除。
	g.recordPart(req.Host, req.User, req.ID, "", part)
	if req.Resume && offset > 0 {
		if _, err := wf.Seek(offset, io.SeekStart); err != nil {
			_ = wf.Close()
			return &TransferError{Op: "sftp put", Host: req.Host, Path: part, Err: err, RemoteMsg: s.Proc.StderrText()}
		}
	}
	// I3 注入点：单测在「os.Stat 判定已完成、本地源尚未打开」的窗口里改写本地源。
	beforeOpenLocalSource(req.Local)
	lf, err := os.Open(req.Local)
	if err != nil {
		_ = wf.Close()
		// 本地源打不开：远端 .part 已建出、按约束 4 保留可续传，但不附远端 stderr（本地错误）。
		return &TransferError{Op: "sftp put", Path: req.Local, PartPath: part, Err: wrapLocalIO(err)}
	}
	// I3：把指纹校验与数据读取绑定到**同一个已打开句柄**。Put 开头的 os.Stat（total/srcMtime）
	// 与这里的 os.Open 之间存在窗口；同尺寸改写若发生在这个窗口里，继续续写既会把旧前缀
	// 拼到新内容上，又会把**错误的指纹**写进锚点（下次续传还会再拼一次）。因此打开后立刻
	// 用句柄自身的 Stat 复核：不符则拒绝本次传输，且绝不记锚点 —— 绝不写出静默损坏的目标。
	lst, lerr := lf.Stat()
	if lerr != nil {
		_ = wf.Close()
		_ = lf.Close()
		return &TransferError{Op: "sftp put", Path: req.Local, PartPath: part, Err: wrapLocalIO(lerr)}
	}
	if lst.Size() != total || !lst.ModTime().Equal(srcMtime) {
		_ = wf.Close()
		_ = lf.Close()
		return &TransferError{Op: "sftp put", Path: req.Local, PartPath: part,
			Err: fmt.Errorf("%w: 本地源在判定与打开之间发生变化（size %d→%d）", errLocalIO, total, lst.Size())}
	}
	// 记录本地源指纹（Task 11）：这份远端 .part 的已写字节对应**已打开句柄**看到的本地源
	// (身份, size, mtime)；用句柄 Stat 记录，保证锚点与真正读到的字节出自同一份元数据（I3）。
	// 记录必须晚于上面的复核：绝不给一份会被拼错的 .part 留下「合法」锚点。
	g.recordResumeAnchor(uploadAnchorKey(req.Host, req.User, req.Remote, part), req.Local, lst.Size(), lst.ModTime())
	if req.Resume && offset > 0 {
		// 上传续传：本地源与远端 .part 必须从同一 offset 续写（见上）。offset 的选择由
		// Task 11 的 decideResume 负责；这里只保证两侧对称，避免拼出损坏文件。
		if _, err := lf.Seek(offset, io.SeekStart); err != nil {
			_ = wf.Close()
			_ = lf.Close()
			return &TransferError{Op: "sftp put", Path: req.Local, PartPath: part, Err: wrapLocalIO(err)}
		}
	}
	em := newProgressEmitter(req.ID, report)
	// 首帧 Done 从续传起点起算，UI 不会在续传时先看到 0。
	cr := &countingReader{r: lf, e: em, p: Progress{Host: req.Host, Direction: DirUpload, Name: req.Remote, PartPath: part, Done: offset, Total: total, Phase: PhaseTransfer}, base: offset}
	em.send(cr.p, true)
	n, cerr := copyStream(wf, cr)
	// I4（Task 17 修复波）：单文件上传的失败/取消/短传路径也必须补发强制末帧 + 诚实计数。
	// Done 取远端 .part 的**真实落盘大小**（不是 countingReader 的已读字节：它是超前读，会
	// 比真正写出去的字节多算一块，虽然保守但不够诚实）。Stat 必须在 Close 之前做。
	written := cr.base
	if st, serr := wf.Stat(); serr == nil {
		written = st.Size()
	}
	// H4：远端目标 Close 错误（SSH_FXP_CLOSE 延迟落盘失败）不得静默放行提交。
	wfCloseErr := wf.Close()
	_ = lf.Close()
	// PartPath 契约（Task 17 修复轮 2）：失败帧必须填**保留下来、可续传的远端 .part**
	// （与返回的 te.PartPath 同一语义），绝不填已提交目标 req.Remote —— 那是成功帧的语义。
	// 前端会拿失败帧的 partPath 覆盖 rec.partPath 并据此提供「清理」，填目标会让清理删掉
	// 远端已有的同名文件。此处 part 必非空（上面 OpenFile(part) 已成功）。
	failFrame := func() {
		em.send(Progress{
			Host: req.Host, Direction: DirUpload, Name: req.Remote, PartPath: part,
			Done: written, Total: total, Phase: PhaseTransfer,
		}, true)
	}
	if cerr != nil {
		failFrame()
		return putCopyError(req, part, cerr, s.Proc.StderrText())
	}
	if wfCloseErr != nil {
		failFrame()
		return &TransferError{Op: "sftp put", Host: req.Host, Path: req.Remote, PartPath: part, Err: wfCloseErr, RemoteMsg: s.Proc.StderrText()}
	}
	if decideCommit(n+offset, total) != commitOK {
		failFrame()
		return &TransferError{Op: "sftp put", Path: req.Remote, PartPath: part, Err: shortReadError(n+offset, total, part)}
	}
	if err := commitRemote(s, hasPosix, part, req.Remote, g.journal.Load(), func(f string, a ...any) { g.warnf(s.Host, f, a...) }); err != nil {
		// 提交失败：只有真正的远端失败才附 stderr；.part 仍在（提交没成功）⇒ 如实给出锚点。
		var remoteMsg string
		if isRemoteError(err) {
			remoteMsg = s.Proc.StderrText()
		}
		return &TransferError{Op: "sftp put", Host: req.Host, Path: req.Remote, PartPath: part, Err: err, RemoteMsg: remoteMsg}
	}
	// 提交成功后 .part 已不存在（被 rename 成目标），锚点与登记随之失效。
	g.forgetResumeAnchor(uploadAnchorKey(req.Host, req.User, req.Remote, part))
	g.forgetPart(req.ID, part)
	// I2：提交已完成，先标记 committed 再发末帧（末帧经 UI 同步回调）—— Cancel 绝不
	// 能在「远端文件已落地」时返回 true。
	g.markCommitted(entry)
	// 末帧强制且只有在提交成功之后才发：末帧 = 提交完成（约束 6 的 PartPath 语义）。
	// PartPath 必须指向**已提交的最终目标**，绝不能填那个已被 rename 掉、不再存在的旧 .part。
	em.send(Progress{
		Host: req.Host, Direction: DirUpload, Name: req.Remote, PartPath: req.Remote,
		Done: total, Total: total, Phase: PhaseTransfer,
	}, true)
	reuse = true
	return nil
}

// remotePartIfExists 返回确实存在于远端的 .part 路径；不存在（或为空）返回空串。
// 与下载方向的 localPartIfExists 对称（Task 12 加固 M4）：错误分支只上报**已核实存在**的
// 锚点，绝不因为一次 Stat 抖动就发布一个 ENOENT 的假路径。Stat 本身失败同样返回空串。
func remotePartIfExists(s *Session, part string) string {
	if part == "" {
		return ""
	}
	if st, err := s.Conn.Stat(part); err == nil && st.Mode().IsRegular() {
		return part
	}
	return ""
}

// putCopyError 给搬运阶段（copyStream）的错误定性：本地源读失败不附远端 stderr（约束 6），
// 远端写失败才附。PartPath 在两条分支上都有值 —— 远端 .part 此时已真实建立。
func putCopyError(req TransferRequest, part string, err error, stderr string) *TransferError {
	if isRemoteError(err) {
		return &TransferError{Op: "sftp put", Host: req.Host, Path: req.Remote, PartPath: part, Err: err, RemoteMsg: stderr}
	}
	return &TransferError{Op: "sftp put", Path: req.Local, PartPath: part, Err: err}
}

// putNonAtomic 是 legacy 面（req.Atomic=false）：直写远端目标，不建我方 .part、
// 不做 PosixRename/backup-swap、不登记 journal —— 原子性由调用方（internal/sync 自己的
// .part+rename）保证。与 Get 的 legacy 分支对称，错误归属同样用 isRemoteError 判据。
// 先开本地源再开远端目标：本地源打不开时绝不先把远端目标截断。
// markCommitted 由 Put 传入（I2）：必须在末帧（同步回调）之前调用，否则 Cancel 会在
// 「目标已写完」的窗口里返回 true。可为 nil（测试直调时无注册表条目）。
func (g *GoBackend) putNonAtomic(s *Session, req TransferRequest, total int64, report func(Progress), markCommitted func()) error {
	lf, err := os.Open(req.Local)
	if err != nil {
		return &TransferError{Op: "sftp put", Path: req.Local, Err: wrapLocalIO(err)}
	}
	wf, err := s.Conn.OpenFile(req.Remote, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	if err != nil {
		_ = lf.Close()
		return &TransferError{Op: "sftp put", Host: req.Host, Path: req.Remote, Err: err, RemoteMsg: s.Proc.StderrText()}
	}

	em := newProgressEmitter(req.ID, report)
	cr := &countingReader{r: lf, e: em, p: Progress{Host: req.Host, Direction: DirUpload, Name: req.Remote, PartPath: req.Remote, Total: total, Phase: PhaseTransfer}}
	em.send(cr.p, true)
	n, cerr := copyStream(wf, cr)
	// H4：显式 Close 并检查远端目标 Close 错误，不得用 defer 丢弃。
	wfCloseErr := wf.Close()
	_ = lf.Close()
	if cerr != nil {
		// legacy 面没有我方 .part：PartPath 必须为空（Task 7 同款契约，绝不把直写目标当锚点）。
		return putCopyError(req, "", cerr, s.Proc.StderrText())
	}
	if wfCloseErr != nil {
		return &TransferError{Op: "sftp put", Host: req.Host, Path: req.Remote, Err: wfCloseErr, RemoteMsg: s.Proc.StderrText()}
	}
	if decideCommit(n, total) != commitOK {
		return &TransferError{Op: "sftp put", Host: req.Host, Path: req.Remote, Err: shortReadError(n, total, "")}
	}
	// I2：末帧（同步回调）之前先标记完成，Cancel 不能在收尾窗口里假装取消成功。
	if markCommitted != nil {
		markCommitted()
	}
	em.send(Progress{
		Host: req.Host, Direction: DirUpload, Name: req.Remote, PartPath: req.Remote,
		Done: total, Total: total, Phase: PhaseTransfer,
	}, true)
	return nil
}
func (g *GoBackend) TransferGet(req TransferRequest, report func(Progress)) error {
	return g.Get(req, report)
}
func (g *GoBackend) TransferGetTree(req TransferRequest, report func(Progress)) error {
	return g.GetTree(req, report)
}
func (g *GoBackend) TransferPut(req TransferRequest, report func(Progress)) error {
	return g.Put(req, report)
}
func (g *GoBackend) TransferPutTree(req TransferRequest, report func(Progress)) error {
	return g.PutTree(req, report)
}

// AtomicCapable：GoBackend 的新面一律走 .part + 提交（posix-rename 或 backup-swap），
// 因此声明支持原子提交。绑定层据此把 TransferRequest.Atomic 置 true（Task 9）。
func (g *GoBackend) AtomicCapable() bool { return true }

// cancelCloseSession 是 Cancel 关会话的唯一入口（注入点，与 copyStream/posixRename
// 同思路）。单测用它把「Cancel 删除注册表条目」与「真正关闭会话」之间的窗口加宽成确定性，
// 从而复现 I3 竞态：Release 已把会话放回 idle，Cancel 随后才关掉它。
var cancelCloseSession = func(s *Session) { s.close() }

// acquireInflight 是同目标去重的唯一入口（Task 11）：键 = host|user|方向|目标，
// 下载的目标是本地路径、上传的目标是远端路径。重复触发立刻报错，绝不排队 ——
// 排队会把「同目标并发」变成隐式串行，且第一个完成后第二个照样覆盖，用户看不到任何提示。
//
// **user 必须进键**（M3）：不同用户对同一 host + 同一目标路径是两条互不相干的传输
// （远端身份不同、可访问的文件不同），按 host|方向|目标 去重会把它们误判成重复而拒绝。
//
// 诚实契约（Task 17 修复波 / I1）：本表**不是**并发上限的来源 —— 真正的上限是池的全局
// 单传输额度（session.go AcquireTransfer 的容量 1 queue），它把所有传输（含不同 host/user/
// 目标）串行化。因此本表的实际效果只有一条、并且可被观测：某目标有未完成传输时，同键的
// 第二次触发被**立即拒绝**，而不是在额度队列里静默排队 —— 这正是「绝不把同目标并发变成
// 隐式串行」那句话的落地。跨 user 的同目标触发**不会**命中本表（键含 user），
// 但也到不了「并发」：TestPoolGlobalTokenSerializesAcrossUsers 用同一个池钉住
// 「同 user 与不同 user 的第二个 AcquireTransfer 在额度被占时都不拨号、归还后才拿到会话」
// 这一全局串行事实。
//
// 返回的 release 必须 defer 调用（含失败路径），否则该目标会永久被判为「在传输中」。
func (g *GoBackend) acquireInflight(host, user, dir, target, id string) (func(), error) {
	key := host + "|" + user + "|" + dir + "|" + target
	g.inflightMu.Lock()
	if g.inflight == nil {
		g.inflight = map[string]string{}
	}
	if other, busy := g.inflight[key]; busy {
		g.inflightMu.Unlock()
		return nil, &TransferError{Op: "sftp transfer", Host: host, Path: target,
			Err: fmt.Errorf("同一目标已在传输中（%s）", other)}
	}
	g.inflight[key] = id
	g.inflightMu.Unlock()

	// F2：把这次传输计入在飞计数，并拒绝「应用已开始退出」之后的新传输。
	// 检查 closing 与 Add 必须在 transferMu 下与 CloseAll 的「置 closing + Wait」串行：
	// 要么 Add 先于 closing 置位（Wait 一定看得到这个计数），要么这里看到 closing 而拒绝
	//（绝不在 Wait 开始后再 Add —— 违反 WaitGroup 规约会让 Wait 提前返回）。两条互斥。
	g.transferMu.Lock()
	if g.closing {
		g.transferMu.Unlock()
		g.inflightMu.Lock()
		delete(g.inflight, key)
		g.inflightMu.Unlock()
		return nil, &TransferError{Op: "sftp transfer", Host: host, Path: target,
			Err: errors.New("应用正在退出，已拒绝新的传输")}
	}
	g.transfersWG.Add(1)
	g.transferMu.Unlock()

	// release 由调用方 defer（含所有失败路径）。defer 顺序保证它在 pool.Release 之后执行，
	// 因此 CloseAll 的 Wait 返回时，会话也已归还/关闭，恢复探测不会撞上同一条会话。
	return func() {
		g.inflightMu.Lock()
		delete(g.inflight, key)
		g.inflightMu.Unlock()
		g.transfersWG.Done()
	}, nil
}

// register 把一次在飞传输登记进取消表（id → 传输条目），返回条目供 markCommitted /
// unregister 使用。
//
// 空 id（legacy 四参面不带 id）一律不登记，Cancel("") 永远 false —— 绝不把「没有身份标识」
// 的传输暴露成可取消条目，也避免空键被并发无 id 传输互相覆盖（M1）。
//
// 注销必须在传输返回时执行（成功/失败/取消都一样），否则注册表会残留陈旧键。
// 为什么 id 作键是安全的（Task 10 事实 4）：注册表是**进程内**的，进程重启即空，跨重启的
// 陈旧 id 够不到新进程；又因池的传输并发上限为 1（AcquireTransfer 先取额度再登记），任一
// 时刻至多一条在飞条目。
func (g *GoBackend) register(id string, s *Session, cancel context.CancelFunc) *regEntry {
	if id == "" {
		return nil
	}
	e := &regEntry{sess: s, cancel: cancel}
	g.regMu.Lock()
	g.reg[id] = e
	g.regMu.Unlock()
	return e
}

// markCommitted 标记本次传输已成功提交。必须在**末帧进度上报之前**、且在 regMu 下调用：
// 与 Cancel 的「查表 + 判 committed + 删除」互斥，一旦置位，Cancel 只会看到 false（I2）。
// 空条目（id==""）是 no-op。
func (g *GoBackend) markCommitted(e *regEntry) {
	if e == nil {
		return
	}
	g.regMu.Lock()
	e.committed = true
	g.regMu.Unlock()
}

// unregister 幂等注销（由 Get/Put 的 defer 调用，先于 pool.Release 执行 —— LIFO）。
// 只有表里仍是**本次**登记的那条时才删：防止迟到的清理抹掉同 id 的新登记（ABA 防御）。
func (g *GoBackend) unregister(id string, e *regEntry) {
	if e == nil {
		return
	}
	g.regMu.Lock()
	if g.reg[id] == e {
		delete(g.reg, id)
	}
	g.regMu.Unlock()
}

// Cancel 关掉该传输独占的会话（库无逐请求取消，spec §2.3），返回是否真的取消到了一次
// 在飞传输。整批语义（取消当前项 + 停止派发后续项）由前端编排层落实（spec §6.1）。
//
// 诚实契约（Task 14 依赖，绝不为了取悦 UI 返回 true）：
//   - true 仅当注册表里确实有该 id 的**未提交**在飞会话（关会话 ⇒ 在飞 read/write 立刻
//     失败 ⇒ done!=total ⇒ 绝不提交；.part 按约定保留作续传锚点）；
//   - 已提交的传输（committed=true）⇒ false：文件已经落地，绝不能说取消了（I2）；
//   - 未知 id / 空 id / 从未开始 / 已完成（已注销）⇒ false；
//   - 同一 id 第二次取消 ⇒ false（取消时即从注册表移除，天然幂等，不报错）；
//   - batch 后端没有长驻会话 ⇒ 恒 false（见 BatchBackend.Cancel）。
//
// 并发：查表、判 committed、删除都在 regMu 下完成 —— 并发取消同一 id 恰好一个拿到会话返回
// true，其余返回 false（-race 干净）。close 绝不在锁内：Session.close 要关管道并有界等待
// 子进程退出（≤5s），持锁会把清理路径一起堵住。
func (g *GoBackend) Cancel(id string) bool {
	if id == "" {
		return false
	}
	g.regMu.Lock()
	e, ok := g.reg[id]
	if ok && e != nil && !e.committed {
		delete(g.reg, id)
	} else {
		ok = false
	}
	g.regMu.Unlock()
	if !ok {
		return false
	}
	// I3(b)：关闭前先把会话从 idle 摘掉 —— 竞态里 Release 可能已把它放回 idle。
	// 注意仍留一条尾巴：RemoveIdle 之后 Release 才追加的话，会话会以 Closed 状态留在
	// idle；由 AcquireList 出池时的 Closed 兜底拦住（I3(a)），两处缺一不可。
	// I1（Task 12 修复轮 1）：先取消扫描相上下文再关会话。本地 WalkDir 不经过会话 IO，
	// 只关会话拦不住它；远端枚举走 s.Conn.ReadDirContext（scanTree）虽会发会话 IO，也需要
	// 这个 cancel 让批与批之间的 ctx 检查立刻生效。cancel 幂等，且绝不在此归还并发额度
	//（额度仍由原传输的 defer Release 恰好归还一次 —— Task 10 I1）。
	if e.cancel != nil {
		e.cancel()
	}
	g.pool.RemoveIdle(e.sess)
	cancelCloseSession(e.sess)
	return true
}
