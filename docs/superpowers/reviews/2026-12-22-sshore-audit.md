# sshore 全项目审核报告（2026-12-22）

- **审核范围**：Go 后端全部模块（`main.go`、`app.go`、`internal/*`）、Vue 3 前端（视图 / 组件 / store / utils）、工程构建与 CI
- **审核方式**：四路并行只读静态审查（核心后端与基础设施 / SFTP 引擎 / 同步·监控·自升级 / 前端 UI 与状态）+ 主代理复核关键源码与行号；`go test ./... && go vet ./...` 均通过
- **基础状态**：git HEAD = `bde8f5b`（工作区干净）
- **说明**：本报告为纯审核记录，未修改任何业务代码；行号基于 `bde8f5b`。

---

## 严重级别说明

- **C（致命 / Critical）**：正常使用路径下即可触发的静默数据不一致/永久漏同步。
- **H（高危 / High）**：数据丢失/损坏风险、安全边界缺陷、严重并发竞态、核心交互误操作风险、连接池/资源状态污染。
- **M（中危 / Medium）**：边界场景缺陷、跨平台（Windows/macOS）兼容性问题、前端交互与状态同步瑕疵。
- **L（低危 / Low）**：细节打磨项、边缘输入校验、轻微竞态或显示问题。

---

## 一、致命问题（C）

### C1. 远程同步 `align()` / `applyAction()` 在下载完成前就提交 `RemoteSize`/`RemoteMTime` 到状态文件，中断后会永久静默漏同步
- **位置**：`internal/sync/ctrl.go:1040-1109`（`(*Ctrl).align`）、`internal/sync/ctrl.go:1170-1205`（`(*Ctrl).applyAction`）
- **问题与触发**：
  1. 同步规则开始对账一个包含多文件的目录，`align()` 在 L1040-1053 遍历快照时先将所有新增/变更文件的 `RemoteSize`/`RemoteMTime` 写入 `d.Entries`，随后在 L1102 调用 `r.state.Flush()` 落盘，最后才在 L1104-1109 逐个调用 `applyOne` 执行下载。
  2. 同理，事件路径的 `applyAction()` 在发起下载前已将 `remote.RemoteSize/RemoteMTime` 写进 `d.Entries[rel]`；若在下载或重试退避期间调用 `Stop()` 提前退出，文件既未记入 `d.Failed`，新的远端元信息却已被 `Stop()` 刷盘。
  3. 下次启动对账时，`align()` / `alignFile()` 对比 `ent.RemoteSize != meta.Size || ent.RemoteMTime != meta.ModTime` 为 `false`，所有未下载完成的文件被永久跳过，直到远端再次改动。
- **修复建议**：
  - 不在 `align()` 或 `applyAction()` 开头直接改写 `d.Entries[rel]` 的远端元信息。
  - `align()` 只计算变更列表（同时纳入 `!ent.HasLocal` 且不在 `d.Conflicts` 中的未完成条目），把本轮远端快照作为参数传给 `applyOne`。
  - `applyAction()` 使用局部副本 `snap` 参与 `Decide`，仅在 `ActionGet` 或 `ActionAdopt` 成功后才向 `d.Entries[rel]` 原子提交 `Remote*` 与 `Local*` 基线。

---

## 二、高危问题（H）

### H1. 同步 `align()` 无条件清空 `r.resolved` 与 `r.queue`，导致用户冲突裁决（`take_remote`/`save_as`）与「重试失败项」静默丢失
- **位置**：`internal/sync/ctrl.go:1014-1019`（`align`）、`internal/sync/ctrl.go:1456-1485`（`ResolveConflict`）、`internal/sync/ctrl.go:1570-1615`（`RetryFailed`）
- **问题与触发**：
  1. 用户点击「用远端覆盖」「另存远端版本」或「重试失败项」时，`ResolveConflict`/`RetryFailed` 会先从磁盘状态清除 `d.Conflicts`/`d.Failed` 并 `Flush`，再把任务写入 `r.resolved` + `r.queue` 等待 300ms 防抖。
  2. 若 300ms 窗口内（或 `drainQueue` 因 `fetchMeta` 失败回退 `align` 时）收到目录变更或 `KindOverflow` 触发 `align()`，L1014-1019 会直接清空 `r.queue` 和 `r.resolved`。
  3. 由于 `d.Entries[rel]` 的远端元信息与快照一致，`align()` 不会重新下载；而 `d.Conflicts`/`d.Failed` 已被清空，用户操作永久丢失。
