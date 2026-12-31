# 配置与使用指南

本文汇总 sshore 的配置文件格式、SFTP 传输后端切换、自动更新机制与常见问题。

## 配置文件位置

| 文件 | Linux | Windows | 用途 |
| --- | --- | --- | --- |
| `sshore.toml` | `~/.config/sshore/sshore.toml` | `%APPDATA%\sshore\sshore.toml` | 应用设置、转发/同步规则、书签与最近访问（`0600` 原子写入） |
| `presets.toml` | `~/.config/sshore/presets.toml` | `%APPDATA%\sshore\presets.toml` | SFTP「位置」下拉中的预设条目（首次启动生成一次，不会覆盖） |
| SSH 配置（只读） | `~/.ssh/config` | `%USERPROFILE%\.ssh\config` | 枚举可选主机别名 |

## `sshore.toml`

缺失字段自动回退默认值；非法值会在加载时规范化。

```toml
[app]
  theme = "dark"                   # dark | light | system
  font_scale = 1.0                 # 0.9 | 1.0 | 1.15
  latin_font = ""                  # 英文字体（留空使用内置默认）
  cjk_font = ""                    # 中文字体（留空使用内置默认）
  auto_start_on_launch = false     # 启动后自动连接转发通道
  auto_reconnect_default = true    # 新建同步规则默认断线自动重连
  sftp_transport = ""              # ""/auto（= gosftp）| "gosftp" | "batch"
  update_check_auto = true         # 启动及定时自动检查更新
  update_check_interval_hours = 12 # 12 | 24 | 48 | 168 | 0（关闭轮询）
  update_source = ""               # 留空默认 GitHub API，可填镜像源
  update_proxy = ""                # 可选代理（http/https/socks5/socks5h:// 或 host:port；留空跟随系统代理）
  update_skipped_version = ""      # 已跳过版本（由更新界面维护）

[[tunnels]]                        # SSH 端口转发规则（-L / -R / -D）
[[syncs]]                          # 远端 → 本地 同步规则
[[bookmarks]]                      # SFTP 书签（scope = local | remote）
[[local_recent]]                   # 本地最近目录（上限 20）
[[remote_recent]]                  # 远程最近目录（按 host 隔离，上限 20）
```

## `presets.toml`

SFTP 面板右上角「位置」下拉里的「预设」组完全来自此文件。首次启动自动生成以下默认项：

- **本地**：主目录、桌面、下载、文档、根目录（非 Windows）
- **远程**：主目录（`~`）、桌面（`~/Desktop`）、下载（`~/Downloads`）、文档（`~/Documents`）、根目录（`/`）

```toml
[[presets]]
name  = "主目录"
scope = "local"         # local | remote（缺省 local）
path  = "/home/lan"     # 本地支持 ~/xxx 自动展开

[[presets]]
name  = "主目录"
scope = "remote"
path  = "~"             # 远端 ~ / ~/... 连接后按远端 home 展开

# 可选：仅对某台主机显示
# [[presets]]
# name  = "生产日志"
# scope = "remote"
# host  = "prod"
# path  = "/var/log"
```

使用说明：

- **恢复默认**：删除 `presets.toml` 后重启即可重新生成；保留文件并清空条目则隐藏「预设」组。
- **Windows 路径**：推荐使用单引号（`'C:\Users\you\Desktop'`）或双反斜杠（`"C:\\Users\\you\\Desktop"`），避免转义报错。
- **Windows 盘符**：每次打开「位置」菜单实时枚举，不写入配置文件。
- **修改生效**：保存后重启应用（进入 SFTP 页时读取一次）。

## SFTP 传输后端

优先级：`SSHORE_SFTP_TRANSPORT` 环境变量 > `[app] sftp_transport` 配置项 > 内置默认（`gosftp`）。

- `gosftp`（默认）：基于 `ssh -s <host> sftp` 与 `pkg/sftp` 的长连会话池；支持字节级进度、整批取消、失败重试与 `.part` 续传。
- `batch`（兼容回退）：每次操作调用 `sftp -b`，无进度、无续传。

```bash
SSHORE_SFTP_TRANSPORT=batch sshore    # 临时回退旧后端
```

关键说明：

- 原子提交使用的临时文件带 `.sshore-sftppart-` 标记，文件面板自动隐藏且同步引擎自动忽略。
- 单次目录递归扫描上限为 **20000 个文件** 或 **5 秒**；递归删除上限为 **64 层** 或 **100000 个条目**。
- Windows 下请在**交互桌面会话**运行 sshore，不要作为 Session 0 系统服务启动。

## 自动更新与升级

- 默认更新源为 `https://api.github.com/repos/i2534/sshore`（请求 `<source>/releases/latest`）。
- 自定义更新源必须提供 GitHub 兼容 JSON；非本机地址仅允许 `https://`（仅 `127.0.0.1` / `localhost` / `::1` 允许 `http://`）。
- **下载可靠性**：内置 `DialContext` / TLS / 响应头超时与 HTTP/2 支持，支持 **HTTP Range 断点续传**（服务端不支持时自动重下）、**premature EOF 检测** 与 **指数退避重试**（最多 4 次重试）。
- **代理支持**：默认按「环境变量（`HTTP_PROXY` / `HTTPS_PROXY` / `ALL_PROXY`）→ 系统代理（Windows 注册表 / Linux GNOME `gsettings`）」自动走代理；也可在「设置 → 更新 → 代理地址」（`update_proxy`）手动指定 `http://`、`https://`、`socks5://`、`socks5h://` 或 `host:port`。本机 loopback 地址始终直连。
- **完整性校验**：下载后校验 `checksums.txt`（SHA256），安装前再次校验 sidecar；不受信的跨源重定向会被直接拒绝。
- **开发构建**：`Version` 为 `dev` 或 `git describe` 非 tag 版本时自动跳过后台检查，仍可手动点「立即检查更新」。

![设置 → 更新](images/update.png)

### 手动升级

若安装目录不可写（如 `/usr/bin`、`Program Files`）或杀毒软件拦截自升级，可手动覆盖：

```bash
# Linux
mkdir -p /tmp/upd ~/bin
tar -xzf sshore-<version>-linux-amd64.tar.gz -C /tmp/upd
install -m 0755 /tmp/upd/sshore ~/bin/sshore
```

Windows：退出 sshore 后，将压缩包内的 `sshore.exe` 覆盖原文件即可。

### 杀毒软件误报

Release 二进制默认使用 UPX 压缩且未做代码签名。若被安全软件误报拦截，可将 `sshore` / `sshore.exe` 加入白名单、使用手动升级，或执行 `make both COMPRESS=0` 自行构建未压缩版本。
