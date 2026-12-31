package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sshore/internal/fsutil"
	"strings"
	"time"
)

// StartDownload 在 available / verify-failed / io-failed 上启动下载（重试路径）。
func (s *Service) StartDownload(ctx context.Context) error {
	if ctx == nil {
		ctx = context.Background()
	}
	s.mu.Lock()
	switch s.info.State {
	case StateAvailable, StateVerifyFailed, StateIOFailed:
	case StateDownloading:
		s.mu.Unlock()
		return fmt.Errorf("%w: 已在下载", ErrBusy)
	default:
		state := s.info.State
		s.mu.Unlock()
		return fmt.Errorf("%w: 当前状态 %s", ErrBusy, state)
	}
	// M10：零值 rel（重启恢复/状态被外部置位但未检查）不得进入下载，
	// 否则 download() 里 PickArchive 会误报「本平台暂无可用包」。
	if s.rel.Tag == "" {
		s.mu.Unlock()
		return fmt.Errorf("%w: 尚未获取到可下载的发布信息，请先重新检查更新", ErrBusy)
	}
	// 守卫与置位必须在同一临界区完成：否则两个并发调用都会通过上面的状态检查，
	// 各自起一个 goroutine、用同一个 .part 互相 O_TRUNC（最终评审 I-1）。
	// 置为 downloading 后重活全部交给 goroutine，失败路径由 failIO/failVerify 收敛。
	s.info.Progress = 0
	// cancelDL 必须在持锁状态下创建并保存：否则 StartDownload 返回后用户立刻
	// Cancel/Shutdown 时 goroutine 还没跑到赋值点，取消会丢失（M8）。
	ctx, cancel := context.WithCancel(ctx)
	s.dlSeq++
	seq := s.dlSeq
	s.cancelDL = cancel
	s.setLocked(StateDownloading, "")
	s.mu.Unlock()
	go func() {
		defer cancel()
		s.download(ctx, seq)
	}()
	return nil
}

