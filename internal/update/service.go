package update

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// 状态常量（spec §7.1）。
const (
	StateIdle         = "idle"
	StateChecking     = "checking"
	StateUpToDate     = "up-to-date"
	StateAvailable    = "available"
	StateSkipped      = "skipped"
	StateRateLimited  = "rate-limited"
	StateCheckFailed  = "check-failed"
	StateNoAsset      = "no-asset"
	StateNoChecksum   = "no-checksum"
	StateDownloading  = "downloading"
	StateVerifyFailed = "verify-failed"
	StateIOFailed     = "io-failed"
	StateReady        = "ready"
	StateApplying     = "applying"
	StateDisabled     = "disabled"
	HintManualUpgrade = "manual-upgrade"
)

// ErrBusy 表示当前状态不允许该操作（并发守卫）。
var ErrBusy = errors.New("当前状态不允许该操作")

// ErrLocked 是取 ExeDir 排他锁失败时给用户的文案（spec §7.6）。
//
// 底层错误在 Unix 是 errno、在 Windows 可能是 ACCESS_DENIED 等英文文本，
// 一律不原样抛给用户（Task 7 评审 M-4）；原始错误只经 Options.Log 进诊断日志。
var ErrLocked = errors.New("另一个实例正在升级，请稍后重试")

// Settings 是服务需要的配置子集。
type Settings struct {
	Auto     bool
	Interval time.Duration
	Source   string
	Skipped  string
}

// Options 注入全部外部依赖（测试可零网络、零进程）。
type Options struct {
	Goos, Goarch, Version, ExePath string
	Doer                           Doer
	// Launch 分离启动升级脚本并返回脚本 PID（owner 交接记录需要按 PID 判活/清理）。
	Launch  func(goos, path string, args, env []string) (int, error)
	Acquire func(exeDir string) (func(), error)
	Emit    func(event string, payload any)
	Log     func(msg string) // 诊断日志（门卫原因 / X-RateLimit / 自动检查失败）→ 前端日志面板
	Config  func() Settings
	Save    func(Settings) error
	Now     func() time.Time
}

// UpdateInfo 是前后端唯一契约（JSON 字段见 spec §5.2）。
type UpdateInfo struct {
	Seq         int64  `json:"seq"`
	State       string `json:"state"`
	Current     string `json:"current"`
	Latest      string `json:"latest"`
	Notes       string `json:"notes"`
	PublishedAt string `json:"published_at"`
	Source      string `json:"source"`
	Progress    int    `json:"progress"`
	ReadyPath   string `json:"ready_path"`
	Skipped     bool   `json:"skipped"`
	Manual      bool   `json:"manual"`
	Hint        string `json:"hint"`
	Error       string `json:"error"`
	PendingLog  string `json:"pending_log"`
}

// Service 是更新状态机。
type Service struct {
	opts Options

	mu        sync.Mutex
	info      UpdateInfo
	rel       Release
	checksums map[string]string
	cancelDL  context.CancelFunc
	dlSeq     uint64
	pending   Plan
	gen       *loopGeneration
	baseCtx   context.Context
	stopped   bool
	// rateReset 是限流解除时刻（来自 X-RateLimit-Reset）；在该时刻前不自动重试（spec §7.2.3）。
	rateReset time.Time

	// checkSeq/checkCtx 标识当前占用 checking 状态的检查，用于代际切换或
	// 调用方取消时判断是否还能接管/收尾（避免 checking 卡死新代）。
	checkSeq int64
	checkCtx context.Context

	// 以下字段仅用于可注入钩子与测试，生产路径保持默认值。
	firstDelay     time.Duration
	tempBase       string
	beforeDownload func()
	discardHook    func()
}

// loopGeneration 是调度循环的一代：stopCh/ctx 成对创建与取消。
// Reconfigure/Shutdown 只取消旧代；loop 入口一次性捕获自己这一代，
// 不再每轮重读共享字段，避免「旧 loop 拿到新 stopCh」而永久泄漏。
type loopGeneration struct {
	ctx      context.Context
	cancel   context.CancelFunc
	stopCh   chan struct{}
	done     chan struct{}
	stopOnce sync.Once
	doneOnce sync.Once
}

