package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/wailsapp/wails/v2/pkg/runtime"
	"os"
	"path"
	"path/filepath"
	"sshore/internal/clipboard"
	"sshore/internal/config"
	"sshore/internal/forward"
	"sshore/internal/preset"
	"sshore/internal/sftp"
	"time"
)

// 用户改设置（setAppSettings/saveConfig）构成数据竞争。
func (a *App) localRecentPaths() []string {
	a.cfgMu.RLock()
	cfg := a.cfg
	if cfg == nil {
		a.cfgMu.RUnlock()
		return nil
	}
	locals := make([]config.RecentLocal, len(cfg.LocalRecent))
	copy(locals, cfg.LocalRecent)
	a.cfgMu.RUnlock()
	seen := map[string]bool{}
	roots := make([]string, 0, len(locals))
	for _, r := range locals {
		if r.Path == "" || seen[r.Path] {
			continue
		}
		seen[r.Path] = true
		roots = append(roots, r.Path)
	}
	return roots
}

// cleanupStaleLocalPartsAt 逐个目录清理陈旧本地临时文件（>7 天，仅 IsInternalTemp 名字）。
// 只扫配置里记录过的本地目录（用户机器上没有可枚举「我们写过的所有目标目录」的全局索引）；

// .part 清理曾把 Init 拖到十几秒后，那段时间 a.sftp 一直是 nil）。
func (a *App) sftpCtrl() (*sftp.Ctrl, error) {
	if a.sftp == nil {
		return nil, errors.New("SFTP 尚未就绪（应用仍在初始化），请稍后重试")
	}
	return a.sftp, nil
}

// validateSFTPHost 是 SFTP 绑定入口的统一 host 校验（新发现 #7）：禁止 "-" 开头等
// 会被 ssh/sftp 当成选项的 alias，与 forward.ValidateTunnel / sync.ValidateSyncRule
// 共用同一条白名单规则。
func validateSFTPHost(host string) error {
	if !forward.ValidateHost(host) {
		return fmt.Errorf("主机名不合法: %q（只允许字母、数字、点、下划线和连字符，且不得以 - 开头）", host)
	}
	return nil
}

func (a *App) SftpList(host, user, path string) ([]sftp.Item, error) {
	c, err := a.sftpCtrl()
	if err != nil {
		return nil, err
	}
	if err := validateSFTPHost(host); err != nil {
		return nil, err
	}
	return c.List(host, user, path)
}

// —— Task 9：新传输面绑定（id + resume/partPath + 进度事件 + 取消）——
//
// id 由前端生成（runBatch 的 t<seq>-<n>），是取消与续传唯一的关联键；每次调用的 Progress
// 帧都带它。resume/partPath 这轮由前端传 false/""，Task 14 的「续传」按钮才填真实锚点。
// Atomic 一律能力驱动（见 sftpAtomic）：batch 不支持 .part + 提交，传 true 会被后端硬拒。
//
// 调用是阻塞的：Wails 绑定 + sftp:transfer-progress 事件回推（spec §6.1）。

// progressToEvent 把 Progress 翻成前端事件载荷。字段名是前后端唯一契约（spec §6.3）：
// 这里用显式 map 而不是直接序列化 struct —— 前端读 camelCase，且 Done/Total 保持 int64。
func progressToEvent(p sftp.Progress) map[string]any {
	return map[string]any{
		"id": p.ID, "host": p.Host, "direction": string(p.Direction), "name": p.Name,
		"partPath": p.PartPath, "done": p.Done, "total": p.Total,
		"filesDone": p.FilesDone, "filesTotal": p.FilesTotal, "phase": string(p.Phase),
	}
}

// progressEventName 是进度事件名的唯一来源：前端把同一个字面量放在
// frontend/src/utils/queue.js 的 TRANSFER_PROGRESS_EVENT（vitest 钉死），本包测试
// TestTransferProgressEventNamePinnedWithFrontend 断言两边逐字相等 —— 只在一侧改名
// 不会让任何东西编译失败，只会让订阅静默失效。
const progressEventName = "sftp:transfer-progress"

// emitProgress 转发一帧进度到前端。a.ctx 为空（startup 之前）时静默：绝不对 nil context
// 调 runtime.EventsEmit。
func (a *App) emitProgress(p sftp.Progress) {
	if a.ctx != nil {
		runtime.EventsEmit(a.ctx, progressEventName, progressToEvent(p))
	}
}

