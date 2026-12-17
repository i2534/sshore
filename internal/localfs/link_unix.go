//go:build !windows

package localfs

import "os"

// isLinkLikeMode：Unix 上只有符号链接算链接类（FIFO/设备不是链接）。
func isLinkLikeMode(mode os.FileMode) bool { return mode&os.ModeSymlink != 0 }