func newLoopGeneration(parent context.Context) *loopGeneration {
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	return &loopGeneration{
		ctx:    ctx,
		cancel: cancel,
		stopCh: make(chan struct{}),
		done:   make(chan struct{}),
	}
}

func (g *loopGeneration) stop() {
	g.stopOnce.Do(func() {
		g.cancel()
		close(g.stopCh)
	})
}

func (g *loopGeneration) finish() {
	g.doneOnce.Do(func() { close(g.done) })
}

// New 构造服务；零值 App 场景下也不会 panic（Info 返回 disabled 快照）。
func New(o Options) *Service {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Acquire == nil {
		o.Acquire = Acquire
	}
	if o.Config == nil {
		o.Config = func() Settings { return Settings{} }
	}
	s := &Service{opts: o, firstDelay: 5 * time.Second}
	s.info = UpdateInfo{State: StateIdle, Current: o.Version, Source: DefaultSource}
	return s
}

// now 返回当前时间（可经 Options.Now 注入以测试 deadline）。
func (s *Service) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now()
	}
	return time.Now()
}

// Info 返回快照（含 seq，前端据此丢弃迟到载荷）。
func (s *Service) Info() UpdateInfo {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.info
}

// log 写一行诊断日志；Options.Log 为 nil 时必须安全（零依赖注入场景）。
func (s *Service) log(msg string) {
	if s.opts.Log != nil {
		s.opts.Log(msg)
	}
}

// setLocked 在持锁状态更新快照并发事件；调用方保证 s.mu 已加锁。
func (s *Service) setLocked(state, errMsg string) {
	s.info.Seq++
	s.info.State = state
	s.info.Error = errMsg
	// 成功转移（available/ready）一并清掉上一轮失败留下的 Hint/PendingLog：
	// 否则「安装目录不可写」提示会在用户修好权限、重新下载成功后仍然显示（最终评审顺手项③）。
	if state == StateAvailable || state == StateReady {
		s.info.Hint = ""
		s.info.PendingLog = ""
	}
	payload := s.info
	if s.opts.Emit != nil {
		go s.opts.Emit("update:state", payload)
	}
}

// resetCapture 包一层 Doer，记录最近一次响应的 X-RateLimit-Reset。
//
// source.go（Task 3 文件）的 Client.Latest 不暴露响应头，而限流退避需要它；
// 在不改 Task 3 文件、不改 Doer 接口的前提下，只能在 Do 外层捕获。
type resetCapture struct {
	inner Doer
	mu    sync.Mutex
	reset string
}

func (c *resetCapture) Do(r *http.Request) (*http.Response, error) {
	resp, err := c.inner.Do(r)
	if resp != nil {
		if v := strings.TrimSpace(resp.Header.Get("X-RateLimit-Reset")); v != "" {
			c.mu.Lock()
			c.reset = v
			c.mu.Unlock()
		}
	}
	return resp, err
}

// Reset 返回捕获到的 X-RateLimit-Reset（没有则为空串）。
func (c *resetCapture) Reset() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.reset
}

// resolveSource 按配置与合法性挑源（非法/非 loopback 的 http 源回退默认并记一行日志）。
func (s *Service) resolveSource() (string, string) {
	src := strings.TrimSpace(s.opts.Config().Source)
	if src == "" {
		return DefaultSource, ""
	}
	if !strings.HasPrefix(src, "https://") && !strings.HasPrefix(src, "http://") {
		return DefaultSource, "更新源非法，已回退默认源"
	}
	if strings.HasPrefix(src, "http://") {
		// fix round 1：必须对 Hostname() 做精确比较。用 strings.Contains 会被
		// http://127.0.0.1.evil.com / http://localhost.evil.com 绕过（spec §10.2）。
		u, err := url.Parse(src)
		if err != nil || !isLoopbackHost(u.Hostname()) {
			return DefaultSource, "非 loopback 的更新源必须使用 https，已回退默认源"
		}
	}
	return src, ""
}

