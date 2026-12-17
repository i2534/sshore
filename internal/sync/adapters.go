package sync

import (
	"sshore/internal/sftp"
	"sshore/internal/watch"
)

// NewSftpAdapter 让 sync 通过 sftp.Ctrl 完成传输与列举，同时保持
// internal/sync 不依赖 sftp 的内部实现。
//
// 返回类型必须是 watch.ListManyFunc（它定义在 watch 包），不能在这里另起一个
// 同名命名类型——Deps.ListMany 的字段类型是 watch.ListManyFunc，命名类型不同
// 会赋值失败。
func NewSftpAdapter(c *sftp.Ctrl) (Transferer, watch.ListManyFunc) {
	return sftpTransfer{c: c}, sftpListMany{c: c}.ListMany
}

// SftpHome 把 sftp.Ctrl.Home 暴露成 sync.Deps 需要的 Home 函数，供 app.go 注入：
//
//	sync.Deps{..., Home: sync.SftpHome(a.sftp)}
//
// ~ / ~/... 规则在每次连接尝试开头经它解析远端 home，运行期使用解析后的绝对根；
// 本函数不修改任何配置。
func SftpHome(c *sftp.Ctrl) HomeFunc {
	if c == nil {
		return nil
	}
	return c.Home
}

// NewSftpHome 是 SftpHome 的别名，便于与 NewSftpAdapter 命名风格一致地接线。
func NewSftpHome(c *sftp.Ctrl) HomeFunc { return SftpHome(c) }

type sftpTransfer struct{ c *sftp.Ctrl }

func (t sftpTransfer) Get(host, user, remote, local string) error {
	return t.c.Get(host, user, remote, local)
}

type sftpListMany struct{ c *sftp.Ctrl }

func (t sftpListMany) ListMany(host, user string, paths []string) (map[string][]sftp.Item, error) {
	return t.c.ListMany(host, user, paths)
}
