package sftp

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

// M1：Err 与 RemoteMsg 同时存在时两者都体现。
func TestBatch2TransferErrorKeepsBothErrAndRemoteMsg(t *testing.T) {
	e := &TransferError{Op: "sftp ls", Path: "/x", Err: errors.New("permission denied"), RemoteMsg: "Warning: Permanently added"}
	msg := e.Error()
	if !strings.Contains(msg, "permission denied") || !strings.Contains(msg, "Warning: Permanently added") {
		t.Fatalf("两者都应体现: %s", msg)
	}
	// 单字段格式保持兼容。
	if got := (&TransferError{Op: "op", Path: "/p", RemoteMsg: "boom"}).Error(); got != "op /p: boom" {
		t.Fatalf("仅 RemoteMsg 格式漂移: %q", got)
	}
	if got := (&TransferError{Op: "op", Path: "/p", Err: errors.New("e1")}).Error(); got != "op /p: e1" {
		t.Fatalf("仅 Err 格式漂移: %q", got)
	}
}

// H6：remote readdir / Couldn't read directory 判失败，无权限目录缺席而非空目录。
func TestBatch2StderrListFailureRemoteReaddir(t *testing.T) {
	for _, stderr := range []string{
		`remote readdir("/noaccess"): Permission denied` + "\r\n",
		`remote readdir "/noaccess" failed` + "\r\n",
		`Couldn't read directory: "/noaccess"` + "\r\n",
		`Couldn't read directory: "/noaccess" Permission denied` + "\r\n",
	} {
		if msg := stderrListFailure(stderr, "/noaccess"); msg == "" {
			t.Fatalf("应命中失败原文: %q", stderr)
		}
		if msg := stderrListFailure(stderr, "/other"); msg != "" {
			t.Fatalf("不应命中其它路径: %q -> %q", stderr, msg)
		}
	}
	fixture := "sftp> -ls -la \"/noaccess\"\n"
	got := parseListMany(fixture, `remote readdir("/noaccess"): Permission denied`+"\r\n", []string{"/noaccess"})
	if _, ok := got["/noaccess"]; ok {
		t.Fatal("无权限目录必须缺席（未知），不得误判为空目录")
	}
}

// M2：退化短名判定按 len(cleanTarget)+len(partBase) 精确判定（169–172 字节目标应放行）。
func TestBatch2ValidateDegradedBoundary169to172(t *testing.T) {
	id := "abcdef12" // 8 字符
	for _, n := range []int{169, 170, 171, 172} {
		target := "/" + strings.Repeat("y", n-1) // len == n
		part := filepath.Join("/", ShortPartName(id))
		if err := validatePartPathForTarget(part, target, true); err != nil {
			t.Fatalf("len(target)=%d 的退化短名应放行: %v", n, err)
		}
	}
	target168 := "/" + strings.Repeat("y", 167) // len == 168，常规名恰好 200
	if err := validatePartPathForTarget(filepath.Join("/", ShortPartName(id)), target168, true); err == nil {
		t.Fatal("len(target)=168 时退化短名应被拒绝（常规名放得下）")
	}
}

// M3：shortID 净化。
func TestBatch2ShortIDSanitization(t *testing.T) {
	if got := shortID("ab/c\\d..e f"); got != "abcdef" {
		t.Fatalf("应净化为 abcdef，got %q", got)
	}
	if got := shortID("///"); got != "anon" {
		t.Fatalf("全非法字符应回落 anon，got %q", got)
	}
	if got := shortID(""); got != "anon" {
		t.Fatalf("空 id 应回落 anon，got %q", got)
	}
	if got := shortID("a-b_c9xyz"); got != "a-b_c9xy" {
		t.Fatalf("应保留合法字符并截 8，got %q", got)
	}
}

// M7：searchBFS 规范化 root 且恰好等于 limit 时 Truncated=false。
func TestBatch2SearchBFSExactLimitNotTruncated(t *testing.T) {
	lister := func(host, user string, paths []string) (map[string][]Item, error) {
		res := map[string][]Item{}
		for _, p := range paths {
			switch p {
			case "/a/b":
				res[p] = []Item{{Name: "x.log", Size: 1}, {Name: "y.log", Size: 2}}
			}
		}
		return res, nil
	}
	out, err := searchBFS(context.Background(), lister, "h", "u", "/a//b/", "*.log", 0, 2, nil)
	if err != nil {
		t.Fatalf("searchBFS: %v", err)
	}
	if out.Truncated || len(out.Hits) != 2 {
		t.Fatalf("恰好等于 limit 不得误报 Truncated: %+v", out)
	}
	// 超出 limit 才截断。
	out, err = searchBFS(context.Background(), lister, "h", "u", "/a/b", "*.log", 0, 1, nil)
	if err != nil {
		t.Fatalf("searchBFS: %v", err)
	}
	if !out.Truncated || len(out.Hits) != 1 {
		t.Fatalf("超出 limit 应 Truncated: %+v", out)
	}
}