// download 执行下载 → 校验 → 解包 → sidecar → ready。
func (s *Service) download(ctx context.Context, seq uint64) {
	s.mu.Lock()
	rel := s.rel
	plan := PlanFor(s.opts.Goos, s.opts.ExePath, s.opts.Version, rel.Tag, 0, DefaultWait)
	src := strings.TrimSpace(s.info.Source)
	hook := s.beforeDownload
	tempBase := s.tempBase
	s.mu.Unlock()
	if hook != nil {
		hook()
	}
	defer func() {
		s.mu.Lock()
		if s.dlSeq == seq {
			s.cancelDL = nil
		}
		s.mu.Unlock()
	}()
	// 取消可能在 goroutine 启动前就已发生：StartDownload 已在持锁状态下创建并
	// 保存 cancelDL，因此立即 Cancel/Shutdown 能取消；这里直接回到可重试状态。
	if errors.Is(ctx.Err(), context.Canceled) {
		s.finishCanceledDownload()
		return
	}

	// 错误收敛必须在释放 s.mu 之后：failIO/failVerify 内部会再次加锁，持锁调用会自死锁。
	archiveAsset, err := PickArchive(rel, s.opts.Goos, s.opts.Goarch)
	if err != nil {
		_ = s.failIO(err, "")
		return
	}
	csAsset, err := PickChecksums(rel)
	if err != nil {
		_ = s.failVerify(err)
		return
	}

	// 可写性探测：在 ExeDir 建一个独占临时文件再删掉（spec §7.3.1）。
	probe, err := os.CreateTemp(plan.ExeDir, ".sshore-write-test-")
	if err != nil {
		_ = s.failIO(fmt.Errorf("安装目录不可写：%w", err), HintManualUpgrade)
		return
	}
	probePath := probe.Name()
	_ = probe.Close()
	_ = os.Remove(probePath)

	free, err := FreeSpace(plan.ExeDir)
	if err != nil {
		_ = s.failIO(err, "")
		return
	}
	// spec §7.3.2：可用空间需 ≥ 资产大小 + 64MiB。Asset.Size 取自上游 assets[].size；
	// 上游 size 缺失（Size == 0）时，该式自然退化为 64MiB 下限。
	need := archiveAsset.Size + 64<<20
	if free < need {
		_ = s.failIO(fmt.Errorf("磁盘可用空间不足：需要 %d 字节（资产 %d 字节 + 预留 64MiB），可用 %d 字节", need, archiveAsset.Size, free), "")
		return
	}

	if src == "" {
		src, _ = s.resolveSource()
	}
	doer := withSameOriginRedirects(s.opts.Doer, src)
	client := &Client{HTTP: doer, UserAgent: "sshore/" + s.opts.Version}
	// 私有临时目录：不再使用可预测的 /tmp/sshore-update-<pid>.part；目录 0700，
	// 归档由 Client.Download 以 O_EXCL 创建，避免符号链接与竞态替换。
	base := tempBase
	if base == "" {
		base = os.TempDir()
	}
	partDir, err := os.MkdirTemp(base, "sshore-update-")
	if err != nil {
		_ = s.failIO(err, "")
		return
	}
	defer os.RemoveAll(partDir)
	part := filepath.Join(partDir, "archive.part")
	err = client.Download(ctx, archiveAsset.URL, part, DownloadOpt{
		IdleTimeout:  45 * time.Second,
		Throttle:     200 * time.Millisecond,
		MaxRetries:   4,
		RetryBackoff: time.Second,
		Progress: func(done, total int64) {
			percent := -1
			if total > 0 {
				percent = int(done * 100 / total)
			}
			s.mu.Lock()
			s.info.Progress = percent
			s.mu.Unlock()
			if s.opts.Emit != nil {
				s.opts.Emit("update:progress", map[string]any{"done": done, "total": total, "percent": percent})
			}
		},
	})
	if err != nil {
		if errors.Is(err, context.Canceled) {
			// 用户取消：删半截文件、回 available（spec §7.3.6），不算失败
			s.finishCanceledDownload()
			return
		}
		_ = s.failIO(err, "")
		return
	}

	csBytes, err := fetchBytes(ctx, doer, csAsset.URL, 1<<20, client.UserAgent)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			s.finishCanceledDownload()
			return
		}
		_ = s.failIO(err, "")
		return
	}
	all, err := ParseChecksums(strings.NewReader(string(csBytes)))
	if err != nil {
		_ = s.failVerify(err)
		return
	}
	hash, ok := all[archiveAsset.Name]
	if !ok {
		_ = s.failVerify(fmt.Errorf("校验文件里没有 %s", archiveAsset.Name))
		return
	}
	if err := VerifyFile(part, hash); err != nil {
		_ = s.failVerify(err)
		return
	}
	if err := ExtractBinary(part, s.opts.Goos, plan.Pending); err != nil {
		_ = s.failIO(err, "")
		return
	}
	// ExtractBinary 成功后若后续步骤失败，只清理本次落盘的 pending（不碰旧文件）。
	cleanupPending := func() { _ = os.Remove(plan.Pending) }
	st, err := os.Stat(plan.Pending)
	if err != nil {
		cleanupPending()
		_ = s.failIO(err, "")
		return
	}
	plan.Size = st.Size()
	fileHash, err := FileSHA256(plan.Pending)
	if err != nil {
		cleanupPending()
		_ = s.failIO(err, "")
		return
	}
	line := fileHash + "  " + filepath.Base(plan.Pending) + "\n"
	if err := writeFileAtomic(plan.Sidecar, []byte(line), 0o600); err != nil {
		cleanupPending()
		_ = s.failIO(err, "")
		return
	}
	s.mu.Lock()
	s.pending = plan
	s.info.ReadyPath = plan.Pending
	s.info.Progress = 100
	s.setLocked(StateReady, "")
	s.mu.Unlock()
}

