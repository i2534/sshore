package sftp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pkg/sftp"

	"sshore/internal/forward"
	"sshore/internal/localfs"
	"sshore/internal/osutil"
)

// 注入点（与 Task 7 的 ioCopy 同思路）：让 hermetic 单测能在不联网、不起真实 ssh 的
// 前提下断言 dial 构造的 ssh 参数与错误路径。生产路径一律走 osutil.StartPipes /
// sftp.NewClientPipe。
var (
	startSFTPPipes = osutil.StartPipes

	newSFTPClientPipe = func(rd io.Reader, wr io.WriteCloser) (*sftp.Client, error) {
		return sftp.NewClientPipe(rd, wr)
	}
)

// posixRenameExt 是 OpenSSH 的原子覆盖扩展名（spec §2.3）。
const posixRenameExt = "posix-rename@openssh.com"

// posixRename 是远端覆盖提交原语的注入点。Task 0 只在极少样本上观测到它能覆盖
// （6 次运行、零次独立失败），单测必须能分别钉住「成功 → 直接提交」与
// 「返回非 nil → 必须回退 backup-swap」两条分支（约束 3），故做成变量。
var posixRename = func(c *sftp.Client, oldname, newname string) error {
	return c.PosixRename(oldname, newname)
}

// renameRemote / removeRemote 是 backup-swap 两条普通 rename 与 bak 清理的注入点
// （与 posixRename 同思路）。做成变量有两个必要用途：
//  1. 单测能在「破坏性改名动手之前」观测 journal 是否已落盘（C1 顺序不变量）；
//  2. 单测能稳定构造非 ENOENT 的 rename 失败与回滚失败，不必依赖服务端对 rename 的
//     具体 errno（I4/I3）。
var renameRemote = func(c *sftp.Client, oldname, newname string) error {
	return c.Rename(oldname, newname)
}

var removeRemote = func(c *sftp.Client, path string) error {
	return c.Remove(path)
}

// beforeOpenLocalSource 是上传方向 I3 的确定性注入点：在 Put 已完成 os.Stat 与续传判定、
// 但尚未 os.Open 本地源时被调用。生产实现是 no-op；单测用它模拟「判定与打开之间本地源被
// 同尺寸改写」，验证 Put 会在已打开句柄上复核指纹并拒绝续传。
//
// Task 12 修复轮 2：putFileAtomic（目录上传的逐文件原语）在 os.Open 本地源之前也调用它，
// 单测据此在「枚举已完成、共享 helper 尚未打开源」的窗口里把文件改大，构造 M2/NEW-2 的
// 真实分母/分子分叉（不是只靠 treeProgress 的夹取单测）。
var beforeOpenLocalSource = func(local string) {}

// regEntry 是一次在飞传输在取消表里的条目。committed 在**提交成功之后、末帧进度上报
// 之前**置位（Task 10 修复轮 1 / I2）：UI 的 emitProgress 是同步回调，若不标记，Cancel
// 会在「文件其实已落地」的窗口里返回 true。一旦置位，Cancel 只答 false。
type regEntry struct {
	sess      *Session
	committed bool
	// cancel 取消本次传输的扫描相上下文（Task 12 修复轮 1 / I1）。目录传输在扫描相需要
	// 一个能被 Cancel 主动触发的 ctx：PutTree 的本地 WalkDir 不是 ctx 感知 API，扫描相
	// 不经过会话 IO，光关会话拦不住它；GetTree 的远端枚举虽然走 s.Conn.ReadDirContext
	// （scanTree，会发会话 IO），但它是按目录批推进的，仅靠关会话也无法在批与批之间立即
	// 中止。两条路径都靠这个 ctx 的检查点生效；单文件传输传 nil。
	cancel context.CancelFunc
}

