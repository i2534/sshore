package sftp

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"

	"sshore/internal/event"
	"sshore/internal/localfs"
	"sshore/internal/osutil"
	"sshore/internal/sshconn"
)

// isWindows: Windows OpenSSH has no ControlMaster/-f support, so connection
// reuse (mux) is Linux/macOS only. Windows falls back to per-command connects.
var isWindows = runtime.GOOS == "windows"

type BatchBackend struct {
	runner osutil.Runner
	emit   event.EmitFunc
	active map[string]bool   // hosts marked connected (Windows per-command mode)
	users  map[string]string // host → 最近一次使用的 user（用于把 user 纳入 socket key）
	mu     sync.Mutex
}

func NewBatchBackend(r osutil.Runner, emit event.EmitFunc) *BatchBackend {
	return &BatchBackend{runner: r, emit: emit, active: map[string]bool{}, users: map[string]string{}}
}

// controlPathFor 委托给 sshconn（socket 路径的唯一来源）；user 纳入 key，
// 否则同 host 异 user 会共用 master，用错身份读写远端文件。
func (c *BatchBackend) controlPathFor(host, user string) string {
	return sshconn.ControlPath(host, user)
}

func (c *BatchBackend) rememberUser(host, user string) {
	c.mu.Lock()
	if c.users == nil {
		c.users = map[string]string{}
	}
	c.users[host] = user
	c.mu.Unlock()
}

// userFor 返回该 host 最近一次使用的 user；无记录时返回空串，即
// ControlPath(host, "")，与旧版 cm-<host>.sock 完全一致。
func (c *BatchBackend) userFor(host string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.users[host]
}

func (c *BatchBackend) run(host, user string, batch []byte) (osutil.Outcome, error) {
	if err := validateHostAlias(host); err != nil {
		return osutil.Outcome{}, err
	}
	c.rememberUser(host, user)
	dir, err := os.MkdirTemp("", "sshore-sftp")
	if err != nil {
		return osutil.Outcome{}, err
	}
	defer os.RemoveAll(dir)
	batchPath, err := c.writeBatch(dir, batch)
	if err != nil {
		return osutil.Outcome{}, err
	}
	cp := c.controlPathFor(host, user)
	args := []string{
		"-o", "BatchMode=yes",
		"-o", "IdentitiesOnly=yes",
		"-o", "ConnectTimeout=10",
		"-b", batchPath,
	}
	if !isWindows {
		// Linux/macOS reuse one SSH connection via ControlMaster.
		args = append(args,
			"-o", "ControlMaster=no",
			"-o", "ControlPersist=30",
			"-o", "ControlPath="+cp,
		)
	}
	if user != "" {
		args = append(args, "-o", "User="+user)
	}
	args = append(args, host)
	return c.runner("sftp", args...)
}

// CloseAll closes any lingering ControlMaster connections and removes sockets.
// socket 名形如 cm-<host>+<user>.sock，从文件名反解不出 host，因此改为遍历
// 内存中的 host→user 映射；随后仍清掉整个 control 目录。
func (c *BatchBackend) CloseAll() {
	// L5：Windows 无 ControlMaster，清理 active 后直接返回，不跑 ssh -O exit。
	// Unix：快照 users 后在锁外执行 disconnectLocked，避免持锁跑外部命令。
	c.mu.Lock()
	if isWindows {
		c.active = map[string]bool{}
		c.users = map[string]string{}
		c.mu.Unlock()
		return
	}
	type hu struct{ host, user string }
	var targets []hu
	for host, user := range c.users {
		targets = append(targets, hu{host, user})
	}
	c.users = map[string]string{}
	c.mu.Unlock()
	for _, t := range targets {
		_ = c.disconnectLocked(t.host, t.user)
	}
	_ = os.RemoveAll(sshconn.ControlDir())
}

// logEvent 记录一条 SFTP 操作日志(SourceType=sftp, SourceID=host),
// 供前端日志面板展示/按主机过滤。emit 为 nil(测试/未接线)时静默。
func (c *BatchBackend) logEvent(host, level, msg string) {
	if c.emit != nil {
		c.emit(event.Event{
			SourceType: "sftp",
			SourceID:   host,
			TS:         time.Now().Format(time.RFC3339),
			Level:      level,
			Message:    msg,
		})
	}
}

// Connect establishes a ControlMaster SSH connection for host so subsequent
// sftp ops reuse it. This is the explicit "connect" action.
// On Windows (no ControlMaster/-f) it instead verifies connectivity by
// running a throwaway sftp command, and marks the host as connected.
func (c *BatchBackend) Connect(host, user string) error {
	if err := validateHostAlias(host); err != nil {
		return err
	}
	c.logEvent(host, "info", "sftp connect "+host)
	if isWindows {
		// Per-command mode: prove connectivity with a quick `sftp ls .`.
		batch, err := c.buildBatch("ls", ".", "")
		if err != nil {
			return err
		}
		out, err := c.run(host, user, batch)
		if err != nil {
			return fmt.Errorf("sftp connect %s: %w (%s)", host, err, commandErr(out))
		}
		if out.ExitCode != 0 {
			return fmt.Errorf("sftp connect %s failed: %s", host, commandErr(out))
		}
		c.mu.Lock()
		c.active[host] = true
		c.mu.Unlock()
		c.logEvent(host, "info", "sftp connect "+host+" ok")
		return nil
	}

	c.rememberUser(host, user)
	cp := c.controlPathFor(host, user)
	args := []string{"-o", "BatchMode=yes", "-o", "IdentitiesOnly=yes", "-o", "ConnectTimeout=10", "-o", "ControlMaster=yes", "-o", "ControlPersist=30", "-o", "ControlPath=" + cp, "-N", "-f"}
	if user != "" {
		args = append(args, "-o", "User="+user)
	}
	args = append(args, host)
	out, err := c.runner("ssh", args...)
	if err != nil {
		return fmt.Errorf("sftp connect %s: %w (%s)", host, err, out.Stderr)
	}
	// Confirm the master socket exists (the -f ssh may fork and return before binding).
	for i := 0; i < 20; i++ {
		if _, statErr := os.Stat(cp); statErr == nil {
			c.logEvent(host, "info", "sftp connect "+host+" ok")
			return nil
		}
		time.Sleep(50 * time.Millisecond)
	}
	return fmt.Errorf("sftp connect %s: ControlPath not created", host)
}