// sftpAtomic 返回当前后端是否支持原子提交（.part + 提交）。绑定层的 Atomic 只从这里取值，
// 绝不写死 true/false：写死 true 会让 batch 后端（Atomic=false 直写）的传输全盘失败，
// 写死 false 会丢掉原子语义。
func (a *App) sftpAtomic() bool {
	if a.sftp == nil {
		return false
	}
	return a.sftp.AtomicCapable()
}

// SftpGet 下载单个远端文件；resume/partPath 为 Task 11 的续传参数。
func (a *App) SftpGet(id, host, user, remote, local string, resume bool, partPath string) error {
	c, err := a.sftpCtrl()
	if err != nil {
		return err
	}
	if err := validateSFTPHost(host); err != nil {
		return err
	}
	if err := c.TransferGet(sftp.TransferRequest{ID: id, Host: host, User: user, Remote: remote, Local: local, Resume: resume, PartPath: partPath, Atomic: a.sftpAtomic()}, a.emitProgress); err != nil {
		return err
	}
	a.recordRecentSFTP(host, path.Dir(remote), filepath.Dir(local), false)
	return nil
}

// SftpGetDir recursively downloads a remote directory tree (`sftp get -r`).
func (a *App) SftpGetDir(id, host, user, remote, local string, resume bool, partPath string) error {
	c, err := a.sftpCtrl()
	if err != nil {
		return err
	}
	if err := validateSFTPHost(host); err != nil {
		return err
	}
	if err := c.TransferGetTree(sftp.TransferRequest{ID: id, Host: host, User: user, Remote: remote, Local: local, Resume: resume, PartPath: partPath, Atomic: a.sftpAtomic()}, a.emitProgress); err != nil {
		return err
	}
	a.recordRecentSFTP(host, path.Dir(remote), filepath.Dir(local), false)
	return nil
}

// SftpPut 上传单个本地文件；resume/partPath 为 Task 11 的续传参数。
func (a *App) SftpPut(id, host, user, local, remote string, resume bool, partPath string) error {
	c, err := a.sftpCtrl()
	if err != nil {
		return err
	}
	if err := validateSFTPHost(host); err != nil {
		return err
	}
	if err := c.TransferPut(sftp.TransferRequest{ID: id, Host: host, User: user, Remote: remote, Local: local, Resume: resume, PartPath: partPath, Atomic: a.sftpAtomic()}, a.emitProgress); err != nil {
		return err
	}
	a.recordRecentSFTP(host, path.Dir(remote), filepath.Dir(local), false)
	return nil
}
func (a *App) SftpRemove(host, user, path string) error {
	c, err := a.sftpCtrl()
	if err != nil {
		return err
	}
	if err := validateSFTPHost(host); err != nil {
		return err
	}
	return c.Remove(host, user, path)
}
func (a *App) SftpMkdir(host, user, path string) error {
	c, err := a.sftpCtrl()
	if err != nil {
		return err
	}
	if err := validateSFTPHost(host); err != nil {
		return err
	}
	return c.Mkdir(host, user, path)
}
func (a *App) SftpRename(host, user, oldPath, newPath string) error {
	c, err := a.sftpCtrl()
	if err != nil {
		return err
	}
	if err := validateSFTPHost(host); err != nil {
		return err
	}
	return c.Rename(host, user, oldPath, newPath)
}

// SftpRemoveRecursive 删除远端文件或目录（目录递归）。
// 目录语义见 sftp.RemoveRecursive：BFS 收集 + 单条 '-' 前缀批处理；含 glob 元字符的路径直接拒绝。
func (a *App) SftpRemoveRecursive(host, user, path string) error {
	c, err := a.sftpCtrl()
	if err != nil {
		return err
	}
	if err := validateSFTPHost(host); err != nil {
		return err
	}
	return c.RemoveRecursive(host, user, path)
}