// GoBackend 是基于 pkg/sftp 的新传输后端（spec D1）。
// 技术审核 S5：Go 没有 partial struct —— 后续 task 新增字段必须回来改**这一处**声明。
// 这里一次性声明全部字段，后续 task 只实现方法，避免每个 task 都要改结构体。
type GoBackend struct {
	pool *Pool
	emit forward.EmitFunc
	sel  TransportSelector

	journalMu  sync.Mutex   // L7：保护 journalDir 写与 journal 替换
	journalDir string       // Task 8：journal 目录（app 用 stateDir() 注入）
	journal    atomic.Pointer[swapJournal] // L7：atomic 读写，消除 SetJournalDir 与并发传输/恢复的数据竞争

	regMu sync.Mutex // Task 10：id → 在飞传输条目（取消用）
	reg   map[string]*regEntry

	inflightMu sync.Mutex // Task 11：同目标去重
	inflight   map[string]string

	resumeMu      sync.Mutex // Task 11：.part 路径 → 传输开始时的源指纹（内存态）
	resumeAnchors map[string]resumeAnchor

	partsMu    sync.Mutex           // Task 13：已知 .part（退出清理用）
	knownParts map[string][4]string // id → {host, user, local, remote}

	// Task 13（Task 6 重审 I3）：Connected 是**粘性连接意图**，不是「池里现在有没有会话」。
	// 成功 dial 置位；只有显式 Disconnect / CloseAll 清除。池的 idle 上限 LRU 逐出、
	// 会话被关、传输结束归还，都不能让 UI 翻回未连接。
	connMu    sync.Mutex
	connected map[string]bool

	// Task 13 修复轮 1（F2）：退出静默。transferMu 把 acquireInflight 的
	// 「检查 closing + transfersWG.Add」与 CloseAll 的「置 closing + 有界等待」串行化，
	// 保证不会在 Wait 开始之后再 Add（Go WaitGroup 规约）。closing 一旦置位即拒绝新的
	// 传输（应用正在退出）；transfersWG 计数在飞传输，CloseAll 先等它归零再做清理与恢复，
	// 绝不删一条仍在提交中的 .part。
	transferMu  sync.Mutex
	closing     bool
	transfersWG sync.WaitGroup

	// Task 13 修复轮 2（D1）：把「静默」从无界等待改成有界等待。
	// transferCtx 是后端级传输上下文：所有传输的取额度排队与扫描相都从它派生，
	// 生产期从不取消；CloseAll 在宽限期耗尽时取消它，从而真正中断一个卡住的传输
	//（排队的 select 与 scanTree/scanLocalTree 的 ctx 检查都监听它）。
	// transferCancel 只由 CloseAll 调用（幂等）；closeGrace 是等待在飞传输静默的上限，
	// 默认 shutdownGrace=5s（与项目其它退出等待一致），单测可调小以免每条用例真等 5 秒。
	transferCtx    context.Context
	transferCancel context.CancelFunc
	closeGrace     time.Duration
}

func NewGoBackend(sel TransportSelector, emit forward.EmitFunc) *GoBackend {
	// D1：后端级传输上下文。派生点必须在这里唯一创建 —— CloseAll 取消的是同一个 ctx，
	// 所有传输共享它，宽限期到点才能一次性中断全部在飞传输的排队与扫描。
	transferCtx, transferCancel := context.WithCancel(context.Background())
	g := &GoBackend{
		emit:           emit,
		sel:            sel,
		transferCtx:    transferCtx,
		transferCancel: transferCancel,
		closeGrace:     shutdownGrace,
		// Task 6 评审 M2：这些 map 到 Task 10/11/13 才被写入。构造时就初始化，
		// 后续 task 直接写字段（g.reg[id] = e 等）不会 panic: assignment to entry in nil map。
		reg:           map[string]*regEntry{},
		inflight:      map[string]string{},
		resumeAnchors: map[string]resumeAnchor{},
		knownParts:    map[string][4]string{},
		connected:     map[string]bool{},
	}
	// Task 13：池每真正建出一条会话就置 Connected 粘性 true（回调在池内，覆盖
	// AcquireList/AcquireTransfer/Probe 的全部返回点）。
	g.pool = NewPoolWithConnected(g.dial, g.markConnected)
	return g
}

// markConnected 记录一次成功握手（粘性连接意图）。由池在真正建出会话
// （有着落地的子进程，即不是测试替身）之后调用 —— AcquireList/AcquireTransfer/Probe 都走它。
// 修复轮 1（F1）起这里**不再**记录「最近握手凭据」：journal 条目自带 host/user，
// 恢复探测以条目为准，与本次进程握过谁无关。
func (g *GoBackend) markConnected(host, user string) {
	_ = user // 只用于回调签名；恢复不再依赖最近握手用户
	if host == "" {
		return
	}
	g.connMu.Lock()
	if g.connected == nil {
		g.connected = map[string]bool{}
	}
	g.connected[host] = true
	g.connMu.Unlock()
}

// clearConnected 只在显式 Disconnect / CloseAll 调用（连接意图的清除点）。
func (g *GoBackend) clearConnected(host string) {
	g.connMu.Lock()
	delete(g.connected, host)
	g.connMu.Unlock()
}

