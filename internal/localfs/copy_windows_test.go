//go:build windows

package localfs

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestStripLongPathPrefix(t *testing.T) {
	cases := map[string]string{
		`\\?\C:\data\x`:       `C:\data\x`,
		`\\?\UNC\srv\share\x`: `\\srv\share\x`,
		`C:\plain`:            `C:\plain`,
	}
	for in, want := range cases {
		if got := stripLongPathPrefix(in); got != want {
			t.Fatalf("stripLongPathPrefix(%q) = %q, want %q", in, got, want)
		}
	}
}

// Windows junction（IO_REPARSE_TAG_MOUNT_POINT）在 Go 1.23+ 不是 ModeSymlink，
// 必须被 IsLinkLike/ResolveRealPath 识别为链接类并解析到真实目标。
func TestWindowsJunctionIsLinkLikeAndResolves(t *testing.T) {
	target := t.TempDir()
	base := t.TempDir()
	junc := filepath.Join(base, "junc")
	if err := exec.Command("cmd", "/c", "mklink", "/J", junc, target).Run(); err != nil {
		t.Skipf("无法创建 junction: %v", err)
	}
	link, err := IsLinkLike(junc)
	if err != nil || !link {
		t.Fatalf("junction 必须被识别为链接类: link=%v err=%v", link, err)
	}
	got, err := ResolveRealPath(filepath.Join(junc, "new", "file.txt"))
	if err != nil {
		t.Fatalf("ResolveRealPath: %v", err)
	}
	want, err := ResolveRealPath(filepath.Join(target, "new", "file.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !pathsEqual(got, want) {
		t.Fatalf("junction 未被解析: got %q want %q", got, want)
	}
}

// 目标根以下的 junction 必须拒绝跟随；合法祖先 junction 允许。
func TestCopyRejectsJunctionBelowTargetRoot(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	if err := os.MkdirAll(filepath.Join(src, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "sub", "evil.txt"), []byte("EVIL"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(dir, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "dst")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := exec.Command("cmd", "/c", "mklink", "/J", filepath.Join(dst, "sub"), outside).Run(); err != nil {
		t.Skipf("无法创建 junction: %v", err)
	}
	err := Copy(src, dst)
	if err == nil {
		t.Fatal("目标根以下的 junction 必须拒绝")
	}
	if _, serr := os.Stat(filepath.Join(outside, "evil.txt")); !os.IsNotExist(serr) {
		t.Fatalf("不得穿过 junction 写到根之外: stat err=%v", serr)
	}
}