// SftpPutRecursive 递归上传本地目录到远端目录。
// put -r 在远端同名目录已存在时是**并入**（同名文件被本地内容覆盖），本绑定不加"整树替换"
// 补偿；需要整树替换的调用方须先自行删除远端同名目录（语义与门面 TransferPutTree 一致）。
func (a *App) SftpPutRecursive(id, host, user, local, remoteDir string, resume bool, partPath string) error {
	c, err := a.sftpCtrl()
	if err != nil {
		return err
	}
	if err := validateSFTPHost(host); err != nil {
		return err
	}
	if err := c.TransferPutTree(sftp.TransferRequest{ID: id, Host: host, User: user, Remote: remoteDir, Local: local, Resume: resume, PartPath: partPath, Atomic: a.sftpAtomic()}, a.emitProgress); err != nil {
		return err
	}
	a.recordRecentSFTP(host, path.Dir(remoteDir), filepath.Dir(local), false)
	return nil
}

// SftpTransferCancel 取消指定 id 的传输，返回是否真的取消到了正在跑的传输。
// Task 9 只接线到门面；整批语义（取消当前项 + 停止派发后续项）由前端编排层落实（spec §6.1），
// 真实的「关该传输会话」由 Task 10 的后端注册表提供（batch 恒 false，幂等）。
func (a *App) SftpTransferCancel(id string) bool {
	if a.sftp == nil {
		return false
	}
	return a.sftp.Cancel(id)
}

// SftpMove 语义等于远端 Rename（跨目录移动）。
func (a *App) SftpMove(host, user, oldPath, newPath string) error {
	c, err := a.sftpCtrl()
	if err != nil {
		return err
	}
	if err := validateSFTPHost(host); err != nil {
		return err
	}
	return c.Rename(host, user, oldPath, newPath)
}

// PathInfo 描述一个本地路径（供前端处理系统拖入的文件/目录）。
// Err 非空表示该项 Lstat 失败，前端据此跳过该项。
type PathInfo struct {
	Path  string `json:"path"`
	Name  string `json:"name"`
	IsDir bool   `json:"isDir"`
	Size  int64  `json:"size"`
	Err   string `json:"err,omitempty"`
}

// StatPaths 批量 Lstat；单项失败不整体失败（前端据此跳过该项并提示）。
// 非常规类型（符号链接 / FIFO / 设备 / socket）同样置 Err：localfs.Copy 对符号链接是**静默跳过**，
// 若这里不报错，前端会把它记成「完成」却什么都没复制（静默假成功）。
func (a *App) StatPaths(paths []string) []PathInfo {
	out := make([]PathInfo, 0, len(paths))
	for _, p := range paths {
		info := PathInfo{Path: p, Name: filepath.Base(p)}
		st, err := os.Lstat(p)
		if err != nil {
			info.Err = err.Error()
			out = append(out, info)
			continue
		}
		// Lstat 不跟随链接，因此 mode 是链接本身的 mode，ModeSymlink 判定成立。
		if !st.IsDir() && !st.Mode().IsRegular() {
			if st.Mode()&os.ModeSymlink != 0 {
				info.Err = "符号链接暂不支持"
			} else {
				info.Err = "非常规文件类型暂不支持"
			}
			out = append(out, info)
			continue
		}
		info.IsDir = st.IsDir()
		if !st.IsDir() {
			info.Size = st.Size()
		}
		out = append(out, info)
	}
	return out
}

// ClipboardFileSupport 报告本平台能否把文件/目录作为文件对象写入系统剪贴板。
// Windows 为 true；其它平台为 false —— 前端据此不渲染右键菜单的「文件」项
// （不是置灰，是根本不出现在子菜单里，设计 §3.4）。
func (a *App) ClipboardFileSupport() bool {
	return clipboard.Support()
}

// ClipboardTempDir 新建一个剪贴板专用临时目录，作为远程「文件」的下载落点。
// 目录在本次复制后不删除（剪贴板存的是路径引用），由下次启动的陈旧清理回收。
func (a *App) ClipboardTempDir() (string, error) {
	return clipboard.NewTempDir()
}

// CopyFilesToClipboard 把 paths 指向的文件/目录作为文件对象写入系统剪贴板，
// 之后可直接粘贴到资源管理器。非 Windows 平台返回 clipboard.ErrUnsupported。
func (a *App) CopyFilesToClipboard(paths []string) error {
	return clipboard.SetFiles(paths)
}

// CopyLocal 复制本地文件/目录到 dst。拒绝把 src 复制进它自己的子树。
// 与远端无关：复用 internal/localfs（纯本地、只依赖标准库）。