- **修复建议**：`align()` 保留 `r.resolved`（及其对应 `r.queue` 键），或在全量对账前后显式消费 `r.resolved`。

### H2. 镜像删除在首轮 `FirstRound` 硬拒绝后未清空 `r.pendingDel`，导致事件路径删除永久卡死
- **位置**：`internal/sync/ctrl.go:1388-1404`（`maybeDelete`）、`internal/sync/ctrl.go:797, 849-861`（`drainQueue`）
- **问题与触发**：
  1. 开启 `mirror_delete` 的规则启动时若远端在离线期间已有文件删除，首轮 `align()` 填充 `r.pendingDel` 后进入 `maybeDelete()`。
  2. `EvaluateDeleteGate` 因 `FirstRound=true` 返回硬拒绝（`Allowed=false, NeedsConfirm=false`），`maybeDelete()` 把 `DeleteNeedsConfirm` 置 `false` 后直接返回，但未清空 `r.pendingDel`。
  3. 后续所有远端删除事件进入 `drainQueue()` 时，`priorPending >= 1` 恒成立，导致 `canEval := newDels > 0 && priorPending == 0 && ...` 恒为 `false`，事件路径既不执行删除也不再弹窗确认，直至发生一次新的全量 `align()`。
- **修复建议**：`maybeDelete()` 在 `!res.Allowed && !res.NeedsConfirm`（硬拒绝）时清空 `r.pendingDel = nil` 并调用 `r.refreshDeleteFingerprint()`（保留 `d.Entries` 供下次完整对账重新评估）。

### H3. `ConfirmDeletes()` 在调用方 goroutine 直接执行 `executeDeletes()`，与 `loop()` 和 `Stop()` 并发竞争
- **位置**：`internal/sync/ctrl.go:1381-1455`（`ConfirmDeletes` / `executeDeletes`）
- **问题与触发**：
  - 与 `ResolveConflict`/`RetryFailed` 走队列由 `loop()` 串行执行不同，`ConfirmDeletes()` 在锁外直接调用 `c.executeDeletes(r, final)`：
    1. 若确认期间远端重建了同名文件且 `loop()` 正在下载并 `os.Rename`，`executeDeletes()` 可能在旧 stat 通过后删掉刚下载的新文件并清除基线。
    2. `Stop()` 仅等待 `r.done`（`loop()` 退出），不等待 `ConfirmDeletes()`；规则停用/删除或重启后，`ConfirmDeletes()` 仍可能继续删本地文件并刷盘。
- **修复建议**：将用户确认的删除批次挂到规则运行时字段（如 `r.confirmedDel`）并唤醒 `loop()` 串行执行，每次删除前检查 `r.isCanceled()`。

### H4. SFTP 传输所有写路径均静默丢弃目标文件 `Close()` 错误
- **位置**：
  - `internal/sftp/gosftp.go:946`（`Put`）
  - `internal/sftp/gosftp.go:1022`（`putNonAtomic`）
  - `internal/sftp/gosftp.go:1458`（`putFileAtomic`）
  - `internal/sftp/copy.go:239`（`copyFileToLocal`）
  - `internal/sftp/copy.go:304`（`getNonAtomic`）
- **问题与触发**：所有上传/下载目标句柄均写为 `_ = wf.Close()` 或 `_ = f.Close()`。在 NFS/SMB/FUSE、磁盘配额或 SFTP 远端缓冲写（`SSH_FXP_CLOSE`）场景下，延迟落盘错误（`ENOSPC`/`EDQUOT`/`EIO`）只在 `Close()` 返回；忽略它会导致把残缺 `.part` 原子重命名为最终文件并报告成功（`internal/localfs/copy.go:185` 已正确处理，SFTP 遗漏）。
- **修复建议**：捕获目标句柄的 `Close()` 返回值，若主拷贝无错而 `Close()` 报错则中止提交并返回错误（本地文件错误用 `wrapLocalIO` 包装）。