// Disconnect closes the ControlMaster connection for host.
// On Windows it just clears the connected mark (per-command mode).
func (c *BatchBackend) Disconnect(host string) error {
	if err := validateHostAlias(host); err != nil {
		return err
	}
	c.logEvent(host, "info", "sftp disconnect "+host)
	c.mu.Lock()
	if isWindows {
		delete(c.active, host)
		c.mu.Unlock()
		return nil
	}
	user := c.users[host]
	c.mu.Unlock()
	return c.disconnectLocked(host, user)
}

// disconnectLocked 由调用方传入 user（map 读在锁内完成）；CloseAll 在锁外调用它，
// Disconnect 在持锁时调用 —— 本函数自身不访问 c.mu，可在锁内外安全调用。
func (c *BatchBackend) disconnectLocked(host, user string) error {
	cp := c.controlPathFor(host, user)
	out, err := c.runner("ssh", "-O", "exit", "-o", "ControlPath="+cp, "-o", "ConnectTimeout=10", host)
	if err != nil {
		return fmt.Errorf("sftp disconnect %s: %w (%s)", host, err, out.Stderr)
	}
	_ = os.Remove(cp)
	return nil
}

// Connected reports whether a ControlMaster connection exists for host.
// On Windows it reports the in-memory connected mark instead.
func (c *BatchBackend) Connected(host string) bool {
	if validateHostAlias(host) != nil {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if isWindows {
		return c.active[host]
	}
	cp := c.controlPathFor(host, c.users[host])
	_, err := os.Stat(cp)
	return err == nil
}

// quoteArg validates a path for batch use and wraps it in double quotes so the
// sftp batch parser treats it as a single argument. Control characters (e.g.
// \n) are rejected outright: a newline would split the batch into two commands,
// and sftp batch lines starting with `!` execute local shell commands.
func quoteArg(p string) (string, error) {
	for _, r := range p {
		if unicode.IsControl(r) {
			return "", fmt.Errorf("路径包含非法控制字符: %q", p)
		}
	}
	p = strings.ReplaceAll(p, "\\", "\\\\")
	p = strings.ReplaceAll(p, "\"", "\\\"")
	return "\"" + p + "\"", nil
}

// quoteRemoteArg 校验**远端**路径并转义。OpenSSH sftp 即使在双引号参数里仍会做远端
// glob 展开（* ? [），所以单文件操作（rm/get/put/ls/mkdir/rename 等）与 RemoveRecursive
// 一样统一拒绝通配符元字符，避免一次操作命中一批用户没选中的远端文件（M4）。
// 本地路径继续用 quoteArg：本地文件名里的 [ ] * 是合法字符，且 sftp 不对本地参数做 glob。
func quoteRemoteArg(p string) (string, error) {
	q, err := quoteArg(p)
	if err != nil {
		return "", err
	}
	if strings.ContainsAny(p, "*?[") {
		return "", fmt.Errorf("路径含通配符 %s，暂不支持（避免远端 glob 展开）", p)
	}
	return q, nil
}

func (c *BatchBackend) buildBatch(op, remote, local string) ([]byte, error) {
	switch op {
	case "ls":
		r, err := quoteRemoteArg(remote)
		if err != nil {
			return nil, err
		}
		// -a includes hidden entries (dotfiles); ParseLsLf filters out "."/"..".
		return []byte(fmt.Sprintf("ls -la %s\n", r)), nil
	case "get":
		r, err := quoteRemoteArg(remote)
		if err != nil {
			return nil, err
		}
		l, err := quoteArg(local)
		if err != nil {
			return nil, err
		}
		return []byte(fmt.Sprintf("get %s %s\n", r, l)), nil
	case "getr":
		// Recursive directory download; sftp creates the local target dir.
		r, err := quoteRemoteArg(remote)
		if err != nil {
			return nil, err
		}
		l, err := quoteArg(local)
		if err != nil {
			return nil, err
		}
		return []byte(fmt.Sprintf("get -r %s %s\n", r, l)), nil
	case "put":
		r, err := quoteRemoteArg(remote)
		if err != nil {
			return nil, err
		}
		l, err := quoteArg(local)
		if err != nil {
			return nil, err
		}
		return []byte(fmt.Sprintf("put %s %s\n", l, r)), nil
	case "putr":
		// 递归上传：**不能**用 OpenSSH 的 `put -r <local> <remoteDir>` —— 那条命令把
		// remoteDir 当父目录、再追加源目录名（多套一层，与 GetTree/前端 dst 的「最终路径」
		// 约定相反）。改为本地遍历源树、逐文件 put 到最终路径，见 buildPutTreeBatch。
		return c.buildPutTreeBatch(remote, local)
	case "rm":
		r, err := quoteRemoteArg(remote)
		if err != nil {
			return nil, err
		}
		return []byte(fmt.Sprintf("rm %s\n", r)), nil
	case "mkdir":
		r, err := quoteRemoteArg(remote)
		if err != nil {
			return nil, err
		}
		return []byte(fmt.Sprintf("mkdir %s\n", r)), nil
	case "rename":
		// rename 的两个参数都在远端：两端都要过 glob 拒绝。
		o, err := quoteRemoteArg(remote)
		if err != nil {
			return nil, err
		}
		n, err := quoteRemoteArg(local)
		if err != nil {
			return nil, err
		}
		return []byte(fmt.Sprintf("rename %s %s\n", o, n)), nil
	default:
		return nil, nil
	}
}

// buildPutTreeBatch 构造「递归上传到最终目录」的 `sftp -b` 脚本（契约见 PutRecursive）。
//
// 脚本形状：
//   - 先对目标目录的**全部祖先**自上而下逐级 `-mkdir`（OpenSSH 的 mkdir 是单级语义：
//     目标中间层缺失时只建叶子会失败，见 mkdirAncestors），再补源树里每一级子目录
//     （WalkDir 保证父先于子）；
//   - 再逐文件 `put <local> <remoteDir>/<相对源根路径>`。
//
// 两个刻意的选择：
//  1. `-mkdir` 带 `-` 前缀：`-b` 模式下未加前缀的命令失败会**中止整批**，而「目录已存在」
//     在合并语义下是必须容忍的正常情况（与 RemoveRecursive 的 -rm/-rmdir 同一手法）。
//     这也让逐级建祖先天然幂等：`-mkdir` 对已存在目录同样报 Failure，但被前缀抑制、EXIT=0。
//  2. `put` **不加**前缀：文件级失败必须中止整批并把 stderr 透出，绝不静默漏传。
//
// 本地路径用 filepath 家族（本机语义），远端路径一律用 path 家族（POSIX）——Windows
// 客户端的反斜杠绝不能进远端路径。
func (c *BatchBackend) buildPutTreeBatch(remoteDir, local string) ([]byte, error) {
	batch, _, err := c.buildPutTreePlan(remoteDir, local)
	return batch, err
}

// buildPutTreePlan 同时返回批处理脚本与本次需要建出的远端目录清单（供上传后校验，
// 防止只有 `-mkdir` 的空目录树因前缀抑制失败而假成功）。
func (c *BatchBackend) buildPutTreePlan(remoteDir, local string) ([]byte, []string, error) {
	lines, dirs, err := putTreeBatchLines(remoteDir, local)
	if err != nil {
		return nil, nil, err
	}
	return []byte(strings.Join(lines, "\n") + "\n"), dirs, nil
}

// mkdirAncestors 返回远端目录 p **自上而下**的全部层级（含 p 自身），用于逐级幂等 `-mkdir`。
//
// 为什么需要它（2026-10-10 复核轮 2 / Minor-2）：GoBackend 用 MkdirAll 自己补缺失祖先，
// 而 OpenSSH sftp 的 mkdir 是**单级**语义 —— 真机实测（一次性 sshd；本机
// OpenSSH_8.9p1 的 sftp 客户端，脚本见报告「第二轮」小节）：
// `-mkdir <深路径>` 在父目录缺失时报 "No such file or directory" 且**什么也不建**；带 `-`
// 前缀时该失败被抑制（EXIT=0），于是后续 put 落到不存在的父目录 ⇒ 整批 EXIT=1。
// 逐级 `-mkdir` 与 MkdirAll 等价；`-mkdir` 对已存在目录报 Failure 但同样被抑制，故幂等。
//
// 绝对路径到根为止（不返回 "/"：它一定存在，建它只会多一条无意义的 Failure 行）；
// 相对路径到第一级为止（不返回 "."）。p 为 "." / "" / "/" 时返回 nil。
func mkdirAncestors(p string) []string {
	if p == "" || p == "." || p == "/" {
		return nil
	}
	var rev []string
	for cur := p; ; {
		rev = append(rev, cur)
		parent := path.Dir(cur)
		if parent == cur || parent == "/" || parent == "." {
			break
		}
		cur = parent
	}
	out := make([]string, 0, len(rev))
	for i := len(rev) - 1; i >= 0; i-- {
		out = append(out, rev[i])
	}
	return out
}

// putTreeBatchLines 遍历本地源树，产出批处理行（目录行在前、文件行在后）与远端目录清单。
//
// 不套用 GoBackend 的 D16 枚举阈值（scanLocalTree）：batch 后端没有进度通道，静默截断
// 一次上传是数据丢失而调用方无从察觉 —— 宁可慢，不可少传。内部临时文件/目录（本地 .part）
// 照旧不进清单（D18；命中内部临时目录时 return fs.SkipDir 整棵跳过），源根软链/junction 先
// 解析成真实目录；目录软链/junction 不递归（PutTree 不跟随）。远端路径统一过 quoteRemoteArg
// 拒绝 glob 元字符。
func putTreeBatchLines(remoteDir, local string) (lines []string, dirs []string, err error) {
	root := local
	// 常规路径沿用 filepath.EvalSymlinks（与既有行为/测试一致）；Windows junction 不是
	// ModeSymlink、EvalSymlinks 不解析，因此根是链接类（或 Eval 失败）时改用 ResolveRealPath。
	if resolved, rerr := filepath.EvalSymlinks(root); rerr == nil {
		root = resolved
	}
	if link, lerr := localfs.IsLinkLike(local); lerr == nil && link {
		if resolved, rerr := localfs.ResolveRealPath(root); rerr == nil {
			root = resolved
		}
	}
	st, err := os.Stat(root)
	if err != nil {
		return nil, nil, err
	}
	if !st.IsDir() {
		return nil, nil, errors.New("递归上传的本地源必须是目录: " + local)
	}
	remoteRoot := path.Clean(remoteDir)
	mkdirLine := func(remote string) (string, error) {
		r, qerr := quoteRemoteArg(remote)
		if qerr != nil {
			return "", qerr
		}
		return "-mkdir " + r, nil
	}
	dirLines := make([]string, 0, 8)
	fileLines := make([]string, 0, 8)
	// 目标目录的祖先自上而下逐级建（幂等，见 mkdirAncestors）。
	for _, ancestor := range mkdirAncestors(remoteRoot) {
		line, aerr := mkdirLine(ancestor)
		if aerr != nil {
			return nil, nil, aerr
		}
		dirLines = append(dirLines, line)
		dirs = append(dirs, ancestor)
	}
	// 注：remoteRoot 为 "." 时 mkdirAncestors 返回 nil（当前目录一定存在），下面的
	// 子目录行与文件行照旧 —— 不需要任何特殊分支。

	werr := filepath.WalkDir(root, func(p string, d fs.DirEntry, werr error) error {
		if werr != nil {
			return werr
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
			// 目录链接（软链 / Windows junction）：不递归，也不作为远端目录创建。
			if d.IsDir() {
				return fs.SkipDir
			}
			if IsInternalTemp(base) {
				return nil
			}
			sst, serr := os.Stat(p)
			if serr != nil {
				return serr
			}
			if sst.IsDir() || !sst.Mode().IsRegular() {
				return nil
			}
			info = sst
		} else if d.IsDir() {
			if IsInternalTemp(base) {
				// M4：内部临时目录必须整棵跳过，绝不递归进入。
				return fs.SkipDir
			}
			remote := path.Join(remoteRoot, filepath.ToSlash(rel))
			line, lerr := mkdirLine(remote)
			if lerr != nil {
				return lerr
			}
			dirLines = append(dirLines, line)
			dirs = append(dirs, remote)
			return nil
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		if IsInternalTemp(base) {
			return nil
		}
		lq, lerr := quoteArg(p)
		if lerr != nil {
			return lerr
		}
		rq, rerr := quoteRemoteArg(path.Join(remoteRoot, filepath.ToSlash(rel)))
		if rerr != nil {
			return rerr
		}
		fileLines = append(fileLines, "put "+lq+" "+rq)
		return nil
	})
	if werr != nil {
		return nil, nil, werr
	}
	// 目录行必须在文件行之前：sftp 的 put **不建父目录**，父目录不存在则整批在第一个
	// 文件上失败。空目录因此也能被建出（与 GoBackend.PutTree / sftp get -r 一致）。
	return append(dirLines, fileLines...), dirs, nil
}

func (c *BatchBackend) writeBatch(dir string, content []byte) (string, error) {
	f, err := os.CreateTemp(dir, "sshore-sftp-*.bat")
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := f.Chmod(0600); err != nil {
		return "", err
	}
	if _, err := f.Write(content); err != nil {
		return "", err
	}
	return f.Name(), nil
}

func (c *BatchBackend) List(host, user, path string) ([]Item, error) {
	c.logEvent(host, "info", "sftp ls "+path)
	batch, err := c.buildBatch("ls", path, "")
	if err != nil {
		c.logEvent(host, "error", "sftp ls failed: "+err.Error())
		return nil, err
	}
	out, err := c.run(host, user, batch)
	if err != nil {
		c.logEvent(host, "error", "sftp ls failed: "+commandErr(out))
		return nil, fmt.Errorf("sftp ls %s: %w (%s)", host, err, commandErr(out))
	}
	if out.ExitCode != 0 {
		c.logEvent(host, "error", "sftp ls failed: "+commandErr(out))
		return nil, fmt.Errorf("sftp ls failed: %s", commandErr(out))
	}
	items, err := ParseLsLf(out.Stdout)
	if err != nil {
		c.logEvent(host, "error", "sftp ls parse failed: "+err.Error())
		return nil, err
	}
	c.logEvent(host, "info", fmt.Sprintf("sftp ls done (%d items)", len(items)))
	return items, nil
}

// ListMany 在一个 sftp 批处理里列出多个远端目录，返回 path -> items。
// 返回的 map 中缺失某个 key 表示"该目录未知"，绝不表示"空目录"——调用方必须凭
// 缺失的 key 判断完整性，否则会把"列不出来"当成"目录为空"而误删本地文件。
func (c *BatchBackend) ListMany(host, user string, paths []string) (map[string][]Item, error) {
	if len(paths) == 0 {
		return map[string][]Item{}, nil
	}
	c.logEvent(host, "info", fmt.Sprintf("sftp ls many (%d dirs)", len(paths)))
	var sb strings.Builder
	for _, p := range paths {
		q, err := quoteRemoteArg(p)
		if err != nil {
			c.logEvent(host, "error", "sftp ls many failed: "+err.Error())
			return nil, fmt.Errorf("ListMany: %w", err)
		}
		// 前缀 '-' 抑制逐命令中止：man sftp 明确 ls 失败会中止整批，
		// 任一个子目录不可读就会让后面所有目录永远列不出来。
		sb.WriteString("-ls -la " + q + "\n")
	}
	out, err := c.run(host, user, []byte(sb.String()))
	if err != nil {
		c.logEvent(host, "error", "sftp ls many failed: "+commandErr(out))
		return nil, fmt.Errorf("sftp ListMany %s: %w (%s)", host, err, commandErr(out))
	}
	if out.ExitCode != 0 {
		c.logEvent(host, "error", "sftp ls many failed: "+commandErr(out))
		return nil, fmt.Errorf("sftp ListMany failed: %s", commandErr(out))
	}
	// stderr 一并传入：Windows OpenSSH 的成功列表不含 "." / ".."，
	// 空块只有靠该路径的 stderr 失败原文才能与"空目录"区分开。
	res := parseListMany(out.Stdout, out.Stderr, paths)
	// stderr 是客户端错误行的真实来源(实测 OpenSSH sftp)。stdout 里失败目录只剩回显行,
	// 空块不变量已把它判为未知;这里再按请求路径反查 stderr:既兜底,
	// 又把"为什么列不出来"的远端原文写进日志。
	for _, p := range paths {
		if msg := stderrListFailure(out.Stderr, p); msg != "" {
			delete(res, p)
			c.logEvent(host, "error", "sftp ls "+p+" failed: "+msg)
		}
	}
	c.logEvent(host, "info", fmt.Sprintf("sftp ls many done (%d/%d dirs)", len(res), len(paths)))
	return res, nil
}

// Home returns the remote user's home directory by running `pwd`. The output
// is the sftp prompt line followed by the absolute home path, which we extract.
func (c *BatchBackend) Home(host, user string) (string, error) {
	c.logEvent(host, "info", "sftp pwd")
	out, err := c.run(host, user, []byte("pwd\n"))
	if err != nil {
		c.logEvent(host, "error", "sftp pwd failed: "+commandErr(out))
		return "", fmt.Errorf("sftp pwd %s: %w (%s)", host, err, commandErr(out))
	}
	if out.ExitCode != 0 {
		c.logEvent(host, "error", "sftp pwd failed: "+commandErr(out))
		return "", fmt.Errorf("sftp pwd failed: %s", commandErr(out))
	}
	// pwd output: "sftp> pwd\nRemote working directory: <abs>\n" (or bare "<abs>")
	for _, line := range strings.Split(out.Stdout, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "Remote working directory: ") {
			p := strings.TrimSpace(strings.TrimPrefix(line, "Remote working directory: "))
			if p != "" {
				return p, nil
			}
		}
		if strings.HasPrefix(line, "/") && !strings.HasPrefix(line, "sftp>") {
			return line, nil
		}
	}
	return "", fmt.Errorf("sftp pwd: no absolute path in output %q", out.Stdout)
}

// commandErr returns stderr (or stdout) trimmed, preferring stderr, so the
// original sftp/ssh message (e.g. "Host key verification failed", "Permission
// denied") is surfaced to the user instead of a bare exit code.
func commandErr(out osutil.Outcome) string {
	s := out.Stderr
	if s == "" {
		s = out.Stdout
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return fmt.Sprintf("exit %d", out.ExitCode)
	}
	return s
}

// humanSize 将字节数格式化为可读大小(B/KB/MB/GB,保留 1 位小数)。
func humanSize(n int64) string {
	if n < 1024 {
		return fmt.Sprintf("%d B", n)
	}
	v := float64(n)
	for _, u := range []string{"KB", "MB", "GB", "TB"} {
		v /= 1024
		if v < 1024 {
			return fmt.Sprintf("%.1f %s", v, u)
		}
	}
	return fmt.Sprintf("%.1f PB", v/1024)
}

// remoteSize 通过一次 `sftp ls -la <file>` 查询远端单文件大小;
// 路径不存在/是目录/查询失败时返回错误(日志降级为不带大小,不阻塞传输)。
func (c *BatchBackend) remoteSize(host, user, path string) (int64, error) {
	batch, err := c.buildBatch("ls", path, "")
	if err != nil {
		return -1, err
	}
	out, err := c.run(host, user, batch)
	if err != nil {
		return -1, err
	}
	if out.ExitCode != 0 {
		return -1, fmt.Errorf("ls exit %d", out.ExitCode)
	}
	items, err := ParseLsLf(out.Stdout)
	if err != nil || len(items) != 1 || items[0].IsDir {
		return -1, fmt.Errorf("not a regular file")
	}
	return items[0].Size, nil
}

func (c *BatchBackend) Get(host, user, remote, local string) error {
	msg := "sftp get " + remote + " → " + local
	if size, err := c.remoteSize(host, user, remote); err == nil {
		msg += fmt.Sprintf(" (%s)", humanSize(size))
	}
	c.logEvent(host, "info", msg)
	batch, err := c.buildBatch("get", remote, local)
	if err != nil {
		c.logEvent(host, "error", "sftp get failed: "+err.Error())
		return err
	}
	out, err := c.run(host, user, batch)
	if err != nil {
		c.logEvent(host, "error", "sftp get failed: "+commandErr(out))
		return fmt.Errorf("sftp get %s: %w (%s)", host, err, commandErr(out))
	}
	if out.ExitCode != 0 {
		c.logEvent(host, "error", "sftp get failed: "+commandErr(out))
		return fmt.Errorf("sftp get failed: %s", commandErr(out))
	}
	done := "sftp get done"
	if st, statErr := os.Stat(local); statErr == nil {
		done += fmt.Sprintf(" (%s)", humanSize(st.Size()))
	}
	c.logEvent(host, "info", done)
	return nil
}

// GetRecursive downloads a remote directory tree with `sftp get -r`.
func (c *BatchBackend) GetRecursive(host, user, remote, local string) error {
	c.logEvent(host, "info", "sftp get -r "+remote+" → "+local+" (directory)")
	batch, err := c.buildBatch("getr", remote, local)
	if err != nil {
		c.logEvent(host, "error", "sftp get -r failed: "+err.Error())
		return err
	}
	out, err := c.run(host, user, batch)
	if err != nil {
		c.logEvent(host, "error", "sftp get -r failed: "+commandErr(out))
		return fmt.Errorf("sftp get -r %s: %w (%s)", host, err, commandErr(out))
	}
	if out.ExitCode != 0 {
		c.logEvent(host, "error", "sftp get -r failed: "+commandErr(out))
		return fmt.Errorf("sftp get -r failed: %s", commandErr(out))
	}
	c.logEvent(host, "info", "sftp get -r done")
	return nil
}

func (c *BatchBackend) Put(host, user, local, remote string) error {
	msg := "sftp put " + local + " → " + remote
	size := int64(-1)
	if st, err := os.Stat(local); err == nil {
		size = st.Size()
		msg += fmt.Sprintf(" (%s)", humanSize(size))
	}
	c.logEvent(host, "info", msg)
	batch, err := c.buildBatch("put", remote, local)
	if err != nil {
		c.logEvent(host, "error", "sftp put failed: "+err.Error())
		return err
	}
	out, err := c.run(host, user, batch)
	if err != nil {
		c.logEvent(host, "error", "sftp put failed: "+commandErr(out))
		return fmt.Errorf("sftp put %s: %w (%s)", host, err, commandErr(out))
	}
	if out.ExitCode != 0 {
		c.logEvent(host, "error", "sftp put failed: "+commandErr(out))
		return fmt.Errorf("sftp put failed: %s", commandErr(out))
	}
	done := "sftp put done"
	if size >= 0 {
		done += fmt.Sprintf(" (%s)", humanSize(size))
	}
	c.logEvent(host, "info", done)
	return nil
}

// PutRecursive 递归上传本地目录到远端**最终目录** remoteDir（2026-10-10 契约统一）。
//
// 参数基准（与 GoBackend.PutTree、与 GetTree 的 local 对称，也与前端 `dst` 计算一致）：
// remoteDir **就是最终目标目录本身**，源树内容直接落在它下面
// （`<remoteDir>/<相对源根路径>`）；同名目录已存在则**并入**（同名文件被覆盖），
// 绝不清理远端独有的旧文件（不做整树替换），也不额外嵌套出 `<base>/<base>`。
//
// 实现：本地遍历源树（目录 + 文件）后，在同一个 `sftp -b` 批处理里先 `-mkdir` 出每一级
// 目标目录（含空目录），再逐文件 `put <local> <最终远端路径>`（见 buildPutTreeBatch）。
// **不再使用 OpenSSH 的 `put -r <local> <remoteDir>`**：那条命令把 remoteDir 当父目录、
// 再追加源目录名 —— 与「remoteDir 即最终目录」相反，正是本轮消除的「多套一层」。
//
// batch 后端本就不支持原子语义（`guardAtomic` 硬拒 Atomic=true），这里只保证落点正确、
// 命令失败如实透出（`-mkdir` 容忍「已存在」，`put` 失败仍中止整批）。
func (c *BatchBackend) PutRecursive(host, user, local, remoteDir string) error {
	c.logEvent(host, "info", "sftp put -r "+local+" → "+remoteDir)
	batch, dirs, err := c.buildPutTreePlan(remoteDir, local)
	if err != nil {
		c.logEvent(host, "error", "sftp put -r failed: "+err.Error())
		return err
	}
	out, err := c.run(host, user, batch)
	if err != nil {
		c.logEvent(host, "error", "sftp put -r failed: "+commandErr(out))
		return fmt.Errorf("sftp put -r %s: %w (%s)", host, err, commandErr(out))
	}
	if out.ExitCode != 0 {
		c.logEvent(host, "error", "sftp put -r failed: "+commandErr(out))
		return fmt.Errorf("sftp put -r failed: %s", commandErr(out))
	}
	// M4：`-mkdir` 失败被前缀抑制（EXIT 仍为 0）。空目录树（没有任何 put 文件）会因此
	// 整批假成功；上传后必须逐个校验本次应建目录确实存在（缺失/为文件都算失败）。
	if verr := c.verifyRemoteDirs(host, user, dirs); verr != nil {
		c.logEvent(host, "error", "sftp put -r verify failed: "+verr.Error())
		return fmt.Errorf("sftp put -r 目录校验失败: %w", verr)
	}
	c.logEvent(host, "info", "sftp put -r done")
	return nil
}

// verifyRemoteDirs 在一次上传批处理后校验本次声称建出的远端目录是否真实存在。
// 使用一次 ListMany 批量列出所有目录：缺失（尤其 `-mkdir` 被抑制的失败）会缺席于返回 map，
// 因此能被识别；若某路径被一个同名文件占据，`ls -l <file>` 返回单条且 Name == 请求路径，
// 同样判为失败。空目录在 parseListMany 里是「存在的空块」，不会被误判为缺失。
func (c *BatchBackend) verifyRemoteDirs(host, user string, dirs []string) error {
	if len(dirs) == 0 {
		return nil
	}
	res, err := c.ListMany(host, user, dirs)
	if err != nil {
		return err
	}
	for _, d := range dirs {
		items, ok := res[d]
		if !ok {
			return fmt.Errorf("远端目录未创建或不可读: %s", d)
		}
		if len(items) == 1 && !items[0].IsDir && items[0].Name == d {
			return fmt.Errorf("远端目标不是目录: %s", d)
		}
	}
	return nil
}

func (c *BatchBackend) Remove(host, user, path string) error {
	c.logEvent(host, "info", "sftp rm "+path)
	batch, err := c.buildBatch("rm", path, "")
	if err != nil {
		c.logEvent(host, "error", "sftp rm failed: "+err.Error())
		return err
	}
	out, err := c.run(host, user, batch)
	if err != nil {
		c.logEvent(host, "error", "sftp rm failed: "+commandErr(out))
		return fmt.Errorf("sftp rm %s: %w (%s)", host, err, commandErr(out))
	}
	if out.ExitCode != 0 {
		c.logEvent(host, "error", "sftp rm failed: "+commandErr(out))
		return fmt.Errorf("sftp rm failed: %s", commandErr(out))
	}
	c.logEvent(host, "info", "sftp rm done")
	return nil
}

// RemoveRecursive 递归删除远端路径（文件或目录）。
// 约束（spec §5.1 / 决策 27、28）：
//  1. 每条命令加 '-' 前缀：否则任一条失败即中止整批，留下半棵树。
//  2. 不用 '@' 前缀：保留回显，便于按 stderr 反查失败路径。
//  3. 路径含 glob 元字符（* ? [）→ 直接拒绝：sftp 会对参数做远端 glob 展开，可能删错文件。
//
// 失败语义：部分删除不回滚，错误里带上远端原文。
// validateRemoveRecursiveTarget 是两个后端共用的递归删除路径校验（M5）：
// 先 path.Clean 再判定根/相对根，堵住 "//"、"/."、"/tmp/.." 等规范化后为根的绕过；
// 拒绝空、.、..、根以及 "../..." 逃逸路径。任何原始路径分量里出现 ".." 都直接拒绝
// （即使 path.Clean 后落在根内，如 "/../x"）。返回 clean 后的路径，后续操作只用它。
func validateRemoveRecursiveTarget(remotePath string) (string, error) {
	for _, comp := range strings.Split(remotePath, "/") {
		if comp == ".." {
			return "", fmt.Errorf("拒绝递归删除含 .. 的路径: %q", remotePath)
		}
	}
	clean := path.Clean(remotePath)
	if remotePath == "" || clean == "" || clean == "." || clean == ".." || clean == "/" ||
		strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/../") {
		return "", fmt.Errorf("拒绝递归删除根路径: %q", remotePath)
	}
	return clean, nil
}