// Check 执行一次检查；manual=false 时受门卫与轮询约束。
func (s *Service) Check(ctx context.Context, manual bool) (UpdateInfo, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Config/resolveSource 只读注入依赖（生产 Config 走独立的配置锁，不重入
	// s.mu），放在临界区外读取；守卫判断与置位则必须在同一临界区完成（I-1 同形）。
	cfg := s.opts.Config()
	src, warn := s.resolveSource()
	// 检查请求总超时 10s（spec §7.2.2）；创建在守卫之前，便于记录当前检查的 ctx。
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	if errors.Is(ctx.Err(), context.Canceled) {
		return s.Info(), nil
	}

	s.mu.Lock()
	switch s.info.State {
	case StateDownloading, StateReady, StateApplying:
		state := s.info.State
		s.mu.Unlock()
		return s.Info(), fmt.Errorf("%w: 当前状态 %s", ErrBusy, state)
	case StateChecking:
		// 上一轮检查可能已因代际切换/调用方取消而中止，但尚未完成收尾：
		// 允许接管，否则残留的 checking 会挡住新一代的自动检查。
		if s.checkCtx == nil || !errors.Is(s.checkCtx.Err(), context.Canceled) {
			s.mu.Unlock()
			return s.Info(), nil
		}
	}
	if !manual && (!cfg.Auto || !IsRelease(s.opts.Version)) {
		s.info.Manual = false
		s.setLocked(StateDisabled, "")
		s.mu.Unlock()
		s.log("未自动检查更新（非 release 构建或已关闭自动检查）")
		return s.Info(), nil
	}
	// 守卫与置位同一临界区：否则两个并发 Check 都会通过上面的状态检查、
	// 各发一次请求，旧响应还会覆盖新状态（F4）。
	s.info.Manual = manual
	s.info.Source = src
	if warn != "" {
		s.info.Error = warn
	}
	prevState, prevErr := s.info.State, s.info.Error
	s.setLocked(StateChecking, warn)
	mySeq := s.info.Seq
	s.checkSeq = mySeq
	s.checkCtx = ctx
	s.mu.Unlock()
	if warn != "" {
		// spec §6/§10.2：回退默认源也要写一行日志
		s.log(warn)
	}

	// X-RateLimit-Reset 只在响应头里；Doer 为 nil 时不包（让 Client 的 nil 检查照常生效）。
	doer := withSameOriginRedirects(s.opts.Doer, src)
	var rec *resetCapture
	if doer != nil {
		rec = &resetCapture{inner: doer}
		doer = rec
	}
	client := &Client{HTTP: doer, UserAgent: "sshore/" + s.opts.Version}
	rel, err := client.Latest(ctx, src)
	if err != nil {
		if errors.Is(ctx.Err(), context.Canceled) {
			// 取消（代际切换/Shutdown/调用方取消）不是检查失败：不写 check-failed、
			// 不写误导日志，并释放 checking 让新代可以继续。
			s.abortCanceledCheck(mySeq, prevState, prevErr)
			return s.Info(), nil
		}
		state, msg := StateCheckFailed, err.Error()
		if errors.Is(err, ErrRateLimited) {
			state = StateRateLimited
			reset := ""
			if rec != nil {
				reset = rec.Reset()
			}
			// 记录 reset 作为退避依据：在该时刻前不自动重试（裁定 7 / spec §7.2.3）
			s.setRateReset(reset)
			if reset == "" {
				reset = "未知"
			}
			// 限流必须留一行日志，并带上退避依据（spec §7.2.3）
			s.log("更新源限流（rate-limited），X-RateLimit-Reset=" + reset)
		} else {
			s.clearRateReset()
			// 自动检查失败/限流都只在日志面板留一行（spec §7.2.3、§9）
			s.log("检查更新失败：" + msg)
		}
		return s.commitCheck(mySeq, func() { s.setLocked(state, msg) })
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		s.abortCanceledCheck(mySeq, prevState, prevErr)
		return s.Info(), nil
	}
	// 拿到正常响应即清掉限流退避（否则旧的 reset 会永久挡住自动检查）。
	s.clearRateReset()

	// I-5 硬化：tag 必须是规范版本号（vX.Y.Z），否则它会经 PlanFor 拼进文件名，
	// 而 filepath.Join 会把 "a/../../x" 这类 tag 洗到 ExeDir 之外 —— 下载阶段
	// 无需用户点击就已经落盘（最终评审 I-5）。非规范 tag 一律 check-failed。
	if Class(rel.Tag) != KindClean {
		s.log("更新源返回的 tag 非规范，已拒绝：" + rel.Tag)
		return s.commitCheck(mySeq, func() {
			s.info.Latest = rel.Tag
			s.setLocked(StateCheckFailed, "更新源返回的版本号非规范")
		})
	}

	// up-to-date 口径与 ApplyAndRestart 对齐（F5）：describe 构建按其剥后缀的
	// semver 基线参与 Compare（Compare 内部已剥 -N-g<hash> 后缀）。否则
	// v0.7.0-5-gabc 遇到最新 tag v0.7.0 会判 available，下载成功后 Apply
	// 永远 verify-failed——推送一个永远装不上的“新版本”。
	// dev/未知版本不参与版本序比较（与 Apply 的 KindDev 分支一致），保持 available。
	if cur := Class(s.opts.Version); (cur == KindClean || cur == KindDescribe) && Compare(rel.Tag, s.opts.Version) <= 0 {
		return s.commitCheck(mySeq, func() {
			s.info.Latest = rel.Tag
			s.setLocked(StateUpToDate, "")
		})
	}

	if cfg.Skipped != "" && Base(rel.Tag) == Base(cfg.Skipped) {
		return s.commitCheck(mySeq, func() {
			s.info.Latest = rel.Tag
			s.info.Skipped = true
			s.info.Notes = rel.Notes
			s.setLocked(StateSkipped, "")
		})
	}

	archive, err := PickArchive(rel, s.opts.Goos, s.opts.Goarch)
	if err != nil {
		return s.commitCheck(mySeq, func() {
			s.info.Latest = rel.Tag
			s.setLocked(StateNoAsset, err.Error())
		})
	}
	csAsset, err := PickChecksums(rel)
	if err != nil {
		return s.commitCheck(mySeq, func() {
			s.info.Latest = rel.Tag
			s.setLocked(StateNoChecksum, err.Error())
		})
	}
	if !SameOrigin(src, archive.URL) || !SameOrigin(src, csAsset.URL) {
		return s.commitCheck(mySeq, func() {
			s.info.Latest = rel.Tag
			s.setLocked(StateCheckFailed, "下载地址不在受信主机集合内")
		})
	}

	return s.commitCheck(mySeq, func() {
		s.rel = rel
		s.info.Latest = rel.Tag
		s.info.Notes = rel.Notes
		s.info.PublishedAt = rel.PublishedAt
		s.info.Skipped = false
		s.setLocked(StateAvailable, "")
	})
}