// L6：跨年 HH:MM 时间超过 now+24h 时年份减 1。
func TestBatch2ParseModTimeCrossYear(t *testing.T) {
	// 构造「当前年 + 200 天前」的日历日期：按当前年拼会落到未来，应减一年。
	d := time.Now().AddDate(0, 0, -200)
	rest := fmt.Sprintf("%s %d %02d:%02d", d.Format("Jan"), d.Day(), d.Hour(), d.Minute())
	got := parseModTime(rest)
	want := fmt.Sprintf("%04d-%02d-%02d %02d:%02d", d.Year(), int(d.Month()), d.Day(), d.Hour(), d.Minute())
	if got != want {
		t.Fatalf("跨年应减一年: got %q want %q", got, want)
	}
	// 近期日期不减年。
	d2 := time.Now().AddDate(0, 0, -1)
	rest2 := fmt.Sprintf("%s %d %02d:%02d", d2.Format("Jan"), d2.Day(), d2.Hour(), d2.Minute())
	got2 := parseModTime(rest2)
	want2 := fmt.Sprintf("%04d-%02d-%02d %02d:%02d", d2.Year(), int(d2.Month()), d2.Day(), d2.Hour(), d2.Minute())
	if got2 != want2 {
		t.Fatalf("近期日期不应减年: got %q want %q", got2, want2)
	}
}

// M5：GoBackend.RemoveRecursive 拒绝 .. 分量且不拨号。
func TestBatch2GoRemoveRecursiveRejectsDotDot(t *testing.T) {
	g := NewGoBackend(nil, nil)
	g.pool.dial = func(host, user string) (*Session, error) {
		t.Fatal("含 .. 的路径应在拨号前被拒绝")
		return nil, nil
	}
	for _, p := range []string{"../x", "/../x", "/a/../b", "a/../../b", "/a/.."} {
		if err := g.RemoveRecursive("h", "", p); err == nil {
			t.Fatalf("路径 %q 应被拒绝", p)
		}
	}
}

// M4：Put 拒绝本地目录/FIFO（在 AcquireTransfer 之前）。
func TestBatch2PutRejectsNonRegularLocal(t *testing.T) {
	g := NewGoBackend(nil, nil)
	dialed := false
	g.pool.dial = func(host, user string) (*Session, error) {
		dialed = true
		return nil, errors.New("不应拨号")
	}
	if err := g.Put(TransferRequest{ID: "x", Host: "h", Remote: "dst", Local: t.TempDir(), Atomic: true}, nil); err == nil {
		t.Fatal("目录源应被拒绝")
	}
	if dialed {
		t.Fatal("非普通文件应在 AcquireTransfer 之前拒绝")
	}
	if runtime.GOOS != "windows" {
		fifo := filepath.Join(t.TempDir(), "fifo")
		if err := syscall.Mkfifo(fifo, 0600); err != nil {
			t.Fatalf("Mkfifo: %v", err)
		}
		if err := g.Put(TransferRequest{ID: "x2", Host: "h", Remote: "dst", Local: fifo, Atomic: true}, nil); err == nil {
			t.Fatal("FIFO 源应被拒绝")
		}
	}
}

// M4：scanTree/GetTree 跳过远端 FIFO，正常文件照常传输。
func TestBatch2GetTreeSkipsRemoteFIFO(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("FIFO 仅 Unix")
	}
	remoteRoot, localDir := t.TempDir(), t.TempDir()
	writeRemote(t, remoteRoot, "ok.txt", []byte("hello"))
	if err := syscall.Mkfifo(filepath.Join(remoteRoot, "pipe"), 0600); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	g := backendForTestServer(t, remoteRoot)
	if err := g.GetTree(TransferRequest{ID: "fifo-tree", Host: "h", Remote: ".", Local: localDir, Atomic: true}, nil); err != nil {
		t.Fatalf("GetTree 应跳过 FIFO 成功: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(localDir, "ok.txt")); err != nil || string(b) != "hello" {
		t.Fatalf("正常文件应传输: err=%v content=%q", err, b)
	}
	if _, err := os.Stat(filepath.Join(localDir, "pipe")); !os.IsNotExist(err) {
		t.Fatalf("FIFO 不应出现在本地: %v", err)
	}
}