func (a *App) SftpConnect(host string) error {
	c, err := a.sftpCtrl()
	if err != nil {
		return err
	}
	if err := validateSFTPHost(host); err != nil {
		return err
	}
	return c.Connect(host, "")
}
func (a *App) SftpDisconnect(host string) error {
	c, err := a.sftpCtrl()
	if err != nil {
		return err
	}
	if err := validateSFTPHost(host); err != nil {
		return err
	}
	return c.Disconnect(host)
}
func (a *App) SftpConnected(host string) bool {
	if a.sftp == nil {
		return false
	}
	if !forward.ValidateHost(host) {
		return false
	}
	return a.sftp.Connected(host)
}

// SftpProbe 是「真探活」：与粘性的 SftpConnected（刻意不看池里是否有活会话）不同，
// 它做一次真实远端往返（GoBackend 走池化会话的 ReadDirContext；legacy batch 走一次列
// 目录且带 ctx 上界），所以主机休眠/断链后它会答 false，前端据此自愈（规格 §8.2）。
// user 恒传 ""：与 SFTP 视图其它调用（SftpList/SftpGet/…）的会话键 host\x00"" 一致。
//
// ⚠️ 调用方必读：探活会经 markSessionConnected 把粘性 connected[host] 置 true，所以
// 「探针答 false」与「SftpConnected 答 true」会同时成立 —— 降级路径必须再调
// SftpDisconnect 清连接意图，否则未连接分支会读到粘性 true 又翻回「已连接」。
func (a *App) SftpProbe(host string) bool {
	if a.sftp == nil {
		return false
	}
	if !forward.ValidateHost(host) {
		return false
	}
	return a.sftp.Probe(context.Background(), host, "")
}

// DeleteLocal removes a local file or directory (recursively for dirs).

// remote pane path.
func (a *App) SftpHome(host string) (string, error) {
	c, err := a.sftpCtrl()
	if err != nil {
		return "", err
	}
	if err := validateSFTPHost(host); err != nil {
		return "", err
	}
	home, err := c.Home(host, "")
	if err != nil {
		return "", err
	}
	a.recordRecentSFTP(host, home, "", false)
	return home, nil
}

// normDepth：绑定层把 0 当"未设置"归一为 5；-1 表示无限（仓库惯例，UI 不给入口）；>0 原样。
func normDepth(d int) int {
	if d == 0 {
		return 5
	}
	return d
}

type RemoteSearchRequest struct {
	ID       string `json:"id"`
	Host     string `json:"host"`
	Root     string `json:"root"`
	Pattern  string `json:"pattern"`
	MaxDepth int    `json:"maxDepth"`
	Limit    int    `json:"limit"`
}

// cleanup 只取消自身并在 token 仍匹配时删除记录，不误杀复用同 ID 的新搜索（M13）。
func (a *App) trackSearch(id string) (context.Context, func()) {
	ctx, cancel := context.WithCancel(context.Background())
	a.searchMu.Lock()
	if a.searchCancels == nil {
		a.searchCancels = map[string]searchCancelEntry{}
	}
	if old, ok := a.searchCancels[id]; ok {
		old.cancel()
	}
	a.searchSeq++
	token := a.searchSeq
	a.searchCancels[id] = searchCancelEntry{token: token, cancel: cancel}
	a.searchMu.Unlock()
	cleanup := func() {
		cancel()
		a.searchMu.Lock()
		if e, ok := a.searchCancels[id]; ok && e.token == token {
			delete(a.searchCancels, id)
		}
		a.searchMu.Unlock()
	}
	return ctx, cleanup
}

// SearchCancel 取消指定搜索；完成后由调用方调用（幂等）。
func (a *App) SearchCancel(id string) {
	a.searchMu.Lock()
	if e, ok := a.searchCancels[id]; ok {
		e.cancel()
		delete(a.searchCancels, id)
	}
	a.searchMu.Unlock()
}

// SftpSearch 远端深搜。取消**不**作为 error 返回：Wails 在 err != nil 时会丢弃
// 第一个返回值，前端将拿不到部分结果（spec §3 决策 18）。
func (a *App) SftpSearch(req RemoteSearchRequest) (sftp.SearchOutcome, error) {
	ctx, cleanup := a.trackSearch(req.ID)
	defer cleanup()
	c, cerr := a.sftpCtrl()
	if cerr != nil {
		return sftp.SearchOutcome{}, cerr
	}
	if err := validateSFTPHost(req.Host); err != nil {
		return sftp.SearchOutcome{}, err
	}
	out, err := c.Search(ctx, req.Host, "", req.Root, req.Pattern, normDepth(req.MaxDepth), req.Limit,
		func(scanned int) {
			if a.ctx != nil {
				runtime.EventsEmit(a.ctx, "sftp:search-progress", map[string]any{"id": req.ID, "scanned": scanned})
			}
		})
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		out.Cancelled = true
		return out, nil
	}
	return out, err
}