// sftpDialArgs 构造 ssh 的参数（纯函数，便于单测逐字钉顺序）。
// 非法 host（如以 - 开头的 alias）返回 nil：dial 在调用前还会显式校验并返回错误。
func sftpDialArgs(host, user string) []string {
	if validateHostAlias(host) != nil {
		return nil
	}
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "IdentitiesOnly=yes",
		"-o", "ConnectTimeout=10",
		"-o", "ServerAliveInterval=30",
		"-o", "ServerAliveCountMax=3",
	}
	if user != "" {
		args = append(args, "-o", "User="+user)
	}
	// Task 0 实测：-s 前置/后置在 Win32-OpenSSH 9.5p1 都可用；采用前置（不依赖 getopt 置换）。
	// 另注（Task 0 的 Session 0 现象）：本函数必须在交互桌面会话里运行 ——
	// Session 0 中 spawn 的 ssh.exe 会卡在 SFTP INIT 之后（裸 ssh 命令同样卡），属环境限制。
	args = append(args, "-s", host, "sftp")
	return args
}

// dial 起 ssh -s sftp，把 stdin/stdout 交给 NewClientPipe。
// stderr 由 osutil.StartPipes 后台 drain，错误上报读 PipedProcess.StderrText()。
func (g *GoBackend) dial(host, user string) (*Session, error) {
	if err := validateHostAlias(host); err != nil {
		return nil, err
	}
	pp, err := startSFTPPipes("ssh", sftpDialArgs(host, user)...)
	if err != nil {
		return nil, err
	}
	cl, err := newSFTPClientPipe(pp.Stdout, pp.Stdin)
	if err != nil {
		// 绝不直接读 Proc.Stderr：会与 primitive 的 drain goroutine 竞争；StderrText 是唯一来源。
		msg := pp.StderrText()
		_ = pp.Close()
		if strings.Contains(msg, "subsystem request failed") {
			return nil, fmt.Errorf("远端未启用 sftp 子系统（检查 sshd_config 的 Subsystem sftp）: %s", msg)
		}
		if msg == "" {
			// dial 失败时子进程可能尚未退出，StderrText 仍为空 —— 报通用错误，
			// 绝不阻塞等待 stderr（那会把失败变成挂起）。
			return nil, fmt.Errorf("建立 SFTP 会话失败: %v", err)
		}
		return nil, fmt.Errorf("建立 SFTP 会话失败: %v (%s)", err, msg)
	}
	return &Session{Host: host, User: user, Conn: cl, Proc: pp, state: sessBusy}, nil
}

// Capabilities 通过会话池真实建一次会话，探测远端 posix-rename 扩展。
func (g *GoBackend) Capabilities(host, user string) (bool, error) {
	if err := validateHostAlias(host); err != nil {
		return false, err
	}
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return false, err
	}
	if s.Conn == nil {
		g.pool.Release(s, false)
		return false, errors.New("会话没有 SFTP 连接")
	}
	_, ok := s.Conn.HasExtension(posixRenameExt)
	g.pool.Release(s, true)
	return ok, nil
}

// SetJournalDir 注入 backup-swap 崩溃恢复日志目录（app 装配时用 stateDir()）。
// dir=="" 表示不做崩溃恢复（journal=nil）：commitRemote 仍会 backup-swap + 回滚，
// 只是不落 journal。由 Ctrl.SetJournalDir 在 GoBackend 懒构造前后统一转发。
func (g *GoBackend) SetJournalDir(dir string) {
	g.journalMu.Lock()
	defer g.journalMu.Unlock()
	g.journalDir = dir
	if dir == "" {
		g.journal.Store(nil)
		return
	}
	g.journal.Store(newSwapJournal(dir))
}

// warnf 发一条 warn 级 SFTP 日志（SourceType=sftp, SourceID=host）。emit 为 nil（测试/
// 未接线）时静默，与 BatchBackend.logEvent 一致。commitRemote 用它上报「已提交但清理
// 失败」这类不改变成功结论、却必须可观测的异常（I3 修复轮 1）。
func (g *GoBackend) warnf(host, format string, args ...any) {
	if g.emit == nil {
		return
	}
	g.emit(forward.Event{
		SourceType: "sftp",
		SourceID:   host,
		TS:         time.Now().Format(time.RFC3339),
		Level:      "warn",
		Message:    fmt.Sprintf(format, args...),
	})
}

// —— Task 7-13 才实现的正文 ——

// itemFrom 是唯一构造 Item 的地方：ModTime 必须逐字保持 2006-01-02 15:04。
// watch/sync 用它做**字符串比较**（远端快照 vs 记录值），格式一变就会出现假冲突；
// 零值 mtime 输出空串，前端据此显示 "—"。Mode 必须填（UI 暂不使用，但字段不可空）。
func itemFrom(name string, size int64, isDir bool, mode os.FileMode, mtime time.Time) Item {
	mt := ""
	if !mtime.IsZero() {
		mt = mtime.Format("2006-01-02 15:04")
	}
	return Item{Name: name, Size: size, IsDir: isDir, Mode: mode.String(), ModTime: mt}
}