### H5. `GoBackend.Home` 和 `ListMany` 将死会话归还空闲池，且 `ListMany` 静默吞掉传输断线错误
- **位置**：`internal/sftp/gosftp.go:287-299`（`Home`）、`internal/sftp/gosftp.go:334-367`（`ListMany`）
- **问题与触发**：
  1. `Home()` 使用 `defer g.pool.Release(s, true)`，即使 `s.Conn == nil` 或 `Getwd()` 断线失败也会把坏会话放回空闲池。
  2. `ListMany()` 循环内从未将 `reusable` 置 `false`。当连接中断（`io.EOF` / `ErrSSHFxConnectionLost`）时，`ReadDirContext` 与 `Stat` 均报错并被 `continue` 吞掉，方法返回 `(空/部分 map, nil)` 并将死会话归还空闲池，导致 `Search` 静默返回空结果并污染后续请求。
- **修复建议**：`Home()` 出错时 `reusable = false`；`ListMany()` 判断错误是否为 `*sftp.StatusError`，若为底层传输/连接错误则置 `reusable = false` 并立即返回 `&TransferError{...}`。

### H6. `BatchBackend` 的 `stderrListFailure` 漏匹配 OpenSSH `remote readdir` 错误，将无权限目录误判为空目录
- **位置**：`internal/sftp/listmany_parse.go:25-49`（`parseListMany`）、`internal/sftp/listmany_parse.go:100-119`（`stderrListFailure`）
- **问题与触发**：当远端目录存在但 `chmod 000` 无读权限时，OpenSSH `sftp` 在 stderr 输出 `remote readdir("<path>"): Permission denied`（或 `remote readdir "<path>" failed`）且 stdout 对应块为空。`stderrListFailure` 只匹配 `Can't ls:` / `Couldn't ls:`，导致 `parseListMany` 返回 `res[p] = []Item{}`（空目录）而非缺席（未知），违反同步与搜索的安全契约。
- **修复建议**：在 `stderrListFailure` 中补充匹配 `remote readdir("...")`、`remote readdir "..." failed` 及 `Couldn't read directory "..."`。

### H7. 隧道 `StopTunnel` 与 `StartTunnel` 并发时错误持久化 `Enabled: true`；`Update*` 与 `Start*` 存在 TOCTOU 竞态
- **位置**：`internal/forward/ctrl.go:255-260`、`app.go:903-952`（`UpdateTunnel`）、`app.go:1005-1026`（`StartTunnel`）、`app.go:2376-2489`（`UpdateSyncRule`/`StartSyncRule`）
- **问题与触发**：
  1. `StartTunnel(id)` 阻塞在 `trySpawn` 时若并发执行 `StopTunnel(id)`，`Ctrl.Start` 的 `!adopted` 分支杀掉新进程后返回 **`nil`**；`App.StartTunnel` 误以为启动成功，调用 `setTunnelEnabled(id, true)` 并落盘，导致已停止隧道被持久化为启用（下次启动自动连接）。
  2. `UpdateTunnel` 若见 `wasEnabled == false` 会跳过 `fc.Stop(t.ID)`；并发中的 `StartTunnel` 基于旧配置启动完成后会把**新配置**标为 `Enabled: true`，实际运行的却是**旧配置**进程（`StartSyncRule`/`UpdateSyncRule` 存在同类窗口）。
- **修复建议**：`Ctrl.Start` 被取消时返回 `ErrStartCancelled` 并在 `App.StartTunnel` 中提前返回；`UpdateTunnel` 始终调用 `fc.Stop`；`set*Enabled` 在锁内校验配置快照/版本号未变，否则停掉陈旧进程。

### H8. `sshconn` 控制目录位于共享 `/tmp` 固定路径、存在 `%C` 令牌破坏、`AF_UNIX` 路径长度溢出且缺少 `--`
- **位置**：`internal/sshconn/sshconn.go:19-32`（`ControlDir`/`ControlPath`）、`internal/sshconn/sshconn.go:41-96`（`EnsureMaster`/`masterAlive`/`Exec`）
- **问题与触发**：
  1. `/tmp/sshore-sftp-ctrl` 为多用户共享固定名且未验证属主与 `0700` 权限，多用户系统上存在预占/劫持风险。
  2. `url.PathEscape` 对非 ASCII 字符产生 `%C0`..`%CF`，OpenSSH 会将 `%C` 当令牌展开，导致 Go 侧 `os.Remove` 与 `ssh` 实际 socket 路径不一致。
  3. 长 host/user 或长 `TMPDIR`（如 macOS）会超出 `sun_path`（104/108 字节）上限导致 ControlMaster 失败。
  4. `EnsureMaster`/`masterAlive`/`Exec` 传参未在 `host` 前加 `--`。
