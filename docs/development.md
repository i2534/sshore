# 开发与构建指南

## 环境要求

- **Go** 1.26
- **Node.js** 22+
- **OpenSSH**（`ssh`；仅回退旧 `batch` 后端时需要 `sftp` 二进制）
- **Wails CLI**：`go install github.com/wailsapp/wails/v2/cmd/wails@latest`
- **Linux 编译依赖**：`libwebkit2gtk-4.1-dev`（运行需 `libwebkit2gtk-4.1-0`）
- **UPX**（可选）：未安装时 `wails build -upx` 会自动跳过压缩

## 常用命令

```bash
make dev        # 开发模式（热重载）
make build      # 构建当前平台二进制
make linux      # 构建 Linux amd64（build/bin/sshore）
make windows    # 构建 Windows amd64（build/bin/sshore.exe，保留图标资源打包）
make both       # 清理并同时构建 Linux 与 Windows
make fmt        # gofmt -s 格式化 Go 代码
make vet        # go vet ./...
make test       # 运行 Go + 前端单元测试
make ci         # 完整 CI 校验（前端构建 + vet + go test -race + vitest）
make e2e        # 启动临时本地 sshd 跑端到端测试
```

### 构建参数

- `COMPRESS=0`：禁用 UPX 压缩（如 `make both COMPRESS=0`）。
- `WEBKIT_TAG=`：Linux 上若使用 `webkit2gtk-4.0`，可覆盖默认 `webkit2_41`。
- Windows 目标刻意不传 `-nopackage`，以便 Wails 嵌入 `.syso` 图标资源。
- 构建自动通过 `-ldflags "-s -w -X main.Version=$(git describe --tags)"` 注入版本号。

## 测试

### 单元测试

```bash
go test ./... -race -count=1    # Go 测试（含竞态检测）
cd frontend && npx vitest run   # 前端单测（Vitest + happy-dom）
```

### E2E 与真机探测

- **`e2e/test_local.sh`**：启动一次性本地 `sshd`（需 `/usr/sbin/sshd`、`ssh-keygen`、`python3`），覆盖 `ssh -G`、`ssh -N -L` 与 SFTP 矩阵测试。
- **`e2e/winprobe`**：独立的 Windows OpenSSH + `pkg/sftp` 探测工具，可在无 Go 环境的 Windows 机器上验证 `-s` 参数、POSIX rename 与 Seek 续写行为。
- 单独运行 `internal/sftp` 或 `internal/sync` 的 E2E 测试时，需同时设置 `SSHORE_E2E_HOST`、`SSHORE_E2E_REMOTE` 与 `SSHORE_SFTP_TRANSPORT`。

## CI 与发布

`.github/workflows/ci.yml` 在 push / PR 时运行：

1. `go`：Ubuntu 上 `go vet` + `-race` 测试
2. `go-windows`：Windows runner 上执行相同 Go 检查
3. `frontend`：`vitest run` + `vite build`
4. `build-linux` / `build-windows`：双平台构建与压缩打包
5. `release`：推送 `v*` tag（或手动触发 `workflow_dispatch`）时发布到 GitHub Releases