func (g *GoBackend) Home(host, user string) (string, error) {
	if err := validateHostAlias(host); err != nil {
		return "", err
	}
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return "", err
	}
	reusable := true
	defer func() { g.pool.Release(s, reusable) }()
	if s.Conn == nil {
		reusable = false
		return "", &TransferError{Op: "sftp pwd", Host: host, Err: errors.New("会话没有 SFTP 连接")}
	}
	wd, err := s.Conn.Getwd()
	if err != nil {
		reusable = false
		return "", err
	}
	return wd, nil
}

func (g *GoBackend) List(host, user, path string) ([]Item, error) {
	if err := validateHostAlias(host); err != nil {
		return nil, err
	}
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return nil, err
	}
	reusable := true
	defer func() { g.pool.Release(s, reusable) }()
	if s.Conn == nil {
		reusable = false
		return nil, &TransferError{Op: "sftp ls", Host: host, Path: path, Err: errors.New("会话没有 SFTP 连接")}
	}
	infos, err := s.Conn.ReadDirContext(context.Background(), path)
	if err != nil {
		// 会话级失败（含关会话导致的取消）：不归还给 idle 复用。
		reusable = false
		return nil, &TransferError{Op: "sftp ls", Host: host, Path: path, Err: err, RemoteMsg: s.Proc.StderrText()}
	}
	items := make([]Item, 0, len(infos))
	for _, fi := range infos {
		if fi.Name() == "." || fi.Name() == ".." {
			continue
		}
		items = append(items, itemFrom(fi.Name(), fi.Size(), fi.IsDir(), fi.Mode(), fi.ModTime()))
	}
	return items, nil
}

// ListMany：失败目录**缺席**于返回 map（绝不返回空切片）—— Search 与 sync 都依赖这条契约，
// 一旦把「列不出来」当成「空目录」，sync 的删除闸门会误删本地文件。
func (g *GoBackend) ListMany(host, user string, paths []string) (map[string][]Item, error) {
	if err := validateHostAlias(host); err != nil {
		return nil, err
	}
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return nil, err
	}
	reusable := true
	defer func() { g.pool.Release(s, reusable) }()
	if s.Conn == nil {
		reusable = false
		return nil, &TransferError{Op: "sftp ls", Host: host, Err: errors.New("会话没有 SFTP 连接")}
	}
	res := make(map[string][]Item, len(paths))
	for _, p := range paths {
		infos, err := s.Conn.ReadDirContext(context.Background(), p)
		if err != nil {
			// H5：底层传输/连接错误（非 *sftp.StatusError）立即判死会话并返回，
			// 不吞错 continue 归还死会话。
			if isTransportError(err) {
				reusable = false
				return nil, &TransferError{Op: "sftp ls", Host: host, Path: p, Err: err, RemoteMsg: s.Proc.StderrText()}
			}
			// 单文件路径：OPENDIR 对文件必败（ENOTDIR），但文件本身可能存在——
			// 单文件同步规则（alignFile）依赖 ListMany 返回文件自身的元信息。
			// 回退 Stat：成功且非目录 ⇒ 单条条目；Stat 也失败才保持「缺席 = 未知」。
			// 目录的 ReadDir 失败（如无权限）不走此分支：Stat 成功但 IsDir ⇒ 跳过，
			// 既有「缺席」语义逐字不变（2026-12-11 真机报告：单文件规则恒报缺失）。
			if fi, serr := s.Conn.Stat(p); serr == nil && !fi.IsDir() {
				res[p] = []Item{itemFrom(fi.Name(), fi.Size(), false, fi.Mode(), fi.ModTime())}
			} else if serr != nil && isTransportError(serr) {
				reusable = false
				return nil, &TransferError{Op: "sftp ls", Host: host, Path: p, Err: serr, RemoteMsg: s.Proc.StderrText()}
			}
			continue
		}
		items := make([]Item, 0, len(infos))
		for _, fi := range infos {
			if fi.Name() == "." || fi.Name() == ".." {
				continue
			}
			items = append(items, itemFrom(fi.Name(), fi.Size(), fi.IsDir(), fi.Mode(), fi.ModTime()))
		}
		res[p] = items
	}
	return res, nil
}

