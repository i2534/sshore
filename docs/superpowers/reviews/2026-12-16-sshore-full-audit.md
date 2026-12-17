# sshore 全项目审核报告（2026-12-16）

- **审核范围**：Go 后端全部模块（`main.go`、`app.go`、`internal/*`）、Vue 3 前端（视图 / 组件 / store / utils）、工程构建与 CI、测试套件
- **审核方式**：四路并行只读静态审查（顶层与转发配置 / SFTP / 同步监控与升级 / 前端与工程）+ 主代理复核源码，未执行写盘测试
- **独立复核**：2026-12-17 由全新只读 subagent 逐条核对源码；复核结论与修订已并入本文件（见文末「六、独立复核补充发现」）
- **基础状态**：git HEAD = 31748d5，工作区干净（仅 `?? .audit/` 未忽略）
- **说明**：行号基于 2026-12-16 工作树；本报告仅记录问题与建议，不修改业务代码。

---

## 严重级别说明

- **H（高危）**：数据丢失/损坏、静默失败、安全边界绕过、核心功能不可用、进程/资源泄漏。
- **M（中危）**：并发竞态、状态错乱、可靠性与跨平台缺陷、需要明确设计的边界。
- **L（低危/工程）**：打磨项、文档不一致、构建/CI/测试质量问题。

---

## 一、高危问题（H）

### H1. 目录传输枚举触达“降级阈值”时直接停止扫描，静默丢失未枚举文件却报「完成」
- **位置**：`internal/sftp/copy.go:394-405, 473-531`（`scanTree`）、`internal/sftp/gosftp.go:1216-1288`（`scanLocalTree`）、`internal/sftp/gosftp.go:561-660`（`GetTree`）
- **问题**：文件数 `> 20000` 或扫描耗时 `> 5s` 时，`scanTree` 直接返回已枚举子集（丢弃队列中未扫目录），`scanLocalTree` 返回 `fs.SkipAll` 提前终止；`GetTree`/`PutTree` 随后只传这部分文件并返回 `nil` 成功，UI 显示「完成」。慢链路或大目录会造成静默少传文件的数据丢失。
- **复核修正**：该行为是 D16 规格的明文设计（`docs/superpowers/specs/2026-09-18-sftp-gosftp-transport-design.md:265-268`），`internal/sftp/tree_test.go:209-250`、`704-745` 属于**有意断言该设计**，不是实现违反规格。因此仍保留最高优先级，但应定性为「**设计缺陷/需重审**」（未枚举文件是未传输、不是被删，但后果仍是静默不完整复制且返回成功）。
- **建议**：D16 的“降级”只应让分母（总大小/总文件数）未知（`-1` 不定进度），不能停止枚举丢弃文件；若设硬上限，必须返回明确错误而非成功。

### H2. 远端同步的删除确认闸门可被后续任意文件事件绕过，未确认即静默删除本地文件
- **位置**：`internal/sync/ctrl.go:526-532`（`drainQueue`）、`internal/sync/ctrl.go:924-956`（`maybeDelete`）、`internal/sync/delete_gate.go:35-45`（`EvaluateDeleteGate`）
- **问题**：`align` 调用 `maybeDelete(r, len(snap.Entries))`（`CountKnown=true`），待删数达到相对阈值（`n*2 >= PrevCount` 且 `n < 10`）时挂起并置 `DeleteNeedsConfirm=true`。随后收到任意文件事件时 `drainQueue` 末尾见 `len(pendingDel)>0` 即调用 `maybeDelete(r, -1)`；此时 `CountKnown=false`，相对阈值和 `CurCount==0 && PrevCount>0` 防掉线分支均被跳过，只看 `n>=10`，直接 `Allowed=true` 执行 `executeDeletes` 删除挂起等待确认的本地文件。
- **建议**：区分“已挂起等待确认的批次”和“增量事件”；`DeleteNeedsConfirm` 为真时 `drainQueue` 不得以 `CountKnown=false` 放行删除，直到用户确认或下一轮完整 `align` 重评。