func (c *BatchBackend) RemoveRecursive(host, user, remotePath string) error {
	clean, err := validateRemoveRecursiveTarget(remotePath)
	if err != nil {
		return err
	}
	if strings.ContainsAny(clean, "*?[") {
		return fmt.Errorf("路径含通配符 %s，暂不支持递归删除（避免远端 glob 误删）", remotePath)
	}
	remotePath = clean
	c.logEvent(host, "info", "sftp rm -r "+remotePath)

	var files []string
	var dirs []string // BFS 收集（父先于子）；删除前整体反转成自底向上
	queue := []string{remotePath}
	for len(queue) > 0 {
		batch := queue
		if len(batch) > 64 {
			batch = queue[:64]
		}
		queue = queue[len(batch):]
		res, err := c.ListMany(host, user, batch)
		if err != nil {
			return fmt.Errorf("sftp rm -r %s: 列举失败: %w", remotePath, err)
		}
		for _, dir := range batch {
			items, ok := res[dir]
			if !ok {
				return fmt.Errorf("sftp rm -r %s: 目录不可读 %s", remotePath, dir)
			}
			// 单文件目标：sftp ls -l <file> 只返回它自己，且实测 Item.Name 就是**完整远端路径**
			// （见 watch/scan.go:121-127 的同类处理）。判别必须用 Name == path 逐字比较：
			// 目录参数的列表返回的是子项 basename，因此"目录 /root/foo 里恰有一个同名文件 foo"
			// 不会被误判成单文件（否则只发 -rm、漏删整棵子树）。
			if dir == remotePath && len(items) == 1 && !items[0].IsDir &&
				items[0].Name == remotePath {
				return c.removeBatch(host, user, []string{remotePath}, nil)
			}
			for _, it := range items {
				full := dir + "/" + it.Name
				if strings.ContainsAny(full, "*?[") {
					// 子项名可能自带通配符：sftp 的 rm 会对参数做远端 glob 展开，
					// 顶层检查拦不住它（spec 决策 28 / R9），只能拒绝整次递归删除。
					return fmt.Errorf("子路径含通配符 %s，暂不支持递归删除（避免远端 glob 误删）", full)
				}
				if it.IsDir {
					queue = append(queue, full)
					dirs = append(dirs, full)
				} else {
					files = append(files, full)
				}
			}
		}
	}

	// BFS 收集顺序保证父先于子；整体反转即子→父（O(n) 替代原先前插的 O(n²)）。
	for i, j := 0, len(dirs)-1; i < j; i, j = i+1, j-1 {
		dirs[i], dirs[j] = dirs[j], dirs[i]
	}
	return c.removeBatch(host, user, files, append(dirs, remotePath))
}

