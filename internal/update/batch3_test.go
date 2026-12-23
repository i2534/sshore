package update

import (
	"context"
	"errors"
	"net/http"
	"testing"
)

// M11：PickArchive 按 _/-/. 分词精确匹配，arm 不得误匹配 arm64。
func TestPickArchiveExactTokenMatch(t *testing.T) {
	rel := Release{Tag: "v0.7.0", Assets: []Asset{
		{Name: "sshore-v0.7.0-linux-arm64.tar.gz", URL: "https://github.com/a/arm64.tar.gz"},
		{Name: "sshore-v0.7.0-linux-arm.tar.gz", URL: "https://github.com/a/arm.tar.gz"},
	}}
	got, err := PickArchive(rel, "linux", "arm")
	if err != nil || got.Name != "sshore-v0.7.0-linux-arm.tar.gz" {
		t.Fatalf("arm 应精确选中 arm 包: %v %+v", err, got)
	}
	got, err = PickArchive(rel, "linux", "arm64")
	if err != nil || got.Name != "sshore-v0.7.0-linux-arm64.tar.gz" {
		t.Fatalf("arm64 应选中 arm64 包: %v %+v", err, got)
	}
	only64 := Release{Assets: []Asset{{Name: "sshore-v0.7.0-linux-arm64.tar.gz", URL: "https://github.com/a/x"}}}
	if _, err := PickArchive(only64, "linux", "arm"); !errors.Is(err, ErrNoAsset) {
		t.Fatalf("仅有 arm64 时 arm 必须 ErrNoAsset, got %v", err)
	}
}

// M10：零值 rel 时 StartDownload 必须拒绝且不改变状态。
func TestStartDownloadRejectsZeroRel(t *testing.T) {
	svc, _ := newSvc(t, "v0.6.0")
	svc.mu.Lock()
	svc.info.State = StateAvailable
	svc.rel = Release{}
	svc.mu.Unlock()
	if err := svc.StartDownload(context.Background()); err == nil {
		t.Fatal("零值 rel 必须拒绝下载")
	}
	if got := svc.Info().State; got != StateAvailable {
		t.Fatalf("拒绝后状态不得变为 downloading, got %s", got)
	}
}

// H11：检查进行中 checkSeq 被新代接管后，旧检查的完成路径不得覆写状态。
func TestCheckStaleSeqDoesNotOverwrite(t *testing.T) {
	var svc *Service
	svc, _ = newSvc(t, "v0.6.0", func(o *Options) {
		o.Doer = doerFunc(func(*http.Request) (*http.Response, error) {
			// 模拟新代检查接管：推进 checkSeq 后再返回旧响应。
			svc.mu.Lock()
			svc.checkSeq++
			svc.mu.Unlock()
			return latestOKResponse("v0.7.0"), nil
		})
	})
	info, err := svc.Check(context.Background(), true)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if info.State != StateChecking {
		t.Fatalf("陈旧检查不得把状态写成 available, got %s", info.State)
	}
	svc.mu.Lock()
	defer svc.mu.Unlock()
	if svc.rel.Tag != "" {
		t.Fatalf("陈旧检查不得填充 rel, got %q", svc.rel.Tag)
	}
}