// LocalSearch 本地深搜。localfs.Search 取消时**只**返回 err（没有 Cancelled 字段），
// 这里统一转成 Cancelled=true + nil error，与远端保持一致（否则前端拿不到部分结果）。

type Locations struct {
	Bookmarks     []config.Bookmark     `json:"bookmarks"`
	LocalRecents  []config.RecentLocal  `json:"localRecents"`
	RemoteRecents []config.RecentRemote `json:"remoteRecents"`
}

// toConfigPresets / presetEntries 是 app 层**唯一**的类型转换点：
// internal/preset 刻意不 import internal/config（叶子包只依赖标准库）。
func toConfigPresets(es []preset.Entry) []config.Preset {
	out := make([]config.Preset, 0, len(es))
	for _, e := range es {
		out = append(out, config.Preset{Name: e.Name, Scope: e.Scope, Host: e.Host, Path: e.Path})
	}
	return out
}

func presetEntries(ps []config.Preset) []preset.Entry {
	out := make([]preset.Entry, 0, len(ps))
	for _, p := range ps {
		out = append(out, preset.Entry{
			Name:  p.Name,
			Scope: config.NormalizeScope(p.Scope), // 与 LoadPresets 同一条归一规则，双保险
			Host:  p.Host,
			Path:  p.Path,
		})
	}
	return out
}

// Presets 是「📍 位置」下拉里的固定预设：本地面板（local）、Windows 的逻辑盘
// （localDisks）、远程面板（remote）。local/remote 完全来自 presets.toml，
// localDisks 每次实时枚举；remote 条目的 Host 由前端按当前主机过滤。
type Presets struct {
	Local      []preset.Preset `json:"local"`
	LocalDisks []preset.Preset `json:"localDisks"`
	Remote     []preset.Preset `json:"remote"`
	// Err 非空 = presets.toml 读/解析失败（前端据此在日志面板提示用户）。
	// 预设组同时退化为空，但**绝不覆盖**用户文件；不能只靠 startup 的 Init 事件——
	// 那个事件可能早于前端订阅而丢失（Task 8 真机发现）。
	Err string `json:"err,omitempty"`
}

// ListPresets 返回位置下拉的预设：每次调用都重新读 presets.toml 并实时枚举盘符。
// 坏文件不让面板整体失败：预设组退化为空，并通过返回值的 Err 让前端把解析错误写进日志面板
// （startup 阶段也会记录一次，供 Init 时补发事件；两条路径都不改写用户文件）。
// 注意前端只在进入 SFTP 页时拉一次 → 手改文件后需要重启应用生效。
func (a *App) ListPresets() Presets {
	var entries []preset.Entry
	var perr string
	a.cfgMu.RLock()
	pp := a.presetsPath
	a.cfgMu.RUnlock()
	if pp != "" {
		ps, err := config.LoadPresets(pp)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				perr = err.Error() // 坏文件：只降级、只报告，绝不覆盖用户文件
			}
			ps = nil
		}
		entries = presetEntries(ps)
	}
	local, disks, remote := preset.All(entries)
	return Presets{Local: local, LocalDisks: disks, Remote: remote, Err: perr}
}

