package update

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// M8：ExtractBinary 失败（归档里没有目标二进制）时必须保留已存在的 pending。
func TestDownloadExtractFailurePreservesOldPending(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "sshore")
	if err := os.WriteFile(exe, []byte("OLD\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	plan := PlanFor("linux", exe, "v0.6.0", "v0.7.0", 0, DefaultWait)
	oldPending := []byte("OLD-PENDING\n")
	if err := os.WriteFile(plan.Pending, oldPending, 0o755); err != nil {
		t.Fatal(err)
	}
	hash, _ := FileSHA256(plan.Pending)
	oldSidecar := hash + "  " + filepath.Base(plan.Pending) + "\n"
	if err := os.WriteFile(plan.Sidecar, []byte(oldSidecar), 0o600); err != nil {
		t.Fatal(err)
	}

	// 归档是合法 tar.gz 且校验和匹配，但里面没有 sshore 条目 → 解包失败。
	tgz := tarGzWith(t, "./README.md", []byte("doc"))
	srv := fakeSource(t, "v0.7.0", "sshore-v0.7.0-linux-amd64.tar.gz", tgz, sha256Hex(tgz))
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.ExePath = exe
		o.Doer = srv.Client()
		o.Config = func() Settings { return Settings{Source: srv.URL} }
	})
	base := t.TempDir()
	svc.tempBase = base
	if _, err := svc.Check(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if err := svc.StartDownload(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitStateAny(t, svc, StateIOFailed, 5*time.Second)
	got, err := os.ReadFile(plan.Pending)
	if err != nil || string(got) != string(oldPending) {
		t.Fatalf("解包失败后必须保留旧 pending，got %q err=%v", got, err)
	}
	gotSidecar, err := os.ReadFile(plan.Sidecar)
	if err != nil || string(gotSidecar) != oldSidecar {
		t.Fatalf("解包失败不得改动旧 sidecar: %q %v", gotSidecar, err)
	}
	waitDirEmpty(t, base, 3*time.Second)
}

// M8：ExtractBinary 成功但后续 sidecar 原子写失败时，必须清理本次落盘的 pending，
// 且不留下 sidecar 临时文件。
func TestDownloadPostExtractFailureCleansNewPending(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "sshore")
	if err := os.WriteFile(exe, []byte("OLD\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	body := []byte("NEWBIN-v0.7.0\n")
	const archiveName = "sshore-v0.7.0-linux-amd64.tar.gz"
	tgz := tarGzWith(t, "./sshore", body)
	srv := fakeSource(t, "v0.7.0", archiveName, tgz, sha256Hex(tgz))
	plan := PlanFor("linux", exe, "v0.6.0", "v0.7.0", 0, DefaultWait)
	// sidecar 路径先建成目录 → writeFileAtomic 的 rename 必然失败。
	if err := os.Mkdir(plan.Sidecar, 0o755); err != nil {
		t.Fatal(err)
	}
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.ExePath = exe
		o.Doer = srv.Client()
		o.Config = func() Settings { return Settings{Source: srv.URL} }
	})
	base := t.TempDir()
	svc.tempBase = base
	if _, err := svc.Check(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if err := svc.StartDownload(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitStateAny(t, svc, StateIOFailed, 5*time.Second)
	if _, err := os.Stat(plan.Pending); !os.IsNotExist(err) {
		t.Fatalf("ExtractBinary 之后失败必须清理本次 pending: %v", err)
	}
	if names := strings.Join(dirEntries(t, dir), ","); names != "sshore,sshore.v0.7.0.sha256" {
		t.Fatalf("失败后不得留下 pending/sidecar 临时文件，实际: %s", names)
	}
	waitDirEmpty(t, base, 3*time.Second)
}

// M8：StartDownload 持锁创建并保存 cancelDL，返回后立刻 CancelDownload 必须生效。
func TestStartDownloadImmediateCancel(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "sshore")
	if err := os.WriteFile(exe, []byte("OLD\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var calls int32
	block := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.ExePath = exe
		o.Config = func() Settings { return Settings{} }
		o.Doer = doerFunc(func(*http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			return nil, errors.New("不应发网络请求")
		})
	})
	svc.tempBase = t.TempDir()
	svc.beforeDownload = func() {
		once.Do(func() { close(entered) })
		<-block
	}
	svc.mu.Lock()
	svc.rel = Release{Tag: "v0.7.0", Assets: []Asset{
		{Name: "sshore-v0.7.0-linux-amd64.tar.gz", URL: "https://github.com/x/y/releases/download/v0.7.0/a.tar.gz"},
		{Name: "checksums.txt", URL: "https://github.com/x/y/releases/download/v0.7.0/checksums.txt"},
	}}
	svc.info.State = StateAvailable
	svc.info.Latest = "v0.7.0"
	svc.mu.Unlock()

	if err := svc.StartDownload(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitSignal(t, entered, "下载 goroutine 启动")
	if !svc.CancelDownload() {
		t.Fatal("StartDownload 返回后立刻 CancelDownload 必须生效（cancelDL 应在持锁时已保存）")
	}
	close(block)
	waitState(t, svc, StateAvailable, 2*time.Second)
	if n := atomic.LoadInt32(&calls); n != 0 {
		t.Fatalf("立即取消后不得发起下载请求, calls=%d", n)
	}
}

// M8：StartDownload 返回后立刻 Shutdown 同样必须取消在飞下载。
func TestStartDownloadImmediateShutdown(t *testing.T) {
	dir := t.TempDir()
	exe := filepath.Join(dir, "sshore")
	if err := os.WriteFile(exe, []byte("OLD\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	var calls int32
	block := make(chan struct{})
	entered := make(chan struct{})
	var once sync.Once
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.ExePath = exe
		o.Config = func() Settings { return Settings{} }
		o.Doer = doerFunc(func(*http.Request) (*http.Response, error) {
			atomic.AddInt32(&calls, 1)
			return nil, errors.New("不应发网络请求")
		})
	})
	svc.tempBase = t.TempDir()
	svc.beforeDownload = func() {
		once.Do(func() { close(entered) })
		<-block
	}
	svc.mu.Lock()
	svc.rel = Release{Tag: "v0.7.0", Assets: []Asset{
		{Name: "sshore-v0.7.0-linux-amd64.tar.gz", URL: "https://github.com/x/y/releases/download/v0.7.0/a.tar.gz"},
		{Name: "checksums.txt", URL: "https://github.com/x/y/releases/download/v0.7.0/checksums.txt"},
	}}
	svc.info.State = StateAvailable
	svc.info.Latest = "v0.7.0"
	svc.mu.Unlock()

	if err := svc.StartDownload(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitSignal(t, entered, "下载 goroutine 启动")
	svc.Shutdown()
	close(block)
	waitState(t, svc, StateAvailable, 2*time.Second)
	if n := atomic.LoadInt32(&calls); n != 0 {
		t.Fatalf("Shutdown 取消后不得发起下载请求, calls=%d", n)
	}
}

// M8：下载重定向到不受信主机时 CheckRedirect 必须拒绝，且目标主机零请求。
func TestDownloadRedirectToUntrustedOriginBlocked(t *testing.T) {
	body := []byte("NEWBIN-v0.7.0\n")
	const archiveName = "sshore-v0.7.0-linux-amd64.tar.gz"
	tgz := tarGzWith(t, "./sshore", body)
	sum := sha256Hex(tgz)

	var evilHits int32
	evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&evilHits, 1)
		_, _ = w.Write(tgz)
	}))
	defer evil.Close()

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"tag_name":"v0.7.0","body":"n","published_at":"2026-09-19T00:00:00Z","assets":[`+
				`{"name":"`+archiveName+`","browser_download_url":"`+srv.URL+`/asset"},`+
				`{"name":"checksums.txt","browser_download_url":"`+srv.URL+`/checksums.txt"}]}`)
		case "/asset":
			http.Redirect(w, r, evil.URL+"/asset", http.StatusFound)
		case "/checksums.txt":
			_, _ = io.WriteString(w, sum+"  "+archiveName+"\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	exe := filepath.Join(dir, "sshore")
	if err := os.WriteFile(exe, []byte("OLD\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.ExePath = exe
		o.Doer = srv.Client()
		o.Config = func() Settings { return Settings{Source: srv.URL} }
	})
	base := t.TempDir()
	svc.tempBase = base
	if _, err := svc.Check(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if got := svc.Info().State; got != StateAvailable {
		t.Fatalf("check state = %s, want available", got)
	}
	if err := svc.StartDownload(context.Background()); err != nil {
		t.Fatal(err)
	}
	info := waitStateAny(t, svc, StateIOFailed, 5*time.Second)
	if n := atomic.LoadInt32(&evilHits); n != 0 {
		t.Fatalf("重定向到不受信主机必须被拒绝，但目标收到 %d 次请求", n)
	}
	if !strings.Contains(info.Error, "重定向目标不在受信主机集合内") {
		t.Fatalf("错误信息应说明重定向被拒: %q", info.Error)
	}
	waitDirEmpty(t, base, 3*time.Second)
}

// 同源重定向仍应被允许（避免把安全限制误做成拒绝所有 3xx）。
func TestDownloadSameOriginRedirectAllowed(t *testing.T) {
	body := []byte("NEWBIN-v0.7.0\n")
	const archiveName = "sshore-v0.7.0-linux-amd64.tar.gz"
	tgz := tarGzWith(t, "./sshore", body)
	sum := sha256Hex(tgz)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/releases/latest":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"tag_name":"v0.7.0","body":"n","published_at":"2026-09-19T00:00:00Z","assets":[`+
				`{"name":"`+archiveName+`","browser_download_url":"`+srv.URL+`/asset"},`+
				`{"name":"checksums.txt","browser_download_url":"`+srv.URL+`/checksums.txt"}]}`)
		case "/asset":
			http.Redirect(w, r, "/real-asset", http.StatusFound)
		case "/real-asset":
			_, _ = w.Write(tgz)
		case "/checksums.txt":
			_, _ = io.WriteString(w, sum+"  "+archiveName+"\n")
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	dir := t.TempDir()
	exe := filepath.Join(dir, "sshore")
	if err := os.WriteFile(exe, []byte("OLD\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.ExePath = exe
		o.Doer = srv.Client()
		o.Config = func() Settings { return Settings{Source: srv.URL} }
	})
	base := t.TempDir()
	svc.tempBase = base
	if _, err := svc.Check(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	if err := svc.StartDownload(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitState(t, svc, StateReady, 5*time.Second)
	plan := PlanFor("linux", exe, "v0.6.0", "v0.7.0", 0, DefaultWait)
	got, err := os.ReadFile(plan.Pending)
	if err != nil || string(got) != string(body) {
		t.Fatalf("同源重定向后 pending 内容不符: %q %v", got, err)
	}
	waitDirEmpty(t, base, 3*time.Second)
}

// fetchBytes 超限必须报错（旧实现静默截断）。
func TestFetchBytesRejectsOversize(t *testing.T) {
	const limit = 16
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("A", limit)))
	}))
	defer srv.Close()
	got, err := fetchBytes(context.Background(), srv.Client(), srv.URL, limit)
	if err != nil || len(got) != limit {
		t.Fatalf("恰好等于上限应允许: len=%d err=%v", len(got), err)
	}

	big := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(strings.Repeat("A", limit+1)))
	}))
	defer big.Close()
	if _, err := fetchBytes(context.Background(), big.Client(), big.URL, limit); err == nil || !strings.Contains(err.Error(), "超过大小上限") {
		t.Fatalf("超过上限必须明确报错, got %v", err)
	}
}