// finishCanceledDownload 收敛用户取消/关机取消的下载：清进度并回 available。
func (s *Service) finishCanceledDownload() {
	s.mu.Lock()
	s.info.Progress = 0
	s.setLocked(StateAvailable, "")
	s.mu.Unlock()
}

// fetchBytes 取小文件（校验文件），带大小上限与瞬断重试。
func fetchBytes(ctx context.Context, d Doer, rawURL string, limit int64, userAgent ...string) ([]byte, error) {
	if d == nil {
		return nil, errors.New("未配置 HTTP 客户端")
	}
	ua := ""
	if len(userAgent) > 0 {
		ua = userAgent[0]
	}
	const maxAttempts = 4 // 首次 + 3 次重试
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			if err := waitRetry(ctx, 500*time.Millisecond, attempt-1); err != nil {
				return nil, err
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
		if err != nil {
			return nil, err
		}
		if ua != "" {
			req.Header.Set("User-Agent", ua)
		}
		resp, err := d.Do(req)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, errRedirectBlocked) {
				return nil, err
			}
			lastErr = err
			continue
		}
		if resp.StatusCode != http.StatusOK {
			_ = resp.Body.Close()
			lastErr = fmt.Errorf("拉取 %s 失败：HTTP %d", rawURL, resp.StatusCode)
			if isRetryableHTTPStatus(resp.StatusCode) {
				continue
			}
			return nil, lastErr
		}
		// 多读 1 字节判断是否超限：旧实现 LimitReader 静默截断，超大校验文件会被
		// 当成截断内容解析，错误信息误导。
		data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
		_ = resp.Body.Close()
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if errors.Is(err, errRedirectBlocked) {
				return nil, err
			}
			lastErr = err
			continue
		}
		if int64(len(data)) > limit {
			return nil, fmt.Errorf("拉取 %s 失败：响应超过大小上限 %d 字节", rawURL, limit)
		}
		return data, nil
	}
	return nil, lastErr
}

// CancelDownload 取消在飞下载（幂等）。
func (s *Service) CancelDownload() bool {
	s.mu.Lock()
	cancel := s.cancelDL
	s.mu.Unlock()
	if cancel == nil {
		return false
	}
	cancel()
	return true
}

// DiscardPending 删除待安装文件与 sidecar。
//
// 只允许在持有/已落盘 pending 的终态（ready / verify-failed / io-failed）执行；
// 删除与状态转移在同一临界区完成：ApplyAndRestart/StartDownload 的守卫也走
// s.mu，因此不可能在删除半途切进 applying/downloading，也不会把进行中的状态
// 覆盖回 available（新发现 #1）。
func (s *Service) DiscardPending() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch s.info.State {
	case StateReady, StateVerifyFailed, StateIOFailed:
	default:
		return fmt.Errorf("%w: 当前状态 %s 不能丢弃待安装文件", ErrBusy, s.info.State)
	}
	if s.discardHook != nil {
		s.discardHook()
	}
	plan := s.pending
	if plan.Pending != "" {
		_ = os.Remove(plan.Pending)
		_ = os.Remove(plan.Sidecar)
	}
	s.pending = Plan{}
	s.info.ReadyPath = ""
	s.info.Progress = 0
	// available 必须以「手里有可下载的 Release」为前提（F6）：重启自检恢复的
	// ready 只填 Latest/ReadyPath，rel 是零值——丢弃后置 available 会让下一次
	// 下载拿零值 rel 报 ErrNoAsset「本平台暂无可用包」（误导文案的死胡同）。
	// rel 缺失时回 idle，前端 idle 态提供「立即检查更新」重新取回 Release。
	if s.info.Latest != "" && s.rel.Tag != "" {
		s.setLocked(StateAvailable, "")
	} else {
		s.setLocked(StateIdle, "")
	}
	return nil
}