// removeBatch 把删除命令压成一个批处理：每条加 '-' 前缀（一项失败不中止整批），
// 先删文件，再按深度倒序删空目录。dirsBottomUp 必须已自底向上排好。
func (c *BatchBackend) removeBatch(host, user string, files, dirsBottomUp []string) error {
	var sb strings.Builder
	write := func(cmd, p string) error {
		q, err := quoteRemoteArg(p)
		if err != nil {
			return err
		}
		sb.WriteString("-" + cmd + " " + q + "\n")
		return nil
	}
	for _, f := range files {
		if err := write("rm", f); err != nil {
			return err
		}
	}
	for _, d := range dirsBottomUp {
		if err := write("rmdir", d); err != nil {
			return err
		}
	}
	out, err := c.run(host, user, []byte(sb.String()))
	if err != nil {
		c.logEvent(host, "error", "sftp rm -r failed: "+commandErr(out))
		return fmt.Errorf("sftp rm -r: %w (%s)", err, commandErr(out))
	}
	// '-' 前缀抑制了逐命令中止，退出码无法区分【全部成功】与【部分失败】：
	// 必须按 stderr 反查失败路径，否则调用方会把部分失败当成整批成功，
	// 进而把没删掉的项也从选中集合里移除。
	if failed := failedDeletePaths(out.Stderr, append(append([]string{}, files...), dirsBottomUp...)); len(failed) > 0 {
		msg := "删除失败: " + strings.Join(failed, ", ") + "（" + commandErr(out) + "）"
		c.logEvent(host, "error", "sftp rm -r partial: "+msg)
		return fmt.Errorf("sftp rm -r: %s", msg)
	}
	if out.ExitCode != 0 {
		c.logEvent(host, "error", "sftp rm -r failed: "+commandErr(out))
		return fmt.Errorf("sftp rm -r failed: %s", commandErr(out))
	}
	c.logEvent(host, "info", "sftp rm -r done")
	return nil
}