- **修复建议**：改用按 UID 隔离目录（优先 `XDG_RUNTIME_DIR` 或 `sshore-sftp-ctrl-<uid>` 并校验属主/权限）；socket 名改用定长 `cm-<sha256前16位>.sock`；所有 `ssh` 调用在 `host` 前加 `--` 并校验 `host`/`user`。

### H9. `startup()` 在释放 `cfgMu` 后无锁修改并保存 `a.cfg`，与前端并发 IPC 存在数据竞争与丢更新风险
- **位置**：`app.go:237-273`（`(*App).startup`）、`app.go:1882`（`(*App).ListPresets`）
- **问题与触发**：`startup()` 在 L248 解锁 `a.cfgMu` 发布 `a.cfg` 后，L253-256 无锁调用 `config.MigrateLegacyRecents(cfg)` 修改 `a.cfg` 并直接调用 `config.SaveConfig(p, cfg)`（绕过 `cfgMu` 和 `saveMu`）；L260 无锁写入 `a.presetsPath`，与前端 `ListPresets()` 存在数据竞争。
- **修复建议**：在获取 `a.cfgMu` 发布之前对局部变量 `cfg` 完成迁移与落盘，并在锁内赋值 `a.presetsPath`。

### H10. Windows 剪贴板 `SetFiles` 缺少 `runtime.KeepAlive(data)`，存在 GC 悬空指针风险
- **位置**：`internal/clipboard/clipboard_windows.go:97-103`（`SetFiles`）
- **问题与触发**：`procRtlMoveMemory.Call(ptr, uintptr(unsafe.Pointer(&data[0])), uintptr(len(data)))` 不是编译器特殊识别的 `syscall.Syscall*` 内建调用，且之后不再引用 `data`，GC 可在内存拷贝前回收 `data`；此外 L98 丢弃了 `Call` 返回的 `unlockErr`，转而在未锁 OS 线程的情况下再次调用 `windows.GetLastError()`。
- **修复建议**：在 `procRtlMoveMemory.Call` 后立即调用 `runtime.KeepAlive(data)`，并用 `unlockErr != windows.ERROR_SUCCESS` 判断 `GlobalUnlock` 错误。

### H11. 自升级 `Service.Check()` 完成路径缺少 `s.checkSeq == mySeq` 守卫，被取消的旧检查可覆盖新状态
- **位置**：`internal/update/service.go:346-420`（`(*Service).Check`）
- **问题与触发**：当检查 #1 通过 `ctx.Err()` 后、获取 `s.mu` 前，若 `Reconfigure` 取消旧代且手动检查 #2 接管完成并进入下载（`StateDownloading`），检查 #1 随后获取 `s.mu` 会直接调用 `s.setLocked(...)` 覆写正在下载或已就绪的状态，破坏单下载互斥。
- **修复建议**：在 `Check()` 每次获取 `s.mu` 写入状态前统一检查 `if s.checkSeq != mySeq { s.mu.Unlock(); return s.Info(), nil }`。

### H12. 前端：`SettingsDialog` 打开时未捕获焦点且未阻止键盘冒泡，SFTP 快捷键穿透并可在弹窗背后静默删文件
- **位置**：`frontend/src/components/SettingsDialog.vue:36-38`、`frontend/src/views/SftpView.vue:1088-1091`、`frontend/src/App.vue:105-114`
- **问题与触发**：
  1. 在 SFTP 页选中文件后点击侧栏「⚙ 设置」，`SettingsDialog` 的 `.ui-overlay` 没有 `tabindex="-1"` 也不主动聚焦，焦点停留在侧栏按钮上。
  2. 按 `Delete` 穿透至 `SftpView.onKeydown` 打开「确认删除」`AppDialog`。
  3. 两者同为 `z-index: 2000` 且 `SettingsDialog` 在 DOM 中更靠后，删除确认框**完全被设置弹窗遮挡**却自动获取了焦点；用户再按 `Enter` 会在看不见确认框的情况下静默删除选中文件。
- **修复建议**：给 `SettingsDialog` 的 `.ui-overlay` 加上 `tabindex="-1"`、打开时聚焦并添加 `@keydown.stop`（同时在 `SftpView.onKeydown` 中守卫是否存在打开的 `.ui-overlay`）。

