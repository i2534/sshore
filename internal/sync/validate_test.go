package sync

import (
	"strings"
	"testing"

	"sshore/internal/config"
)

func validRule() config.SyncRule {
	return config.SyncRule{ID: "x", Host: "prod-01", Kind: "dir",
		RemotePath: "/srv/conf", LocalPath: "/tmp/conf", MaxDepth: 2, PollIntervalS: 5}
}

func TestValidateSyncRuleAccepts(t *testing.T) {
	if err := ValidateSyncRule(validRule()); err != nil {
		t.Fatalf("合法规则被拒: %v", err)
	}
}

func TestValidateSyncRuleRejects(t *testing.T) {
	cases := map[string]func(*config.SyncRule){
		"host 含注入字符":   func(r *config.SyncRule) { r.Host = "-oProxyCommand=x" },
		"host 为空":      func(r *config.SyncRule) { r.Host = "" },
		"kind 非法":      func(r *config.SyncRule) { r.Kind = "symlink" },
		"远端路径为空":       func(r *config.SyncRule) { r.RemotePath = "" },
		"远端路径含换行":      func(r *config.SyncRule) { r.RemotePath = "/srv/a\nb" },
		"本地路径为空":       func(r *config.SyncRule) { r.LocalPath = "" },
		"max_depth 越界": func(r *config.SyncRule) { r.MaxDepth = 999 },
		"轮询间隔为 0":      func(r *config.SyncRule) { r.PollIntervalS = 0 },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			r := validRule()
			mutate(&r)
			if err := ValidateSyncRule(r); err == nil {
				t.Fatal("必须被拒绝")
			}
		})
	}
}

// 单文件的 mirror_delete 无意义：源消失一律不删本地，校验层显式拒绝以免误会。
func TestValidateSyncRuleRejectsMirrorDeleteForFile(t *testing.T) {
	r := validRule()
	r.Kind = "file"
	r.MirrorDelete = true
	err := ValidateSyncRule(r)
	if err == nil || !strings.Contains(err.Error(), "mirror_delete") {
		t.Fatalf("应拒绝 kind=file 且 mirror_delete=true，得到 %v", err)
	}
}

// M2：规则 ID 会被拼进状态文件名 sync-<id>.json，必须非空且符合白名单，
// 防止 ../ 之类的 ID 在删除/写状态时越界。
func TestValidateSyncRuleIDWhitelist(t *testing.T) {
	for _, id := range []string{"", "   ", "a/b", "../x", "a b", "a.b", "a:b", "a\\b", "中文"} {
		r := validRule()
		r.ID = id
		if err := ValidateSyncRule(r); err == nil {
			t.Fatalf("非法规则 ID %q 必须被拒绝", id)
		}
	}
	for _, id := range []string{"x", "rule-1", "rule_2", "ABCdef0123", "a"} {
		r := validRule()
		r.ID = id
		if err := ValidateSyncRule(r); err != nil {
			t.Fatalf("合法规则 ID %q 被拒绝: %v", id, err)
		}
	}
}

// M5（决策 A）：只支持 /...、~、~/...；~user / ~foo 必须在后端校验层拒绝。
func TestValidateSyncRuleTildeRemotePath(t *testing.T) {
	for _, p := range []string{"/srv/conf", "/", "~", "~/", "~/conf", "~/conf/sub"} {
		r := validRule()
		r.RemotePath = p
		if err := ValidateSyncRule(r); err != nil {
			t.Fatalf("合法远端路径 %q 被拒绝: %v", p, err)
		}
	}
	for _, p := range []string{"~user", "~user/conf", "~foo", "~foo/bar", "relative/path"} {
		r := validRule()
		r.RemotePath = p
		if err := ValidateSyncRule(r); err == nil {
			t.Fatalf("非法远端路径 %q 必须被拒绝", p)
		}
	}
}