// failedDeletePaths 按 stderr 原文反查哪些路径删除失败。
// 实测 OpenSSH（internal-sftp，'-' 前缀，EXIT 恒为 0）给出**两种**形状：
//  1. '-rm' 失败**不带引号**： remote delete /tmp/x/f.txt: Permission denied
//  2. '-rmdir' 失败**带引号**： remote rmdir "/tmp/x/d": Failure
//
// 只认**请求路径**逐字匹配（见 deleteFailureMentions），不做模糊子串匹配：
// 请求 /a 时绝不能命中 /ab 或 /a.txt.bak 的失败行。
// 与 listmany_parse.go 的 stderrListFailure 同一思路。
func failedDeletePaths(stderr string, paths []string) []string {
	if stderr == "" {
		return nil
	}
	var out []string
	for _, p := range paths {
		for _, line := range strings.Split(stderr, "\n") {
			l := strings.TrimSpace(strings.TrimRight(line, "\r"))
			if deleteFailureMentions(l, p) {
				out = append(out, p)
				break
			}
		}
	}
	return out
}

// deleteFailureMentions 判断一行 stderr 是否就是「请求路径 p 删除失败」的远端原文。
// 覆盖实测的两种动词（remote delete / remote rmdir）× 两种路径写法（裸路径 / 双引号包裹），
// 且一律要求路径之后**紧跟** ": "，因此是路径级精确匹配。
func deleteFailureMentions(line, p string) bool {
	quoted := ""
	if q, err := quoteArg(p); err == nil {
		quoted = q // 形如 "/tmp/x/d"
	}
	for _, verb := range []string{"remote delete ", "remote rmdir "} {
		rest, ok := strings.CutPrefix(line, verb)
		if !ok {
			continue
		}
		if strings.HasPrefix(rest, p+": ") {
			return true
		}
		if quoted != "" && strings.HasPrefix(rest, quoted+": ") {
			return true
		}
	}
	return false
}

