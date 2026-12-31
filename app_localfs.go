package main

import (
	"context"
	"errors"
	"fmt"
	"github.com/wailsapp/wails/v2/pkg/runtime"
	"io/fs"
	"os"
	"path/filepath"
	"sshore/internal/fsutil"
	"sshore/internal/localfs"
	"sshore/internal/sftp"
	"strings"
)

func (a *App) CopyLocal(src, dst string) error {
	rep, err := localfs.CopyWithReport(src, dst)
	if err != nil {
		return err
	}
	if len(rep.SkippedSymlinks) > 0 {
		a.logf("本地复制跳过了 %d 个符号链接/链接目录（不会复制其内容）: %v", len(rep.SkippedSymlinks), rep.SkippedSymlinks)
	}
	return nil
}

func (a *App) DeleteLocal(path string) error {
	// 先按原始输入过一遍闸门：Linux 上 filepath.Abs 会把 "\\server\share" 之类
	// Windows 风格 UNC 根变成相对路径，若只查 Abs 后结果就漏掉了跨平台根判定。
	if err := checkDeletablePath(path); err != nil {
		return err
	}
	p, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if err := checkDeletablePath(p); err != nil {
		return err
	}
	return os.RemoveAll(p)
}

// checkDeletablePath is the M9 defense-in-depth gate: these paths are never
// handed to os.RemoveAll — the Unix filesystem root, Windows volume roots
// (e.g. "C:\"), UNC share roots, extended/device roots (\\?\ / \\.\),
// and the user's home directory itself (case-insensitive exact match).
func checkDeletablePath(p string) error {
	if strings.TrimSpace(p) == "" {
		return errors.New("拒绝删除空路径")
	}
	clean := filepath.Clean(p)
	if clean == string(filepath.Separator) {
		return fmt.Errorf("拒绝删除文件系统根目录: %s", p)
	}
	// 同时按原始输入与 Clean 后路径判定：在 Unix 上 filepath.Clean 会把
	// "//server/share" 折叠成 "/server/share"，单看 clean 会漏掉跨平台的 UNC 根。
	if fsutil.IsVolumeRoot(p) || fsutil.IsVolumeRoot(clean) {
		return fmt.Errorf("拒绝删除磁盘/共享根目录: %s", p)
	}
	if home, err := os.UserHomeDir(); err == nil && home != "" &&
		deletionPathKey(clean) == deletionPathKey(home) {
		return fmt.Errorf("拒绝删除用户主目录: %s", p)
	}
	return nil
}

// deletionPathKey 把路径归一成用于 home 比较的键：统一斜杠、去尾分隔符、剥扩展/设备
// 前缀、小写化（大小写不敏感，避免 Windows 上换个大小写就被当成"不是 home"）。
func deletionPathKey(p string) string {
	s := strings.ReplaceAll(p, "\\", "/")
	t := strings.TrimRight(s, "/")
	low := strings.ToLower(t)
	switch {
	case strings.HasPrefix(low, "//?/unc/"):
		t = "//" + t[len("//?/UNC/"):]
	case strings.HasPrefix(low, "//?/") || strings.HasPrefix(low, "//./"):
		t = t[4:]
	}
	return strings.ToLower(strings.TrimRight(t, "/"))
}

// MkdirLocal creates a local directory (and parents).
func (a *App) MkdirLocal(path string) error {
	return os.MkdirAll(path, 0755)
}

// RenameLocal renames/moves a local file or directory.
//
// 新发现 #9：预检目标是否存在。目标已存在且源或目标任一方为目录时返回明确中文错误，
// 绝不先删目标（Windows MoveFileEx 不能覆盖已有目录；跨平台也避免误删目录）。文件→
// 文件保持 os.Rename 的原子覆盖语义；目标不存在时正常改名。
func (a *App) RenameLocal(oldPath, newPath string) error {
	if strings.TrimSpace(oldPath) == "" || strings.TrimSpace(newPath) == "" {
		return errors.New("重命名路径不能为空")
	}
	if filepath.Clean(oldPath) == filepath.Clean(newPath) {
		if _, err := os.Lstat(oldPath); err != nil {
			return err
		}
		return nil
	}
	if dstInfo, derr := os.Lstat(newPath); derr == nil {
		if dstInfo.IsDir() {
			// M16：大小写不敏感文件系统上仅改大小写的目录重命名会命中原目录，
			// SameFile 时放行 os.Rename（POSIX 上 Clean 相同已在前面处理）。
			srcInfo, serr := os.Lstat(oldPath)
			if serr != nil {
				return serr
			}
			if os.SameFile(dstInfo, srcInfo) {
				return os.Rename(oldPath, newPath)
			}
			return fmt.Errorf("目标路径已存在且为目录，拒绝覆盖: %s → %s", oldPath, newPath)
		}
		srcInfo, serr := os.Lstat(oldPath)
		if serr != nil {
			return serr
		}
		if srcInfo.IsDir() {
			return fmt.Errorf("目标路径已存在且源为目录，拒绝覆盖: %s → %s", oldPath, newPath)
		}
	} else if !errors.Is(derr, fs.ErrNotExist) {
		return derr
	}
	return os.Rename(oldPath, newPath)
}

