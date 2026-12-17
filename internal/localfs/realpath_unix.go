//go:build !windows

package localfs

import "path/filepath"

// realPathOfExisting 解析一个已存在路径的真实位置（跟随全部符号链接）。
func realPathOfExisting(p string) (string, error) {
	return filepath.EvalSymlinks(p)
}
