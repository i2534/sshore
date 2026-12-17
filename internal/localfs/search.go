package localfs

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"sshore/internal/namepattern"
)

// Hit 是一次本地深搜的命中项；Path 为相对 root 的路径。
type Hit struct {
	Path    string `json:"path"`
	IsDir   bool   `json:"isDir"`
	Size    int64  `json:"size"`
	ModTime string `json:"modTime"`
}

// SearchOpts 的深度语义与 internal/config、internal/watch 一致。
type SearchOpts struct {
	MaxDepth int
	Limit    int
}

// Search 用 filepath.WalkDir 搜索 root：不跟随符号链接，不可读目录跳过并计数。
func Search(ctx context.Context, root, pattern string, o SearchOpts) ([]Hit, int, bool, error) {
	if o.Limit <= 0 {
		o.Limit = 500
	}
	root = filepath.Clean(root)
	// L4：根不存在/不可读/不是目录必须作为 error 返回，不能降格成「N 个目录不可读」的
	// 普通计数（调用方会误以为搜索成功完成且没有匹配）。
	st, statErr := os.Stat(root)
	if statErr != nil {
		return nil, 0, false, statErr
	}
	if !st.IsDir() {
		return nil, 0, false, fmt.Errorf("搜索根不是目录: %s", root)
	}
	// 根是目录符号链接时先解析成真实目录，否则 WalkDir 按 Lstat 只会把它当普通项、不递归。
	if isLink, lerr := IsLinkLike(root); lerr == nil && isLink {
		if resolved, rerr := ResolveRealPath(root); rerr == nil {
			root = resolved
		}
	}
	hits := []Hit{}
	skipped := 0
	truncated := false
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if p == root {
				// 根错误（竞态下被删/权限变化）原样返回，不混进 skipped。
				return err
			}
			skipped++
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if p == root {
			return nil
		}
		rel, relErr := filepath.Rel(root, p)
		if relErr != nil {
			return nil
		}
		rel = filepath.ToSlash(rel)
		depth := strings.Count(rel, "/")
		// add 统一"先判上限再放行"，避免目录分支与文件分支的截断口径不一致
		// （目录分支原来会把命中推到 limit+1）。返回 false ⇒ 已达上限，调用方 SkipAll。
		// A7: truncated 只在**试图添加第 Limit+1 条**时置位 —— 恰好 Limit 个命中
		// 且没有更多命中时不得误报（原来 append 后的后置置位会误报）。
		add := func(h Hit) bool {
			if len(hits) >= o.Limit {
				truncated = true
				return false
			}
			hits = append(hits, h)
			return true
		}
		if d.IsDir() {
			atMaxDepth := o.MaxDepth >= 0 && depth >= o.MaxDepth
			if namepattern.Match(pattern, rel, d.Name()) {
				if !add(Hit{Path: rel, IsDir: true}) {
					return fs.SkipAll
				}
			}
			if atMaxDepth {
				return fs.SkipDir
			}
			return nil
		}
		info, infoErr := d.Info()
		hit := Hit{Path: rel, IsDir: false}
		if infoErr == nil {
			hit.Size = info.Size()
			hit.ModTime = info.ModTime().Format("2006-01-02 15:04")
		}
		if namepattern.Match(pattern, rel, d.Name()) {
			if !add(hit) {
				return fs.SkipAll
			}
		}
		return nil
	})
	// 取消（ctx 错误）时同样返回已扫描到的部分结果 + err；调用方（app.go）会把它转成
	// Cancelled=true 的正常返回，以免 Wails 因 err != nil 丢弃 Result。
	return hits, skipped, truncated, err
}