// ListLocations 返回收藏与两侧最近位置。
//
// 并发（规格 §6.3.4 第 3 条 / 审核 M8）：Wails 每次绑定调用起一个 goroutine，而
// Bookmarks/LocalRecent/RemoteRecent 会被上文的四个写入函数改写 —— 因此读锁内
// **只取三个切片头**（写方现在一律构造新 slice 后整结构赋值，切片头一旦发布就不再
// 被原地改写），解锁后再做 nil→空切片的兜底组装。锁内不做任何组装/转换。
func (a *App) ListLocations() Locations {
	a.cfgMu.RLock()
	var bookmarks []config.Bookmark
	var localRecents []config.RecentLocal
	var remoteRecents []config.RecentRemote
	if a.cfg != nil {
		bookmarks = a.cfg.Bookmarks
		localRecents = a.cfg.LocalRecent
		remoteRecents = a.cfg.RemoteRecent
	}
	a.cfgMu.RUnlock()

	out := Locations{
		Bookmarks:     bookmarks,
		LocalRecents:  localRecents,
		RemoteRecents: remoteRecents,
	}
	if out.Bookmarks == nil {
		out.Bookmarks = []config.Bookmark{}
	}
	if out.LocalRecents == nil {
		out.LocalRecents = []config.RecentLocal{}
	}
	if out.RemoteRecents == nil {
		out.RemoteRecents = []config.RecentRemote{}
	}
	return out
}

// AddBookmark 追加一条收藏；同 scope/host/path 已存在则直接返回（不写盘）。
//
// 并发（规格 §6.3.4 红线 3）：**不能**只写 `append(a.cfg.Bookmarks, b)` —— cap 有余量
// 时仍会写进 snapshotConfig 浅拷贝所共享的底层数组，与锁外的 TOML 编码并发即数据竞争。
// 因此构造新数组（拷旧 + 追加）后整结构赋值；写锁内只赋值、无 IO，解锁后再落盘。
func (a *App) AddBookmark(b config.Bookmark) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	if b.Path == "" || (b.Scope != "local" && b.Scope != "remote") {
		return errors.New("invalid bookmark")
	}
	a.cfgMu.Lock()
	if a.cfg == nil {
		a.cfg = &config.AppConfig{}
	}
	dup := false
	for _, e := range a.cfg.Bookmarks {
		if e.Scope == b.Scope && e.Host == b.Host && e.Path == b.Path {
			dup = true
			break
		}
	}
	if !dup {
		nb := make([]config.Bookmark, 0, len(a.cfg.Bookmarks)+1)
		nb = append(nb, a.cfg.Bookmarks...)
		nb = append(nb, b)
		a.cfg.Bookmarks = nb
	}
	a.cfgMu.Unlock()
	if dup {
		return nil // 去重语义不变：命中即不追加、也不写盘
	}
	return a.saveConfig()
}

// RemoveBookmark 按 scope/host/path 精确删除一条收藏（匹配规则与改造前逐字一致）。
//
// 并发：同 AddBookmark —— 构造新数组逐项过滤，绝不 `a.cfg.Bookmarks[:0]` 原地复用
// 底层数组（那是与锁外 TOML 编码的真数据竞争）。
func (a *App) RemoveBookmark(scope, host, path string) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	a.cfgMu.Lock()
	if a.cfg == nil {
		a.cfgMu.Unlock()
		return nil
	}
	kept := make([]config.Bookmark, 0, len(a.cfg.Bookmarks))
	for _, e := range a.cfg.Bookmarks {
		if e.Scope == scope && e.Host == host && e.Path == path {
			continue
		}
		kept = append(kept, e)
	}
	a.cfg.Bookmarks = kept
	a.cfgMu.Unlock()
	return a.saveConfig()
}

// —— locations 四个写入点的私有实现（规格 §6.3.1 / §6.3.2 / §6.3.4 / §6.3.5）——
//
// 以下 *Locked 系列**要求调用方已持 cfgMu 写锁**：锁内只构造新值 + 整结构赋值，绝不
// 做 IO，也**绝不调公开绑定**（AddRemoteRecent 等）—— cfgMu 不可重入，同锁重入即死锁。
// 落盘一律由调用方在解锁之后负责。

// rememberRemotePathLocked 把 host 的最后远端目录记为 path，返回内存态是否真的变了。
// 这个读比较只用于短路（省一次落盘），**是否调用本函数由调用方的 rememberLast 门控决定**：
// 若把比较放在门控之外，rememberLast == false 的内部路径会因 map 永不更新而永远判
// changed ⇒ 每个文件一次全量 TOML 编码 + rename（规格 §6.3.2 要避免的写放大回归）。
//
// map 一律**构造新的**（而不是原地 `LastRemoteDirs[host] = path`）：既与锁外 TOML 编码
// 共享不到底层 bucket，也能在裸 `&config.AppConfig{}`（LastRemoteDirs == nil）上安全工作；
// 最后对整个 SftpUI **整结构赋值**（规格 §6.3.4 红线 1）。
func (a *App) rememberRemotePathLocked(host, path string) (changed bool) {
	if a.cfg == nil {
		a.cfg = &config.AppConfig{}
	}
	s := a.cfg.SftpUI
	if s.LastRemoteDirs[host] == path { // nil map 的读是安全的
		return false
	}
	dirs := make(map[string]string, len(s.LastRemoteDirs)+1)
	for k, v := range s.LastRemoteDirs {
		dirs[k] = v
	}
	dirs[host] = path
	s.LastRemoteDirs = dirs
	a.cfg.SftpUI = s
	return true
}