### H3. 同步事件路径不做远端元信息 diff，且重连不清空队列，导致 `keep_local` 被覆盖或远端存活文件被删
- **位置**：`internal/sync/ctrl.go:316-375`（`loop`）、`477-533`（`drainQueue`）、`781-812`（`applyAction`）、`internal/sync/decide.go:73-114`（`Decide`）
- **问题**：
  1. 冲突裁决选 `keep_local` 后，`ResolveConflict` 把当前远端/本地元信息记为基线。后续收到该路径重复/延迟事件时 `drainQueue` 不比较 `ent.RemoteSize/RemoteMTime` 是否变化，直接 `Decide`；因本地与基线 `Local*` 一致返回 `ActionGet`，用远端旧文件覆盖用户保留的本地文件。
  2. 断线重连后 `r.queue` 不清空；或文件在远端删除后立即重建。`fetchMeta` 已查到远端文件存在，但 `applyAction` 仍把原始 `KindDelete` 传给 `Decide`，而 `Decide` 的 `KindDelete` 分支不检查远端是否存在，直接判 `ActionDelete` 删除本地文件。
- **建议**：重连/全量对账前清空 `r.queue`；`KindDelete` 若 `metas[rel] != nil` 转为写入处理；非删除事件远端元信息与 `ent.Remote*` 一致且已有基线时跳过。

### H4. Windows 本地落盘路径穿越守卫不完整（尾随空格/点分量、保留设备名、软链/Junction 递归）
- **位置**：`internal/sftp/copy.go:32-52`（`validateRemoteRel`）、`internal/sync/paths.go:28-70`（`SafeRelPath` / `LocalTarget`）、`internal/localfs/copy.go:16-42`、`app.go:1184-1202`（`CopyLocal`）
- **问题**：
  1. 仅词法判断 `comp == ".."`，未拦截尾随空格/点分量（如 `".. /evil"`、`".. ."`）。Windows Win32 会剥离尾随空格/点，解析成 `".."` 逃出本地根目录；也未拦截 Windows 非法字符 `<>"|?*` 与保留设备名（`CON`/`NUL`/`AUX`/`COM1` 等）。
  2. `CopyLocal` 只做词法 `filepath.Abs` + `IsSubPath`，不解析符号链接/Junction。触发条件是**目标路径 dst 含指向 src 内部的符号链接/Junction**：`localfs.Copy` 对源条目先 `os.Lstat`（符号链接直接跳过），但会先 `os.MkdirAll(dst)` 把新目录建在源树内，随后 `ReadDir(src)` 把刚建出的目录当子项继续复制，形成自我递归。
- **建议**：逐分量拒绝尾随空格/点、Windows 保留设备名与非法字符；`CopyLocal` 先 `filepath.EvalSymlinks` 再做子树校验。

### H5. 配置文件损坏且备份失败（或读取权限失败）时，启动迁移会用空配置覆盖原文件
- **位置**：`app.go:121-152`（`loadOrBackupConfig` / `startup`）、`internal/config/store.go:320-327`（`MigrateLegacyRecents`）
- **问题**：`loadOrBackupConfig` 在解析失败后尝试写 `.bak`，但即便读取/备份失败仍返回 `DefaultAppConfig()`（`LegacyMigrated=false`）。`startup()` 第 150 行 `MigrateLegacyRecents(cfg)` 恒返回 `true`，第 151 行立即 `SaveConfig` rename 覆盖磁盘原始配置为空配置。且 `a.cfgLoadErr` 只在 `Init` 发一次 `log` 事件，早于前端订阅，界面无提示。
- **建议**：备份失败时禁止自动落盘并跳过迁移写盘；提供前端挂载后可拉取或补发的配置错误提示。

### H6. 导入器产出的 IPv6 方括号 `ListenBind` 与 `CheckLocalPort` 不兼容，导入的 IPv6 本地/动态隧道必启动失败
- **位置**：`internal/importer/parser.go:104-123, 195, 218`、`internal/forward/portcheck.go:14-20`、`internal/forward/ctrl.go:260-262`
- **问题**：导入 `ssh -L "[::1]:8080:db:80" host` 时 `ListenBind` 存为 `"[::1]"`（测试已固化）。`CheckLocalPort` 用 `net.JoinHostPort("[::1]", "8080")` 拼出 `"[[::1]]:8080"`，`net.Listen` 恒报错返回 `false`，隧道启动报 `local port [::1]:8080 already in use`。另外 `BuildArgs` 只给 `ListenBind` 补方括号，手工填 `TargetHost="::1"` 会拼出非法 `-L` spec。
- **建议**：统一内部表示，剥离外层方括号存裸地址（`::1`），并在 `CheckLocalPort`/`BuildArgs` 对称归一化。