### H13. 前端：`askConflict` 未结算已挂起的 Promise 且从不清空 `conflict.resolve`
- **位置**：`frontend/src/views/SftpView.vue:845-854`
- **问题与触发**：与已加固的 `openDialog`/`settleDialog` 不同，当冲突弹窗已打开时若再次触发冲突（如系统拖入文件），`askConflict` 直接覆盖 `conflict.resolve`，导致前一个操作的 `await askConflict(...)` 永久挂起。
- **修复建议**：新建 Promise 前先结算旧 `conflict.resolve(null)`，并在 `onConflictConfirm`/`onConflictCancel` 中先将 `conflict.resolve` 置 `null` 再调用。

### H14. 前端：本地递归搜索失败会误触发远端 SSH 探活与重连
- **位置**：`frontend/src/components/SearchOverlay.vue:69-75`、`frontend/src/views/SftpView.vue:1678`
- **问题与触发**：本地面板打开深搜发生错误时，`SearchOverlay` 无条件 `emit('failed', e)`，直接触发 `SftpView.remoteOpFailed`，导致本地错误触发远端 `SftpProbe` 甚至断开重连。
- **修复建议**：仅在 `props.scope === 'remote'` 时触发 `failed` 事件（或在 `SftpView` 中区分本地/远端失败处理）。

---

## 三、中危问题（M）

