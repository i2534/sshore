package watch

import (
	"context"
	"testing"
	"time"
)

// M8：文件名含诊断子串时必须先解析为事件，不得误报致命错误或丢弃事件。
func TestBatch1HandleStdoutParsesEventBeforeDiagnostics(t *testing.T) {
	fs := &fakeStreamer{started: make(chan struct{})}
	src := NewInotifySource(fs, DetectOpts{Host: "h", RemotePath: "/srv/conf"}, func(string, string) {})
	ch, err := src.Start(context.Background())
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer src.Close()
	<-fs.started

	for _, line := range []string{
		"1789033487|/srv/conf/failed to watch upper limit.txt|CLOSE_WRITE,CLOSE",
		"1789033488|/srv/conf/watches established.txt|CLOSE_WRITE,CLOSE",
	} {
		fs.handlers.OnStdout(line)
	}
	for i := 0; i < 2; i++ {
		select {
		case got := <-ch:
			if got.Kind != KindWrite {
				t.Fatalf("含诊断子串的文件事件应解析为 KindWrite，得到 %+v", got)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("含诊断子串的文件事件被误判为诊断行并丢弃")
		}
	}
	if src.Err() != nil {
		t.Fatalf("文件名含诊断子串不得产生启动致命错误: %v", src.Err())
	}

	// 非事件行的诊断文案仍须识别（配额耗尽 ⇒ overflow）。
	fs.handlers.OnStdout("Failed to watch /srv/conf/deep; upper limit on watches reached!")
	select {
	case got := <-ch:
		if got.Kind != KindOverflow {
			t.Fatalf("非事件诊断行应产出 overflow，得到 %+v", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("非事件诊断行未被识别")
	}
}
