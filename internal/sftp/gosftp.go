package sftp

import (
	"context"
	"errors"
	"fmt"
	"github.com/pkg/sftp"
	"io"
	"sshore/internal/event"
	"sshore/internal/osutil"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// 注入点（与 Task 7 的 ioCopy 同思路）：让 hermetic 单测能在不联网、不起真实 ssh 的
// 前提下断言 dial 构造的 ssh 参数与错误路径。生产路径一律走 osutil.StartPipes /
// sftp.NewClientPipe。
var (
	// startSFTPPipes is kept nil in production so dialContext uses startSFTPPipesContext;
	// tests may override it to intercept ssh invocation without context.
	startSFTPPipes        func(name string, args ...string) (*osutil.PipedProcess, error)
	startSFTPPipesContext = osutil.StartPipesContext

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
	emit event.EmitFunc
	sel  TransportSelector

	journalMu  sync.Mutex                  // L7：保护 journalDir 写与 journal 替换
	journalDir string                      // Task 8：journal 目录（app 用 stateDir() 注入）
	journal    atomic.Pointer[swapJournal] // L7：atomic 读写，消除 SetJournalDir 与并发传输/恢复的数据竞争

	regMu sync.Mutex // Task 10：id → 在飞传输条目（取消用）
	reg   map[string]*regEntry

	inflightMu sync.Mutex // Task 11：同目标去重
	inflight   map[string]string

	resumeMu      sync.Mutex // Task 11：.part 路径 → 传输开始时的源指纹（内存态）
	resumeAnchors map[string]resumeAnchor

	partsMu    sync.Mutex            // Task 13：已知 .part（退出清理用）
	knownParts map[string]partRecord // id+target → host/user/local/remote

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

func NewGoBackend(sel TransportSelector, emit event.EmitFunc) *GoBackend {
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
		knownParts:    map[string]partRecord{},
		connected:     map[string]bool{},
	}
	// Task 13：池每真正建出一条会话就置 Connected 粘性 true（回调在池内，覆盖
	// AcquireList/AcquireTransfer/Probe 的全部返回点）。
	g.pool = NewPoolWithConnected(nil, g.markConnected)
	g.pool.SetDialContext(g.dialContext)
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
	return g.dialContext(context.Background(), host, user)
}

func (g *GoBackend) dialContext(ctx context.Context, host, user string) (*Session, error) {
	if err := validateHostAlias(host); err != nil {
		return nil, err
	}
	var (
		pp  *osutil.PipedProcess
		err error
	)
	if startSFTPPipes != nil {
		pp, err = startSFTPPipes("ssh", sftpDialArgs(host, user)...)
	} else {
		pp, err = startSFTPPipesContext(ctx, "ssh", sftpDialArgs(host, user)...)
	}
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
	g.emit(event.Event{
		SourceType: "sftp",
		SourceID:   host,
		TS:         time.Now().Format(time.RFC3339),
		Level:      "warn",
		Message:    fmt.Sprintf(format, args...),
	})
}

// —— Task 7-13 才实现的正文 ——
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