### H7. 并发启动/停止隧道与同步规则存在竞态，可泄漏孤儿进程或使运行态与配置脱节
- **位置**：`internal/forward/ctrl.go:185-251`、`internal/sync/ctrl.go:190-251`、`app.go:715-847, 1929-2032`
- **问题**：
  1. `forward.Ctrl.Start` 检查后释放 `c.mu`，再重新加锁直接覆盖 `c.procs[t.ID] = entry`；并发调用后一个覆盖前一个 entry，前一个 ssh 孤儿无法 Stop/OnShutdown。
  2. `sync.Ctrl.Start` 同样先查后写；`sync.Ctrl.Stop` 不等待 `loop` 退出，删除规则后旧 `loop` 仍可能 Flush 重建 `sync-<id>.json` 或与新 loop 并发写状态/本地文件。
  3. `app.go` 启停先读整条 struct 快照，锁外耗时启停后用旧 struct 整条覆盖回 slice，覆盖并发 `Update*` 的新字段。
- **建议**：启动在首个临界区占位；`sync.Ctrl.Stop` 加完成信号等待 loop 退出；app 层启停只按 ID 更新 `Enabled` 布尔字段。

### H8. SFTP 视图异步操作未绑定主机快照，切主机后会把在途传输/删除/重命名打到新主机
- **位置**：`frontend/src/views/SftpView.vue:90-135`（`dispatchTransfer`）、`904-945`（`removeSelected`）、`1117-1183`（`onMoveDrop`）、`269-348`（`verifyRemote` / `recoverConnection`）、`1302-1315`（`syncConnection` 经 `recoverConnection` 受影响）
- **问题**：`runBatch` 虽存了 `rec.host`，但 `dispatchTransfer` 实际调用 `SftpGet`/`SftpPut` 仍传实时 `host.value`；`removeSelected` / `onMoveDrop` 循环同样逐项读实时 `host.value`；传输期间主机下拉未禁用，切换主机后剩余/重试项发往新主机（跨主机误删/误覆盖）。`verifyRemote`/`recoverConnection` 探活 15s 返回 `'lost'` 后不检查 `host.value === h` 就清空列表并重连当前新主机（`syncConnection` 自身有主机守卫，但会经第 1312 行调用 `recoverConnection` 间接受影响）。
- **建议**：所有远程绑定使用操作发起时捕获的 `rec.host`/`h`；切主机时中止未派发批次；每个 `await` 后校验 `host.value === h`。

### H9. `GoBackend.GetTree` 把远端指向目录的符号链接当普通文件下载，包含目录软链的目录树下载整项失败（复核后级别建议 M）
- **位置**：`internal/sftp/copy.go:506-523`（`scanTree`）、`internal/sftp/gosftp.go:612-640`（`GetTree`）
- **问题**：SFTP `ReadDir` 用 lstat，符号链接 `fi.IsDir()==false`；`scanTree` 只跳过目录，把所有非目录项（含指向目录的软链）放进 `files`。随后 `GetTree` 对其远端 `Open`/读取，远端因目标是目录报错，整棵树失败。上传方向 `scanLocalTree:1256` 已专门 `os.Stat` 识别并跳过目录软链，两端不对称。`tree_test.go:863-921` 只断言目录软链不递归/不进 `subdirs`，默许 `linkdir` 进入 `files`；缺少 `GetTree` 整链验证（无数据丢失，建议降为 M）。
- **建议**：`scanTree` 对 symlink 调用 `Conn.Stat`，目标为目录则跳过，目标为常规文件用真实大小加入 `files`。