// rememberLocalPathLocked 同构：写 LastLocalDir（字符串字段，整结构赋值同样一次到位）。
func (a *App) rememberLocalPathLocked(path string) (changed bool) {
	if a.cfg == nil {
		a.cfg = &config.AppConfig{}
	}
	s := a.cfg.SftpUI
	if s.LastLocalDir == path {
		return false
	}
	s.LastLocalDir = path
	a.cfg.SftpUI = s
	return true
}

// addRemoteRecentLocked 是 AddRemoteRecent 的锁内实现。rememberLast 为 true 时才写
// last path —— 门控**必须在 rememberRemotePathLocked 之外**（见其注释的写放大成因）。
// 返回值 changed = 内存态是否真的变了，调用方据此决定要不要落盘。
// 入参守卫（host/path 为空直接返回）、去重置顶与 20 条上限一律照旧。
func (a *App) addRemoteRecentLocked(host, path string, rememberLast bool) (changed bool) {
	if host == "" || path == "" {
		return false
	}
	if a.cfg == nil {
		a.cfg = &config.AppConfig{}
	}
	// last path 的写入**不受队首短路约束**（规格 §6.3.2）：队首同值只说明 recents 不必
	// 重排，不说明 last path 已正确（升级场景：老配置根本没有 last path）。
	if rememberLast {
		changed = a.rememberRemotePathLocked(host, path)
	}
	// 队首已是同一 (host, path) ⇒ 不再重排/刷新 TS。一次成功传输最多触发两次保存，
	// 批量传输时这是主要写放大来源（100 个文件约 200 次磁盘写）。
	if len(a.cfg.RemoteRecent) > 0 && a.cfg.RemoteRecent[0].Host == host && a.cfg.RemoteRecent[0].Path == path {
		return changed
	}
	rec := config.RecentRemote{Host: host, Path: path, TS: time.Now().Format(time.RFC3339)}
	kept := make([]config.RecentRemote, 0, len(a.cfg.RemoteRecent))
	for _, e := range a.cfg.RemoteRecent {
		if e.Host == host && e.Path == path {
			continue
		}
		kept = append(kept, e)
	}
	next := append([]config.RecentRemote{rec}, kept...)
	if len(next) > 20 {
		next = next[:20]
	}
	a.cfg.RemoteRecent = next
	return true
}

// addLocalRecentLocked 是 AddLocalRecent 的锁内实现（同构）。本地侧与改造前一致：
// 语义不做任何收紧 —— 唯一例外是下面的空路径守卫（见注释）。
func (a *App) addLocalRecentLocked(path string, rememberLast bool) (changed bool) {
	// 空路径 = 无操作，与 addRemoteRecentLocked 的 `host == "" || path == ""` 守卫对齐
	// （收尾复核 Minor：两侧原来不对称）。没有这条守卫时，**直接调用绑定**传空路径会清掉
	// LastLocalDir、把一条 {Path: ""} 置顶进 LocalRecent、再整份落盘。
	// 可达性（收尾复核逐行核过）：**今天没有任何调用点能触达该破坏性行为** —— recordRecentSFTP
	// 内部自带 `if localDir != ""` 守卫（SftpHome 传空串时根本进不到这里），UI 也传不出空路径。
	// 所以这条守卫是**防御性对齐**（对齐 addRemoteRecentLocked 的空值语义 + 给未来调用点留护栏），
	// 不是线上缺陷修复。
	if path == "" {
		return false
	}
	if a.cfg == nil {
		a.cfg = &config.AppConfig{}
	}
	if rememberLast {
		changed = a.rememberLocalPathLocked(path)
	}
	// 队首已是同一路径 ⇒ 语义与"去重置顶"完全一致（它本来就会落到队首），
	// 但省掉一次 TOML 全量编码 + tmp + rename。前端 store 有同构短路（T10）。
	if len(a.cfg.LocalRecent) > 0 && a.cfg.LocalRecent[0].Path == path {
		return changed
	}
	rec := config.RecentLocal{Path: path, TS: time.Now().Format(time.RFC3339)}
	kept := make([]config.RecentLocal, 0, len(a.cfg.LocalRecent))
	for _, e := range a.cfg.LocalRecent {
		if e.Path == path {
			continue
		}
		kept = append(kept, e)
	}
	next := append([]config.RecentLocal{rec}, kept...)
	if len(next) > 20 {
		next = next[:20]
	}
	a.cfg.LocalRecent = next
	return true
}