func (c *BatchBackend) Mkdir(host, user, path string) error {
	c.logEvent(host, "info", "sftp mkdir "+path)
	batch, err := c.buildBatch("mkdir", path, "")
	if err != nil {
		c.logEvent(host, "error", "sftp mkdir failed: "+err.Error())
		return err
	}
	out, err := c.run(host, user, batch)
	if err != nil {
		c.logEvent(host, "error", "sftp mkdir failed: "+commandErr(out))
		return fmt.Errorf("sftp mkdir %s: %w (%s)", host, err, commandErr(out))
	}
	if out.ExitCode != 0 {
		c.logEvent(host, "error", "sftp mkdir failed: "+commandErr(out))
		return fmt.Errorf("sftp mkdir failed: %s", commandErr(out))
	}
	c.logEvent(host, "info", "sftp mkdir done")
	return nil
}

// Rename renames/moves a remote file or directory.
//
// 注意（新 #9）：batch 后端直接发 OpenSSH `rename` 批处理命令，**不做** GoBackend.Rename
// 的 Lstat 目录预检；目标已存在时的覆盖行为由远端 sftp 服务端决定（OpenSSH sftp-server
// 的普通 rename 在目标存在/为目录时会失败，不会删除目标），错误原文随 stderr 透出。
// 需要「目标存在且任一方为目录 → 明确中文拒绝覆盖；文件→文件原子替换」语义时请使用 gosftp 后端。
// 两端的远端路径同样过 quoteRemoteArg 拒绝 glob 元字符。
func (c *BatchBackend) Rename(host, user, oldPath, newPath string) error {
	c.logEvent(host, "info", "sftp rename "+oldPath+" → "+newPath)
	batch, err := c.buildBatch("rename", oldPath, newPath)
	if err != nil {
		c.logEvent(host, "error", "sftp rename failed: "+err.Error())
		return err
	}
	out, err := c.run(host, user, batch)
	if err != nil {
		c.logEvent(host, "error", "sftp rename failed: "+commandErr(out))
		return fmt.Errorf("sftp rename %s: %w (%s)", host, err, commandErr(out))
	}
	if out.ExitCode != 0 {
		c.logEvent(host, "error", "sftp rename failed: "+commandErr(out))
		return fmt.Errorf("sftp rename failed: %s", commandErr(out))
	}
	c.logEvent(host, "info", "sftp rename done")
	return nil
}

