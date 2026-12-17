//go:build windows

package localfs

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// realPathOfExisting 解析已存在路径的真实位置。
//
// 不能只用 filepath.EvalSymlinks：Go 1.23+ 的 os.Lstat 把 Windows junction
// （IO_REPARSE_TAG_MOUNT_POINT）报告为 ModeIrregular 而非 ModeSymlink，EvalSymlinks
// 因此不解析 junction。这里用打开句柄 + GetFinalPathNameByHandle 跟随所有重解析点，
// 同时兼容文件与目录（FILE_FLAG_BACKUP_SEMANTICS）。
func realPathOfExisting(p string) (string, error) {
	ptr, err := windows.UTF16PtrFromString(p)
	if err != nil {
		return "", err
	}
	h, err := windows.CreateFile(ptr, 0, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, nil, windows.OPEN_EXISTING, windows.FILE_FLAG_BACKUP_SEMANTICS, 0)
	if err != nil {
		return "", &os.PathError{Op: "realpath", Path: p, Err: err}
	}
	defer windows.CloseHandle(h)
	buf := make([]uint16, 260)
	for {
		n, herr := windows.GetFinalPathNameByHandle(h, &buf[0], uint32(len(buf)), 0)
		if herr != nil {
			return "", &os.PathError{Op: "realpath", Path: p, Err: herr}
		}
		if int(n) < len(buf) {
			return stripLongPathPrefix(windows.UTF16ToString(buf[:n])), nil
		}
		buf = make([]uint16, n+1)
	}
}

// stripLongPathPrefix 去掉 GetFinalPathNameByHandle 返回的 \\?\ 前缀，
// 并把 \\?\UNC\server\share 还原成普通 UNC 形式。
func stripLongPathPrefix(s string) string {
	const unc = `\\?\UNC\`
	const local = `\\?\`
	if strings.HasPrefix(s, unc) {
		return `\\` + s[len(unc):]
	}
	if strings.HasPrefix(s, local) {
		return s[len(local):]
	}
	return filepath.Clean(s)
}
