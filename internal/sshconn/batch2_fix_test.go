package sshconn

import (
	"context"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"sshore/internal/osutil"
)

// H8：socket 名定长 cm-<16 位 hex>.sock，不含 % 令牌；长 host/user 也一样。
func TestBatch2ControlPathFixedLengthHashName(t *testing.T) {
	re := regexp.MustCompile(`^cm-[0-9a-f]{16}\.sock$`)
	for _, tc := range []struct{ host, user string }{
		{"h1", "u1"},
		{"very-long-host-name-" + strings.Repeat("x", 200), "user-" + strings.Repeat("y", 200)},
		{"主机-üser", "用户"},
	} {
		cp := ControlPath(tc.host, tc.user)
		if !re.MatchString(filepath.Base(cp)) {
			t.Fatalf("socket 名应为定长哈希: %q", cp)
		}
		if strings.Contains(cp, "%") {
			t.Fatalf("socket 路径不得含 %% 令牌: %q", cp)
		}
	}
	if ControlPath("h1", "u1") == ControlPath("h1", "u2") {
		t.Fatal("不同 user 必须得到不同 socket")
	}
	if ControlPath("h1", "u1") != ControlPath("h1", "u1") {
		t.Fatal("同参数必须幂等")
	}
}

// H8：控制目录按 UID 隔离。
func TestBatch2ControlDirUIDIsolated(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("TMPDIR", dir)
	t.Setenv("TMP", dir)
	t.Setenv("TEMP", dir)
	t.Setenv("XDG_RUNTIME_DIR", "")
	if got, want := ControlDir(), filepath.Join(dir, "sshore-sftp-ctrl-"+uidSuffix()); got != want {
		t.Fatalf("ControlDir = %q, want %q", got, want)
	}
}

// H8：EnsureMaster / masterAlive / Exec 在 host 前加 --。
func TestBatch2SSHArgsUseDoubleDash(t *testing.T) {
	var calls [][]string
	fake := func(ctx context.Context, name string, args ...string) (osutil.Outcome, error) {
		calls = append(calls, args)
		// 第一次 check 失败，建 master 与复核成功。
		if len(calls) == 1 {
			return osutil.Outcome{ExitCode: 255, Stderr: "refused"}, nil
		}
		return osutil.Outcome{ExitCode: 0}, nil
	}
	if err := EnsureMaster(context.Background(), fake, "-weird-host", "u1"); err != nil {
		t.Fatalf("EnsureMaster: %v", err)
	}
	for i, args := range calls {
		idx := indexOf(args, "--")
		if idx < 0 || idx+1 >= len(args) || args[idx+1] != "-weird-host" {
			t.Fatalf("调用 %d 应在 host 前加 --: %v", i, args)
		}
	}
	calls = nil
	fake2 := func(ctx context.Context, name string, args ...string) (osutil.Outcome, error) {
		calls = append(calls, args)
		return osutil.Outcome{ExitCode: 0, Stdout: "ok"}, nil
	}
	if _, err := Exec(context.Background(), fake2, "-h", "u", "true"); err != nil {
		t.Fatalf("Exec: %v", err)
	}
	args := calls[0]
	idx := indexOf(args, "--")
	if idx < 0 || idx+1 >= len(args) || args[idx+1] != "-h" || args[len(args)-1] != "true" {
		t.Fatalf("Exec 应为 -- host cmd: %v", args)
	}
}

// H8：并发 EnsureMaster 只建一次 master（包级互斥）。
func TestBatch2EnsureMasterConcurrentBuildsOnce(t *testing.T) {
	var mu sync.Mutex
	builds, checks := 0, 0
	fake := func(ctx context.Context, name string, args ...string) (osutil.Outcome, error) {
		mu.Lock()
		defer mu.Unlock()
		joined := strings.Join(args, " ")
		if strings.Contains(joined, "-O check") {
			checks++
			// 第一次 check 失败（无 master），之后成功。
			if checks == 1 {
				return osutil.Outcome{ExitCode: 255}, nil
			}
			return osutil.Outcome{ExitCode: 0}, nil
		}
		builds++
		return osutil.Outcome{ExitCode: 0}, nil
	}
	var wg sync.WaitGroup
	errs := make([]error, 2)
	for i := range errs {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			errs[n] = EnsureMaster(context.Background(), fake, "conc-host", "u")
		}(i)
	}
	wg.Wait()
	for _, err := range errs {
		if err != nil {
			t.Fatalf("并发 EnsureMaster 应成功: %v", err)
		}
	}
	if builds != 1 {
		t.Fatalf("并发调用应只建一次 master，实际 %d 次（checks=%d）", builds, checks)
	}
}

func indexOf(ss []string, want string) int {
	for i, s := range ss {
		if s == want {
			return i
		}
	}
	return -1
}
