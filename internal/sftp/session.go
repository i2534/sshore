package sftp

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"

	"sshore/internal/osutil"
)

// sessionState 是会话状态机的状态（spec D2）。
type sessionState int

const (
	sessIdle    sessionState = iota // 可被复用
	sessBusy                        // 被一个传输/列表操作独占
	sessClosing                     // 已发起关闭，等子进程退出
	sessDead                        // 已关闭
)

const (
	probeTimeout   = 5 * time.Second
	shutdownGrace  = 5 * time.Second
	maxIdlePerHost = 2
)

// Session 是一条 ssh -s sftp 长驻会话。
type Session struct {
	Host string
	User string
	Conn *sftp.Client
	Proc *osutil.PipedProcess

	state    sessionState
	last     time.Time
	transfer bool
	mu       sync.Mutex
}

// Closed 报告会话是否已进入 closing/dead（Release、Probe 据此判定能否复用）。
func (s *Session) Closed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == sessDead || s.state == sessClosing
}

// setState 是唯一写 state 的入口（技术审核 S7：Release/AcquireList 里裸写 state
// 与 Closed/close 构成数据竞争，-race 已复现）。
func (s *Session) setState(st sessionState) {
	s.mu.Lock()
	s.state = st
	s.last = time.Now()
	s.mu.Unlock()
}

// markTransfer 标记该会话占用了传输额度（技术审核 S8：列表会话 Release 不得归还
// 额度，否则并发 1 被突破）。
func (s *Session) markTransfer() {
	s.mu.Lock()
	s.transfer = true
	s.mu.Unlock()
}

// takeTransfer 是唯一的消费入口：返回旧值并清零，保证同一会话只归还一次额度。
// Task 4 评审 Critical C1：只读不清会让「传输会话停 idle → 被 AcquireList 复用 →
// 再按 list 语义 Release」二次归还 token，容量 1 的 queue 拦不住已在飞行的传输。
func (s *Session) takeTransfer() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	was := s.transfer
	s.transfer = false
	return was
}

// close 走有界退出流程：关 client → 关管道 → 有界等待 → 必要时 Kill。
// 任何 goroutine 都不得在持有 Pool.mu 时调用它（实现里总是在放锁之后调用）。
func (s *Session) close() {
	s.setState(sessClosing)
	if s.Conn != nil {
		_ = s.Conn.Close()
	}
	if s.Proc != nil {
		_ = s.Proc.Close()
		done := make(chan struct{})
		go func() {
			_ = s.Proc.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(shutdownGrace):
			_ = s.Proc.Kill()
		}
	}
	s.setState(sessDead)
}

// DialFunc 由 GoBackend 提供（起 ssh -s sftp + NewClientPipe）。
type DialFunc func(host, user string) (*Session, error)

// DialContextFunc is the context-aware variant of DialFunc.
type DialContextFunc func(ctx context.Context, host, user string) (*Session, error)

// Pool 是 (host,user) → 会话池。传输并发上限 1/host（FIFO 排队）；idle 上限 2/键（LRU）。
type Pool struct {
	mu         sync.Mutex
	dial       DialFunc
	dialCtx    DialContextFunc
	idle       map[string][]*Session
	hostQueues map[string]chan struct{} // 按 host 的传输并发额度（每 host 容量 1）
	all        map[*Session]struct{}

	// onConnected 在池真正建出一条会话后被调用（host,user）。GoBackend 用它把 Connected
	// 置为粘性 true 并记住最近握手凭据；为 nil 时 no-op（纯池测试不关心连接意图）。
	onConnected func(host, user string)
}

func NewPool(d DialFunc) *Pool {
	return NewPoolWithConnected(d, nil)
}

// NewPoolWithConnected 额外注入「成功建立会话」的回调（Task 13 的粘性 Connected）。
func NewPoolWithConnected(d DialFunc, onConnected func(host, user string)) *Pool {
	return &Pool{
		dial:        d,
		idle:        map[string][]*Session{},
		hostQueues:  map[string]chan struct{}{},
		all:         map[*Session]struct{}{},
		onConnected: onConnected,
	}
}

// SetDialContext installs a context-aware dialer on the pool.
func (p *Pool) SetDialContext(d DialContextFunc) {
	p.mu.Lock()
	p.dialCtx = d
	p.mu.Unlock()
}

