package sftp

import (
	"context"
	"errors"
	"fmt"
	"github.com/pkg/sftp"
	"os"
	"path"
	"strings"
	"syscall"
	"time"
)

// itemFrom 是唯一构造 Item 的地方：ModTime 必须逐字保持 2006-01-02 15:04。
// watch/sync 用它做**字符串比较**（远端快照 vs 记录值），格式一变就会出现假冲突；
// 零值 mtime 输出空串，前端据此显示 "—"。Mode 必须填（UI 暂不使用，但字段不可空）。
func itemFrom(name string, size int64, isDir bool, mode os.FileMode, mtime time.Time) Item {
	mt := ""
	if !mtime.IsZero() {
		mt = mtime.Format("2006-01-02 15:04")
	}
	return Item{Name: name, Size: size, IsDir: isDir, Mode: mode.String(), ModTime: mt}
}

func (g *GoBackend) Home(host, user string) (string, error) {
	if err := validateHostAlias(host); err != nil {
		return "", err
	}
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return "", err
	}
	reusable := true
	defer func() { g.pool.Release(s, reusable) }()
	if s.Conn == nil {
		reusable = false
		return "", &TransferError{Op: "sftp pwd", Host: host, Err: errors.New("会话没有 SFTP 连接")}
	}
	wd, err := s.Conn.Getwd()
	if err != nil {
		reusable = false
		return "", err
	}
	return wd, nil
}

func (g *GoBackend) List(host, user, path string) ([]Item, error) {
	if err := validateHostAlias(host); err != nil {
		return nil, err
	}
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return nil, err
	}
	reusable := true
	defer func() { g.pool.Release(s, reusable) }()
	if s.Conn == nil {
		reusable = false
		return nil, &TransferError{Op: "sftp ls", Host: host, Path: path, Err: errors.New("会话没有 SFTP 连接")}
	}
	infos, err := s.Conn.ReadDirContext(context.Background(), path)
	if err != nil {
		// 会话级失败（含关会话导致的取消）：不归还给 idle 复用。
		reusable = false
		return nil, &TransferError{Op: "sftp ls", Host: host, Path: path, Err: err, RemoteMsg: s.Proc.StderrText()}
	}
	items := make([]Item, 0, len(infos))
	for _, fi := range infos {
		if fi.Name() == "." || fi.Name() == ".." {
			continue
		}
		items = append(items, itemFrom(fi.Name(), fi.Size(), fi.IsDir(), fi.Mode(), fi.ModTime()))
	}
	return items, nil
}

// ListMany：失败目录**缺席**于返回 map（绝不返回空切片）—— Search 与 sync 都依赖这条契约，
// 一旦把「列不出来」当成「空目录」，sync 的删除闸门会误删本地文件。
func (g *GoBackend) ListMany(host, user string, paths []string) (map[string][]Item, error) {
	if err := validateHostAlias(host); err != nil {
		return nil, err
	}
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return nil, err
	}
	reusable := true
	defer func() { g.pool.Release(s, reusable) }()
	if s.Conn == nil {
		reusable = false
		return nil, &TransferError{Op: "sftp ls", Host: host, Err: errors.New("会话没有 SFTP 连接")}
	}
	res := make(map[string][]Item, len(paths))
	for _, p := range paths {
		infos, err := s.Conn.ReadDirContext(context.Background(), p)
		if err != nil {
			// H5：底层传输/连接错误（非 *sftp.StatusError）立即判死会话并返回，
			// 不吞错 continue 归还死会话。
			if isTransportError(err) {
				reusable = false
				return nil, &TransferError{Op: "sftp ls", Host: host, Path: p, Err: err, RemoteMsg: s.Proc.StderrText()}
			}
			// 单文件路径：OPENDIR 对文件必败（ENOTDIR），但文件本身可能存在——
			// 单文件同步规则（alignFile）依赖 ListMany 返回文件自身的元信息。
			// 回退 Stat：成功且非目录 ⇒ 单条条目；Stat 也失败才保持「缺席 = 未知」。
			// 目录的 ReadDir 失败（如无权限）不走此分支：Stat 成功但 IsDir ⇒ 跳过，
			// 既有「缺席」语义逐字不变（2026-12-11 真机报告：单文件规则恒报缺失）。
			if fi, serr := s.Conn.Stat(p); serr == nil && !fi.IsDir() {
				res[p] = []Item{itemFrom(fi.Name(), fi.Size(), false, fi.Mode(), fi.ModTime())}
			} else if serr != nil && isTransportError(serr) {
				reusable = false
				return nil, &TransferError{Op: "sftp ls", Host: host, Path: p, Err: serr, RemoteMsg: s.Proc.StderrText()}
			}
			continue
		}
		items := make([]Item, 0, len(infos))
		for _, fi := range infos {
			if fi.Name() == "." || fi.Name() == ".." {
				continue
			}
			items = append(items, itemFrom(fi.Name(), fi.Size(), fi.IsDir(), fi.Mode(), fi.ModTime()))
		}
		res[p] = items
	}
	return res, nil
}

