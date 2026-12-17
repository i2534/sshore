package localfs

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestSearchFindsByNameAndDepth(t *testing.T) {
	root := t.TempDir()
	_ = os.MkdirAll(filepath.Join(root, "sub"), 0o755)
	_ = os.WriteFile(filepath.Join(root, "a.log"), []byte("1"), 0o644)
	_ = os.WriteFile(filepath.Join(root, "sub", "b.log"), []byte("22"), 0o644)
	hits, _, _, err := Search(context.Background(), root, "*.log", SearchOpts{MaxDepth: 0, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Path != "a.log" {
		t.Fatalf("depth 0 hits = %+v", hits)
	}
	hits, _, _, err = Search(context.Background(), root, "*.log", SearchOpts{MaxDepth: 1, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("depth 1 hits = %+v", hits)
	}
}

func TestSearchTruncatesAndCancels(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"a.log", "b.log"} {
		_ = os.WriteFile(filepath.Join(root, n), []byte("x"), 0o644)
	}
	hits, _, truncated, err := Search(context.Background(), root, "*.log", SearchOpts{MaxDepth: 0, Limit: 1})
	if err != nil || !truncated || len(hits) != 1 {
		t.Fatalf("truncate: hits=%v truncated=%v err=%v", hits, truncated, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _, err = Search(ctx, root, "", SearchOpts{MaxDepth: 0, Limit: 10})
	if err == nil {
		t.Fatal("expected ctx error")
	}
}

// A7: 恰好 Limit 个命中且没有更多命中时，不得误报 truncated。
func TestSearchExactlyLimitNotTruncated(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"a.log", "b.log", "c.log"} {
		if err := os.WriteFile(filepath.Join(root, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hits, _, truncated, err := Search(context.Background(), root, "*.log", SearchOpts{MaxDepth: 0, Limit: 3})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 3 {
		t.Fatalf("want 3 hits, got %d: %+v", len(hits), hits)
	}
	if truncated {
		t.Fatal("恰好 Limit 个命中、没有更多命中时不得误报 truncated")
	}
}

// A7 对照：Limit+1 个命中 → truncated=true 且 hits 长度=Limit（截断语义不变）。
func TestSearchOverLimitTruncated(t *testing.T) {
	root := t.TempDir()
	for _, n := range []string{"a.log", "b.log", "c.log", "d.log"} {
		if err := os.WriteFile(filepath.Join(root, n), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hits, _, truncated, err := Search(context.Background(), root, "*.log", SearchOpts{MaxDepth: 0, Limit: 3})
	if err != nil || !truncated || len(hits) != 3 {
		t.Fatalf("truncate: hits=%d truncated=%v err=%v", len(hits), truncated, err)
	}
}

func TestSearchSkipsSymlinkTargets(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	_ = os.WriteFile(filepath.Join(outside, "outside.log"), []byte("x"), 0o644)
	if err := os.Symlink(outside, filepath.Join(root, "link")); err != nil {
		t.Skip("symlink not supported")
	}
	hits, _, _, err := Search(context.Background(), root, "*.log", SearchOpts{MaxDepth: 5, Limit: 100})
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hits {
		if h.Path == "link/outside.log" {
			t.Fatalf("must not follow symlinked dirs: %+v", hits)
		}
	}
}

// L4: 根不存在 / 不是目录 / 不可读必须以 error 返回，不能降格成 skipped 计数。
func TestSearchRootErrors(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "no-such-dir")
	if _, _, _, err := Search(context.Background(), missing, "*", SearchOpts{}); err == nil {
		t.Fatal("根不存在必须返回 error")
	}
	f := filepath.Join(t.TempDir(), "file.txt")
	if err := os.WriteFile(f, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := Search(context.Background(), f, "*", SearchOpts{}); err == nil {
		t.Fatal("根不是目录必须返回 error")
	}
}

func TestSearchUnreadableRootReturnsError(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 无 unix 目录权限位语义")
	}
	if os.Geteuid() == 0 {
		t.Skip("root 下 CAP_DAC_OVERRIDE 会绕过权限")
	}
	root := t.TempDir()
	if err := os.Chmod(root, 0o000); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(root, 0o755) })
	if _, _, _, err := Search(context.Background(), root, "*", SearchOpts{}); err == nil {
		t.Fatal("根不可读必须返回 error")
	}
}

// 根是目录符号链接时应解析后正常搜索（不跟随嵌套链接，但根本身可用）。
func TestSearchRootDirectorySymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 创建软链需要额外权限")
	}
	realRoot := t.TempDir()
	if err := os.WriteFile(filepath.Join(realRoot, "a.log"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	linkRoot := filepath.Join(t.TempDir(), "linkroot")
	if err := os.Symlink(realRoot, linkRoot); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	hits, _, _, err := Search(context.Background(), linkRoot, "*.log", SearchOpts{MaxDepth: 3, Limit: 10})
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(hits) != 1 || hits[0].Path != "a.log" {
		t.Fatalf("hits = %+v", hits)
	}
}