// commitCheck 原子提交检查结果：仅当 mySeq 仍为当前检查代数时执行 fn。
func (s *Service) commitCheck(mySeq int64, fn func()) (UpdateInfo, error) {
	s.mu.Lock()
	if s.checkSeq != mySeq {
		s.mu.Unlock()
		return s.Info(), nil
	}
	fn()
	s.mu.Unlock()
	return s.Info(), nil
}

// abortCanceledCheck 收尾一次被取消的检查：仅当它还拥有 checking 时才恢复
// 进入检查前的状态；若新检查已接管（seq 不同）则静默返回，绝不覆盖新代状态。
func (s *Service) abortCanceledCheck(seq int64, prevState, prevErr string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.checkSeq != seq {
		return
	}
	s.checkSeq = 0
	s.checkCtx = nil
	if s.info.State != StateChecking {
		return
	}
	if prevState == "" || prevState == StateChecking {
		prevState = StateIdle
	}
	s.setLocked(prevState, prevErr)
}

// lastResult 读日志末行：返回 "ok"、"fail:<step>" 或 ""（无日志/空文件）。
func lastResult(logPath string) string {
	raw, err := os.ReadFile(logPath)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	if len(lines) == 0 {
		return ""
	}
	last := strings.TrimSpace(lines[len(lines)-1])
	if strings.HasPrefix(last, "RESULT=") {
		return strings.TrimPrefix(last, "RESULT=")
	}
	return ""
}