### H10. 自升级服务排他锁在脚本启动瞬间释放；`Reconfigure` 在自动检查期间会泄漏旧轮询协程（复核后级别建议 M）
- **位置**：`internal/update/service.go:413-443, 475-486`（`loop`/`Reconfigure`）、`799-835`（`ApplyAndRestart`）
- **问题**：
  1. `loop` 每次 `for` 迭代重新调 `s.currentStop()`。若 `autoCheck`（最长 10s）期间用户改设置触发 `Reconfigure`，旧 `stopCh` 被关闭并换新；旧 loop 返回后拿到未关闭的新 `stopCh`，永远错过关闭信号，导致旧 loop 与 ticker 永久泄漏并重复轮询。
  2. `ApplyAndRestart` 获取排他锁后 `defer release()`，分离启动脚本后函数立即返回释放锁，而脚本实际等待旧进程退出/替换二进制的窗口内锁已释放。
- **建议**：`loop` 入口一次性捕获属于自己这一代的 `stopCh`/context；排他锁不要在主进程退出前过早释放（由内核随进程退出释放或脚本内加锁）。

---

## 二、中危问题（M）

### M1. 配置与状态文件锁外落盘缺串行化，并发保存会旧快照覆盖新快照（丢失更新）
- **位置**：`app.go:853-874`（`saveConfig`）、`internal/sync/state.go:127-168`（`StateStore.Flush`）
- **问题**：均采用“加锁取快照 → 解锁 → 写临时文件 rename”的锁外写盘，没有独立 `saveMu`/`flushMu`。并发保存 T1、T2 时较旧的 T1 可能后 rename，把磁盘回退到旧快照；`SetSettings` 整结构覆盖也会用前端旧的 `update_skipped_version` 覆盖后端新值。
- **建议**：增加独立 `saveMu` / `flushMu` 串行化“取快照+写盘+rename”。

### M2. 同步规则 ID 与 SFTP PartPath 等外部入参缺少校验，存在路径穿越与误删
- **位置**：`app.go:1901-1999`、`internal/sync/validate.go:17-47`、`internal/sftp/gosftp.go:413-437, 712-777`
- **问题**：`ValidateSyncRule` 不校验 ID，`DeleteSyncRule(id)` 直接拼 `sync-<id>.json`，含 `../` 可删越界文件；`UpdateSyncRule` 漏调 `Normalize()` 且没做去重；`partPath` 未校验是否含 `PartMarker`/同目录。
- **建议**：ID 白名单 `[A-Za-z0-9_-]+`；补齐 `UpdateSyncRule` 归一化与去重；校验 `partPath` 来源。

### M3. `RecoverSwaps` 与在飞上传竞争 journal；探测会话未从 `Pool.all` 清理且误点亮 `Connected`；退出清理阻塞
- **位置**：`internal/sftp/gosftp.go:2239-2266, 2387-2435`、`internal/sftp/journal.go:149-163`
- **问题**：恢复与 `commitRemote` 无互斥，`j.Done` 只按 `(host,user,target)` 删条目不核对 `Bak/Part`；`probeRecoverSession` 经 `AcquireList` 创建会话会触发 `markSessionConnected` 把主机标已连接，结束时只 `sess.close()` 未 `Release(s,false)`，死会话留在 `pool.all`；`CloseAll` 后 `CleanupParts` 对不可达主机重新串行 `dial`（每次 10s），阻塞退出。
- **复核备注**：强停竞态（`gosftp.go:2383-2386`、`app.go:1838-1842`）已被规格/代码明确记为接受的低概率取舍；更值得修的是启动异步 `RecoverSwaps` 与用户新建上传同键并发时的误清（`j.Done` 身份校验）、探测会话泄漏与退出拨号阻塞。
- **建议**：`sessionReopener.close()` 走 `pool.Release(s,false)` 且不触发粘性标记；恢复与提交对同目标加锁或校验身份；清理只复用已有会话或带短超时。