// ApplyAndRestart 是唯一允许替换二进制的入口（必须显式调用）。
func (s *Service) ApplyAndRestart(ctx context.Context) error {
	s.mu.Lock()
	if s.info.State == StateApplying {
		s.mu.Unlock()
		return ErrBusy
	}
	if s.info.State != StateReady {
		state := s.info.State
		s.mu.Unlock()
		return fmt.Errorf("%w: 需 ready，当前 %s", ErrBusy, state)
	}
	// 守卫与置位必须在同一临界区完成：否则并发两次调用都会通过 state==ready 检查、
	// 各自启动一次替换脚本（最终评审 I-1）。失败路径由 failIO/failVerify 覆盖。
	plan := s.pending
	s.setLocked(StateApplying, "")
	s.mu.Unlock()

	// ① size 守卫：Size>0 时校验，Size==0（重启后由自检进入 ready）以磁盘为准
	st, err := os.Stat(plan.Pending)
	if err != nil {
		return s.failIO(fmt.Errorf("待安装文件不存在：%w", err), "")
	}
	if plan.Size > 0 && st.Size() != plan.Size {
		return s.failVerify(fmt.Errorf("待安装文件大小已变化：%d != %d", st.Size(), plan.Size))
	}
	plan.Size = st.Size()

	// ② sidecar 重算（补上「落盘后被替换」的窗口，spec §10.1）
	want, err := readSidecar(plan.Sidecar)
	if err != nil {
		return s.failVerify(fmt.Errorf("缺少或无法读取哈希 sidecar：%w", err))
	}
	if err := VerifyFile(plan.Pending, want); err != nil {
		return s.failVerify(err)
	}

	// ③ 与当前版本比较：绝不允许降级安装。
	// dev 构建（spec §2.8/§9）不与 release 做版本序比较（Compare 对 dev 恒返回 0，
	// 旧写法会让 dev 永远无法升级）：只要求目标版本是规范 tag；
	// dev 的备份名是 sshore.dev-<ts>，与 Clean 文件名不冲突，不会把备份误认成 pending。
	toVer, ok := ParsePendingName(filepath.Base(plan.Pending))
	if !ok {
		return s.failVerify(fmt.Errorf("待安装文件名 %q 无法解析出版本", filepath.Base(plan.Pending)))
	}
	if Class(s.opts.Version) == KindDev {
		if Class(toVer) != KindClean {
			return s.failVerify(fmt.Errorf("待安装版本 %q 不是规范版本号，拒绝安装", toVer))
		}
	} else if Compare(toVer, s.opts.Version) <= 0 {
		return s.failVerify(fmt.Errorf("待安装版本 %q 不高于当前版本 %q，拒绝安装", toVer, s.opts.Version))
	}

	// ④ 排他锁：底层错误（errno / ACCESS_DENIED 等英文文本）只进诊断日志，
	// 给用户的一律是 spec §7.6 的中文文案（Task 7 评审 M-4）。
	release, err := s.opts.Acquire(plan.ExeDir)
	if err != nil {
		s.log("取排他锁失败：" + err.Error())
		return s.failIO(ErrLocked, "")
	}
	// 成功路径不释放 OS 锁：锁由主进程退出时内核自动释放，配合 .sshore-update.owner
	// 的 handoff/script 记录覆盖「主进程已退出、脚本尚未完成」的窗口（H10）。
	// 失败路径必须清理本次启动的脚本、owner 记录并释放锁，否则会卡住下一次升级。
	launchedPID := 0
	started := false
	defer func() {
		if started {
			return
		}
		if launchedPID > 0 {
			if err := killPID(launchedPID); err != nil {
				s.log("清理升级脚本失败：" + err.Error())
			}
		}
		clearOwner(plan.ExeDir)
		release()
	}()

	// ⑤ 先写 handoff owner 记录，再写脚本并启动：任何时刻崩溃，新 Acquire 都能
	// 按 owner 记录（PID 存活 / deadline）判断交接是否仍在进行。
	if err := writeOwner(plan.ExeDir, ownerRecord{
		State:    ownerStateHandoff,
		PID:      os.Getpid(),
		Deadline: s.now().Add(plan.Wait + ownerGrace),
	}); err != nil {
		return s.failIO(fmt.Errorf("写入升级交接记录失败：%w", err), "")
	}
	body, err := ScriptBytes(s.opts.Goos)
	if err != nil {
		return s.failIO(err, "")
	}
	scriptPath := filepath.Join(plan.ExeDir, ScriptName(s.opts.Goos))
	mode := os.FileMode(0o755)
	if s.opts.Goos == "windows" {
		mode = 0o644
	}
	if err := writeFileAtomic(scriptPath, body, mode); err != nil {
		return s.failIO(err, "")
	}
	launch := s.opts.Launch
	if launch == nil {
		launch = StartDetached
	}
	pid := os.Getpid()
	var args, env []string
	if s.opts.Goos == "windows" {
		env = ScriptEnv(plan, pid)
	} else {
		args = ScriptArgs(plan, pid)
	}
	scriptPID, err := launch(s.opts.Goos, scriptPath, args, env)
	if err != nil {
		return s.failIO(err, "")
	}
	if scriptPID <= 0 {
		return s.failIO(errors.New("升级脚本未返回有效 PID"), "")
	}
	launchedPID = scriptPID
	// 启动后把 owner 推进到 script 状态：此后判活依据是脚本 PID；脚本完成/死亡
	// 后下一次 Acquire 会清理该记录并成功。
	if err := writeOwner(plan.ExeDir, ownerRecord{
		State:    ownerStateScript,
		PID:      scriptPID,
		Deadline: s.now().Add(plan.Wait + ownerGrace),
	}); err != nil {
		return s.failIO(fmt.Errorf("写入升级脚本交接记录失败：%w", err), "")
	}
	started = true
	// applying 已在守卫临界区置好（I-1）；脚本已分离启动，锁与 owner 有意保留。
	return nil
}

