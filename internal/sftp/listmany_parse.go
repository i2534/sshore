package sftp

import "strings"

// parseListMany 把多命令批处理的输出按命令回显切成块，按**发送顺序**归属到 paths。
//
// 分段依据是回显行前缀 "sftp> "（实测格式形如 `sftp> -ls -la "/x"`）。因此批处理中
// **不能**用 '@' 前缀：它抑制回显，分段依据会丢失。
//
// 关键：失败的块必须判为"未知"并**缺席于返回值**。实测（真实 OpenSSH）中 `sftp -b`
// 把客户端错误原文写到 **stderr**（形如 `Can't ls: "<path>" not found`，退出码仍为 0），
// 失败目录在 stdout 里**只剩一行回显、内容为空**。若把这种空块当成"目录是空的"，就会把
// "列不出来"误当成空目录，进而对整棵子树产出 delete 事件。
//
// 但"空块"并不总是失败：Linux OpenSSH 成功列目录时至少输出 "." 与 ".."，
// **Windows OpenSSH 不输出** "." / ".."（实测），所以 Windows 上"存在但为空"的目录
// 在 stdout 里同样是空块。二者只能靠 stderr 区分：该路径有失败原文 ⇒ 未知；
// 没有 ⇒ 空目录。为此调用方必须把 stderr 一并传进来（见 ListMany）。
//
// 归属按索引：第 i 个回显块对应 paths[i]。若块数少于请求数（批处理被截断/回显缺失），
// 多出来的路径一律**缺席**（未知），绝不为它们返回空列表；调用方凭缺失的 key 判断完整性。
func parseListMany(out, stderr string, paths []string) map[string][]Item {
	res := make(map[string][]Item, len(paths))
	blocks := splitBlocks(out)
	for i, p := range paths {
		if i >= len(blocks) {
			// 没有对应回显块的路径：未知，缺席于返回值。
			break
		}
		// 空块：(a) 列不出来（未知）还是 (b) 目录确实为空？
		// 该路径在 stderr 里有失败原文 ⇒ (a)；没有 ⇒ (b) 空目录。
		// Windows OpenSSH 成功列表不含 "." / ".."，空目录的块就是空的。
		if strings.TrimSpace(blocks[i]) == "" {
			if stderrListFailure(stderr, p) != "" {
				continue
			}
			res[p] = []Item{}
			continue
		}
		if blockFailed(blocks[i]) {
			continue
		}
		items, err := ParseLsLf(blocks[i])
		if err != nil {
			continue
		}
		res[p] = items
	}
	return res
}

// splitBlocks 以 "sftp> " 开头的行作为块边界；首个回显之前的内容（banner）丢弃。
func splitBlocks(out string) []string {
	var blocks []string
	var cur strings.Builder
	started := false
	for _, line := range strings.Split(out, "\n") {
		l := strings.TrimRight(line, "\r")
		if strings.HasPrefix(l, "sftp> ") {
			if started {
				blocks = append(blocks, cur.String())
			}
			started = true
			cur.Reset()
			continue
		}
		if started {
			cur.WriteString(l)
			cur.WriteString("\n")
		}
	}
	if started {
		blocks = append(blocks, cur.String())
	}
	return blocks
}

// blockFailed 判断一个输出块是否代表"该目录未知"。
//
// 实测 OpenSSH 把客户端错误写到 stderr，stdout 的失败块只剩回显与空内容，因此判
// "未知"的主路径是上面的**空块**检查；本函数只是防御性兜底（个别版本/包装可能把
// 错误回显进 stdout）。只用**紧凑前缀**匹配：'not found' 之类的子串检查会误伤
// 文件名里含该字样的正常目录；`Can't ls: "..." not found` 已被 "Can't " 前缀覆盖。
func blockFailed(block string) bool {
	for _, line := range strings.Split(block, "\n") {
		l := strings.TrimSpace(strings.TrimRight(line, "\r"))
		if l == "" {
			continue
		}
		for _, bad := range []string{"Can't ", "Couldn't ", "Invalid command", "Permission denied"} {
			if strings.HasPrefix(l, bad) {
				return true
			}
		}
	}
	return false
}

// stderrListFailure 在 stderr 中按已请求路径反查客户端错误原文,找不到返回 "".
//
// 实测 OpenSSH sftp 把 `ls` 的客户端错误写到 **stderr**(形如
// `Can't ls: "<path>" not found`,行尾带 CR),stdout 里失败目录只剩回显行。
// 这里用请求路径反查而不是解析任意引号路径:stderr 打印的是 sftp 解析后的真实路径,
// 与请求值逐字相同,可避免路径含引号/反斜杠时的转义歧义。
func stderrListFailure(stderr, path string) string {
	if stderr == "" || path == "" {
		return ""
	}
	for _, line := range strings.Split(stderr, "\n") {
		l := strings.TrimSpace(strings.TrimRight(line, "\r"))
		if l == "" {
			continue
		}
		if strings.Contains(l, "Can't ls: \""+path+"\"") ||
			strings.Contains(l, "Couldn't ls: \""+path+"\"") {
			return l
		}
		// H6：无权限目录的 OpenSSH 报错形如 remote readdir("<path>"): ... /
		// remote readdir "<path>" failed / Couldn't read directory: "<path>"。
		if (strings.Contains(l, "remote readdir") || strings.Contains(l, "Couldn't read directory:")) &&
			(strings.Contains(l, `"`+path+`"`) || strings.Contains(l, " "+path+" ") || strings.HasSuffix(l, " "+path) || strings.Contains(l, " "+path+":") || strings.Contains(l, " "+path+" failed")) {
			return l
		}
	}
	return ""
}
