# 项目架构

sshore 采用 **Wails v2（Go）+ Vue 3（Pinia）** 桌面架构：Go 负责 SSH 子进程管理、SFTP 协议、文件同步、配置存储与自动更新；前端负责交互状态与跨平台深浅主题 UI。

## 目录结构

```text
.
├── main.go                 # Wails 应用入口与窗口配置
├── internal/
│   ├── app/                # Wails 绑定层（App 结构体、配置/转发/本地文件/SFTP/同步/更新绑定）
│   └── ...                 # 领域与基础设施包
├── frontend/src/           # Vue 3 + Pinia 前端
├── e2e/                    # 本地 sshd E2E 脚本与 Windows 探测工具
├── docs/                   # 用户与开发文档 + 预览图
├── Makefile                # 构建、测试、CI 与 E2E 入口
└── wails.json              # Wails 项目配置
```

## Go 后端包（`internal/`）

| 包 | 职责 |
| --- | --- |
| `app` | Wails 前端绑定门面：`App` 生命周期、配置/转发/本地文件/SFTP/同步/更新接口（`app*.go`） |
| `clipboard` | 跨平台剪贴板读写（Windows 支持复制为文件对象） |
| `config` | `~/.ssh/config` 解析与 `sshore.toml` / `presets.toml` 原子读写 |
| `event` | 统一日志与状态事件结构 |
| `forward` | `ssh -N` 端口转发子进程管理、状态机、端口预检与自动重连 |
| `fsutil` | 原子文件写入、卷根判断、退避重试等通用文件工具 |
| `importer` | `ssh -L/-R/-D` 命令行安全分词与规则导入 |
| `localfs` | 本地目录浏览、递归搜索、删除与移动 |
| `namepattern` | 文件名排除规则与通配符匹配 |
| `osutil` | 跨平台进程启动、信号、取消与进程树清理 |
| `pathguard` | 路径安全校验（防越界、符号链接与非法路径） |
| `preset` | SFTP 位置预设播种、解析与 Windows 盘符枚举 |
| `sftp` | SFTP 门面与双后端（默认 `gosftp` 会话池 / 兼容 `batch`），含传输、续传与原子提交 |
| `sshconn` | OpenSSH ControlMaster socket 与通用连接参数构建 |
| `sync` | 远程→本地同步引擎：状态机、对账、冲突队列、删除闸门 |
| `update` | 自动更新状态机、Range 断点续传下载、SHA256 校验、解包与回滚脚本 |
| `watch` | 远端变更探测（优先 `inotifywait`，自动降级轮询） |

## 前端结构（`frontend/src/`）

| 目录 | 职责 |
| --- | --- |
| `App.vue` / `style.css` | 侧栏导航、全局事件订阅、深/浅主题变量与统一控件规范 |
| `views/` | 三个主视图：`ForwardView.vue`、`SyncView.vue`、`SftpView.vue` |
| `components/` | 通用组件与弹窗：`AppIcon`、`AppDialog`、`FilePane`、`LogPanel`、`RuleCard`、`SyncCard`、`SettingsDialog`、`UpdateSection`、`TransferQueue`、`ContextMenu`、`MenuSubmenu`、`ConflictDialog`、`SyncConflictsDialog`、`SearchOverlay`、`ConfigStatusBanner` |
| `composables/` | 可复用组合式逻辑：`useConfirmDialog`、`useVerticalSplitter`、`useSftpConnection`、`useSftpOperations`、`useSftpTransfers` |
| `stores/` | Pinia 状态存储：`hosts`、`locations`、`logs`、`settings`、`sftpui`、`update` |
| `utils/` | 纯函数工具模块及对应单元测试（路径、排序、筛选、队列、更新、时间格式等） |
