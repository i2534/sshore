package update

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestDownloadProgressIsMonotonicAndThrottled(t *testing.T) {
	const total = 3 * 1024 * 1024
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(total))
		chunk := make([]byte, 256*1024)
		for i := 0; i < 12; i++ {
			if _, err := w.Write(chunk); err != nil {
				return
			}
		}
	}))
	defer srv.Close()

	var mu sync.Mutex
	var seen []int64
	client := &Client{HTTP: srv.Client()}
	dest := filepath.Join(t.TempDir(), "a.part")
	err := client.Download(context.Background(), srv.URL, dest, DownloadOpt{
		IdleTimeout: 5 * time.Second,
		Throttle:    time.Millisecond,
		Progress: func(done, got int64) {
			mu.Lock()
			defer mu.Unlock()
			if got != total {
				t.Errorf("total = %d, want %d", got, total)
			}
			seen = append(seen, done)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(seen) == 0 || seen[len(seen)-1] != total {
		t.Fatalf("最后一帧必须是完成量: %v", seen)
	}
	for i := 1; i < len(seen); i++ {
		if seen[i] < seen[i-1] {
			t.Fatalf("进度必须单调: %v", seen)
		}
	}
}

func TestDownloadCancelAndIdleTimeoutRemovePartial(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", "1024")
		_, _ = w.Write([]byte("start"))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		time.Sleep(3 * time.Second)
	}))
	defer slow.Close()

	// ① 空闲超时：IdleTimeout 200ms 远小于服务端 3s 静默
	dest := filepath.Join(t.TempDir(), "idle.part")
	err := (&Client{HTTP: slow.Client()}).Download(context.Background(), slow.URL, dest,
		DownloadOpt{IdleTimeout: 200 * time.Millisecond})
	if err == nil {
		t.Fatal("空闲超时必须报错")
	}
	if _, statErr := os.Stat(dest); !os.IsNotExist(statErr) {
		t.Fatal("失败后必须删除半截文件")
	}

	// ② ctx 取消
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()
	dest2 := filepath.Join(t.TempDir(), "cancel.part")
	err = (&Client{HTTP: slow.Client()}).Download(ctx, slow.URL, dest2, DownloadOpt{IdleTimeout: 5 * time.Second})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("取消应返回 context.Canceled, got %v", err)
	}
	if _, statErr := os.Stat(dest2); !os.IsNotExist(statErr) {
		t.Fatal("取消后必须删除半截文件")
	}
}

func TestFreeSpace(t *testing.T) {
	n, err := FreeSpace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if n <= 0 {
		t.Fatalf("可用空间应大于 0: %d", n)
	}
}

// M8：Download 以 O_EXCL 创建 dest，遇到预置符号链接必须失败且不写穿目标文件。
func TestDownloadRefusesSymlinkDest(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("PAYLOAD"))
	}))
	defer srv.Close()
	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("ORIGINAL"), 0o600); err != nil {
		t.Fatal(err)
	}
	dest := filepath.Join(dir, "download.part")
	if err := os.Symlink(victim, dest); err != nil {
		t.Skipf("当前环境无法创建符号链接: %v", err)
	}
	err := (&Client{HTTP: srv.Client()}).Download(context.Background(), srv.URL, dest, DownloadOpt{IdleTimeout: time.Second})
	if err == nil {
		t.Fatal("dest 是预置符号链接时必须失败（不得跟随/覆盖）")
	}
	got, _ := os.ReadFile(victim)
	if string(got) != "ORIGINAL" {
		t.Fatalf("符号链接目标被写穿: %q", got)
	}
}

func TestDownloadResumesWithRangeAfterMidStreamDrop(t *testing.T) {
	payload := bytes.Repeat([]byte("0123456789abcdef"), 64*1024) // 1 MiB
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		start := 0
		if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
			s := strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-")
			start, _ = strconv.Atoi(s)
		}
		if start > 0 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(payload)-1, len(payload)))
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)-start))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			w.WriteHeader(http.StatusOK)
		}
		// 前两次中途截断（触发 premature EOF），第三次发完剩余全部字节。
		chunkLen := len(payload) - start
		if n <= 2 && chunkLen > 200*1024 {
			chunkLen = 200 * 1024
		}
		_, _ = w.Write(payload[start : start+chunkLen])
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		if n <= 2 {
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		}
	}))
	defer srv.Close()

	var mu sync.Mutex
	var seen []int64
	dest := filepath.Join(t.TempDir(), "resumed.part")
	err := (&Client{HTTP: srv.Client(), UserAgent: "sshore/test"}).Download(context.Background(), srv.URL, dest, DownloadOpt{
		IdleTimeout:  5 * time.Second,
		Throttle:     time.Millisecond,
		MaxRetries:   3,
		RetryBackoff: 10 * time.Millisecond,
		Progress: func(done, total int64) {
			mu.Lock()
			defer mu.Unlock()
			seen = append(seen, done)
		},
	})
	if err != nil {
		t.Fatalf("续传重试应成功: %v", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("期望 3 次请求（2 次中断 + 1 次续传完成），实际 %d", hits.Load())
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("续传结果与源数据不一致: got %d bytes, want %d bytes", len(got), len(payload))
	}
	mu.Lock()
	defer mu.Unlock()
	for i := 1; i < len(seen); i++ {
		if seen[i] < seen[i-1] {
			t.Fatalf("进度应单调递增: %v", seen)
		}
	}
}

func TestDownloadFallsBackToFullRestartWhenRangeUnsupported(t *testing.T) {
	payload := bytes.Repeat([]byte("abcdefghij"), 40*1024) // 400 KiB
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		n := hits.Add(1)
		w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		w.WriteHeader(http.StatusOK) // 故意忽略 Range，始终返回 200
		if n == 1 {
			_, _ = w.Write(payload[:100*1024])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "restart.part")
	err := (&Client{HTTP: srv.Client()}).Download(context.Background(), srv.URL, dest, DownloadOpt{
		IdleTimeout:  5 * time.Second,
		MaxRetries:   2,
		RetryBackoff: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("服务端不支持 Range 时应回退重下并成功: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("回退重下后内容不一致: got %d bytes, want %d bytes", len(got), len(payload))
	}
}

func TestDownloadRetriesOnIdleTimeoutThenSucceeds(t *testing.T) {
	payload := []byte("complete-body-after-stall")
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
			_, _ = w.Write(payload[:5])
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			time.Sleep(time.Second)
			return
		}
		start := 0
		if rng := r.Header.Get("Range"); strings.HasPrefix(rng, "bytes=") {
			s := strings.TrimSuffix(strings.TrimPrefix(rng, "bytes="), "-")
			start, _ = strconv.Atoi(s)
		}
		if start > 0 {
			w.Header().Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", start, len(payload)-1, len(payload)))
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)-start))
			w.WriteHeader(http.StatusPartialContent)
		} else {
			w.Header().Set("Content-Length", fmt.Sprint(len(payload)))
		}
		_, _ = w.Write(payload[start:])
	}))
	defer srv.Close()

	dest := filepath.Join(t.TempDir(), "idle-retry.part")
	err := (&Client{HTTP: srv.Client()}).Download(context.Background(), srv.URL, dest, DownloadOpt{
		IdleTimeout:  150 * time.Millisecond,
		MaxRetries:   2,
		RetryBackoff: 10 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("空闲超时后重试应成功: %v", err)
	}
	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("结果不符: got %q, want %q", got, payload)
	}
}