// AddLocalRecent 记录一次导航到的本地目录：去重置顶、上限 20，并写 LastLocalDir。
// 公开绑定就是「写锁内 *Locked(..., true) → 解锁 → 仅当 changed 时才 saveConfig()」
// （规格 §6.3.5：锁内无 IO，changed == false 不写盘）。
// 空路径是**无操作**：守卫在 addLocalRecentLocked 内 ⇒ 公开绑定与内部路径（recordRecentSFTP）
// 语义一致，且与 AddRemoteRecent(host/path 为空) 同口径（返回 nil、不落盘、内存态不变）。
func (a *App) AddLocalRecent(path string) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	a.cfgMu.Lock()
	changed := a.addLocalRecentLocked(path, true)
	a.cfgMu.Unlock()
	if !changed {
		return nil
	}
	return a.saveConfig()
}

// AddRemoteRecent 记录一次导航到的远端目录：去重置顶、上限 20，并写
// LastRemoteDirs[host]。只有**面向用户的导航绑定**能写 last path（规格 §6.3.1）。
func (a *App) AddRemoteRecent(host, path string) error {
	if a.configReadOnly() {
		return ErrConfigReadOnly
	}
	a.cfgMu.Lock()
	changed := a.addRemoteRecentLocked(host, path, true)
	a.cfgMu.Unlock()
	if !changed {
		return nil
	}
	return a.saveConfig()
}

// recordRecentSFTP 记录一次成功的 SFTP 操作：远端目录进 RemoteRecent、本地目录进
// LocalRecent（各自去重置顶、上限 20，见 AddRemoteRecent/AddLocalRecent）；
// 落盘沿用 saveConfig 的 fire-and-forget 模式（见 OnShutdown）。
//
// rememberLast **必须为 false**（规格 §6.3.1，审核 BF1/Blocking）：本函数是后端内部
// 路径，全部调用点是传输完成 4 处与 SftpHome。SftpHome 每次 connect 都被调用，若它顺带
// 写 last path，单主机用户的"最后路径"会被静默改写成 home —— 而前端 store 的队首短路
// 会让紧接着的 addRemoteRecent(记忆路径) 不发 IPC，于是本次会话落点仍正确、盘上已是
// home，验收看不出来（最坏一类静默损坏）。只有面向用户的导航绑定传 true。
//
// 两次 *Locked 在**同一个写锁段**内完成（持锁调 *Locked，不重入公开绑定 ⇒ 不死锁），
// 解锁后按**合并结果**决定是否落盘一次：changed == false ⇒ 直接返回、不写盘
// （§6.3.2 的写盘合并；rememberLast == false 的内部路径因此不会产生任何落盘）。
//
// remoteDir 必须是 **POSIX 语义**的远端目录（调用方用 path.Dir —— 远端没有 Windows
// 反斜杠概念，Windows 上 filepath.Dir("/a/x") 会得到 "\a"）；localDir 是本机目录
// （调用方用 filepath.Dir，Windows 上自然得到反斜杠）。
func (a *App) recordRecentSFTP(host, remoteDir, localDir string, rememberLast bool) {
	if a.configReadOnly() {
		return
	}
	a.cfgMu.Lock()
	if a.cfg == nil {
		a.cfg = &config.AppConfig{}
	}
	changed := false
	if host != "" && remoteDir != "" {
		changed = a.addRemoteRecentLocked(host, remoteDir, rememberLast)
	}
	if localDir != "" && a.addLocalRecentLocked(localDir, rememberLast) {
		changed = true
	}
	a.cfgMu.Unlock()
	if !changed {
		return
	}
	_ = a.saveConfig()
}
