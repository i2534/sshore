package sftp

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

func swapReadRemoteDir(t *testing.T, fn func(c *sftp.Client, ctx context.Context, dir string) ([]os.FileInfo, error)) {
	t.Helper()
	orig := readRemoteDir
	readRemoteDir = fn
	t.Cleanup(func() { readRemoteDir = orig })
}

// H1/D16：软阈值在扫描**中途**（多批）命中时仍必须完整枚举并传输全部文件/空目录，
// 只把进度分母置为 -1；末帧 Done/FilesDone 必须完整。
func TestGoBackendGetTreeDegradesMidScanTransfersAll(t *testing.T) {
	remoteRoot, dst := t.TempDir(), t.TempDir()
	a := bytes.Repeat([]byte("a"), 64)
	b := bytes.Repeat([]byte("b"), 96)
	writeRemoteTree(t, remoteRoot, "src/a.txt", a)
	writeRemoteTree(t, remoteRoot, "src/d1/b.txt", b)
	if err := os.MkdirAll(filepath.Join(remoteRoot, "src", "empty"), 0o755); err != nil {
		t.Fatal(err)
	}
	orig := scanLimit
	scanLimit = func(files int, elapsed time.Duration) bool { return files >= 1 }
	t.Cleanup(func() { scanLimit = orig })

	g := backendForTestServer(t, remoteRoot)
	sink := &progressSink{}
	if err := g.GetTree(TransferRequest{ID: "h1-mid", Host: "h", Remote: "src", Local: dst, Atomic: true}, sink.report); err != nil {
		t.Fatalf("软阈值不得让 GetTree 失败或漏传: %v", err)
	}
	for rel, want := range map[string][]byte{"a.txt": a, "d1/b.txt": b} {
		got, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(rel)))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("阈值命中后仍必须传全部文件 %s: err=%v len=%d", rel, err, len(got))
		}
	}
	if st, err := os.Stat(filepath.Join(dst, "empty")); err != nil || !st.IsDir() {
		t.Fatalf("空目录也必须建出: err=%v st=%v", err, st)
	}
	_, xfer := splitScanFrames(t, sink.all())
	if len(xfer) == 0 {
		t.Fatal("降级也必须有 transfer 相进度帧")
	}
	first := xfer[0]
	if first.Total != -1 || first.FilesTotal != -1 || first.Phase != PhaseTransfer {
		t.Fatalf("降级首帧必须 Total=-1/FilesTotal=-1/Phase=transfer, got %+v", first)
	}
	last := xfer[len(xfer)-1]
	if last.Total != -1 || last.FilesTotal != -1 || last.FilesDone != 2 || last.Done != int64(len(a)+len(b)) {
		t.Fatalf("降级末帧必须完整累计 Done=%d/FilesDone=2 且分母未知, got %+v", len(a)+len(b), last)
	}
	for _, p := range xfer {
		if p.Total > 0 || p.FilesTotal > 0 {
			t.Fatalf("降级路径不得出现正分母: %+v", p)
		}
	}
}

