package localfs

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrSamePath 表示源与目标解析后的真实路径相同（CopyLocal 可把它当作 no-op）。
var ErrSamePath = errors.New("源与目标相同")

// ErrCopyIntoSubtree 表示目标位于源目录自身或子树内（含经符号链接/联接点解析后的等价路径），
// 继续复制会自我递归或覆盖源文件，必须拒绝。
var ErrCopyIntoSubtree = errors.New("拒绝复制到自身子树")

// ResolveRealPath 解析路径的真实位置：从路径本身向上找到**最近存在的祖先**，
// 解析该祖先的符号链接/联接点，再把尚不存在的尾部组件拼回去。
//
// 这样即便目标文件/目录尚未创建，也能得到「如果现在创建它，真实会落在哪里」的路径，
// 用于自身子树判断（H4：dst 含指向 src 内部的链接时 EvalSymlinks 对不存在的尾部会报错，
// 不能简单整路径 EvalSymlinks）。Windows 上走 GetFinalPathNameByHandle（能解析 Go 1.23+
// 不是 ModeSymlink 的 junction）；Unix 上走 filepath.EvalSymlinks。
func ResolveRealPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	cur := filepath.Clean(abs)
	var suffix []string
	for {
		if _, lerr := os.Lstat(cur); lerr == nil {
			real, rerr := realPathOfExisting(cur)
			if rerr != nil {
				return "", rerr
			}
			for i := len(suffix) - 1; i >= 0; i-- {
				real = filepath.Join(real, suffix[i])
			}
			return filepath.Clean(real), nil
		} else if !os.IsNotExist(lerr) {
			return "", lerr
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			// 根都不存在（异常环境）：原样返回规范化路径，由调用方后续 IO 报错。
			return cur, nil
		}
		suffix = append(suffix, filepath.Base(cur))
		cur = parent
	}
}

// IsLinkLikeMode 报告一个 os.FileMode 是否代表符号链接、Windows junction 或其它
// 重解析点（reparse point）。
func IsLinkLikeMode(mode os.FileMode) bool { return isLinkLikeMode(mode) }

// IsLinkLike 报告 path 自身是否存在且是符号链接/联接点/重解析点（按 Lstat，不跟随）。
// 路径不存在时返回 (false, nil)；其它 stat 错误返回该错误。
func IsLinkLike(path string) (bool, error) {
	info, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return IsLinkLikeMode(info.Mode()), nil
}

// CheckCopyPaths 是 Copy/CopyLocal 的路径预检：解析源/目标真实路径并拒绝
//   - 顶层源路径本身是符号链接/联接点（不静默假成功）；
//   - 目标解析后与源相同（ErrSamePath；仅当传入的源/目标字面路径也相同才可视为 no-op）；
//   - 目标解析后位于源目录自身或子树内（ErrCopyIntoSubtree）；
//   - 源为文件时目标末级本身已是符号链接/联接点（拒绝跟随覆盖链接目标）。
//
// 目录复制到符号链接指向的目录时，dst 作为目标根按解析后的真实目录落盘（合法目标根链接）；
// 目标根以下任何已存在的链接类分量仍由 Copy 递归逐项拒绝。
//
// 返回解析后的真实源/目标路径，Copy 实际使用它们落盘：祖先链上的合法符号链接
// （例如用户主目录本身经链接挂载）因此被允许，而不会因路径里出现链接就被一刀切拒绝。
func CheckCopyPaths(src, dst string) (srcReal, dstReal string, err error) {
	sp, err := filepath.Abs(src)
	if err != nil {
		return "", "", err
	}
	dp, err := filepath.Abs(dst)
	if err != nil {
		return "", "", err
	}
	linfo, err := os.Lstat(sp)
	if err != nil {
		return "", "", err
	}
	if IsLinkLikeMode(linfo.Mode()) {
		return "", "", fmt.Errorf("源路径是符号链接/联接点，暂不支持复制: %s", sp)
	}
	srcReal, err = ResolveRealPath(sp)
	if err != nil {
		return "", "", err
	}
	dstReal, err = ResolveRealPath(dp)
	if err != nil {
		return "", "", err
	}
	if pathsEqual(srcReal, dstReal) {
		if pathsEqual(sp, dp) {
			return srcReal, dstReal, fmt.Errorf("%w: %s", ErrSamePath, sp)
		}
		return srcReal, dstReal, fmt.Errorf("%w: 目标 %s 经符号链接/联接点指向源 %s", ErrCopyIntoSubtree, dp, sp)
	}
	if IsSubPath(srcReal, dstReal) {
		return srcReal, dstReal, fmt.Errorf("%w: %s → %s", ErrCopyIntoSubtree, sp, dp)
	}
	// 目标路径本身若已存在且是符号链接/联接点：
	//   - 源是文件：目标文件就是末级落点，绝不能跟随链接去覆盖链接目标（否则可借 dst 链接
	//     写到用户没选的敏感位置）⇒ 拒绝；
	//   - 源是目录：dst 是目标根，前面的真实路径解析已经把它解析成真实目录（类似合法祖先
	//     链接）；若它指向源自身/源子树，上面的 ErrSamePath/ErrCopyIntoSubtree 已拒绝；
	//     指向其它目录时按解析后的真实目录落盘（目标根以下的链接仍由递归逐项拒绝）。
	if !linfo.IsDir() {
		if link, lerr := IsLinkLike(dp); lerr != nil {
			return "", "", lerr
		} else if link {
			return srcReal, dstReal, fmt.Errorf("目标路径是符号链接/联接点，拒绝跟随或覆盖: %s", dp)
		}
	}
	return srcReal, dstReal, nil
}

// pathsEqual 判断两个已规范化的绝对路径是否指向同一位置（Windows 大小写不敏感）。
func pathsEqual(a, b string) bool {
	return IsSubPath(a, b) && IsSubPath(b, a)
}