### M4. `BatchBackend` 遗留问题：单文件操作未拦截 glob、`RemoveRecursive` 根路径守卫可绕过、`-mkdir` 吞错
- **位置**：`internal/sftp/batch.go:205-289, 292-445, 725-805`
- **问题**：OpenSSH sftp 对双引号参数仍做 glob 展开，仅 `RemoveRecursive` 拒绝 `* ? [`，单文件 `Remove`/`Get`/`Put`/`List` 未拦；`RemoveRecursive` 只判 `""`/`"/"` 未 `path.Clean`（`"//"`、`"/."`、`"/tmp/.."` 可绕过）；`-mkdir` 抑制所有失败，空目录树失败退出码仍 0 假成功；内部临时目录未 `return fs.SkipDir`。
- **建议**：单文件操作同样拒绝/转义 glob；`path.Clean` 后判定；空目录上传不盲信退出码；内部目录 `SkipDir`。

### M5. 同步规则允许 `~/...` 远端路径，但全链路都没有展开 `~`（默认 gosftp / 轮询 / inotify 均失败）
- **位置**：`internal/sync/validate.go:32-34`、`frontend/src/views/SyncView.vue:253`、`internal/sftp/gosftp.go:318-352`（`ListMany` 直接把字面量 `~` 交给 SFTP，协议无 `~` 语义）、`internal/watch/poll.go:113`、`internal/watch/inotify.go:65-68`、`internal/sshconn/sshconn.go:101-104`
- **问题**：校验明确允许 `~` 开头且 UI 提示支持 `~/conf`，但默认 gosftp 后端、轮询和 inotify 三路都没有把 `~` 展开成绝对路径。inotify 单引号不展开 `~` 只是第三处失败点；默认后端与轮询同样必败。
- **建议**：在规则启动统一对账前通过 SFTP/ssh 将 `~`/`~/...` 解析为远端绝对路径，对两种后端与两种探测一致生效。

### M6. 同步引擎其它可靠性缺陷
- **位置**：`internal/sync/ctrl.go:509-514, 713-727, 864-897`、`internal/sync/delete_gate.go:35-36`
- **问题**：`drainQueue` 先清空队列，`fetchMeta` 失败时直接 return 永久丢失本批 inotify 事件；`CurCount==0 && PrevCount>0` 硬拒绝导致目录从 1 个文件删到 0 时永远无法镜像删除且无确认入口；`ActionAdopt` 成功不清 `Conflicts`，`ActionGet` 成功不清 `Failed`。
- **建议**：失败时把 pending 放回队列或触发 `align`；区分“疑似掉线”与“合法删空”；成功时同步清理同路径冲突/失败记录。

### M7. 进程与管道管理：`StartStream` 后代进程持管道可致 `Wait` 永久阻塞；`ssh -G` 在 Windows 闪黑框；`a.emit` 竞态
- **位置**：`internal/osutil/runner.go:116-172`、`internal/config/parser.go:260-268`、`app.go:211-225, 277-278`
- **问题**：`PipedProcess.Close` 已关父端读管道，但 `realSpawner.StartStream` 未保存管道读端也未设 `cmd.WaitDelay`/进程组；`ProxyCommand` 派生进程持有 stderr 时 `Stop` 后 `streams.Wait()` 永不返回；`defaultSSHGRun` 未走 `osutil` 隐藏窗口，Windows 并发闪黑框且未拒绝 `-` 开头 alias；`a.emit` 在 updater 协程启动后被 Init 写入，存在数据竞争。
- **建议**：`Process` 保存管道读端在 `Kill()` 关闭（或 `WaitDelay`）；`defaultSSHGRun` 改用 `osutil.NewCtxRunner()`；`a.emit` 加锁或前置注入。

### M8. 自升级包边界缺陷
- **位置**：`internal/update/extract.go:152-175, 216-234`、`internal/update/service.go:347-367, 511-523, 561`、`internal/update/scripts/update.cmd:8, 57-58, 70-72`
- **问题**：`extractTarGz`/`extractZip` 错误 defer 执行 `os.Remove(dest)`，重试解包失败会删掉已有可用 pending；`StartDownload` 在 goroutine 内才设 `cancelDL`，立即取消失效；临时包路径 `/tmp/sshore-update-<pid>.part` 可预测且 `O_TRUNC` 不防符号链接；`update.cmd` 开启 delayed expansion 遇路径含 `!` 被吞、漏清无 `v` 备份、`tasklist` 按 `IMAGENAME` 判存活会被另一同名实例误判。
- **建议**：错误只删本次临时文件不删 `dest`；`cancelDL` 持锁时创建；临时文件用 `os.CreateTemp`；`update.cmd` 关闭延迟展开或安全引用。