### 后端与跨平台
- **M1. `TransferError.Error()` 在 `s.Proc.StderrText()` 非空时完全丢弃 `e.Err`**（`internal/sftp/api.go:68-78`）：长驻 SSH 会话一旦产生过任何告警/Banner（如 `Warning: Permanently added...`），后续所有真实 SFTP 错误（如 `permission denied`）都会被旧告警文本遮蔽。
- **M2. `validatePartPathForTarget` 误拒自身生成的合法退化短 `.part` 名**（`internal/sftp/partname.go:132-146`）：`PartName` 按实际 `shortID(id)` 长度（常为 8 字节）决定是否退化，校验函数却按 `len("anon")`（4 字节）反推，导致目标路径 169–172 字节（或含多字节 UTF-8）时续传被自己拒绝。
- **M3. `shortID(id)` 未净化路径分隔符与非法文件名字符**（`internal/sftp/partname.go:29-37`）：`TransferRequest.ID` 含 `/`/`\`/`..` 会污染 `.part` 路径；应过滤为 `[A-Za-z0-9_-]`。
- **M4. `scanTree` 未跳过远端非软链特殊文件（FIFO/socket/设备），`GoBackend.Put` 未拒绝本地 FIFO/目录**（`internal/sftp/copy.go:513-532`、`internal/sftp/gosftp.go:793-801`）：打开 FIFO 会永久阻塞并占死唯一传输槽位 `p.queue`。
- **M5. `GoBackend.RemoveRecursive` 未拦截路径中的 `..` 分量**（`internal/sftp/gosftp.go:1534-1537`）：与已加固的 `BatchBackend.RemoveRecursive`（`batch.go:845-856`）不一致，应抽共享校验函数。
- **M6. `Pool.Probe` 对假死空闲连接超时加倍（10s 而非 5s）**（`internal/sftp/session.go:360-367`）：`ReadDirContext` 本身超时后 `cctx.Err() != nil` 成立，代码又对同一假死会话重试了一次 5s。应在 `AcquireList` 返回后、`ReadDirContext` 调用前判断 `cctx.Err()`。
- **M7. `searchBFS` 命中恰好等于 `limit` 时误报 `Truncated=true`，且未 `path.Clean(root)` 污染 `Hit.Path`**（`internal/sftp/search.go:53-100`）：本地搜索已修复，远端 `searchBFS` 遗漏同步。
- **M8. `InotifySource.handleStdout` 先于 `ParseInotifyLine` 做诊断关键字子串匹配**（`internal/watch/inotify.go:223-243, 254-305`）：路径/文件名含 `upper limit`、`failed to watch`、`watches established` 等子串会被误判为 inotify 致命错误或丢弃事件。
- **M9. `update.sh` 比较 `wc -c` 输出未剥除空白，macOS/BSD 升级步骤 3 必败**（`internal/update/scripts/update.sh:70-71`）：BSD `wc -c < file` 带前导空格，需 `tr -d '[:space:]'`。
- **M10. `Service.StartDownload()` 未校验零值 `s.rel`**（`internal/update/service.go:516-545`）：启动恢复磁盘 `StateReady` 后若安装失败再点重试下载，会以空 `Release{}` 误报「本平台暂无可用包」。
- **M11. `PickArchive()` 用 `strings.Contains` 匹配 `goarch` 导致 `arm` 误匹配 `arm64`**（`internal/update/asset.go:10-24`）：应按分隔符分词做精确 token 匹配。
- **M12. `main.go` 延迟 1s 的 `AutoStartEnabled` 忽略 `ctx.Done()`**（`main.go:57-61`）：1 秒内关闭应用会在 `OnShutdown` 之后继续拉起子进程导致孤儿进程泄漏。
- **M13. `SftpSearch`/`LocalSearch` 的 `defer a.SearchCancel(req.ID)` 会误取消复用同 ID 的新搜索**（`app.go:1750-1806`）：`trackSearch` 应按唯一令牌清理，仅删除自身记录。
- **M14. `forward.Ctrl.Start` 未将 `StateReconnecting` 视为占用态**（`internal/forward/ctrl.go:196-206`）：重连期间再次 `Start` 会覆盖 entry 但不关闭旧 `p.cancel`，两个循环竞争绑定端口。
- **M15. `config.includeGlobs` 未剥离 Windows `\r\n` 的 `\r`**（`internal/config/parser.go:68-107, 220`）：Windows 上 CRLF 格式的 `~/.ssh/config` 中 `Include` 指令静默失效。
- **M16. `RenameLocal` 在 Windows/macOS 上拒绝仅改大小写的目录重命名**（`app.go:1627-1657`）：大小写不敏感文件系统上 `os.Lstat(newPath)` 命中原目录，缺少 `os.SameFile` 判断放行。
- **M17. `osutil.NewCtxRunner` 未设置 `cmd.WaitDelay`**（`internal/osutil/runner.go:44-65`）：超时杀直接子进程后，若孙进程仍持有管道写端，`cmd.Run()` 会永久阻塞。

### 前端交互与状态
- **M18. `LogPanel` 达到 1000 条上限后自动滚动永久失效**（`frontend/src/components/LogPanel.vue:69-73`、`frontend/src/stores/logs.js:30-32`）：满 1000 条后每次 push+splice 保持 `.length === 1000`，watch 不再触发。
- **M19. `SearchOverlay` 关闭时未递增 `seq`**（`frontend/src/components/SearchOverlay.vue:53-107`）：关闭后立刻重开，前一次取消搜索的迟到响应仍满足 `id === 's' + seq`，覆盖新结果。
- **M20. `FilePane` 批量下拉菜单（`.bmenu`）点击外部、失焦或按 `Esc` 均不关闭**（`frontend/src/components/FilePane.vue:100-115, 269-274`）。
- **M21. `handleSystemDrop` 中 `await StatPaths(paths)` 无 `try/catch` 且调用点未接 `.catch()`**（`frontend/src/views/SftpView.vue:1223-1231`）：失败会触发全局红条 `⚠ 界面错误`。
- **M22. `ForwardView` 刷新成功后不清空 `loadError`，且在 `<KeepAlive>` 切走后仍持续响应 `logStore.$subscribe` 发 IPC**（`frontend/src/views/ForwardView.vue:50-55, 101-115`）。
- **M23. `SftpView` 首次挂载时 `syncConnection()` 早于 `loadHosts()` 完成而直接早退**（`frontend/src/views/SftpView.vue:1270-1271, 1317-1320`）：首次进入时已连接的后端主机仍显示未连接。
- **M24. `SftpView.cleanItem` 缺少并发防抖**（`frontend/src/views/SftpView.vue:189-206`）：双击「清理」会并发发两次删除，第二次失败并可能误触发远端探活。
- **M25. `UpdateSection` 的 `skip()`/`clearSkip()` 未捕获 `settings.load()` 异常，且卸载时未清理 `commitSource` 500ms 定时器**（`frontend/src/components/UpdateSection.vue:48-55, 133-141`）。

---

## 四、低危与体验打磨（L）

1. **`FilePane` 过滤高亮时丢失文件/文件夹图标（`📁`/`📄`）**（`frontend/src/components/FilePane.vue:253-256`）：输入过滤词后进入 `v-if="hit(it.name)"` 分支，漏渲染图标前缀。
2. **`useSettingsStore.load()` 将 `null`/`""` 强转为 `0` 静默关闭更新轮询**（`frontend/src/stores/settings.js:104`）：JS 中 `Number(null) === 0`、`Number('') === 0`。
3. **`ValidateTunnel` 与 `importer` 未校验 `Tunnel.Port` 范围（`0..65535`），`-D` 导入静默忽略多余分段**（`internal/forward/validate.go:19-39`、`internal/importer/parser.go:210-224`）。
4. **`internal/sync/ctrl.go` 对本地路径误用 POSIX `path.Join`/`path.Base`**（`internal/sync/ctrl.go:325, 1179`）：Windows 下日志打印整条路径而非文件名。
5. **`BatchBackend.CloseAll` 在 Windows 上仍执行 Unix 专用的 `ssh -O exit` 且不清理 `c.active`**（`internal/sftp/batch.go:96-103`）。
6. **`parseModTime` 对 `MMM DD HH:MM` 一律赋当前年份，跨年会算出未来日期**（`internal/sftp/parser.go:146-152`）。
7. **`GoBackend.SetJournalDir` 写入 `g.journal` 与并发传输/恢复读取存在数据竞争**（`internal/sftp/gosftp.go:250-257`）。
8. **`internal/update/lock_windows.go` 未锁 OS 线程即调用 `windows.GetLastError()`**（`internal/update/lock_windows.go:27-35`；`CreateMutex` 的 `err` 已带 `ERROR_ALREADY_EXISTS`）。

---

## 五、建议修复顺序

1. **第一批（数据一致性与安全）**：`C1`、`H1`–`H6`、`H8`、`H10`
2. **第二批（生命周期与并发竞态）**：`H7`、`H9`、`H11`–`H14`
3. **第三批（跨平台边界与错误诊断）**：`M1`–`M17`
4. **第四批（前端交互打磨与低危清理）**：`M18`–`M25`、`L1`–`L8`

---

## 六、新增需求与交互改进（待设计与实现）

以下为本轮新增的功能与体验打磨需求（暂未动手修改，先落盘记录现状与实现要点）：

### N1. 端口转发日志展示转发内部信息
- **现状**：`internal/forward/ctrl.go:46-88`（`BuildArgs`）启动 `ssh -N` 时未开启 verbose/debug 级别日志（默认 `LogLevel=INFO`）。除连接失败或绑定错误外，OpenSSH 对正常建连、端口监听、实际转发连接进入/关闭、单条 channel 转发失败等内部事件几乎完全静默，用户在转发日志面板中看不到任何转发内部动态。
- **需求目标**：在端口转发日志中可以看到转发的内部信息（如监听建立、每次转发连接/channel 请求、远端连接拒绝或超时、认证/跳板机建立等关键过程信息）。
- **设计要点**：
  - 评估在 `BuildArgs` 中增加 `-v` 或 `-o LogLevel=VERBOSE` / `DEBUG1`（或提供规则/全局诊断日志级别开关），确认不同 OpenSSH 版本（Linux / Windows）下输出的 stderr 行格式。
  - 在 `internal/forward/ctrl.go` 的日志采集回调中做好行过滤与级别归类（`sshLineLevel`）：保留并突出高价值转发内部事件（如 `Local connections to ... forwarded to ...`、`Connection to port ... forwarding to ... requested`、`direct-tcpip: listening port ...`、`channel N: open failed: ...`、`Authenticated to ...` 等），避免底层加密协商/算法枚举等纯噪音刷爆 1000 条环形日志缓冲，且不要把正常的 `debug1:` 信息误标为 `error`。

### N2. SFTP 右键菜单项增加区分明显的背景色
- **现状**：`frontend/src/components/ContextMenu.vue:12-28`、`MenuSubmenu.vue:85-99` 与 `frontend/src/views/SftpView.vue:1620-1665` 中，右键菜单所有按钮（含传输、复制、编辑、危险删除、刷新）均为透明底色（`background: none`），悬浮高亮与整体面板也偏平淡，视觉区分度不足。
- **需求目标**：为 SFTP 右键菜单项增加区分明显的背景色（及悬停反馈），让不同类别/状态的菜单项（以及菜单项与背景面板之间）一目了然。
- **设计要点**：
  - 在 `frontend/src/style.css` 中同时兼容深色/浅色两套主题（`dark` / `light`）定义清晰的菜单项语义色 token（如主操作/传输类、常规操作类、危险删除类、禁用态的底色与 hover 背景色，并适当拉开项间距或分组底色对比）。
  - 同步覆盖主菜单（`ContextMenu.vue`）与「复制 ▸」二级子菜单（`MenuSubmenu.vue`），并确保禁用项（`:disabled`）保持置灰且 hover 不误亮。

### N3. SFTP 传输日志（传输队列）与底部日志合并为同一位置的 Tab，并自动切换到最新活动 Tab
- **现状**：`frontend/src/views/SftpView.vue:1615-1619` 中，`<TransferQueue>` 与 `<div class="splitter">` + `<LogPanel>` 纵向堆叠在双栏文件面板下方，分别占据独立空间（`.queue` 固定 `max-height: 140px`，底部 `.logpane` 另占 `logHeight`），挤压文件浏览区域且用户需在两处来回查看。
- **需求目标**：
  1. 将 SFTP 页的**传输日志（`TransferQueue`）**与**底部操作日志（`LogPanel`）**合并到同一个底部区域，共享可拖拽调整高度的 `splitter`，通过 Tab 页签（如「传输」/「日志」，可带进行中/失败计数或未读角标）切换。
  2. **自动切换到活动的最新 Tab**：当有新的传输任务开始或状态推进时，自动切到「传输」Tab 并定位到最新项；当有新的 SFTP 日志产生时，自动切到「日志」Tab 并自动滚动到最新一行。
- **设计要点**：
  - 解决两类事件并发时的抖动/抢焦问题：一次传输往往同时写入传输队列并产生 SFTP 日志，需明确切换策略（例如按最新活动时间戳/事件来源区分，或传输启动/进行中以传输 Tab 为主、独立操作/报错日志触发切回日志 Tab，或设置短防抖避免频繁闪烁）。
  - 同步修复 `M18`（`LogPanel` 达到 1000 条上限后 `visibleLogs.value.length` 恒定导致自动滚动失效），确保切换或新日志到达时始终滚到最新一条；`TransferQueue` 合并进统一面板后移除其 `max-height: 140px` 硬限，改为充满 Tab 内容区高度并随新项自动滚到底部。


---

## 七、独立复核修订与分批执行记录（2026-12-22）

### 1. DSH 独立复核结论（`work/Muse-Glimmer-1.5-30B`）
- **删除误报（2 项）**：
  - `H10`（Windows 剪贴板 `SetFiles`）：`x/sys v0.47.0` 的 `windows.LazyProc.Call` 已带 `//go:uintptrescapes` 且已 `runtime.LockOSThread()`，误报已排除。
  - `L2`（`settings.js:104`）：行号与语义不成立，已排除。