// isTransportError 判底层传输/连接错误（H5）：pkg/sftp 会把 *StatusError 归一化为
// os.ErrNotExist / os.ErrPermission 等标准错误，这些与 StatusError 本身都是远端对
// 单路径的正常拒绝（缺席语义）；其余错误（EOF、连接丢失、closed pipe 等）说明
// 会话已死，必须丢弃并上报，不得吞错归还死会话。
func isTransportError(err error) bool {
	if err == nil {
		return false
	}
	var se *sftp.StatusError
	if errors.As(err, &se) {
		return false
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) ||
		errors.Is(err, syscall.ENOTDIR) {
		return false
	}
	return true
}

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

func (g *GoBackend) Remove(host, user, path string) error {
	if err := validateHostAlias(host); err != nil {
		return err
	}
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return err
	}
	reusable := true
	defer func() { g.pool.Release(s, reusable) }()
	if s.Conn == nil {
		reusable = false
		return &TransferError{Op: "sftp rm", Host: host, Path: path, Err: errors.New("会话没有 SFTP 连接")}
	}
	if err := s.Conn.Remove(path); err != nil {
		reusable = false
		return &TransferError{Op: "sftp rm", Host: host, Path: path, Err: err, RemoteMsg: s.Proc.StderrText()}
	}
	return nil
}

// removeMaxDepth / removeMaxEntries 是递归删除的硬上限（修复轮 1 / F6）。
// 做成变量而不是常量：单测可以调小，确定性地验证「撞上限即整体失败、且未删除任何东西」。
var (
	removeMaxDepth   = 64
	removeMaxEntries = 100000
)

// RemoveRecursive 保留旧语义：拒绝根路径、目录不可读即整体失败（不静默漏删）。
// Walk 的错误一律上报 —— 部分删除绝不回滚，也绝不把「有目录没走到」当成成功。
//
// 修复轮 1：
//   - F5：条目类型用 Walker 自己的 Stat（Lstat 语义，与 Walk 的非跟随语义一致）。
//     原先用 Conn.Stat（跟随符号链接）会把「指向目录的符号链接」误判成目录，
//     RemoveDirectory(link) 报 ENOTDIR 让整次递归失败；顺带省掉每个条目一次往返。
//     目标自身也用 Lstat 区分（符号链接按普通文件 unlink）。
//   - F6：拒绝 "."/".." 等相对根；遍历有深度与条目数上限，且**在收集阶段**撞上限即
//     整体失败 —— 此时还没删任何东西，不会留下删一半的树。
func (g *GoBackend) RemoveRecursive(host, user, remotePath string) error {
	if err := validateHostAlias(host); err != nil {
		return err
	}
	// M5：与 BatchBackend 共享 .. 分量防护。
	clean, err := validateRemoveRecursiveTarget(remotePath)
	if err != nil {
		return err
	}
	remotePath = clean
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return err
	}
	reusable := true
	defer func() { g.pool.Release(s, reusable) }()
	if s.Conn == nil {
		reusable = false
		return &TransferError{Op: "sftp rm -r", Host: host, Path: remotePath, Err: errors.New("会话没有 SFTP 连接")}
	}
	// 两相：先把 Walk 完整走完（只收集，不在遍历中做任何远端写操作 —— 库的 Walk 在
	// 遍历期间并发发请求会让连接紊乱，实测报 "connection lost"），再自底向上删除。
	var files, dirs []string // dirs 按父→子收集，删除时倒序即子→父
	entries := 0
	w := s.Conn.Walk(remotePath)
	for w.Step() {
		if err := w.Err(); err != nil {
			reusable = false
			return &TransferError{Op: "sftp rm -r", Host: host, Path: remotePath, Err: err, RemoteMsg: s.Proc.StderrText()}
		}
		p := w.Path()
		if path.Clean(p) == clean {
			continue // 目标自身最后删
		}
		entries++
		if entries > removeMaxEntries {
			reusable = false
			return &TransferError{Op: "sftp rm -r", Host: host, Path: remotePath,
				Err: fmt.Errorf("递归删除条目数超过上限 %d，已中止（未删除任何文件）", removeMaxEntries)}
		}
		if depth := removeDepth(clean, p); depth > removeMaxDepth {
			reusable = false
			return &TransferError{Op: "sftp rm -r", Host: host, Path: remotePath,
				Err: fmt.Errorf("递归删除深度超过上限 %d，已中止（未删除任何文件）", removeMaxDepth)}
		}
		// F5：用 Walker 自己的 FileInfo（Lstat 语义）分类，绝不 Conn.Stat 跟随符号链接。
		if fi := w.Stat(); fi != nil && fi.IsDir() {
			dirs = append(dirs, p)
			continue
		}
		files = append(files, p)
	}
	for _, f := range files {
		if err := s.Conn.Remove(f); err != nil {
			reusable = false
			return &TransferError{Op: "sftp rm -r", Host: host, Path: f, Err: err, RemoteMsg: s.Proc.StderrText()}
		}
	}
	// dirs 是父→子收集的，倒序删除保证先删空子目录再删父目录。
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := s.Conn.RemoveDirectory(dirs[i]); err != nil {
			reusable = false
			return &TransferError{Op: "sftp rm -r", Host: host, Path: dirs[i], Err: err, RemoteMsg: s.Proc.StderrText()}
		}
	}
	// 目标自身（文件或目录）最后删：用 Lstat 区分（不跟随符号链接，符号链接按文件 unlink），
	// 保证失败时上报的是**正确操作**的错误（对文件报 RemoveDirectory 的失败会掩盖真因）。
	// Lstat 失败按文件处理，错误原样上报。
	if fi, serr := s.Conn.Lstat(remotePath); serr == nil && fi.IsDir() {
		if err := s.Conn.RemoveDirectory(remotePath); err != nil {
			reusable = false
			return &TransferError{Op: "sftp rm -r", Host: host, Path: remotePath, Err: err, RemoteMsg: s.Proc.StderrText()}
		}
	} else if err := s.Conn.Remove(remotePath); err != nil {
		reusable = false
		return &TransferError{Op: "sftp rm -r", Host: host, Path: remotePath, Err: err, RemoteMsg: s.Proc.StderrText()}
	}
	return nil
}

