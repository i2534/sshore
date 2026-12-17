package pathguard

import (
	"strings"
	"testing"
)

func TestValidateWindowsComponentRejectsUnsafeNames(t *testing.T) {
	cases := []struct {
		name string
		want string // 期望错误里包含的关键字（空=只要报错即可）
	}{
		{"", "空"},
		{".", "非法"},
		{"..", "非法"},
		{".. ", "结尾"},
		{".. .", "结尾"},
		{"foo.", "结尾"},
		{"foo ", "结尾"},
		{"a<b", "非法字符"},
		{"a>b", "非法字符"},
		{"a\"b", "非法字符"},
		{"a|b", "非法字符"},
		{"a?b", "非法字符"},
		{"a*b", "非法字符"},
		{"a:b", "非法字符"},
		{"a\\b", "非法字符"},
		{"a/b", "非法字符"},
		{"a\x01b", "控制字符"},
		{"a\x7fb", "控制字符"},
		{"CON", "保留设备名"},
		{"con", "保留设备名"},
		{"PRN", "保留设备名"},
		{"AUX", "保留设备名"},
		{"NUL", "保留设备名"},
		{"NUL.txt", "保留设备名"},
		{"CON.tar.gz", "保留设备名"},
		{"com1", "保留设备名"},
		{"COM9.log", "保留设备名"},
		{"LPT1", "保留设备名"},
		{"lpt9.bak", "保留设备名"},
		{"CONIN$", "保留设备名"},
		{"CONOUT$", "保留设备名"},
		{"CON .txt", "保留设备名"},
	}
	for _, c := range cases {
		err := ValidateWindowsComponent(c.name)
		if err == nil {
			t.Fatalf("Windows 应拒绝 %q", c.name)
		}
		if c.want != "" && !strings.Contains(err.Error(), c.want) {
			t.Fatalf("拒绝 %q 的错误应含 %q, got %v", c.name, c.want, err)
		}
	}
}

func TestValidateWindowsComponentAllowsNormalNames(t *testing.T) {
	for _, name := range []string{
		"a.txt", "normal", "sub-dir", "with space", "a.b.c", "COM10", "LPT0", "CONSOLE", "CONx", "nul_1", ".hidden", "中文名", "a+b=c",
	} {
		if err := ValidateWindowsComponent(name); err != nil {
			t.Fatalf("Windows 不应拒绝合法名 %q: %v", name, err)
		}
	}
}

func TestValidateComponentGOOS(t *testing.T) {
	// Linux 保持合法 POSIX 名：尾随空格/点、非法 Windows 字符、保留设备名均合法。
	for _, name := range []string{".. ", "foo.", "a:b", `a\b`, "CON", "NUL.txt", "a*b", "x?y", "a|b", "a<b"} {
		if err := ValidateComponent(name, "linux"); err != nil {
			t.Fatalf("linux 不应拒绝 %q: %v", name, err)
		}
	}
	// 任何平台都拒绝空 / . / ..。
	for _, goos := range []string{"linux", "windows", "darwin"} {
		for _, name := range []string{"", ".", ".."} {
			if err := ValidateComponent(name, goos); err == nil {
				t.Fatalf("%s 应拒绝 %q", goos, name)
			}
		}
	}
}

func TestValidateRelPath(t *testing.T) {
	// windows：逐分量拒绝尾随空格/点、保留设备名与非法字符。
	for _, rel := range []string{
		".. /evil", ".. .", "sub/.. /x", "sub/foo./x", "CON", "dir/NUL.txt", "a/COM1.log", "a:b/c", `a\b`, "a/<b>/c", "a//b", "/abs", "a/", "", ".", "..", "a/../b",
	} {
		if err := ValidateRelPath(rel, "windows"); err == nil {
			t.Fatalf("windows 应拒绝相对路径 %q", rel)
		}
	}
	// linux：只拒绝空/./.. 与空分量；含反斜杠、冒号、尾随空格的合法 POSIX 名放行。
	for _, rel := range []string{"a//b", "a/./b", "a/../b", "/abs", "a/"} {
		if err := ValidateRelPath(rel, "linux"); err == nil {
			t.Fatalf("linux 应放行 %q（仅空分量/./.. 非法）", rel)
		}
	}
	for _, rel := range []string{"a.txt", "sub/a.txt", `a\b`, "a:b/c", "sub/.. /x", "dir/NUL.txt", "a* b/c"} {
		if err := ValidateRelPath(rel, "linux"); err != nil {
			t.Fatalf("linux 不应拒绝合法相对路径 %q: %v", rel, err)
		}
	}
	for _, rel := range []string{"a.txt", "sub/a.txt", "sub/deep/b.bin", "a b/c-d.e"} {
		for _, goos := range []string{"linux", "windows"} {
			if err := ValidateRelPath(rel, goos); err != nil {
				t.Fatalf("%s 不应拒绝正常路径 %q: %v", goos, rel, err)
			}
		}
	}
}