func (p *Pool) dialWithCtx(ctx context.Context, host, user string) (*Session, error) {
	p.mu.Lock()
	d := p.dial
	dc := p.dialCtx
	p.mu.Unlock()
	if d != nil {
		return d(host, user)
	}
	return dc(ctx, host, user)
}

func (p *Pool) hostQueue(host string) chan struct{} {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.hostQueues == nil {
		p.hostQueues = map[string]chan struct{}{}
	}
	q, ok := p.hostQueues[host]
	if !ok {
		q = make(chan struct{}, 1)
		q <- struct{}{}
		p.hostQueues[host] = q
	}
	return q
}

func (p *Pool) queueLen(host string) int {
	return len(p.hostQueue(host))
}

func (p *Pool) popIdle(host, user string) *Session {
	key := host + "\x00" + user
	for {
		p.mu.Lock()
		lst := p.idle[key]
		if len(lst) == 0 {
			p.mu.Unlock()
			return nil
		}
		s := lst[len(lst)-1]
		p.idle[key] = lst[:len(lst)-1]
		if len(p.idle[key]) == 0 {
			delete(p.idle, key)
		}
		if s.Closed() {
			// 已关闭（典型成因：Cancel 在 Release 入 idle 之后才 close）：绝不交出。
			// close 有界等待子进程退出，必须在放锁之后调用（与 Cancel/Release 同一规约）。
			delete(p.all, s)
			p.mu.Unlock()
			s.close()
			continue
		}
		s.setState(sessBusy)
		p.mu.Unlock()
		return s
	}
}

func (p *Pool) track(s *Session) *Session {
	p.mu.Lock()
	p.all[s] = struct{}{}
	p.mu.Unlock()
	return s
}