// removeDepth 返回 p 相对 root 的层级（root 的直接子项为 1）。
func removeDepth(root, p string) int {
	rel := strings.TrimPrefix(path.Clean(p), root)
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" {
		return 0
	}
	return strings.Count(rel, "/") + 1
}

func (g *GoBackend) Mkdir(host, user, path string) error {
	if err := validateHostAlias(host); err != nil {
		return err
	}
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return err
	}
	reusable := true
	defer func() { g.pool.Release(s, reusable) }()
	if s.Conn == nil {
		reusable = false
		return &TransferError{Op: "sftp mkdir", Host: host, Path: path, Err: errors.New("会话没有 SFTP 连接")}
	}
	if err := s.Conn.Mkdir(path); err != nil {
		reusable = false
		return &TransferError{Op: "sftp mkdir", Host: host, Path: path, Err: err, RemoteMsg: s.Proc.StderrText()}
	}
	return nil
}

// Rename 必须覆盖已存在目标（保持旧 sftp rename 语义）→ 用 PosixRename，扩展缺失时明确失败
// 而不是退化成一条会静默失败的普通 rename（那会让用户以为改名成功了）。
func (g *GoBackend) Rename(host, user, oldPath, newPath string) error {
	if err := validateHostAlias(host); err != nil {
		return err
	}
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return err
	}
	reusable := true
	defer func() { g.pool.Release(s, reusable) }()
	if s.Conn == nil {
		reusable = false
		return &TransferError{Op: "sftp rename", Host: host, Path: oldPath, Err: errors.New("会话没有 SFTP 连接")}
	}
	if _, ok := s.Conn.HasExtension(posixRenameExt); !ok {
		reusable = false
		return &TransferError{Op: "sftp rename", Host: host, Path: oldPath,
			Err: errors.New("远端不支持原子覆盖改名，请先删除目标")}
	}
	// 新 #9：预检源/目标类型（Lstat 不跟随符号链接）。若目标已存在且源/目标任一方是目录，
	// 明确拒绝覆盖（中文错误、绝不先删目标）；文件→文件保持 PosixRename 原子替换。
	oldInfo, oerr := s.Conn.Lstat(oldPath)
	if oerr != nil {
		return &TransferError{Op: "sftp rename", Host: host, Path: oldPath, Err: oerr, RemoteMsg: s.Proc.StderrText()}
	}
	newInfo, nerr := s.Conn.Lstat(newPath)
	switch {
	case nerr == nil:
		if oldInfo.IsDir() || newInfo.IsDir() {
			return &TransferError{Op: "sftp rename", Host: host, Path: newPath,
				Err: fmt.Errorf("拒绝覆盖已存在的目录：目标 %q 已存在，且源或目标为目录；请先删除目标", newPath)}
		}
	case os.IsNotExist(nerr):
		// 目标不存在：允许文件或目录改名（PosixRename 底层是 rename(2)）。
	default:
		return &TransferError{Op: "sftp rename", Host: host, Path: newPath, Err: nerr, RemoteMsg: s.Proc.StderrText()}
	}
	if err := s.Conn.PosixRename(oldPath, newPath); err != nil {
		reusable = false
		return &TransferError{Op: "sftp rename", Host: host, Path: oldPath, Err: err, RemoteMsg: s.Proc.StderrText()}
	}
	return nil
}