// Init 做残留自检并按配置调度（ctx 来自 startup）。
//
// 自检只读扫描；唯一允许的写操作是删除 RESULT=ok 的陈旧日志（spec §7.5）。
func (s *Service) Init(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	dir := filepath.Dir(s.opts.ExePath)
	if plan, ok := ResumePending(s.opts.ExePath, s.opts.Version); ok {
		ver, _ := ParsePendingName(filepath.Base(plan.Pending))
		s.mu.Lock()
		s.pending = plan
		s.info.ReadyPath = plan.Pending
		s.info.Latest = ver
		s.setLocked(StateReady, "")
		s.mu.Unlock()
	}
	logPath := filepath.Join(dir, "sshore-update.log")
	switch res := lastResult(logPath); {
	case res == "ok":
		_ = os.Remove(logPath)
	case strings.HasPrefix(res, "fail:"):
		msg := "上次升级未完成（" + res + "）"
		s.mu.Lock()
		s.info.PendingLog = logPath
		s.info.Error = msg
		// 自检失败日志也必须推进 seq 并发事件，否则前端挂载后只看到旧的
		// 快照/seq，诊断日志提示可能被迟到载荷覆盖或遗漏。
		s.info.Seq++
		payload := s.info
		s.mu.Unlock()
		if s.opts.Emit != nil {
			go s.opts.Emit("update:state", payload)
		}
	}
	s.mu.Lock()
	s.baseCtx = ctx
	if !s.stopped {
		s.startLoopLocked(ctx)
	}
	s.mu.Unlock()
}

// startLoopLocked 创建新一代并取消旧代；调用方必须持有 s.mu。
func (s *Service) startLoopLocked(parent context.Context) *loopGeneration {
	if parent == nil {
		parent = context.Background()
	}
	if s.gen != nil {
		s.gen.stop()
	}
	g := newLoopGeneration(parent)
	s.gen = g
	go s.loop(g)
	return g
}

// initialDelay 返回首轮自动检查前的等待时长（默认 5s，测试可注入）。
func (s *Service) initialDelay() time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.firstDelay
}

// waitGeneration 等待一段时间，期间响应本代取消。返回 false 表示已被取消。
func waitGeneration(g *loopGeneration, d time.Duration) bool {
	if d <= 0 {
		select {
		case <-g.stopCh:
			return false
		case <-g.ctx.Done():
			return false
		default:
			return true
		}
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-g.stopCh:
		return false
	case <-g.ctx.Done():
		return false
	}
}

// loop 负责首次延迟检查与后续轮询。每一代只在入口捕获属于自己的 g，
// 不再每轮重读共享 stopCh；reconfigure 期间旧代在任何等待/检查点都能退出。
func (s *Service) loop(g *loopGeneration) {
	defer g.finish()
	cfg := s.opts.Config()
	if !cfg.Auto || !IsRelease(s.opts.Version) {
		return
	}
	if !waitGeneration(g, s.initialDelay()) {
		return
	}
	if g.ctx.Err() != nil {
		return
	}
	s.autoCheck(g.ctx)
	if g.ctx.Err() != nil {
		return
	}
	if cfg.Interval <= 0 {
		return
	}
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			if g.ctx.Err() != nil {
				return
			}
			s.autoCheck(g.ctx)
			if g.ctx.Err() != nil {
				return
			}
		case <-g.stopCh:
			return
		case <-g.ctx.Done():
			return
		}
	}
}

