// Package pathguard 提供跨平台共享的路径分量校验（纯词法、无 I/O）。
//
// 目标是给「远端相对路径落到本地」的场景提供统一的 Windows 安全守卫：
// 拒绝尾随空格/点分量、非法字符、保留设备名（含带扩展名变体），同时保留
// Linux/POSIX 下合法的反斜杠、冒号等文件名。internal/sftp 的 GetTree 与
// internal/localfs 的复制/写入路径都复用这里的规则，避免两处各写一份而漂移。
package pathguard

import (
	"fmt"
	"strings"
)

// windowsReservedNames 是 Windows 设备保留名（大小写不敏感）。
// 另外把 CONIN$/CONOUT$ 纳入，它们同样是控制台设备别名。
var windowsReservedNames = map[string]bool{
	"CON":     true,
	"PRN":     true,
	"AUX":     true,
	"NUL":     true,
	"CONIN$":  true,
	"CONOUT$": true,
	"COM1":    true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// windowsBadChars 是 Windows 文件名中不允许出现的字符（冒号含 ADS/盘符语义，
// 反斜杠与斜杠是分隔符；它们都必须按危险分量拒绝）。
const windowsBadChars = `<>:"|?*\/`

// IsWindowsReservedName 报告 comp 是否是 Windows 保留设备名（大小写不敏感）。
// 按「第一个点之前的部分」判定，因此 NUL.txt / CON.tar.gz / COM1.log 同样命中；
// 判定前会去掉尾部空格/点（Win32 会剥离它们，属于同一设备名变体）。
func IsWindowsReservedName(comp string) bool {
	base := comp
	if i := strings.IndexByte(base, '.'); i >= 0 {
		base = base[:i]
	}
	base = strings.TrimRight(base, " .")
	if base == "" {
		return false
	}
	return windowsReservedNames[strings.ToUpper(base)]
}

// ValidateWindowsComponent 校验单个 Windows 路径分量。规则：
//   - 不得为空、"." 或 ".."；
//   - 不得以空格或点结尾（Win32 会静默剥离它们，导致 ".. " 解析成 ".." 逃逸）；
//   - 不得含 < > " | ? * : \ / 或控制字符（含 NUL、DEL）；
//   - 不得是保留设备名（含带扩展名变体，如 CON.txt、NUL.tar.gz）。
func ValidateWindowsComponent(comp string) error {
	if comp == "" {
		return fmt.Errorf("路径分量为空")
	}
	if comp == "." || comp == ".." {
		return fmt.Errorf("路径分量 %q 非法（. / ..）", comp)
	}
	if strings.HasSuffix(comp, " ") || strings.HasSuffix(comp, ".") {
		return fmt.Errorf("路径分量 %q 不得以空格或点结尾（Win32 会剥离它们）", comp)
	}
	if strings.ContainsAny(comp, windowsBadChars) {
		return fmt.Errorf("路径分量 %q 含 Windows 非法字符", comp)
	}
	for _, r := range comp {
		if r < 0x20 || r == 0x7f {
			return fmt.Errorf("路径分量 %q 含控制字符", comp)
		}
	}
	if IsWindowsReservedName(comp) {
		return fmt.Errorf("路径分量 %q 是 Windows 保留设备名", comp)
	}
	return nil
}

// ValidateComponent 按目标平台校验单个路径分量。
// goos=windows 时走 ValidateWindowsComponent；其它平台只拒绝空 / . / ..，
// 保留 Linux/POSIX 下合法的名称（含反斜杠、冒号、尾随空格等）。
func ValidateComponent(comp, goos string) error {
	if comp == "" {
		return fmt.Errorf("路径分量为空")
	}
	if comp == "." || comp == ".." {
		return fmt.Errorf("路径分量 %q 非法（. / ..）", comp)
	}
	if goos == "windows" {
		return ValidateWindowsComponent(comp)
	}
	return nil
}

// ValidateRelPath 校验 POSIX 风格相对路径（分隔符恒为 /）在目标 goos 上是否安全。
// 空路径、空分量、"."/".." 在任何平台都拒绝；goos=windows 时逐分量施加
// ValidateWindowsComponent（尾随空格/点、非法字符、保留设备名、反斜杠/冒号）。
func ValidateRelPath(rel, goos string) error {
	if rel == "" {
		return fmt.Errorf("空相对路径")
	}
	for _, comp := range strings.Split(rel, "/") {
		if err := ValidateComponent(comp, goos); err != nil {
			return err
		}
	}
	return nil
}
