//go:build windows

package localfs

import "os"

// isLinkLikeMode：Windows 上同时识别符号链接与 junction/其它重解析点。
// Go 1.23+ 把 junction 报告为 ModeIrregular（不是 ModeSymlink），必须一并拒绝；
// 否则目标根下的 junction 会被当成普通目录/文件跟随，可能形成递归或越界写。
func isLinkLikeMode(mode os.FileMode) bool {
	return mode&(os.ModeSymlink|os.ModeIrregular) != 0
}