// H5：Home 在 Conn==nil 时不归还死会话（第二次调用应再次拨号）。
func TestBatch2HomeDoesNotReuseDeadSession(t *testing.T) {
	g := NewGoBackend(nil, nil)
	dials := 0
	g.pool.dial = func(host, user string) (*Session, error) {
		dials++
		return &Session{Host: host, User: user, Conn: nil, Proc: testHelperPipes(t, "")}, nil
	}
	t.Cleanup(func() { g.pool.CloseAll() })
	if _, err := g.Home("h", "u"); err == nil {
		t.Fatal("Conn 为 nil 时 Home 应报错")
	}
	if _, err := g.Home("h", "u"); err == nil {
		t.Fatal("第二次 Home 应报错")
	}
	if dials != 2 {
		t.Fatalf("死会话不得归还空闲池：应拨号 2 次，实际 %d", dials)
	}
}

// H5：ListMany 遇传输错误返回 TransferError 且不归还死会话。
func TestBatch2ListManyTransportErrorNotSwallowed(t *testing.T) {
	root := t.TempDir()
	g := NewGoBackend(nil, nil)
	dials := 0
	var mu sync.Mutex
	var servers []*sftp.Server
	var conns []interface{ Close() error }
	g.pool.dial = func(host, user string) (*Session, error) {
		mu.Lock()
		dials++
		mu.Unlock()
		s, kill := newPipeSession(t, host, user, root)
		// 立即断链：ReadDirContext 只能拿到传输错误而非 StatusError。
		kill()
		return s, nil
	}
	t.Cleanup(func() {
		_ = servers
		_ = conns
		g.pool.CloseAll()
	})
	_, err := g.ListMany("h", "u", []string{"."})
	if err == nil {
		t.Fatal("断链 ListMany 应返回错误，不得吞错返回空 map")
	}
	var te *TransferError
	if !errors.As(err, &te) {
		t.Fatalf("应为 *TransferError，got %T: %v", err, err)
	}
	// 死会话不归还：第二次调用应再次拨号。
	_, _ = g.ListMany("h", "u", []string{"."})
	mu.Lock()
	defer mu.Unlock()
	if dials != 2 {
		t.Fatalf("传输错误后死会话不得归还：应拨号 2 次，实际 %d", dials)
	}
}

// H4：copyStream 中途失败时 getNonAtomic/putNonAtomic 必须报错而非成功。
func TestBatch2NonAtomicCopyErrorPropagates(t *testing.T) {
	orig := copyStream
	defer func() { copyStream = orig }()
	copyStream = func(dst io.Writer, src io.Reader) (int64, error) {
		return 3, errors.New("boom-copy")
	}
	remoteRoot := t.TempDir()
	writeRemote(t, remoteRoot, "src.bin", []byte("hello world"))
	g := backendForTestServer(t, remoteRoot)
	local := filepath.Join(t.TempDir(), "dst.bin")
	if err := g.Get(TransferRequest{ID: "h4-get", Host: "h", Remote: "src.bin", Local: local, Atomic: false}, nil); err == nil {
		t.Fatal("copyStream 失败时 legacy Get 不得报成功")
	}
	// 上传方向同样：putNonAtomic 应把 copyStream 错误返回。
	localSrc := filepath.Join(t.TempDir(), "up.bin")
	_ = os.WriteFile(localSrc, []byte("data"), 0600)
	if err := g.Put(TransferRequest{ID: "h4-put", Host: "h", Remote: "up.bin", Local: localSrc, Atomic: false}, nil); err == nil {
		t.Fatal("copyStream 失败时 legacy Put 不得报成功")
	}
}

// L7：SetJournalDir 并发调用与 journal 读取无数据竞争（-race 覆盖）。
func TestBatch2SetJournalDirConcurrent(t *testing.T) {
	g := NewGoBackend(nil, nil)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			if n%2 == 0 {
				g.SetJournalDir(t.TempDir())
			} else {
				g.SetJournalDir("")
			}
			_ = g.journal.Load()
		}(i)
	}
	wg.Wait()
}