// AcquireTransfer：每 host 传输并发上限 1，超出 FIFO 排队；不同 host 可并发；每个传输独占新建会话。
func (p *Pool) AcquireTransfer(ctx context.Context, host, user string) (*Session, error) {
	q := p.hostQueue(host)
	select {
	case <-q:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	s, err := p.dialWithCtx(ctx, host, user)
	if err != nil {
		q <- struct{}{}
		return nil, err
	}
	// 技术审核 S9：拿到额度后 ctx 可能已取消 —— 此时必须归还额度并关掉刚建的
	// 会话，否则 token 与会话双泄漏，后续传输永久阻塞。
	if cerr := ctx.Err(); cerr != nil {
		s.close()
		q <- struct{}{}
		return nil, cerr
	}
	s.markTransfer()
	s.setState(sessBusy)
	// Task 13：真建出会话 ⇒ 记录粘性连接意图。
	p.markSessionConnected(s)
	return p.track(s), nil
}

// markSessionConnected 在池**真正建出会话**之后通知宿主（GoBackend.Connected 的
// 粘性置位点）。放在池里而不是 dial 包装里：AcquireList/AcquireTransfer/Probe 都
// 经过这几个返回点，一处挂钩即全覆盖，且不依赖池的 dial 字段被谁替换过。
// 判据含 Conn/Proc 非 nil：只有真的起出子进程并握手成功的会话才算一次「连接」，
// 测试替身（纯内存 Session）不点亮 UI 的连接状态。
func (p *Pool) markSessionConnected(s *Session) {
	if s == nil || s.Conn == nil || s.Proc == nil || p.onConnected == nil {
		return
	}
	p.onConnected(s.Host, s.User)
}

// AcquireList：优先复用 idle；池空则新建；超出 idle 上限关最久未用者。
// 绝不排队、绝不因池满失败（spec D2）。
//
// I3（修复轮 1）：绝不交出 Closed 会话。Cancel 的「删注册表条目 → close」与 Release 的
// 「Closed 检查 → 入 idle」之间没有公共锁，竞态可能把一条已关闭会话留在 idle；出池时
// 必须跳过（从 all 剔除 + 幂等 close）并改新建，否则后续 Capabilities/Probe/List/ListMany
// 会拿到死会话、报与用户操作无关的伪失败。
// 注意：调用方一律传 context.Background()，不要传 nil（Probe 会对 ctx 做 WithTimeout）。
func (p *Pool) AcquireList(ctx context.Context, host, user string) (*Session, error) {
	if s := p.popIdle(host, user); s != nil {
		return s, nil
	}
	// List/Probe sessions are returned to pool.idle and outlive the caller's RPC ctx
	// (e.g. Probe's short timeout with defer cancel()). Binding that ctx to exec.CommandContext
	// would kill the healthy pooled ssh process right when Probe returns.
	s, err := p.dialWithCtx(context.Background(), host, user)
	if err != nil {
		return nil, err
	}
	s.setState(sessBusy)
	p.markSessionConnected(s)
	return p.track(s), nil
}

// AcquireRecover 为启动/退出恢复探测建一条会话：优先复用 idle，否则新建（M3）。
// 与 AcquireList 的关键区别：
//   - 不调用 markSessionConnected —— 启动恢复探测不能把主机误点亮成粘性 Connected；
//   - 新建的会话不加入 pool.all —— 探测结束由调用方 pool.Release(s,false) 关闭，
//     不会在退出/启动路径留下池内死会话（旧实现只 s.close() 导致死会话永久留在 all）。
//
// 复用的 idle 会话原本在 all 里，Release(s,false) 会负责从 all 移除并关闭。
func (p *Pool) AcquireRecover(host, user string) (*Session, error) {
	if s := p.popIdle(host, user); s != nil {
		return s, nil
	}
	s, err := p.dialWithCtx(context.Background(), host, user)
	if err != nil {
		return nil, err
	}
	if s == nil {
		return nil, errors.New("会话为空")
	}
	s.setState(sessBusy)
	return s, nil
}

// TakeIdle 从 idle 取出一个可用会话（不新建、不标记连接）。用于退出清理复用已有会话，
// 避免对不可达主机重新拨号；已关闭的 idle 顺手剔除并关闭。无可用会话返回 nil。
func (p *Pool) TakeIdle(host, user string) *Session {
	return p.popIdle(host, user)
}

// RemoveIdle 把 s 从 idle 列表里摘掉（若在）。I3(b)：Cancel 在关闭会话之前调用 ——
// 若竞态里 Release 已把它放回 idle，先撤出可复用队列，绝不留一条即将关闭的会话给
// 后续 AcquireList。只动 idle，不 close（close 由调用方在锁外执行）。
// 注意：RemoveIdle 之后再发生的 Release 追加仍有窗口，由 AcquireList 的 Closed 兜底
// （I3(a)）拦住 —— 两处缺一不可。
func (p *Pool) RemoveIdle(s *Session) {
	if s == nil {
		return
	}
	key := s.Host + "\x00" + s.User
	p.mu.Lock()
	lst := p.idle[key]
	for i, e := range lst {
		if e == s {
			p.idle[key] = append(lst[:i], lst[i+1:]...)
			break
		}
	}
	if len(p.idle[key]) == 0 {
		delete(p.idle, key)
	}
	p.mu.Unlock()
}

// Release：reusable=true 时把会话放回 idle（并按上限 LRU 关闭多余），否则直接关。
func (p *Pool) Release(s *Session, reusable bool) {
	if s == nil {
		return
	}
	// 只有传输会话才归还并发额度；列表会话从不占用额度（技术审核 S8）。
	// C1 修正：标记必须一次性消费（takeTransfer 清零），保证同一会话只归还一次。
	wasTransfer := s.takeTransfer()
	host := s.Host
	defer func() {
		if wasTransfer {
			p.refill(host)
		}
	}()
	if !reusable || s.Closed() {
		p.mu.Lock()
		delete(p.all, s)
		p.mu.Unlock()
		s.close()
		return
	}
	key := s.Host + "\x00" + s.User
	s.setState(sessIdle)
	p.mu.Lock()
	p.idle[key] = append(p.idle[key], s)
	var evict []*Session
	if len(p.idle[key]) > maxIdlePerHost {
		evict = append(evict, p.idle[key][0])
		p.idle[key] = p.idle[key][1:]
	}
	for e := range evict {
		delete(p.all, evict[e])
	}
	p.mu.Unlock()
	for _, e := range evict {
		e.close()
	}
}

// refill 归还一个指定 host 的传输并发额度（只由传输会话的 Release 触发；列表会话不占额度）。
func (p *Pool) refill(host string) {
	select {
	case p.hostQueue(host) <- struct{}{}:
	default:
	}
}

// Probe 用库唯一 ctx 感知的 ReadDirContext 探活；超时/取消即关掉并丢弃该会话。
//
// 预算缺陷修复（规格 §8.2 / 审核 BF5）：AcquireList（上面）**完全不用 ctx**，池里没有
// idle 会话时会真拨号，最长吃 ConnectTimeout=10s。拨号一旦慢于 probeTimeout，随后的
// ReadDirContext 面对**已过期**的 cctx 会立刻返回 ctx.Err() ⇒ 修复前会把一条刚建好的
// **健康**连接判失效、还会 Release(s,false) 关掉它，进而在前端触发「断开 + 重连」的
// 无辜 teardown（规格 R1）。修法：cctx 过期但会话确实建出来了（Conn != nil，即
// markSessionConnected 已跑）时，用**新预算**复核一次再判 —— 只有新预算也失败才判失效；
// 失败仍按既有语义 Release(s,false) 丢弃会话（绝不把死会话留在池里）。
//
// ⚠️ 未声明的副作用（规格 §8.2，调用方必读）：Probe 经 AcquireList → markSessionConnected
// 会把**粘性** connected[host] 置 true（gosftp.go 的 markConnected）。所以「探针答 false」
// 与「SftpConnected 答 true」会同时成立 —— 降级路径必须再调 SftpDisconnect 清连接意图，
// 否则未连接分支会读到粘性 true 又翻回「已连接」。Probe 不是纯只读操作。
func (p *Pool) Probe(ctx context.Context, host, user string) bool {
	cctx, cancel := context.WithTimeout(ctx, probeTimeout)
	defer cancel()
	// ctx 已取消/超时：不新建也不复用（不得在取消后动池）。
	if cctx.Err() != nil {
		return false
	}
	s, err := p.AcquireList(cctx, host, user)
	if err != nil {
		return false
	}
	// 测试替身/异常会话没有连接：确定性失败，绝不 panic；失败会话一律丢弃。
	if s.Conn == nil {
		p.Release(s, false)
		return false
	}
	// M6：AcquireList 返回后先判 cctx 是否已过期（拨号吃满预算），过期则直接用
	// 新预算做**唯一一次** ReadDirContext，不在超时后再重试一次造成双重超时。
	probeCtx := cctx
	if cctx.Err() != nil {
		// 拨号吃满预算但会话建出来了：用新预算复核（仍以调用方 ctx 为父）。
		var cancel context.CancelFunc
		probeCtx, cancel = context.WithTimeout(ctx, probeTimeout)
		defer cancel()
	}
	_, err = s.Conn.ReadDirContext(probeCtx, ".")
	p.Release(s, err == nil)
	return err == nil
}

// Disconnect 只关闭该 host 的空闲会话；进行中的传输不受影响。
func (p *Pool) Disconnect(host string) error {
	p.mu.Lock()
	var drop []*Session
	for key, lst := range p.idle {
		// 必须匹配完整的 host 分量：key 形如 host + "\x00" + user。
		// 用 key[:len(host)] == host 会把 "h1" 误伤到 "h10\x00u"（Task 4 自审 F1）。
		if strings.HasPrefix(key, host+"\x00") {
			drop = append(drop, lst...)
			delete(p.idle, key)
		}
	}
	for _, s := range drop {
		delete(p.all, s)
	}
	p.mu.Unlock()
	for _, s := range drop {
		s.close()
	}
	return nil
}

// Connected 报告 host 是否仍有已成功建立的会话（idle 或传输中，跨 user）。
// 会话是惰性建立的：池里没有该 host 的会话 ⇒ 从未建过（或已关/被逐出）⇒ false。
// 这是 GoBackend.Connected 的依据，避免对 UI 硬编码 false（Task 6 评审 I3）。
func (p *Pool) Connected(host string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for s := range p.all {
		if s.Host == host {
			return true
		}
	}
	return false
}

// CloseAll 关闭所有已知会话（含进行中的传输），供 OnShutdown 调用。
func (p *Pool) CloseAll() {
	p.mu.Lock()
	all := make([]*Session, 0, len(p.all))
	for s := range p.all {
		all = append(all, s)
	}
	p.all = map[*Session]struct{}{}
	p.idle = map[string][]*Session{}
	p.mu.Unlock()
	for _, s := range all {
		s.close()
	}
}