// failIO / failVerify 收敛错误状态（IO 与校验失败要区分，前者可重试）。
func (s *Service) failIO(err error, hint string) error {
	s.mu.Lock()
	s.info.Hint = hint
	s.setLocked(StateIOFailed, err.Error())
	s.mu.Unlock()
	return err
}

func (s *Service) failVerify(err error) error {
	s.mu.Lock()
	s.setLocked(StateVerifyFailed, err.Error())
	s.mu.Unlock()
	return err
}

// readSidecar 读单行 sidecar（<hash> 两个空格 <文件名>）。
func readSidecar(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	m, err := ParseChecksums(strings.NewReader(string(raw)))
	if err != nil {
		return "", err
	}
	for _, h := range m {
		return h, nil
	}
	return "", fmt.Errorf("sidecar 为空")
}

var errRedirectBlocked = errors.New("重定向被策略拒绝")

// withSameOriginRedirects 为 *http.Client 副本安装 CheckRedirect：重定向目标必须
// 仍满足 SameOrigin(source, target)，防止资产/校验文件被 302 到不受信主机（M8）。
// 非 *http.Client 的注入 Doer 原样返回（测试用 doerFunc 不走重定向）。
func withSameOriginRedirects(d Doer, source string) Doer {
	c, ok := d.(*http.Client)
	if !ok || c == nil {
		return d
	}
	cp := *c
	prev := c.CheckRedirect
	cp.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return fmt.Errorf("%w: 重定向次数过多", errRedirectBlocked)
		}
		if prev != nil {
			if err := prev(req, via); err != nil {
				return err
			}
		}
		if !SameOrigin(source, req.URL.String()) {
			return fmt.Errorf("%w: 重定向目标不在受信主机集合内：%s", errRedirectBlocked, req.URL.Host)
		}
		return nil
	}
	return &cp
}

// writeFileAtomic 以「同目录独占临时文件 + rename」原子写文件；失败只清理本次
// 临时文件，绝不留下半成品，也不写穿目标路径上的符号链接。
func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	return fsutil.WriteBytesAtomic(path, data, perm)
}