// Connect 对 GoBackend 而言就是「握手 + 探测」；建立长驻会话由池按需完成。
// 握手成功由池的 dial 包装置 Connected（粘性意图）。
func (g *GoBackend) Connect(host, user string) error {
	if err := validateHostAlias(host); err != nil {
		return err
	}
	_, err := g.Capabilities(host, user)
	return err
}

// Search 复用与 BatchBackend 相同的 BFS 主体，lister 传 GoBackend 自己的 ListMany。
func (g *GoBackend) Search(ctx context.Context, host, user, root, pattern string, maxDepth, limit int,
	onProgress func(scanned int)) (SearchOutcome, error) {
	if err := validateHostAlias(host); err != nil {
		return SearchOutcome{}, err
	}
	return searchBFS(ctx, g.ListMany, host, user, root, pattern, maxDepth, limit, onProgress)
}

// Connected 报告「本 host 是否处于已连接状态」——**粘性连接意图**（Task 6 重审 I3）：
// 一次成功握手（Connect/Capabilities/任何一次真实传输/列表）即置位；只有显式
// Disconnect 或 CloseAll 清除。刻意**不**看池内是否还有活会话：池的 idle 上限 LRU 逐出
// 或一条会话被关都会让「按池推导」的实现在连接仍可用时把 UI 翻回未连接。
// 从未连接过的 host 必须 false（绝不硬造 true）。
func (g *GoBackend) Connected(host string) bool {
	if validateHostAlias(host) != nil {
		return false
	}
	g.connMu.Lock()
	defer g.connMu.Unlock()
	return g.connected[host]
}

// Disconnect 关闭该 host 的空闲会话，并清除连接意图（用户显式断开）。
func (g *GoBackend) Disconnect(host string) error {
	if err := validateHostAlias(host); err != nil {
		return err
	}
	g.clearConnected(host)
	return g.pool.Disconnect(host)
}

