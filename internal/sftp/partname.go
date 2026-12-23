package sftp

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path"
	"path/filepath"
	"runtime"
	"strings"
)

// PartMarker 是内部临时文件的中缀（唯一来源）。前端有同名同值常量，两边各自单测钉住字面量。
const PartMarker = ".sshore-sftppart-"

// partNameMax 是临时名长度阈值（字节）。超过就退化为目录内短名，避免 ENAMETOOLONG。
const partNameMax = 200

func randHex(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		// 熵不可用（几乎不可达）：保持 n 字符契约，避免同名与长度判定异常
		return strings.Repeat("0", n)
	}
	return hex.EncodeToString(b)[:n]
}

func shortID(id string) string {
	// M3：仅保留 [A-Za-z0-9_-]，剔除路径分隔符与非法文件名字符；净化后为空回落 anon。
	var b strings.Builder
	for _, r := range id {
		if r >= 'A' && r <= 'Z' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9' || r == '_' || r == '-' {
			b.WriteRune(r)
		}
	}
	s := b.String()
	if len(s) > 8 {
		s = s[:8]
	}
	if s == "" {
		return "anon"
	}
	return s
}

// PartName 返回 <target> + 中缀 + <短id>-<随机>；过长时退化为同目录短名。
func PartName(target, id string) string {
	name := target + PartMarker + shortID(id) + "-" + randHex(6)
	if len(name) <= partNameMax {
		return name
	}
	return filepath.Join(filepath.Dir(target), ShortPartName(id))
}

// ShortPartName 是退化短名（以点开头，天然隐藏；仍由中缀判定认出）。
func ShortPartName(id string) string {
	return PartMarker + shortID(id) + "-" + randHex(6)
}

// BakName 是 backup-swap 的备份名，复用同一中缀，保证清理/过滤/忽略一套规则覆盖它。
func BakName(target string) string {
	name := target + PartMarker + "bak-" + randHex(6)
	if len(name) <= partNameMax {
		return name
	}
	return filepath.Join(filepath.Dir(target), PartMarker+"bak-"+randHex(6))
}

// PartNameRemote / BakNameRemote 用于**远端 POSIX 路径**：远端分隔符永远是 /，
// 而 Windows 客户端上的 filepath.Join/Clean 会把 / 变成 \（退化短名会落到别处，
// 破坏「同目录 + rename 原子」）。本地路径继续用 PartName/BakName。
func PartNameRemote(target, id string) string {
	name := target + PartMarker + shortID(id) + "-" + randHex(6)
	if len(name) <= partNameMax {
		return name
	}
	return path.Join(path.Dir(target), ShortPartName(id))
}

func BakNameRemote(target string) string {
	name := target + PartMarker + "bak-" + randHex(6)
	if len(name) <= partNameMax {
		return name
	}
	return path.Join(path.Dir(target), PartMarker+"bak-"+randHex(6))
}

// IsInternalTemp 用中缀判定：常规名（<name>.sshore-sftppart-…）与退化短名（.sshore-sftppart-…）都命中。
// 不能用 strings.HasPrefix(name, PartMarker)，常规名不以它开头。
func IsInternalTemp(name string) bool {
	return strings.Contains(filepath.Base(name), PartMarker)
}

// validatePartPathForTarget 校验调用方传入的 PartPath（M2）：它必须是**目标自己的内部 .part**。
//
// 规则：
//   - 必须与目标位于同一目录（远端按 POSIX 语义，本地 Windows 大小写不敏感）；
//   - 不得等于目标路径本身；
//   - basename 必须含 PartMarker，且为 part 命名而不是 backup-swap 的 bak- 命名；
//   - 常规名必须严格匹配 `<targetBase><PartMarker><...>`；
//   - 退化短名 `<PartMarker><...>` 仅当目标路径长到会触发 PartName 的长度退化时才允许。
//
// 不校验文件是否存在（首次新建时不存在），也不校验随机后缀的精确长度 —— 只收紧来源，
// 拒绝跨目标/跨目录/任意文件被当成 .part 打开或删除（路径穿越与误删）。
func validatePartPathForTarget(part, target string, remote bool) error {
	if part == "" {
		return nil
	}
	var cleanPart, cleanTarget string
	var partDir, targetDir, partBase, targetBase string
	if remote {
		cleanPart = path.Clean(part)
		cleanTarget = path.Clean(target)
		partDir, targetDir = path.Dir(cleanPart), path.Dir(cleanTarget)
		partBase, targetBase = path.Base(cleanPart), path.Base(cleanTarget)
	} else {
		cleanPart = filepath.Clean(part)
		cleanTarget = filepath.Clean(target)
		partDir, targetDir = filepath.Dir(cleanPart), filepath.Dir(cleanTarget)
		partBase, targetBase = filepath.Base(cleanPart), filepath.Base(cleanTarget)
	}
	if targetBase == "" || targetBase == "." || targetBase == ".." {
		return fmt.Errorf("目标路径 %q 非法，无法校验 PartPath", target)
	}
	sameDir := partDir == targetDir
	if !remote && runtime.GOOS == "windows" {
		sameDir = strings.EqualFold(partDir, targetDir)
	}
	if !sameDir {
		return fmt.Errorf("PartPath %q 必须与目标 %q 位于同一目录", part, target)
	}
	if cleanPart == cleanTarget {
		return fmt.Errorf("PartPath 不得等于目标路径: %q", part)
	}
	// 常规名：<targetBase><PartMarker><shortID>-<rand>（优先按完整 targetBase 前缀匹配，
	// 兼容目标 basename 自身含 PartMarker 的极端情况）。
	if normalPrefix := targetBase + PartMarker; strings.HasPrefix(partBase, normalPrefix) {
		suffix := partBase[len(normalPrefix):]
		if suffix == "" || strings.HasPrefix(suffix, "bak-") {
			return fmt.Errorf("PartPath %q 不是合法的内部 .part 命名", part)
		}
		return nil
	}
	// 退化短名：<PartMarker><shortID>-<rand>，只允许在常规名会超长时使用。
	if strings.HasPrefix(partBase, PartMarker) {
		suffix := partBase[len(PartMarker):]
		if suffix == "" || strings.HasPrefix(suffix, "bak-") {
			return fmt.Errorf("PartPath %q 不是合法的内部 .part 命名", part)
		}
		// M2：精确判定 —— 退化短名 partBase 的长度恰为常规名相对目标的后缀长度
		// （PartMarker+shortID+"-"+rand），故 len(cleanTarget)+len(partBase) 就是
		// 同一 id 下常规名的精确长度；放得下时不应出现退化短名。
		if len(cleanTarget)+len(partBase) <= partNameMax {
			return fmt.Errorf("PartPath %q 是退化短名，但目标 %q 未达长度退化条件", part, target)
		}
		return nil
	}
	return fmt.Errorf("PartPath %q 与目标 %q 不匹配（必须是含 %q 的内部 .part 命名）", part, target, PartMarker)
}