// —— Backend 接口的新面方法：包装 legacy 四参实现 ——
// batch 不产生进度、不走 .part（始终直写目标）。Atomic=true 由 guardAtomic 显式拒绝。

// errBatchAtomic 是 Atomic 守卫的错误：batch 后端没有 .part + 提交语义，
// 新面调用方传 Atomic=true 时只能直写目标。静默退化会让调用方误以为拿到了原子提交，
// 所以这里选择**显式报错**（评审 M4 的行为裁决）。
var errBatchAtomic = errors.New("batch 后端不支持 Atomic 传输（无 .part/提交语义）；请改用 gosftp 后端或 Atomic=false")

// guardAtomic 是 M4 守卫：Atomic=true 时绝不静默降级为直写。
func (c *BatchBackend) guardAtomic(req TransferRequest, op string) error {
	if req.Atomic {
		return &TransferError{Op: op, Host: req.Host, Path: req.Remote, Err: errBatchAtomic}
	}
	return nil
}

func (c *BatchBackend) TransferGet(req TransferRequest, _ func(Progress)) error {
	if err := c.guardAtomic(req, "sftp get"); err != nil {
		return err
	}
	return c.Get(req.Host, req.User, req.Remote, req.Local)
}

func (c *BatchBackend) TransferGetTree(req TransferRequest, _ func(Progress)) error {
	if err := c.guardAtomic(req, "sftp get -r"); err != nil {
		return err
	}
	return c.GetRecursive(req.Host, req.User, req.Remote, req.Local)
}

func (c *BatchBackend) TransferPut(req TransferRequest, _ func(Progress)) error {
	if err := c.guardAtomic(req, "sftp put"); err != nil {
		return err
	}
	return c.Put(req.Host, req.User, req.Local, req.Remote)
}

func (c *BatchBackend) TransferPutTree(req TransferRequest, _ func(Progress)) error {
	if err := c.guardAtomic(req, "sftp put -r"); err != nil {
		return err
	}
	return c.PutRecursive(req.Host, req.User, req.Local, req.Remote)
}

// AtomicCapable：batch 没有 .part + 提交语义，永远返回 false。
// 绑定层据此把 Atomic 置 false（直写目标）；传 true 会被 guardAtomic 硬拒。
func (c *BatchBackend) AtomicCapable() bool { return false }

// Cancel：batch 的传输是阻塞的一次性 sftp -b 批处理，没有可单独关闭的会话注册表，
// 恒返回 false（未知/不可取消 id 的幂等语义）。整批新面的取消由 Task 10 的 GoBackend 提供。
func (c *BatchBackend) Cancel(string) bool { return false }