// CloseAll 关闭全部会话并清除所有连接意图（应用退出）。顺序是硬约束（修复轮 1 / F2，
// 修复轮 2 / D1 给「静默」加了上界）：
//
//  1. **静默（有界）**：置 closing 拒绝新传输，并在 closeGrace（默认 shutdownGrace=5s）
//     内等待所有在飞传输结束（提交成功或失败都算结束）。绝不能先删 .part —— 在飞传输的
//     .part 仍要参与提交，先删会让一次正在进行的 rename(target→bak)/rename(part→target)
//     失败，留下 target 缺失、bak 残存的现场。
//  2. **宽限期耗尽 ⇒ 强停**（D1）：取消后端级 transferCtx（中断无界的取额度排队与扫描相），
//     再关闭全部会话（中断阻塞中的网络 IO）。强停前绝不清理：只要还有传输可能提交，
//     就绝不删它的 .part。**注意**：强停只能中断网络 IO，卡在不可中断本地写的传输仍可能
//     晚于 CloseAll 收尾（见下方 RecoverSwaps 段），不能把它当作「绝无在飞提交」的保证。
//  3. 清理已知 .part（M3 修订）：
//     - **正常路径**（静默成功、此刻没有在途 IO）：在关闭会话**之前**清理，优先复用 idle
//     会话，不重新拨号；清理完再 pool.CloseAll。
//     - **强停路径**：先 pool.CloseAll 关闭全部会话，再 CleanupParts —— 后者先尝试复用 idle，
//     没有可用会话时用 cleanupDialTimeout 短超时拨号（绝不对不可达主机 10s 级串行阻塞退出）。
//     此时在飞传输要么已结束、要么已被强停；登记表里剩下的 .part 属于已停止的传输
//     （强停路径下极少数卡死的传输是例外，见下）。
//  4. 关闭全部会话并清除连接意图。强停路径的第二次 pool.CloseAll 是**幂等加固**（B2 窄窗口）。
//     CleanupParts 现在不复用 AcquireList，且短超时/复用 idle 的会话都在清理结束时
//     Release(s, false) 关闭，不会把临时探测会话留在池里，也不会重新点亮 Connected。
//
// app.go 的 OnShutdown 在本方法返回后才调用 RecoverSwaps，但两条路径的保证强度不同
// （Task 13 重审 B1；app.go 的对应注释在 Task 14 已同步，两边必须一致）：
//   - **正常路径**（宽限期内全部传输结束）：此刻没有在飞提交，恢复探测绝不会与它竞争。
//   - **强停路径**（宽限期耗尽）：取消 ctx + 关会话只保证能中断阻塞中的**网络 IO**；
//     一个已经卡在不可中断本地写（例如本地磁盘 hang）的传输仍可能在 CloseAll 返回后
//     继续跑完并尝试提交。此时 RecoverSwaps 与该次提交存在真实竞态：恢复探测可能把
//     一次「target→bak 已成功、part→target 尚未」的在飞提交当成 W0 处理。
//     这是「有界退出 vs 绝不与在飞传输竞争」二选一时选前者的代价 —— 退出必须有确定上界，
//     因此接受这个低概率窗口。RecoverSwaps 的收敛规则（W0 只删「两端都不存在/都已回滚
//     干净」的条目，能回滚就回滚）**不是**为了消除该竞态，而是把误判的破坏面尽量压小。
//
// 旧顺序（有传输在飞时先删 .part，或不等静默就恢复）会留下 target 缺失、bak 残存、
// journal 条目被清的现场，这才是修复轮 2 / F2 要避免的问题。
//
// 为什么不能无界 Wait（D1 的 liveness 回归）：传输入口一律用「生产期从不取消」的
// g.transferCtx 取会话，而对端活着但卡死（或本地写挂起）时在飞 IO 永远不会返回；
// 无界 Wait 等于把退出押在 ssh 的 ServerAliveInterval×CountMax 上，最终仍可能永久挂起。
// 有界等待 + 取消 ctx + 关会话给出确定的上界，并在放弃时发 warn（绝不静默拖延退出）。
func (g *GoBackend) CloseAll() {
	grace := g.closeGrace
	if grace <= 0 {
		grace = shutdownGrace
	}
	g.transferMu.Lock()
	g.closing = true
	g.transferMu.Unlock()

	if !g.waitTransfers(grace) {
		// 宽限期耗尽：强停。顺序不可换 —— 先取消 ctx，任何「已过 closing 检查但尚未
		// 落进池快照」的排队/建会话都会自检 ctx 失败并自我清理；再关会话中断已经在
		// 阻塞 IO 的传输。
		g.transferCancel()
		g.pool.CloseAll()
		g.warnf("", "退出静默超过 %s，已强制取消在飞传输并关闭会话后继续退出", grace)
	}
	// 正常路径下此刻已无在飞传输：先 CleanupParts，可复用 idle 会话而不必重新拨号；
	// 强停路径下会话已关闭，CleanupParts 会走短超时拨号（有界，不阻塞退出）。
	g.CleanupParts()
	g.pool.CloseAll()
	g.connMu.Lock()
	g.connected = map[string]bool{}
	g.connMu.Unlock()
}

// waitTransfers 有界等待在飞传输归零：返回 true 表示已全部结束，false 表示 d 内未结束。
// Wait 必须在独立 goroutine 里跑 —— 强停后若仍有传输（例如本地写永久挂起）不肯结束，
// CloseAll 也不能再被它拖住（这正是 D1 要修的无界等待）。
func (g *GoBackend) waitTransfers(d time.Duration) bool {
	done := make(chan struct{})
	go func() {
		g.transfersWG.Wait()
		close(done)
	}()
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-t.C:
		return false
	}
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
		g.knownParts = map[string][4]string{}
	}
	g.knownParts[partKey(id, local+remote)] = [4]string{host, user, local, remote}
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
func (g *GoBackend) takeParts() [][4]string {
	g.partsMu.Lock()
	defer g.partsMu.Unlock()
	out := make([][4]string, 0, len(g.knownParts))
	for _, p := range g.knownParts {
		out = append(out, p)
	}
	g.knownParts = map[string][4]string{}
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
	type dialRes struct {
		s   *Session
		err error
	}
	ch := make(chan dialRes, 1)
	go func() {
		s, err := g.pool.dial(host, user)
		ch <- dialRes{s: s, err: err}
	}()
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case r := <-ch:
		if r.err != nil {
			return nil, r.err
		}
		if r.s == nil {
			return nil, errors.New("会话为空")
		}
		r.s.setState(sessBusy)
		return r.s, nil
	case <-t.C:
		// 无法取消进行中的 dial（底层 ssh 子进程无 ctx）；等它结束后立刻关闭，
		// 绝不留下孤儿会话/子进程，也不让它加入 pool.all 或点亮 Connected。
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
		host, user, local, remote := p[0], p[1], p[2], p[3]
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
	c := filepath.Clean(p)
	if c == "" {
		return true
	}
	return filepath.Dir(c) == c
}

// —— Task 13：journal 恢复决策表（Task 8 重审 D1）——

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