// autoCheck 是调度路径上的检查：限流未解除前直接跳过，不做任何请求（spec §7.2.3）。
func (s *Service) autoCheck(ctx context.Context) {
	s.mu.Lock()
	until := s.rateReset
	s.mu.Unlock()
	if !until.IsZero() && s.opts.Now().Before(until) {
		s.log("更新源限流未解除，跳过本次自动检查（至 " + until.Format(time.RFC3339) + "）")
		return
	}
	_, _ = s.Check(ctx, false)
}

// setRateReset 记录限流解除时刻（X-RateLimit-Reset 是 Unix 秒；无法解析时不记录）。
func (s *Service) setRateReset(raw string) {
	sec, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || sec <= 0 {
		return
	}
	s.mu.Lock()
	s.rateReset = time.Unix(sec, 0)
	s.mu.Unlock()
}

// clearRateReset 在收到非限流响应后清掉退避时刻。
func (s *Service) clearRateReset() {
	s.mu.Lock()
	s.rateReset = time.Time{}
	s.mu.Unlock()
}

// Reconfigure 在设置保存后重建调度。
func (s *Service) Reconfigure() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	parent := s.baseCtx
	if parent == nil {
		parent = context.Background()
	}
	s.startLoopLocked(parent)
	s.mu.Unlock()
}

// Shutdown 停掉调度与在飞下载。
func (s *Service) Shutdown() {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return
	}
	s.stopped = true
	if s.cancelDL != nil {
		s.cancelDL()
	}
	if s.gen != nil {
		s.gen.stop()
	}
	s.mu.Unlock()
}

// SkipVersion 记录「跳过此版本」；只经 Save 写配置（避免前端全量回写把它清掉）。
func (s *Service) SkipVersion(v string) error {
	s.mu.Lock()
	switch s.info.State {
	case StateAvailable, StateSkipped:
	default:
		state := s.info.State
		s.mu.Unlock()
		return fmt.Errorf("%w: 当前状态 %s 不能跳过版本", ErrBusy, state)
	}
	s.mu.Unlock()
	cfg := s.opts.Config()
	cfg.Skipped = Base(v)
	if s.opts.Save != nil {
		if err := s.opts.Save(cfg); err != nil {
			return err
		}
	}
	s.mu.Lock()
	// 保存配置期间状态可能已被下载/应用推进：只有仍可跳过时才落 skipped，
	// 避免把 downloading/ready/applying 覆盖回 skipped。
	switch s.info.State {
	case StateAvailable, StateSkipped:
		s.info.Skipped = true
		s.setLocked(StateSkipped, "")
		s.mu.Unlock()
		return nil
	default:
		state := s.info.State
		s.mu.Unlock()
		return fmt.Errorf("%w: 当前状态 %s 不能跳过版本", ErrBusy, state)
	}
}

// ClearSkipped 清掉「跳过此版本」并立刻重查（spec §7.1/§12.1）。
//
// 这里不得预置 checking：Check 自身会置 checking 并落到终态；若先置 checking，
// Check 开头的 checking 守卫会直接短路返回，导致这次取消跳过既不发请求、
// 状态又永久停在 checking。
func (s *Service) ClearSkipped() error {
	s.mu.Lock()
	switch s.info.State {
	case StateApplying, StateDownloading, StateReady, StateChecking:
		state := s.info.State
		s.mu.Unlock()
		return fmt.Errorf("%w: 当前状态 %s 不能取消跳过", ErrBusy, state)
	}
	s.mu.Unlock()
	cfg := s.opts.Config()
	cfg.Skipped = ""
	if s.opts.Save != nil {
		if err := s.opts.Save(cfg); err != nil {
			return err
		}
	}
	s.mu.Lock()
	s.info.Skipped = false
	s.mu.Unlock()
	_, err := s.Check(context.Background(), true)
	return err
}