// H1：触达硬上限必须返回明确 *TransferError，且不创建目标目录/任何 .part。
func TestGetTreeScanHardCapErrorsWithoutWriting(t *testing.T) {
	remoteRoot := t.TempDir()
	for _, n := range []string{"a.txt", "b.txt", "c.txt"} {
		writeRemoteTree(t, remoteRoot, "src/"+n, []byte("x"))
	}
	orig := scanHardMaxEntries
	scanHardMaxEntries = 2
	t.Cleanup(func() { scanHardMaxEntries = orig })
	parent := t.TempDir()
	dst := filepath.Join(parent, "out")
	g := backendForTestServer(t, remoteRoot)
	err := g.GetTree(TransferRequest{ID: "h1-cap-get", Host: "h", Remote: "src", Local: dst, Atomic: true}, nil)
	if err == nil {
		t.Fatal("超过硬上限必须报错，绝不返回成功")
	}
	var te *TransferError
	if !errors.As(err, &te) {
		t.Fatalf("应为 *TransferError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "硬上限") {
		t.Fatalf("错误必须明确说明硬上限，got %v", err)
	}
	if _, serr := os.Stat(dst); !os.IsNotExist(serr) {
		t.Fatalf("硬上限失败不得创建目标目录: stat err=%v", serr)
	}
	ents, _ := os.ReadDir(parent)
	if len(ents) != 0 {
		t.Fatalf("硬上限失败不得留下任何目录/.part: %v", ents)
	}
}

func TestPutTreeScanHardCapErrorsWithoutWriting(t *testing.T) {
	remoteRoot, src := t.TempDir(), t.TempDir()
	makeLocalTree(t, src, map[string]string{"a/1.txt": "1", "a/2.txt": "2", "a/3.txt": "3"})
	orig := scanHardMaxEntries
	scanHardMaxEntries = 2
	t.Cleanup(func() { scanHardMaxEntries = orig })
	g := backendForTestServer(t, remoteRoot)
	err := g.PutTree(TransferRequest{ID: "h1-cap-put", Host: "h", Remote: "target", Local: filepath.Join(src, "a"), Atomic: true}, nil)
	if err == nil {
		t.Fatal("超过硬上限必须报错")
	}
	var te *TransferError
	if !errors.As(err, &te) {
		t.Fatalf("应为 *TransferError, got %T: %v", err, err)
	}
	if !strings.Contains(err.Error(), "硬上限") {
		t.Fatalf("错误必须明确说明硬上限，got %v", err)
	}
	ents, _ := os.ReadDir(remoteRoot)
	if len(ents) != 0 {
		t.Fatalf("硬上限失败不得创建远端目录/.part: %v", ents)
	}
}

// H1：单批 ReadDir 超时必须返回错误（独立单批超时，绝不静默降级成成功少传）。
func TestGetTreeScanBatchTimeoutErrors(t *testing.T) {
	origTimeout := scanBatchTimeout
	scanBatchTimeout = 30 * time.Millisecond
	t.Cleanup(func() { scanBatchTimeout = origTimeout })
	swapReadRemoteDir(t, func(c *sftp.Client, ctx context.Context, dir string) ([]os.FileInfo, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	remoteRoot := t.TempDir()
	writeRemoteTree(t, remoteRoot, "src/a.txt", []byte("A"))
	dst := filepath.Join(t.TempDir(), "out")
	g := backendForTestServer(t, remoteRoot)
	err := g.GetTree(TransferRequest{ID: "h1-timeout", Host: "h", Remote: "src", Local: dst, Atomic: true}, nil)
	if err == nil {
		t.Fatal("单批 ReadDir 超时必须报错")
	}
	var te *TransferError
	if !errors.As(err, &te) {
		t.Fatalf("应为 *TransferError, got %T: %v", err, err)
	}
	if _, serr := os.Stat(dst); !os.IsNotExist(serr) {
		t.Fatalf("单批超时失败不得创建目标目录: stat err=%v", serr)
	}
}

// H1：ReadDir 失败必须返回错误（不得像旧实现那样把 budgetHit 当降级成功）。
func TestGetTreeReadDirErrorIsReported(t *testing.T) {
	swapReadRemoteDir(t, func(c *sftp.Client, ctx context.Context, dir string) ([]os.FileInfo, error) {
		return nil, errors.New("permission denied")
	})
	remoteRoot := t.TempDir()
	writeRemoteTree(t, remoteRoot, "src/a.txt", []byte("A"))
	dst := filepath.Join(t.TempDir(), "out")
	g := backendForTestServer(t, remoteRoot)
	err := g.GetTree(TransferRequest{ID: "h1-readdir", Host: "h", Remote: "src", Local: dst, Atomic: true}, nil)
	if err == nil || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("ReadDir 失败必须带原因报错，got %v", err)
	}
	if _, serr := os.Stat(dst); !os.IsNotExist(serr) {
		t.Fatalf("ReadDir 失败不得创建目标目录: stat err=%v", serr)
	}
}

// H1/D16：软阈值（start 早于 5s）绝不能把单批 ReadDirContext 的 deadline 截断成 0/过期；
// 每批必须拿到独立的 scanBatchTimeout 预算，且完整枚举全部目录。
func TestScanTreeSoftElapsedDoesNotTruncateBatches(t *testing.T) {
	remoteRoot := t.TempDir()
	writeRemoteTree(t, remoteRoot, "src/a.txt", []byte("A"))
	writeRemoteTree(t, remoteRoot, "src/sub/b.txt", []byte("BB"))
	g := backendForTestServer(t, remoteRoot)
	s, err := g.pool.AcquireTransfer(context.Background(), "h", "")
	if err != nil {
		t.Fatal(err)
	}
	defer g.pool.Release(s, false)

	batches := 0
	swapReadRemoteDir(t, func(c *sftp.Client, ctx context.Context, dir string) ([]os.FileInfo, error) {
		batches++
		dl, ok := ctx.Deadline()
		if !ok {
			return nil, fmt.Errorf("单批 ReadDir 缺少独立 deadline")
		}
		if time.Until(dl) < scanBatchTimeout/2 {
			return nil, fmt.Errorf("软阈值截断了单批 deadline: remaining=%v", time.Until(dl))
		}
		return c.ReadDirContext(ctx, dir)
	})
	files, subdirs, degraded, err := scanTree(context.Background(), s, "src", time.Now().Add(-2*scanMaxElapsed))
	if err != nil {
		t.Fatalf("软阈值不得让扫描报错: %v", err)
	}
	if !degraded {
		t.Fatal("耗时超过软阈值必须标记 degraded")
	}
	if len(files) != 2 || len(subdirs) != 1 {
		t.Fatalf("软阈值后仍须完整枚举（2 文件/1 子目录），got files=%v subdirs=%v", files, subdirs)
	}
	if batches < 2 {
		t.Fatalf("应逐目录枚举（至少 2 批），got %d", batches)
	}
}

// H9：远端目录软链跳过（不入 files/subdirs/不递归），文件软链按真实大小入 files。
func TestScanTreeSymlinkDirSkippedAndFileFollowed(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 创建软链需要额外权限")
	}
	remoteRoot := t.TempDir()
	data := bytes.Repeat([]byte("Z"), 77)
	writeRemoteTree(t, remoteRoot, "src/real/keep.txt", data)
	if err := os.Symlink(filepath.Join(remoteRoot, "src", "real"), filepath.Join(remoteRoot, "src", "linkdir")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if err := os.Symlink(filepath.Join(remoteRoot, "src", "real", "keep.txt"), filepath.Join(remoteRoot, "src", "linkfile")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	g := backendForTestServer(t, remoteRoot)
	s, err := g.pool.AcquireTransfer(context.Background(), "h", "")
	if err != nil {
		t.Fatal(err)
	}
	defer g.pool.Release(s, false)
	files, subdirs, degraded, err := scanTree(context.Background(), s, "src", time.Now())
	if err != nil || degraded {
		t.Fatalf("scanTree err=%v degraded=%v", err, degraded)
	}
	byRel := map[string]int64{}
	for _, f := range files {
		byRel[f.rel] = f.size
	}
	if _, ok := byRel["linkdir"]; ok {
		t.Fatal("目录软链不得进入 files")
	}
	if byRel["linkfile"] != int64(len(data)) {
		t.Fatalf("文件软链必须按真实目标大小入 files（want %d），got %d (all=%v)", len(data), byRel["linkfile"], byRel)
	}
	if byRel["real/keep.txt"] != int64(len(data)) {
		t.Fatalf("真实文件大小不对: %v", byRel)
	}
	for _, d := range subdirs {
		if d == "linkdir" || strings.HasPrefix(d, "linkdir/") {
			t.Fatalf("目录软链不得进入 subdirs: %v", subdirs)
		}
	}
}

// H9 整链：包含目录软链与文件软链的远端树，GetTree 必须整项成功且不下载目录软链本身。
func TestGoBackendGetTreeSkipsDirSymlinkAndDownloadsFileSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 创建软链需要额外权限")
	}
	remoteRoot, dst := t.TempDir(), t.TempDir()
	data := bytes.Repeat([]byte("chain-"), 20)
	writeRemoteTree(t, remoteRoot, "src/real/keep.txt", data)
	if err := os.Symlink(filepath.Join(remoteRoot, "src", "real"), filepath.Join(remoteRoot, "src", "linkdir")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	if err := os.Symlink(filepath.Join(remoteRoot, "src", "real", "keep.txt"), filepath.Join(remoteRoot, "src", "linkfile")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	g := backendForTestServer(t, remoteRoot)
	if err := g.GetTree(TransferRequest{ID: "h9-chain", Host: "h", Remote: "src", Local: dst, Atomic: true}, nil); err != nil {
		t.Fatalf("包含目录/文件软链的树必须整项成功: %v", err)
	}
	for _, rel := range []string{"real/keep.txt", "linkfile"} {
		got, err := os.ReadFile(filepath.Join(dst, filepath.FromSlash(rel)))
		if err != nil || !bytes.Equal(got, data) {
			t.Fatalf("应下载 %s 且内容正确: err=%v len=%d", rel, err, len(got))
		}
	}
	if _, err := os.Lstat(filepath.Join(dst, "linkdir")); !os.IsNotExist(err) {
		t.Fatalf("目录软链不得被当作目录或文件下载: stat err=%v", err)
	}
}

// M4/L4：内部临时目录命中必须整棵跳过（不递归枚举/上传其子项）。
func TestScanLocalTreeSkipsInternalTempDirectoryTree(t *testing.T) {
	root := t.TempDir()
	tmpDir := "junk" + PartMarker + "dir"
	makeLocalTree(t, root, map[string]string{
		"real/keep.txt":             "KEEP",
		tmpDir + "/nested/file.txt": "JUNK",
	})
	files, subdirs, _, degraded, err := scanLocalTree(context.Background(), root, time.Now())
	if err != nil || degraded {
		t.Fatalf("scanLocalTree err=%v degraded=%v", err, degraded)
	}
	for _, f := range files {
		if strings.HasPrefix(f.rel, tmpDir+"/") || strings.Contains(f.rel, PartMarker) {
			t.Fatalf("内部临时目录的子项不得被枚举: %v", files)
		}
	}
	for _, d := range subdirs {
		if strings.Contains(d, PartMarker) {
			t.Fatalf("内部临时目录不得作为子目录: %v", subdirs)
		}
	}
	if len(files) != 1 || files[0].rel != "real/keep.txt" {
		t.Fatalf("只应枚举真实文件，got %v", files)
	}
}

// H4：GetTree 在任何 MkdirAll 之前检查本地根以下已存在分量；链接类分量 fail-fast，
// 不跟随写根外，也不先建其它目录。
func TestGetTreeRejectsLocalSymlinkComponentBeforeMkdir(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 创建软链需要额外权限")
	}
	remoteRoot := t.TempDir()
	writeRemoteTree(t, remoteRoot, "src/ok/a.txt", []byte("OK"))
	writeRemoteTree(t, remoteRoot, "src/linkdir/evil.txt", []byte("EVIL"))
	base := t.TempDir()
	dst := filepath.Join(base, "dst")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside")
	if err := os.MkdirAll(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dst, "linkdir")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	g := backendForTestServer(t, remoteRoot)
	err := g.GetTree(TransferRequest{ID: "h4-link", Host: "h", Remote: "src", Local: dst, Atomic: true}, nil)
	if err == nil {
		t.Fatal("本地根以下存在链接分量时必须 fail-fast")
	}
	if !strings.Contains(err.Error(), "链接") {
		t.Fatalf("错误应说明链接防护，got %v", err)
	}
	if _, serr := os.Stat(filepath.Join(outside, "evil.txt")); !os.IsNotExist(serr) {
		t.Fatalf("不得沿本地链接写出到根外: stat err=%v", serr)
	}
	if _, serr := os.Stat(filepath.Join(dst, "ok")); !os.IsNotExist(serr) {
		t.Fatalf("fail-fast 必须发生在任何 MkdirAll 之前，不得先建出 ok/: stat err=%v", serr)
	}
}

func TestGetTreeRejectsExistingLocalTargetSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 创建软链需要额外权限")
	}
	remoteRoot := t.TempDir()
	writeRemoteTree(t, remoteRoot, "src/a.txt", []byte("NEW"))
	base := t.TempDir()
	dst := filepath.Join(base, "dst")
	if err := os.MkdirAll(dst, 0o755); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside.txt")
	if err := os.WriteFile(outside, []byte("SECRET"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dst, "a.txt")); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	g := backendForTestServer(t, remoteRoot)
	if err := g.GetTree(TransferRequest{ID: "h4-filelink", Host: "h", Remote: "src", Local: dst, Atomic: true}, nil); err == nil {
		t.Fatal("本地目标文件是链接时必须拒绝")
	}
	if b, _ := os.ReadFile(outside); string(b) != "SECRET" {
		t.Fatalf("链接目标不得被覆盖: %q", b)
	}
}

// H4：合法祖先链接（落点根路径的祖先含链接）不被一刀切禁止：根不存在时允许解析后写入。
func TestGetTreeAllowsLegalAncestorSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 创建软链需要额外权限")
	}
	base := t.TempDir()
	realParent := filepath.Join(base, "real")
	if err := os.MkdirAll(realParent, 0o755); err != nil {
		t.Fatal(err)
	}
	alias := filepath.Join(base, "alias")
	if err := os.Symlink(realParent, alias); err != nil {
		t.Skipf("symlink not supported: %v", err)
	}
	remoteRoot := t.TempDir()
	writeRemoteTree(t, remoteRoot, "src/a.txt", []byte("OK"))
	dst := filepath.Join(alias, "sub", "out")
	g := backendForTestServer(t, remoteRoot)
	if err := g.GetTree(TransferRequest{ID: "h4-ancestor", Host: "h", Remote: "src", Local: dst, Atomic: true}, nil); err != nil {
		t.Fatalf("合法祖先链接下的 GetTree 应成功: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(realParent, "sub", "out", "a.txt")); err != nil || string(b) != "OK" {
		t.Fatalf("必须落到真实目录: err=%v content=%q", err, b)
	}
}