### M9. 前端导航、路径拼接与对话框交互缺陷（复核后拆分为 M 与 L）
- **保留 M**：
  - 双击导航不回滚：`frontend/src/views/SftpView.vue:570-586, 629-642`（`openRemote`/`openLocal`/`openHit` 直接改路径后调 `load*`，失败时路径与列表脱节，应复用 `goRemote`/`goLocal`）。
  - 冲突批量裁决竞态：`frontend/src/views/SyncView.vue:149-176`（`resolveAll` 循环内动态读 `conflictsFor.value.id`，期间切换规则会把旧路径发给新规则）。
  - 模态框无焦点隔离与 IME 守卫：`frontend/src/components/AppDialog.vue:1-40`、`SearchOverlay.vue:121`、`SftpView.vue:208-213, 1075-1086`、`keys.js:16`（弹框时焦点仍在底层，按 Delete 会再次触发并覆盖 `dialogResolve` 致 Promise 悬挂；`@keyup.enter` 无 `isImeCommit`）。
  - 日志过滤失效与跨视图污染：`frontend/src/components/LogPanel.vue:24-41, 80-84`、`stores/logs.js:7-16`（提示按规则名/主机筛选，实际精确匹配 `source_id` 32 位 ID；`filterSource` 全局单例，转发页过滤后同步页日志被滤空）。
- **降为 L（体验/显示/校验类）**：
  - 重命名/新建未拦截 `../` 或分隔符：`SftpView.vue:948-990`（路径栏本就允许任意路径，属输入校验/体验）。
  - Windows 本地路径分隔符混用：`frontend/src/utils/batch.js:7-10, 29-37`、`SftpView.vue:1122, 1141-1142`（Win32 接受混用，多为显示/持久化瑕疵）。
  - README 与 UI 不一致：`SettingsDialog.vue` 缺 `auto_reconnect_default` 控件、`ForwardView.vue:127-159` 缺 `auto_reconnect` 复选框。

---

## 三、低危与工程化问题（L）

