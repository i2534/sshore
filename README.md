# sshore

**简体中文** | [English](README.en.md)

跨平台 SSH 端口转发、远程文件同步与 SFTP 桌面管理工具。基于 **Wails v2（Go）+ Vue 3** 构建，所有连接直接复用系统 OpenSSH（密钥 / `ssh-agent` / `~/.ssh/config`），应用本身不保存任何密码或私钥。

## 界面预览

| 端口转发 | 文件同步 |
| :---: | :---: |
| ![端口转发](docs/images/forward.png) | ![文件同步](docs/images/sync.png) |
| **SFTP 双栏管理** | **设置与更新** |
| ![SFTP 双栏管理](docs/images/sftp.png) | ![设置与更新](docs/images/settings.png) |

## 核心特性

- **SSH 端口转发**：支持本地 `-L`、远程 `-R`、动态 SOCKS `-D` 与跳板机 `-J`；支持弹窗新建/编辑规则、粘贴 `ssh` 命令一键导入、断线退避自动重连。
- **SFTP 双栏文件管理**：默认基于 `gosftp` 长连会话池（`pkg/sftp`），支持字节级进度、整批取消、失败重试与 `.part` 断点续传；支持多选、双栏互拖、系统拖入、右键「复制」子菜单、位置预设/书签/最近访问、递归深搜与隐藏文件切换。
- **远程文件同步**：监控远端目录或单个文件并同步到本地；优先使用 `inotifywait`，不可用时自动降级轮询；支持排除项、递归深度、冲突队列人工裁决、镜像删除二次确认。
- **自动更新**：支持 GitHub Releases 与自定义镜像 API，内置 SHA256 校验、Range 断点续传、瞬断指数退避重试及失败自动回滚。
- **个性化与日志**：深色 / 浅色 / 跟随系统主题，字号与中英文字体可调；按视图隔离的实时日志面板（`HH:mm:ss` 显示，悬停查看完整日期时间）。

## 下载与安装

前往 [GitHub Releases](https://github.com/i2534/sshore/releases) 下载对应平台压缩包解压即用：

- **Linux**：`sshore-<version>-linux-amd64.tar.gz`（需 `libwebkit2gtk-4.1-0` 与 `ssh`）
- **Windows**：`sshore-<version>-windows-amd64.zip`（需系统 OpenSSH `ssh.exe`，建议在交互桌面会话运行）

认证完全依赖系统 OpenSSH，请提前为主机配置密钥或 `ssh-agent` 免密登录。

## 配置概览

- 只读读取 `~/.ssh/config` 自动枚举主机列表。
- 应用配置与规则保存在：
  - Linux：`~/.config/sshore/sshore.toml`
  - Windows：`%APPDATA%\sshore\sshore.toml`
- SFTP 位置预设保存在同目录的 `presets.toml`（首次启动生成一次，包含本地与远程默认的「主目录 / 桌面 / 下载 / 文档 / 根目录」5 项，之后不会自动覆盖）。

详细配置项、SFTP 传输后端切换与手动升级说明见 [配置与使用指南](docs/configuration.md)。

## 从源码构建与测试

```bash
# 开发模式（热重载）
wails dev

# 构建二进制（默认 stripped + UPX 压缩；设 COMPRESS=0 可跳过 UPX）
make both       # Linux + Windows amd64
make linux      # 仅 Linux amd64
make windows    # 仅 Windows amd64（含图标嵌入）

# 运行 CI 全套校验（前端构建 + go vet + go test -race + vitest）
make ci

# 本地 sshd 端到端测试（需 sshd、ssh-keygen、python3）
make e2e
```

## 文档

- [配置与使用指南](docs/configuration.md) — `sshore.toml`、`presets.toml`、SFTP 后端切换、自动更新与常见问题
- [项目架构](docs/architecture.md) — 目录结构、Go 后端包与前端模块说明
- [开发与构建](docs/development.md) — 环境要求、`make` 目标、测试矩阵与 CI/发布流程
