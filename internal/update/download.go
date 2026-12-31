package update

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// DownloadOpt 控制下载行为；IdleTimeout 是「连续无字节」上限，Throttle 是进度最小间隔。
type DownloadOpt struct {
	IdleTimeout  time.Duration
	Throttle     time.Duration
	MaxRetries   int           // 瞬断重试次数（0 表示不重试）
	RetryBackoff time.Duration // 首次重试等待间隔（指数退避，默认 1s，上限 10s）
	Progress     func(done, total int64)
}

func isRetryableHTTPStatus(code int) bool {
	return code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || code >= 500
}

// parseContentRangeTotal 解析 "bytes <start>-<end>/<total>" 中的 total；未知时返回 -1。
func parseContentRangeTotal(hdr string) int64 {
	slash := strings.LastIndexByte(hdr, '/')
	if slash < 0 {
		return -1
	}
	raw := strings.TrimSpace(hdr[slash+1:])
	if raw == "" || raw == "*" {
		return -1
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || n < 0 {
		return -1
	}
	return n
}

func waitRetry(ctx context.Context, backoff time.Duration, attempt int) error {
	delay := backoff << attempt
	if delay <= 0 {
		delay = time.Second
	}
	if delay > 10*time.Second {
		delay = 10 * time.Second
	}
	t := time.NewTimer(delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Download 把 url 流式写到 dest；dest 必须以 O_EXCL 独占创建（不覆盖、不跟随
// 已存在的符号链接），支持断点续传（Range）与瞬断重试，失败/取消只删除本次创建的文件。
func (c *Client) Download(ctx context.Context, url, dest string, opt DownloadOpt) error {
	if c.HTTP == nil {
		return errors.New("未配置 HTTP 客户端")
	}
	if opt.IdleTimeout <= 0 {
		opt.IdleTimeout = 30 * time.Second
	}
	if opt.Throttle <= 0 {
		opt.Throttle = 200 * time.Millisecond
	}
	if opt.RetryBackoff <= 0 {
		opt.RetryBackoff = time.Second
	}
	// O_EXCL：dest 已存在（含符号链接）时直接失败，避免可预测临时路径被抢占
	// 或被写穿链接（服务端使用私有临时目录 + 固定文件名，此处再加一道独占保护）。
	out, err := os.OpenFile(dest, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	fail := func(e error) error {
		_ = out.Close()
		_ = os.Remove(dest)
		return e
	}
	rewind := func() error {
		if _, err := out.Seek(0, io.SeekStart); err != nil {
			return err
		}
		return out.Truncate(0)
	}

	var done int64
	total := int64(-1)
	last := time.Now()
	buf := make([]byte, 256*1024)

	maxAttempts := opt.MaxRetries + 1
	if maxAttempts < 1 {
		maxAttempts = 1
	}

	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			if err := waitRetry(ctx, opt.RetryBackoff, attempt-1); err != nil {
				return fail(err)
			}
		}

		attemptErr, completed, retryable := c.downloadAttempt(ctx, url, out, buf, opt, &done, &total, &last, rewind)
		if completed {
			if err := out.Close(); err != nil {
				_ = os.Remove(dest)
				return err
			}
			if opt.Progress != nil {
				opt.Progress(done, total)
			}
			return nil
		}
		lastErr = attemptErr
		if !retryable || ctx.Err() != nil {
			return fail(lastErr)
		}
	}
	return fail(lastErr)
}

func (c *Client) downloadAttempt(
	ctx context.Context,
	url string,
	out *os.File,
	buf []byte,
	opt DownloadOpt,
	done *int64,
	total *int64,
	last *time.Time,
	rewind func() error,
) (err error, completed bool, retryable bool) {
	reqCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, url, nil)
	if err != nil {
		return err, false, false
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	rangeStart := *done
	if rangeStart > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", rangeStart))
	}

	resp, err := c.HTTP.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err(), false, false
		}
		if errors.Is(err, errRedirectBlocked) {
			return err, false, false
		}
		return err, false, true
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK:
		// 发起 Range 但服务端忽略并返回 200：必须回退到文件开头重下，避免拼接重复数据。
		if rangeStart > 0 {
			if rerr := rewind(); rerr != nil {
				return rerr, false, false
			}
			*done = 0
		}
		if resp.ContentLength >= 0 {
			*total = resp.ContentLength
		} else {
			*total = -1
		}
	case resp.StatusCode == http.StatusPartialContent && rangeStart > 0:
		cr := strings.TrimSpace(resp.Header.Get("Content-Range"))
		wantPrefix := fmt.Sprintf("bytes %d-", rangeStart)
		if !strings.HasPrefix(cr, wantPrefix) {
			if rerr := rewind(); rerr != nil {
				return rerr, false, false
			}
			*done = 0
			return fmt.Errorf("下载续传偏移不匹配：%q", cr), false, true
		}
		if parsed := parseContentRangeTotal(cr); parsed >= 0 {
			*total = parsed
		} else if resp.ContentLength >= 0 {
			*total = rangeStart + resp.ContentLength
		}
	case resp.StatusCode == http.StatusRequestedRangeNotSatisfiable:
		if *total > 0 && *done == *total {
			return nil, true, false
		}
		if rangeStart > 0 {
			if rerr := rewind(); rerr != nil {
				return rerr, false, false
			}
			*done = 0
			return fmt.Errorf("下载失败：HTTP %d", resp.StatusCode), false, true
		}
		return fmt.Errorf("下载失败：HTTP %d", resp.StatusCode), false, false
	default:
		return fmt.Errorf("下载失败：HTTP %d", resp.StatusCode), false, isRetryableHTTPStatus(resp.StatusCode)
	}

	// 空闲看门狗：每次成功读到字节就重置；触发即标记原因并取消 reqCtx。
	var idleHit atomic.Bool
	watchdog := time.AfterFunc(opt.IdleTimeout, func() { idleHit.Store(true); cancel() })
	defer watchdog.Stop()

	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, werr := out.Write(buf[:n]); werr != nil {
				return werr, false, false
			}
			*done += int64(n)
			watchdog.Reset(opt.IdleTimeout)
			if opt.Progress != nil && time.Since(*last) >= opt.Throttle {
				*last = time.Now()
				opt.Progress(*done, *total)
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				if *total > 0 && *done < *total {
					return fmt.Errorf("%w: 已接收 %d / %d 字节", io.ErrUnexpectedEOF, *done, *total), false, true
				}
				return nil, true, false
			}
			if ctx.Err() != nil {
				return ctx.Err(), false, false
			}
			if idleHit.Load() {
				return fmt.Errorf("下载空闲超时（%s 无数据）", opt.IdleTimeout), false, true
			}
			return rerr, false, true
		}
	}
}

// FreeSpace 的实现按平台拆到 freespace_unix.go / freespace_windows.go（见下），
// 这样 download.go 不引入平台专有符号，GOOS=windows 与 linux 都能编译。