1. **`make fmt` 误扫 `.gocache` 与 `.audit`**：`Makefile:85-87` 的 `find . -name "*.go"` 未排除缓存目录，会对只读依赖源码跑 `gofmt -w`。
2. **CI `release` 未依赖测试任务**：`.github/workflows/ci.yml:224-226` 的 `release.needs` 只有 `[build-linux, build-windows]`，测试红也可发布。
3. **`.gitignore` 遗漏 `.audit/` 与 `build/pkg`**：`.gitignore:1-20` 未忽略 `.audit/`，工作区 `?? .audit/` 会被误提交。
4. **本地复制与搜索边界**：`internal/localfs/search.go:35-42` 根不存在/不可读时走 `skipped++`，被降格成 `Unreadable` 计数（前端显示「N 个目录不可读」而非明确报错）；`internal/localfs/copy.go:48-72` 递归遇 FIFO/设备文件会阻塞 `os.Open`；嵌套符号链接静默跳过但整体返回成功（顶层由 `StatPaths` 拦截）。
5. **批量另存副本后原选中项未清除**：`SftpView.vue:818-820` 用改名后的 `r.name` 清理选中集；`batch.js:48-59` 的 `copyName` 把带点目录名当文件扩展名。
6. **传输队列与剪贴板临时目录累积**：`transfers` 只增不减；排队未派发项从入队起计时；`sshore-clip-*` 只在下次启动清理。
7. **测试质量问题**：前端多份测试（`sftpMenuWiring.test.js`、`sftpRestoreWiring.test.js`、`sftpRecoverWiring.test.js` 等）依赖源码文本/注释/第几个 `onMounted` 正则匹配，脆弱且掩盖运行时交互竞态。
8. **`localfs` 与 Windows 路径细节**：`preset.expandLocalTilde` 只认 `~/` 不认 `~\`；`namepattern.Match` 在 Windows 不归一化反斜杠 glob。
9. **配置健壮性细节**：`SaveConfig` 的 `renameWithRetry` 对所有错误重试 20×25ms；POSIX rename 后未对父目录 fsync；`LoadConfig`/`LoadPresets` 静默忽略未知键；`PresetsTemplate` 用 `%q` 生成 TOML 对控制字符非法。

---

## 四、测试覆盖缺口（简述）

- `StartStream` 后代进程持有 stderr 管道未测（现有仅测 `PipedProcess.Close`）。
- `forward.Ctrl.Start` 并发调用未测（仅有串行 `TestStartTwiceRejectsSecond`）。
- 同步删除闸门“`align` 挂起 `NeedsConfirm` 后由 `drainQueue` 事件触发 `maybeDelete(-1)`”跨路径用例缺失；`keep_local` 只测 `align` 路径未测事件路径。
- 配置备份失败后 `startup` 覆盖原始文件未测；并发保存在落盘一致性（丢更新）未测。
- IPv6 导入结果（带方括号 `[::1]`）与 `CheckLocalPort` 无交叉测试。
- Windows 路径 tails/保留设备名/尾随空格与点未测（现有 `tree_pathguard_test.go` 只覆盖反斜杠/冒号/控制字符）。
- `GetTree` 目录软链未测；`RecoverSwaps` 与并发 `commitRemote` 同目标竞态未测；`Reconfigure` 只断言不 panic 未断言旧 loop 退出。

---

## 五、优先修复建议（按风险排序）

1. H1 目录传输降级不得丢文件（改用“只放弃分母”语义）。
2. H2/H3 同步删除闸门与事件路径 diff/重连队列清理（数据安全）。
3. H4 Windows 路径穿越与软链/Junction 递归。
4. H5 配置损坏+备份失败禁止覆盖；并补前端可见错误。
5. H6 IPv6 方括号归一化；H7 启停并发串行化；H8 前端跨主机快照。
6. H9 目录软链处理；H10 更新 service 的 loop 代际与排他锁窗口。
7. M1-M9 并发落盘串行化、ID/partPath 校验、BatchBackend 修复、inotify `~` 路径、前端竞态与交互修复。
8. L1-L9 工程化修复（Makefile fmt、CI release needs、.gitignore）与测试重构。

---

## 六、独立复核补充发现（2026-12-17）

以下由全新只读 subagent 在逐条核对源码后补充（级别为建议值）：

1. **[M] 更新服务 `DiscardPending` 与 `ApplyAndRestart`/`StartDownload` 竞态**：`internal/update/service.go:715-742` 在锁内只取 `plan` 后解锁删除，末尾无条件重置状态；`ApplyAndRestart`（745-760）置 `Applying` 后启动脚本，`StartDownload`（347-367）置 `Downloading`。`ready` 态下 UI 同时显示「立即安装」和「丢弃」（`frontend/src/utils/update.js:49-53`），安装后立刻点丢弃会删掉 `Pending/Sidecar` 并覆盖状态回 `available/idle`，可能让脚本校验失败或在替换期间允许二次操作。建议 `DiscardPending` 与安装/下载状态同临界区守卫。
2. **[M] 同步 `~` 路径全链路失效**：已并入 M5。默认 gosftp `ListMany`、`PollSource` 与 inotify 均未展开 `~`，UI 却明确提示支持 `~/conf`。
3. **[M] inotify 内核队列溢出事件未解析**：`internal/watch/inotify_parse.go:49-90` 未识别 `OVERFLOW` token；`signalOverflow` 只在 watch 失败/配额耗尽时触发（`inotify.go:215-259`）。规格要求内核 `IN_Q_OVERFLOW` 产出 `KindOverflow` 并强制全量对账+禁止删除（`docs/superpowers/specs/2026-09-10-remote-folder-sync-design.md:352`）。实际溢出事件会被 `countUnmatched` 丢弃，导致漏同步且不触发对账，无对应测试。
4. **[M] 启动/重连“先 align 后起 watch/建轮询基线”事件空窗**：`internal/sync/ctrl.go:310-316` 先 `align` 再 `src.Start`；inotify 在 watch 建立前的变更既不在快照也不产生事件；`PollSource.Start`（`poll.go:62-93, 146-154`）在 `align` 之后才做首轮建立 `prev`，空窗内的新文件进入 `prev` 后不再产生事件，文件永久漏同步直到再次变更。建议先建 watch/基线再全量对账，或建立后补一轮对账。
5. **[M，并入 H2 修复范围] 不完整 align 仍保留旧 `pendingDel` 并被事件路径绕过**：`internal/sync/ctrl.go:666-675, 654-656` 扫描失败/不完整时仅 `invalidateDeleteConfirm()` 就返回，不清 `pendingDel`；`drainQueue`（526-532）只要 `len(pendingDel)>0` 就以 `maybeDelete(r,-1)` 评估，而 `maybeDelete` 硬编码 `Complete: true`（931-935）。上一轮遗留的 `<10` 待删批次会在下一轮扫描失败后被任意事件放行删除。建议 `drainQueue` 只处理本批新产生的删除，不完整扫描清空/冻结 `pendingDel`。
6. **[M] 同步 `Entry` 指针锁外读与 UI 裁决写的数据竞争**：`applyAction` 在 `state.With` 内取出 `*Entry`（`ctrl.go:794-805`），解锁后在 `Decide`（811 行）与下载成功后的 871-875 行继续读 `ent.RemoteSize/RemoteMTime`；UI `ResolveConflict(keep_local)` 在线程内直接改同一 `*Entry` 的 `Remote*/Local*`（`conflict.go:79-90`），无公共锁，`-race` 可能暴露。
7. **[M] SFTP 绑定与 `sftp` 子进程的 host 未做 `ValidateHost`**：`app.go:967-973, 1018-1024, 1204-1218`、`gosftp.go:178-198`、`batch.go:72-90` 直接把 host 传给 `ssh -s`/`sftp`；config 枚举只过滤通配符/`!`（`config/parser.go:196-207`），以 `-` 开头的 alias 可被解析为 ssh 选项。建议在绑定/SFTP 入口统一校验。
8. **[M] `localfs.Copy` 覆盖已有目标非原子，失败会截断原文件**：`internal/localfs/copy.go:57-71` 直接 `O_TRUNC` 打开目标再 `io.Copy`；磁盘满/读错误/中断会留下截断的目标文件。本地面板系统拖入走 `CopyLocal → localfs.Copy`（`SftpView.vue:1255`），缺少 SFTP 传输同级的 `.part+rename` 保护。
9. **[M] Windows 本地面板“移动→覆盖”目录目标必然失败**：`onMoveDrop` 的 overwrite 策略把冲突项放入 `run`（`SftpView.vue:1146-1152`），循环直接 `RenameLocal`（1167 行；`app.go:1280-1282`）。Windows `MoveFileEx(MOVEFILE_REPLACE_EXISTING)` 可替换文件但不能覆盖已有目录；规格中的“Windows 覆盖等价于先删目标再改名”未实现（`docs/superpowers/specs/2026-09-16-sftp-selection-dnd-navigation-design.md:321` 仍标“待实测”）。
10. **[M] 同步 `Stop`/`DeleteSyncRule` 不取消在飞下载，规则删除后仍可能提交文件**：`internal/sync/ctrl.go:229-251` 仅关闭 `r.cancel` 并立即返回；`applyAction` 的 `TransferTo` 走 legacy `Get`（`sync/transfer.go:30-53`、`gosftp.go:368-409`），无 context/取消通道。在飞下载会继续到 `os.Rename(tmp,target)`；`DeleteSyncRule` 已删状态文件并 `CleanupParts`（`app.go:1994-1998`），可能删掉临时文件导致失败，也可能在规则删除后仍落盘目标。H7 的“等待 loop 退出”不能中断已进入的同步 IO，需给 `Transferer` 加取消能力或 Stop 等待传输结束。
11. **[L] 同步临时名 `.sshore-part-<id8>-*` 不含 `PartMarker`**：`sync/transfer.go:20-26, 44` 生成的临时名不被 `watch.IsInternalTemp`/`frontend/src/utils/queue.js:63` 识别，同步进行中或异常残留会在 SFTP 本地面板可见，也不在启动陈旧清理范围。

**复核结论**：报告可信度高、行号整体准确，可用于修复排期；已按复核意见修订 H1/H4/H8/H9/H10/M3/M5/M9、补充上述遗漏项，并修正 L4 的表述。