- **补充遗漏并纳入修复（4 项）**：
  - `sync.Ctrl.Stop` 超时保留 `c.run[id]` 并在 `loop` 延迟退出时自清理；
  - `align()` 不在 `ScanTree` 成功前清空 `r.queue`/`r.resolved`；
  - `sshconn.EnsureMaster` 增加互斥保护；
  - `SyncRule.User` 补充字符与前缀校验。

### 2. 分批执行与验收（DSH `work/Muse-Glimmer-1.5-30B` `reasoningEffort=high` 串行执行，主代理逐批 diff 审核）
- **Batch 4（前端缺陷 + N2 + N3 + M18）**：完成。`cd frontend && npx vitest run`（64 文件 / 683 用例全绿）+ `npm run build` 通过。
- **Batch 1（Sync & Watch：C1、H1–H3、Stop 超时自清理、User 校验、M8、L4）**：完成（审核发现并补修了 `loop` 延迟退出自清理 `c.run[id]`）。`go test -race -count=1 ./internal/sync/... ./internal/watch/...` 与 `go vet` 通过。
- **Batch 2（SFTP & SSHConn：H4–H6、H8、M1–M7、L5–L7）**：完成。`go test -race -count=1 ./internal/sftp/... ./internal/sshconn/...`、`go vet` 及 Windows/macOS 交叉编译通过。
- **Batch 3（Core、Forward N1、Config、Importer、OS、Update：N1、H7、H9、H11、M9–M17、L3、L8）**：完成。全仓 `go test -race -count=1 ./...`、`go vet ./...` 及 `GOOS=windows GOARCH=amd64 go build ./...` 全部通过（注：本机未安装 `shellcheck`，`update.sh` 改动仅 `tr -d '[:space:]'` 管道）。
