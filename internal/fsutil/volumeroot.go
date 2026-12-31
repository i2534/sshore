package fsutil

import "strings"

// IsVolumeRoot reports whether p is a filesystem, volume, or share root:
// Windows drive roots ("C:\", "C:"), UNC share roots ("\\server\share"),
// extended/device roots ("\\?\C:\", "\\.\..."), or POSIX "/".
// Purely lexical so cross-platform tests reject Windows-style roots on Unix too.
func IsVolumeRoot(p string) bool {
	if p == "" {
		return false
	}
	s := strings.ReplaceAll(p, "\\", "/")
	t := strings.TrimRight(s, "/")
	if t == "" {
		return true
	}
	low := strings.ToLower(t)
	switch {
	case strings.HasPrefix(low, "//?/unc/"):
		return len(splitPathParts(t[len("//?/UNC/"):])) <= 2
	case strings.HasPrefix(low, "//?/") || strings.HasPrefix(low, "//./"):
		return len(splitPathParts(t[4:])) <= 1
	case strings.HasPrefix(t, "//"):
		return len(splitPathParts(t[2:])) <= 2
	}
	if len(t) >= 2 && t[1] == ':' && isASCIIAlpha(t[0]) {
		return strings.TrimLeft(t[2:], "/") == ""
	}
	return false
}

func splitPathParts(s string) []string {
	var out []string
	for _, part := range strings.Split(s, "/") {
		if part != "" {
			out = append(out, part)
		}
	}
	return out
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}