// writeFileAtomic 必须原子替换目标，失败时只清理自己的临时文件。
func TestWriteFileAtomic(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sidecar")
	if err := writeFileAtomic(path, []byte("one"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(path, []byte("two"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, _ := os.ReadFile(path); string(got) != "two" {
		t.Fatalf("内容未替换: %q", got)
	}
	if err := os.Mkdir(filepath.Join(dir, "is-dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := writeFileAtomic(filepath.Join(dir, "is-dir"), []byte("x"), 0o600); err == nil {
		t.Fatal("目标是目录时必须报错")
	}
	if names := strings.Join(dirEntries(t, dir), ","); names != "is-dir,sidecar" {
		t.Fatalf("失败后不得留下临时文件: %s", names)
	}
}

// M8：自检恢复必须把实际 exePath 记为 Target。
func TestInitRestoresActualExePathTarget(t *testing.T) {
	dir := t.TempDir()
	custom := filepath.Join(dir, "sshore-custom")
	if err := os.WriteFile(custom, []byte("OLD\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "sshore.v0.7.0"), []byte("NEW\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	svc := New(Options{
		Goos: "linux", Goarch: "amd64", Version: "v0.6.0", ExePath: custom,
		Config: func() Settings { return Settings{} },
		Emit:   func(string, any) {},
	})
	svc.Init(context.Background())
	defer svc.Shutdown()
	if got := svc.Info().State; got != StateReady {
		t.Fatalf("state = %s, want ready", got)
	}
	svc.mu.Lock()
	p := svc.pending
	svc.mu.Unlock()
	if p.Target != custom {
		t.Fatalf("恢复出的 Target 必须是实际 exePath %q, got %q", custom, p.Target)
	}
}

// 顺手项：SkipVersion 只允许在 available/skipped 上执行，避免覆盖 downloading/ready/applying/checking。
func TestSkipVersionStateMachine(t *testing.T) {
	for _, state := range []string{StateDownloading, StateReady, StateApplying, StateChecking} {
		t.Run(state, func(t *testing.T) {
			saved := false
			svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
				o.Save = func(Settings) error { saved = true; return nil }
			})
			svc.mu.Lock()
			svc.info.State = state
			svc.mu.Unlock()
			if err := svc.SkipVersion("v0.7.0"); !errors.Is(err, ErrBusy) {
				t.Fatalf("%s 态 SkipVersion 必须 ErrBusy, got %v", state, err)
			}
			if saved {
				t.Fatalf("%s 态 SkipVersion 不得写配置", state)
			}
			if got := svc.Info().State; got != state {
				t.Fatalf("状态被覆盖为 %s（原 %s）", got, state)
			}
		})
	}
}

func TestClearSkippedRejectedWhileApplying(t *testing.T) {
	saved := false
	svc, _ := newSvc(t, "v0.6.0", func(o *Options) {
		o.Save = func(Settings) error { saved = true; return nil }
	})
	svc.mu.Lock()
	svc.info.State = StateApplying
	svc.mu.Unlock()
	if err := svc.ClearSkipped(); !errors.Is(err, ErrBusy) {
		t.Fatalf("applying 态 ClearSkipped 必须 ErrBusy, got %v", err)
	}
	if saved {
		t.Fatal("applying 态 ClearSkipped 不得写配置")
	}
	if got := svc.Info().State; got != StateApplying {
		t.Fatalf("state = %s, want applying", got)
	}
}

// 顺手项：Init 自检发现失败日志时也要推进 seq 并发 update:state 事件。
func TestInitFailedLogEmitsStateEvent(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "sshore"), []byte("x"), 0o755)
	logPath := filepath.Join(dir, "sshore-update.log")
	_ = os.WriteFile(logPath, []byte("STEP=wait ERR=x\nRESULT=fail:wait\n"), 0o644)
	var mu sync.Mutex
	var events []UpdateInfo
	svc := New(Options{
		Goos: "linux", Goarch: "amd64", Version: "v0.7.0",
		ExePath: filepath.Join(dir, "sshore"),
		Config:  func() Settings { return Settings{} },
		Emit: func(name string, payload any) {
			if name != "update:state" {
				return
			}
			if info, ok := payload.(UpdateInfo); ok {
				mu.Lock()
				events = append(events, info)
				mu.Unlock()
			}
		},
	})
	svc.Init(context.Background())
	defer svc.Shutdown()
	waitCond(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, e := range events {
			if e.PendingLog == logPath {
				return true
			}
		}
		return false
	}, 2*time.Second)
	mu.Lock()
	defer mu.Unlock()
	var ev UpdateInfo
	for _, e := range events {
		if e.PendingLog == logPath {
			ev = e
		}
	}
	if ev.Seq <= 0 {
		t.Fatalf("Init 失败日志事件必须推进 seq, got %d", ev.Seq)
	}
	if !strings.Contains(ev.Error, "上次升级未完成") {
		t.Fatalf("事件 Error = %q", ev.Error)
	}
}