// StatLocal returns the size in bytes of a local file (0 for dirs/missing).
func (a *App) StatLocal(path string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, err
	}
	if info.IsDir() {
		return 0, nil
	}
	return info.Size(), nil
}

// PickLocalFile opens a native file picker and returns the chosen local path
// ("" if cancelled). Used as the upload source for SftpPut.
func (a *App) PickLocalFile() (string, error) {
	if a.ctx == nil {
		return "", errors.New("no context")
	}
	path, err := runtime.OpenFileDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "选择要上传的文件",
	})
	if err != nil {
		return "", err
	}
	return path, nil
}

// ListLocal reads a local directory and returns its entries (dirs + files).
// It reuses sftp.Item for a uniform frontend shape.
func (a *App) ListLocal(path string) ([]sftp.Item, error) {
	if path == "" {
		path = "."
	}
	entries, err := os.ReadDir(path)
	if err != nil {
		return nil, err
	}
	var items []sftp.Item
	for _, e := range entries {
		info, _ := e.Info()
		item := sftp.Item{Name: e.Name(), IsDir: e.IsDir()}
		if info != nil {
			item.Size = info.Size()
			item.ModTime = info.ModTime().Format("2006-01-02 15:04")
			item.Mode = info.Mode().String()
		}
		items = append(items, item)
	}
	return items, nil
}

// PickLocalDir opens a native directory picker and returns the chosen local
// directory ("" if cancelled). Used as the download destination.
func (a *App) PickLocalDir() (string, error) {
	if a.ctx == nil {
		return "", errors.New("no context")
	}
	path, err := runtime.OpenDirectoryDialog(a.ctx, runtime.OpenDialogOptions{
		Title: "选择下载保存目录",
	})
	if err != nil {
		return "", err
	}
	return path, nil
}

// HomeDir returns the current user's home directory.
func (a *App) HomeDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return home, nil
}

// Cwd returns the process's current working directory (used as the initial
// local pane path).
func (a *App) Cwd() (string, error) {
	return os.Getwd()
}

// SftpHome returns the remote user's home directory as an absolute path, by
// running `pwd` over a fresh, reused sftp connection. Used as the initial

type LocalSearchRequest struct {
	ID       string `json:"id"`
	Root     string `json:"root"`
	Pattern  string `json:"pattern"`
	MaxDepth int    `json:"maxDepth"`
	Limit    int    `json:"limit"`
}

// LocalSearchOutcome 是本地深搜的结果快照。
// Scanned 恒为 0：WalkDir 不分层，前端对本地不显示"已扫描 N 个目录"的进度。
type LocalSearchOutcome struct {
	Hits       []localfs.Hit `json:"hits"`
	Scanned    int           `json:"scanned"`
	Unreadable int           `json:"unreadable"`
	Truncated  bool          `json:"truncated"`
	Cancelled  bool          `json:"cancelled"`
}

// trackSearch 登记一次深搜，返回 ctx 与基于唯一令牌的 cleanup 闭包：

func (a *App) LocalSearch(req LocalSearchRequest) (LocalSearchOutcome, error) {
	ctx, cleanup := a.trackSearch(req.ID)
	defer cleanup()
	hits, skipped, truncated, err := localfs.Search(ctx, req.Root, req.Pattern, localfs.SearchOpts{
		MaxDepth: normDepth(req.MaxDepth), Limit: req.Limit,
	})
	out := LocalSearchOutcome{Hits: hits, Unreadable: skipped, Truncated: truncated}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		out.Cancelled = true
		return out, nil
	}
	return out, err
}
