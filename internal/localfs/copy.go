// Package localfs 提供本地文件系统的纯本地操作（复制/搜索），只依赖标准库，
// 不依赖 internal/sftp 或 internal/watch，便于单测与复用。
package localfs

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// CopyReport 是 CopyWithReport 的复制结果报告。顶层源链接直接报错；嵌套符号链接
// 保持跳过（不跟随、不复制链接本身），但会在这里逐条登记，供调用方「准确报告」跳过项，
// 不再静默冒充全部复制成功。
type CopyReport struct {
	FilesCopied     int
	DirsCreated     int
	SkippedSymlinks []string
}

// Copy 复制文件或目录树到 dst；调用方负责按冲突策略决定覆盖/改名/跳过。
// 嵌套符号链接保持跳过（不跟随、不复制链接本身），顶层源链接报错而不是静默假成功；
// 目标文件采用同目录临时文件 + rename 原子覆盖，失败不会截断既有目标。
// 需要知道跳过了哪些链接时使用 CopyWithReport。
func Copy(src, dst string) error {
	_, err := CopyWithReport(src, dst)
	return err
}

// CopyWithReport 与 Copy 相同，并返回复制统计与跳过的嵌套符号链接清单。
// 源与目标字面路径相同时返回 (空报告, nil)（与 CopyLocal 既有 no-op 语义一致）。
func CopyWithReport(src, dst string) (CopyReport, error) {
	srcReal, dstReal, err := CheckCopyPaths(src, dst)
	if err != nil {
		if errors.Is(err, ErrSamePath) {
			return CopyReport{}, nil
		}
		return CopyReport{}, err
	}
	rep := CopyReport{}
	guard := &dirIdentityGuard{}
	if err := copyTree(srcReal, dstReal, srcReal, guard, &rep); err != nil {
		return rep, err
	}
	return rep, nil
}

// dirIdentityGuard 记录已经进入过的源目录身份（设备+inode / Windows 文件索引），
// 防止 bind mount、junction 或异常文件系统形成目录环导致无限递归。
type dirIdentityGuard struct {
	seen []os.FileInfo
}

func (g *dirIdentityGuard) contains(info os.FileInfo) bool {
	for _, s := range g.seen {
		if os.SameFile(s, info) {
			return true
		}
	}
	return false
}

func (g *dirIdentityGuard) add(info os.FileInfo) { g.seen = append(g.seen, info) }

// checkTargetNotLink 校验目标路径自身（已存在时）不得是符号链接/联接点，也不得是
// 与条目类型冲突的已存在对象。目标根**以下**的链接一律拒绝跟随（H4）。
func checkTargetNotLink(dst string, wantDir bool) error {
	fi, err := os.Lstat(dst)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	if IsLinkLikeMode(fi.Mode()) {
		return fmt.Errorf("目标路径是符号链接/联接点，拒绝跟随或覆盖: %s", dst)
	}
	if wantDir && !fi.IsDir() {
		return fmt.Errorf("目标已存在且不是目录: %s", dst)
	}
	if !wantDir && fi.IsDir() {
		return fmt.Errorf("目标已存在目录，不能用文件覆盖: %s", dst)
	}
	return nil
}

func copyTree(src, dst, srcRoot string, guard *dirIdentityGuard, rep *CopyReport) error {
	// 目标落在源树内（含 dst 是 src 祖先、而源条目名恰好映射回源根的情况）：拒绝，
	// 否则会把新目录/文件写进源树甚至覆盖源文件本身。
	if IsSubPath(srcRoot, dst) {
		return fmt.Errorf("%w: 目标 %s 位于源树 %s 内", ErrCopyIntoSubtree, dst, srcRoot)
	}
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if IsLinkLikeMode(info.Mode()) {
		// 嵌套符号链接/联接点：保持跳过，不跟随，并如实登记。
		rep.SkippedSymlinks = append(rep.SkippedSymlinks, src)
		return nil
	}
	if info.IsDir() {
		return copyDir(src, dst, srcRoot, guard, rep)
	}
	if !info.Mode().IsRegular() {
		// FIFO / 设备 / socket 等非常规类型：绝不能 os.Open（FIFO 会阻塞），明确报错。
		return fmt.Errorf("非常规文件类型暂不支持复制: %s (%s)", src, info.Mode().Type())
	}
	if err := checkTargetNotLink(dst, false); err != nil {
		return err
	}
	if err := copyFile(src, dst, info.Mode()); err != nil {
		return err
	}
	rep.FilesCopied++
	return nil
}