// isTransportError 判底层传输/连接错误（H5）：pkg/sftp 会把 *StatusError 归一化为
// os.ErrNotExist / os.ErrPermission 等标准错误，这些与 StatusError 本身都是远端对
// 单路径的正常拒绝（缺席语义）；其余错误（EOF、连接丢失、closed pipe 等）说明
// 会话已死，必须丢弃并上报，不得吞错归还死会话。
func isTransportError(err error) bool {
	if err == nil {
		return false
	}
	var se *sftp.StatusError
	if errors.As(err, &se) {
		return false
	}
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) ||
		errors.Is(err, syscall.ENOTDIR) {
		return false
	}
	return true
}
func (g *GoBackend) Remove(host, user, path string) error {
	if err := validateHostAlias(host); err != nil {
		return err
	}
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return err
	}
	reusable := true
	defer func() { g.pool.Release(s, reusable) }()
	if s.Conn == nil {
		reusable = false
		return &TransferError{Op: "sftp rm", Host: host, Path: path, Err: errors.New("会话没有 SFTP 连接")}
	}
	if err := s.Conn.Remove(path); err != nil {
		reusable = false
		return &TransferError{Op: "sftp rm", Host: host, Path: path, Err: err, RemoteMsg: s.Proc.StderrText()}
	}
	return nil
}

// removeMaxDepth / removeMaxEntries 是递归删除的硬上限（修复轮 1 / F6）。
// 做成变量而不是常量：单测可以调小，确定性地验证「撞上限即整体失败、且未删除任何东西」。
var (
	removeMaxDepth   = 64
	removeMaxEntries = 100000
)

// RemoveRecursive 保留旧语义：拒绝根路径、目录不可读即整体失败（不静默漏删）。
// Walk 的错误一律上报 —— 部分删除绝不回滚，也绝不把「有目录没走到」当成成功。
//
// 修复轮 1：
//   - F5：条目类型用 Walker 自己的 Stat（Lstat 语义，与 Walk 的非跟随语义一致）。
//     原先用 Conn.Stat（跟随符号链接）会把「指向目录的符号链接」误判成目录，
//     RemoveDirectory(link) 报 ENOTDIR 让整次递归失败；顺带省掉每个条目一次往返。
//     目标自身也用 Lstat 区分（符号链接按普通文件 unlink）。
//   - F6：拒绝 "."/".." 等相对根；遍历有深度与条目数上限，且**在收集阶段**撞上限即
//     整体失败 —— 此时还没删任何东西，不会留下删一半的树。
func (g *GoBackend) RemoveRecursive(host, user, remotePath string) error {
	if err := validateHostAlias(host); err != nil {
		return err
	}
	// M5：与 BatchBackend 共享 .. 分量防护。
	clean, err := validateRemoveRecursiveTarget(remotePath)
	if err != nil {
		return err
	}
	remotePath = clean
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return err
	}
	reusable := true
	defer func() { g.pool.Release(s, reusable) }()
	if s.Conn == nil {
		reusable = false
		return &TransferError{Op: "sftp rm -r", Host: host, Path: remotePath, Err: errors.New("会话没有 SFTP 连接")}
	}
	// 两相：先把 Walk 完整走完（只收集，不在遍历中做任何远端写操作 —— 库的 Walk 在
	// 遍历期间并发发请求会让连接紊乱，实测报 "connection lost"），再自底向上删除。
	var files, dirs []string // dirs 按父→子收集，删除时倒序即子→父
	entries := 0
	w := s.Conn.Walk(remotePath)
	for w.Step() {
		if err := w.Err(); err != nil {
			reusable = false
			return &TransferError{Op: "sftp rm -r", Host: host, Path: remotePath, Err: err, RemoteMsg: s.Proc.StderrText()}
		}
		p := w.Path()
		if path.Clean(p) == clean {
			continue // 目标自身最后删
		}
		entries++
		if entries > removeMaxEntries {
			reusable = false
			return &TransferError{Op: "sftp rm -r", Host: host, Path: remotePath,
				Err: fmt.Errorf("递归删除条目数超过上限 %d，已中止（未删除任何文件）", removeMaxEntries)}
		}
		if depth := removeDepth(clean, p); depth > removeMaxDepth {
			reusable = false
			return &TransferError{Op: "sftp rm -r", Host: host, Path: remotePath,
				Err: fmt.Errorf("递归删除深度超过上限 %d，已中止（未删除任何文件）", removeMaxDepth)}
		}
		// F5：用 Walker 自己的 FileInfo（Lstat 语义）分类，绝不 Conn.Stat 跟随符号链接。
		if fi := w.Stat(); fi != nil && fi.IsDir() {
			dirs = append(dirs, p)
			continue
		}
		files = append(files, p)
	}
	for _, f := range files {
		if err := s.Conn.Remove(f); err != nil {
			reusable = false
			return &TransferError{Op: "sftp rm -r", Host: host, Path: f, Err: err, RemoteMsg: s.Proc.StderrText()}
		}
	}
	// dirs 是父→子收集的，倒序删除保证先删空子目录再删父目录。
	for i := len(dirs) - 1; i >= 0; i-- {
		if err := s.Conn.RemoveDirectory(dirs[i]); err != nil {
			reusable = false
			return &TransferError{Op: "sftp rm -r", Host: host, Path: dirs[i], Err: err, RemoteMsg: s.Proc.StderrText()}
		}
	}
	// 目标自身（文件或目录）最后删：用 Lstat 区分（不跟随符号链接，符号链接按文件 unlink），
	// 保证失败时上报的是**正确操作**的错误（对文件报 RemoveDirectory 的失败会掩盖真因）。
	// Lstat 失败按文件处理，错误原样上报。
	if fi, serr := s.Conn.Lstat(remotePath); serr == nil && fi.IsDir() {
		if err := s.Conn.RemoveDirectory(remotePath); err != nil {
			reusable = false
			return &TransferError{Op: "sftp rm -r", Host: host, Path: remotePath, Err: err, RemoteMsg: s.Proc.StderrText()}
		}
	} else if err := s.Conn.Remove(remotePath); err != nil {
		reusable = false
		return &TransferError{Op: "sftp rm -r", Host: host, Path: remotePath, Err: err, RemoteMsg: s.Proc.StderrText()}
	}
	return nil
}

