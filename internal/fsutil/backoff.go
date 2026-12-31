package fsutil

import "time"

// BackoffDelay returns the exponential retry delay for attempt (1-indexed):
// 1s, 2s, 4s, 8s, 16s, capped at 30s.
func BackoffDelay(attempt int) time.Duration {
	const max = 30 * time.Second
	if attempt <= 0 {
		return time.Second
	}
	if attempt >= 6 {
		return max
	}
	return time.Second << uint(attempt-1)
}

// After returns a channel closed after d without holding an idle sleeping goroutine.
func After(d time.Duration) <-chan struct{} {
	ch := make(chan struct{})
	time.AfterFunc(d, func() { close(ch) })
	return ch
}