func copyDir(src, dst, srcRoot string, guard *dirIdentityGuard, rep *CopyReport) error {
	st, err := os.Stat(src)
	if err != nil {
		return err
	}
	if guard.contains(st) {
		return fmt.Errorf("检测到目录环（源目录重复出现）: %s", src)
	}
	// 目标根以下已存在的链接类分量一律拒绝（不跟随）。目标自身若是目录则额外做身份环检查。
	if err := checkTargetNotLink(dst, true); err != nil {
		return err
	}
	if _, lerr := os.Lstat(dst); lerr == nil {
		dstat, serr := os.Stat(dst)
		if serr != nil {
			return serr
		}
		if guard.contains(dstat) || os.SameFile(st, dstat) {
			return fmt.Errorf("检测到目录环（目标目录与源目录身份相同）: %s → %s", src, dst)
		}
	}
	// 先 ReadDir 快照再 MkdirAll：即使目标路径以某种方式落在源树内，本次新建的目录
	// 也不会出现在待复制清单里（配合上面的真实路径校验形成双保险）。
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	guard.add(st)
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	rep.DirsCreated++
	for _, e := range entries {
		if err := copyTree(filepath.Join(src, e.Name()), filepath.Join(dst, e.Name()), srcRoot, guard, rep); err != nil {
			return err
		}
	}
	return nil
}

// closeFileOut 是 copyFile 显式 Close 的注入点（**仅测试注入**，与
// internal/sftp 的 scanCheckpoint 同风格）：生产恒走真实 Close。
var closeFileOut = func(f *os.File) error { return f.Close() }

// copyFileData 是字节搬运的注入点（**仅测试注入**）：生产恒走 io.Copy，便于确定性模拟
// 中途读写失败并断言「既有目标不被截断」。
var copyFileData = func(dst io.Writer, src io.Reader) (int64, error) { return io.Copy(dst, src) }

// copyFile 以「同目录临时文件 + rename」原子覆盖目标（新 #8）：任何读写/Close 失败只删
// 临时文件，既有目标保持原内容，绝不像旧实现那样先 O_TRUNC 把目标截断。
func copyFile(src, dst string, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	// 打开后复核类型：避免判定与打开之间被替换成 FIFO/设备。
	if st, err := in.Stat(); err != nil {
		return err
	} else if !st.Mode().IsRegular() {
		return fmt.Errorf("非常规文件类型暂不支持复制: %s (%s)", src, st.Mode().Type())
	}
	dir := filepath.Dir(dst)
	out, err := os.CreateTemp(dir, "."+filepath.Base(dst)+".sshore-copy-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	_, copyErr := copyFileData(out, in)
	// A5: 显式 Close 并合并错误 —— 写满盘/NFS 写回失败恰恰发生在 Close 时刻。
	closeErr := closeFileOut(out)
	_ = out.Close() // 注入的 closeFileOut 可能没有真的关掉 fd；double-close 安全。
	if copyErr != nil {
		_ = os.Remove(tmp)
		return copyErr
	}
	if closeErr != nil {
		_ = os.Remove(tmp)
		return closeErr
	}
	if err := os.Chmod(tmp, mode.Perm()); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, dst); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// IsSubPath 判断 child 是否位于 parent 之内（含相等）。用于拒绝"复制/移动到自身子树"。
// A6: Windows 路径大小写不敏感（C:\Data 与 c:\data\sub 必须判 true），否则自身
// 子树守卫可被大小写变体绕过；POSIX 保持大小写敏感语义。
func IsSubPath(parent, child string) bool {
	return isSubPathGOOS(parent, child, runtime.GOOS)
}

// isSubPathGOOS 是 goos 参数化实现，供测试在 Linux 上直调验证 Windows 语义
// （与 internal/update/extract.go 的 goos 参数风格一致）。
func isSubPathGOOS(parent, child, goos string) bool {
	if goos == "windows" {
		// Windows：大小写不敏感、两种分隔符等价。Linux 上 filepath.Clean 不认
		// 反斜杠，故统一成斜杠后 path.Clean（保留 UNC 开头双斜杠），再折叠大小写。
		norm := func(s string) string {
			s = strings.ReplaceAll(s, "\\", "/")
			unc := strings.HasPrefix(s, "//")
			s = path.Clean(s)
			if unc && !strings.HasPrefix(s, "//") {
				s = "/" + s
			}
			return strings.ToLower(s)
		}
		p := strings.TrimRight(norm(parent), "/")
		c := norm(child)
		if p == c {
			return true
		}
		return strings.HasPrefix(c, p+"/")
	}
	p := strings.TrimRight(filepath.Clean(parent), string(filepath.Separator))
	c := filepath.Clean(child)
	if p == c {
		return true
	}
	return strings.HasPrefix(c, p+string(filepath.Separator))
}
