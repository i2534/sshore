package watch

import (
	"context"
	"testing"
	"time"
)

// 新发现 #3：内核队列溢出（IN_Q_OVERFLOW）的 OVERFLOW token 必须产出
// KindOverflow，而不是被 root 前缀校验/未匹配行计数静默丢弃。
func TestParseInotifyLineOverflow(t *testing.T) {
	cases := []string{
		"1789033487|/srv/conf/|OVERFLOW",
		"1789033487||OVERFLOW",
		"/srv/conf|OVERFLOW",
		"1789033487|/srv/other/|OVERFLOW",
		"/srv/conf/a.txt|OVERFLOW\r",
		"OVERFLOW",
		"1789033487|/srv/conf/|Q_OVERFLOW",
		"1789033487|/srv/conf/|IN_Q_OVERFLOW",
	}
	for _, line := range cases {
		got, ok := ParseInotifyLine("/srv/conf", line)
		if !ok || got.Kind != KindOverflow {
			t.Fatalf("line %q 必须解析为 KindOverflow，得到 %+v ok=%v", line, got, ok)
		}
	}
}

// InotifySource 收到远端 OVERFLOW 行时应向引擎产出 KindOverflow 事件，
// 且不得把它计入 unmatched 噪声。
func TestInotifySourceKernelOverflowProducesEvent(t *testing.T) {
	fs := &fakeStreamer{started: make(chan struct{})}
	src := NewInotifySource(fs, DetectOpts{Host: "h", RemotePath: "/srv/conf"}, func(string, string) {})
	ch, err := src.Start(context.Background())
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer src.Close()
	<-fs.started

	fs.handlers.OnStdout("1789033487|/srv/conf/|OVERFLOW\r")
	select {
	case got := <-ch:
		if got.Kind != KindOverflow {
			t.Fatalf("want KindOverflow, got %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("OVERFLOW 行必须产出 KindOverflow 事件")
	}
	src.mu.Lock()
	unmatched := src.unmatched
	src.mu.Unlock()
	if unmatched != 0 {
		t.Fatalf("OVERFLOW 行不应计入 unmatched 噪声，得到 %d", unmatched)
	}
}

// WaitReady 让引擎在启动/重连时先等 watch 集合建立再全量对账。
func TestInotifySourceWaitReady(t *testing.T) {
	t.Run("established 后返回 nil", func(t *testing.T) {
		fs := &fakeStreamer{started: make(chan struct{})}
		src := NewInotifySource(fs, DetectOpts{Host: "h", RemotePath: "/srv/conf"}, func(string, string) {})
		if _, err := src.Start(context.Background()); err != nil {
			t.Fatalf("start: %v", err)
		}
		defer src.Close()
		<-fs.started
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		ready := make(chan error, 1)
		go func() { ready <- src.WaitReady(ctx) }()
		select {
		case err := <-ready:
			t.Fatalf("Watches established 之前 WaitReady 不应返回: %v", err)
		case <-time.After(50 * time.Millisecond):
		}
		fs.handlers.OnStdout("Watches established.\r")
		select {
		case err := <-ready:
			if err != nil {
				t.Fatalf("established 后 WaitReady 应返回 nil: %v", err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("WaitReady 未被 Watches established 唤醒")
		}
	})

	t.Run("启动期致命错误唤醒并返回错误", func(t *testing.T) {
		fs := &fakeStreamer{started: make(chan struct{})}
		src := NewInotifySource(fs, DetectOpts{Host: "h", RemotePath: "/srv/nope"}, func(string, string) {})
		if _, err := src.Start(context.Background()); err != nil {
			t.Fatalf("start: %v", err)
		}
		defer src.Close()
		<-fs.started
		ready := make(chan error, 1)
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			ready <- src.WaitReady(ctx)
		}()
		fs.handlers.OnStdout("Couldn't watch /srv/nope: No such file or directory\r")
		select {
		case err := <-ready:
			if err == nil {
				t.Fatal("启动期致命错误时 WaitReady 必须返回错误")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("致命错误未唤醒 WaitReady")
		}
	})
}
