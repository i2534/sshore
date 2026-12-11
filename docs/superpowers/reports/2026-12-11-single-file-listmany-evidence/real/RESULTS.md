# 2026-12-11 单文件同步「恒报缺失」修复真机验收

缺陷：`GoBackend.ListMany` 对文件路径只做 `ReadDirContext`（OPENDIR 对文件必败 ENOTDIR），
失败被当「缺席」continue ⇒ 单文件同步规则（alignFile）恒判「远端源文件缺失，本地保留不动」。
用户真机报告：远端文件确实存在（48KB，权限 600）仍报缺失。batch 后端走 `ls -la <文件>` 不受影响。

修复：ReadDir 失败回退 `Stat(p)`——成功且非目录 ⇒ 返回文件自身单条元信息；Stat 也失败才保持缺席；
目录 ReadDir 失败（Stat 成功但 IsDir）不进回退，dir 语义逐字不变。

## RED→GREEN 证据

| 层 | RED（修复前） | GREEN（修复后） |
|---|---|---|
| gosftp 单测 | `TestListManySingleFilePath`：`ok=false items=[]` | PASS（含真缺失仍缺席、目录回归守卫） |
| 协议 e2e（真 sshd） | gosftp 迭代：`单文件规则 15s 内未同步源文件 … SourceMissing:true`（batch 迭代通过，与判断一致） | 双迭代全过（`E2E_RUN=TestSyncE2E`，矩阵 batch→batch / gosftp→gosftp） |
| 全量 | — | `go test ./... -race -count=1` exit=0；windows amd64/386 交叉编译 OK |

## 真机验收（Linux Xvfb + XTEST，真 sshd :2299）

| 项 | 判据 | 结果 | 证据 |
|---|---|---|---|
| 单文件规则下载 | 启动后源文件落地且双侧哈希一致 | **通过** | md5 `a6cfb706947cb3bec03fb9ee1e5c5cef` 双侧相同；v082-02-synced.jpg |
| 不再误报缺失 | 日志无「远端源文件缺失」 | **通过** | 日志原文 `[INFO] 下载 single-sync.md（远端新增/变更，本地不存在）`；已完成 1/失败 0/冲突 0；v082-03-second-align.jpg |
| 第二轮对账零重下载 | 两个轮询周期（8s）后本地 mtime 不变、无新下载日志 | **通过** | mtime `1796962454 → 1796962454`；v082-03-second-align.jpg |

## 收尾

- [x] 宿主 ~/.ssh/config 临时别名块已删，md5 与备份逐字节一致（`fdd861f442e080739731f70953190760`）
- [x] 一次性 sshd（:2299）已 kill；被测应用与 Xvfb 后台任务已取消
- [x] 夹具均在 .audit/acc（未跟踪），未污染仓库与用户真实配置