// removeDepth 返回 p 相对 root 的层级（root 的直接子项为 1）。
func removeDepth(root, p string) int {
	rel := strings.TrimPrefix(path.Clean(p), root)
	rel = strings.TrimPrefix(rel, "/")
	if rel == "" {
		return 0
	}
	return strings.Count(rel, "/") + 1
}

func (g *GoBackend) Mkdir(host, user, path string) error {
	if err := validateHostAlias(host); err != nil {
		return err
	}
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return err
	}
	reusable := true
	defer func() { g.pool.Release(s, reusable) }()
	if s.Conn == nil {
		reusable = false
		return &TransferError{Op: "sftp mkdir", Host: host, Path: path, Err: errors.New("会话没有 SFTP 连接")}
	}
	if err := s.Conn.Mkdir(path); err != nil {
		reusable = false
		return &TransferError{Op: "sftp mkdir", Host: host, Path: path, Err: err, RemoteMsg: s.Proc.StderrText()}
	}
	return nil
}

// Rename 必须覆盖已存在目标（保持旧 sftp rename 语义）→ 用 PosixRename，扩展缺失时明确失败
// 而不是退化成一条会静默失败的普通 rename（那会让用户以为改名成功了）。
func (g *GoBackend) Rename(host, user, oldPath, newPath string) error {
	if err := validateHostAlias(host); err != nil {
		return err
	}
	s, err := g.pool.AcquireList(context.Background(), host, user)
	if err != nil {
		return err
	}
	reusable := true
	defer func() { g.pool.Release(s, reusable) }()
	if s.Conn == nil {
		reusable = false
		return &TransferError{Op: "sftp rename", Host: host, Path: oldPath, Err: errors.New("会话没有 SFTP 连接")}
	}
	if _, ok := s.Conn.HasExtension(posixRenameExt); !ok {
		reusable = false
		return &TransferError{Op: "sftp rename", Host: host, Path: oldPath,
			Err: errors.New("远端不支持原子覆盖改名，请先删除目标")}
	}
	// 新 #9：预检源/目标类型（Lstat 不跟随符号链接）。若目标已存在且源/目标任一方是目录，
	// 明确拒绝覆盖（中文错误、绝不先删目标）；文件→文件保持 PosixRename 原子替换。
	oldInfo, oerr := s.Conn.Lstat(oldPath)
	if oerr != nil {
		if isTransportError(oerr) {
			reusable = false
		}
		return &TransferError{Op: "sftp rename", Host: host, Path: oldPath, Err: oerr, RemoteMsg: s.Proc.StderrText()}
	}
	newInfo, nerr := s.Conn.Lstat(newPath)
	switch {
	case nerr == nil:
		if oldInfo.IsDir() || newInfo.IsDir() {
			return &TransferError{Op: "sftp rename", Host: host, Path: newPath,
				Err: fmt.Errorf("拒绝覆盖已存在的目录：目标 %q 已存在，且源或目标为目录；请先删除目标", newPath)}
		}
	case os.IsNotExist(nerr):
		// 目标不存在：允许文件或目录改名（PosixRename 底层是 rename(2)）。
	default:
		if isTransportError(nerr) {
			reusable = false
		}
		return &TransferError{Op: "sftp rename", Host: host, Path: newPath, Err: nerr, RemoteMsg: s.Proc.StderrText()}
	}
	if err := s.Conn.PosixRename(oldPath, newPath); err != nil {
		reusable = false
		return &TransferError{Op: "sftp rename", Host: host, Path: oldPath, Err: err, RemoteMsg: s.Proc.StderrText()}
	}
	return nil
}
