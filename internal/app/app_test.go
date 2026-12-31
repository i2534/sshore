package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	stdsync "sync"
	syncatomic "sync/atomic"
	"testing"
	"time"

	"sshore/internal/config"
	"sshore/internal/forward"
	"sshore/internal/osutil"
	"sshore/internal/preset"
	"sshore/internal/sftp"
	"sshore/internal/sync"
	"sshore/internal/update"
)

// TestMain 把 os.UserConfigDir() 锚定到临时目录，作为「测试绝不可写用户真实配置」的
// 兜底：任何遗漏 cfgPath 的用例都会写到这里，而不是 ~/.config/sshore/sshore.toml。
// 这不是修具体用例的替代品——TestImportCommandCreatesTunnels 已显式设置 cfgPath。
// 注意：os.UserConfigDir 在 Windows 读 %AppData%、unix 读 $XDG_CONFIG_HOME，
// 所以两处都要设；darwin 读 ~/Library/Application Support，这里不覆盖（避免动 HOME）。
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "sshore-test-config-")
	if err != nil {
		fmt.Fprintln(os.Stderr, "创建测试配置目录失败:", err)
		os.Exit(1)
	}
	if runtime.GOOS == "windows" {
		_ = os.Setenv("APPDATA", dir)
	} else {
		_ = os.Setenv("XDG_CONFIG_HOME", dir)
	}
	code := m.Run()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

// appWithFakeSFTP 返回一个 sftp 控制器由假 runner 支撑的 App：
// 所有 sftp 调用成功，stdout 为给定的固定输出（不启动真实进程）。
func appWithFakeSFTP(t *testing.T, stdout string) *App {
	t.Helper()
	// 这些用例的假 runner 只会应答 `sftp -b` 进程，因此**必须显式钉住 batch 后端**：
	// Task 16 把内置默认切到 gosftp 后，NewCtrl 会按内置默认去起真实 `ssh -s sftp`，
	// 让本组用例（本意是验最近位置记录等绑定层行为）在 CI 里真连 DNS/网络而失败。
	// 显式设置也让本组用例不再随内置默认漂移。
	t.Setenv("SSHORE_SFTP_TRANSPORT", "batch")
	a := NewApp()
	a.Init(func(forward.Event) {})
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	a.sftp = sftp.NewCtrl(func(name string, args ...string) (osutil.Outcome, error) {
		return osutil.Outcome{Stdout: stdout, ExitCode: 0}, nil
	}, func(forward.Event) {})
	return a
}

func TestCreateAndStartInvalidHost(t *testing.T) {
	a := NewApp()
	a.Init(func(forward.Event) {})
	err := a.CreateTunnel(config.Tunnel{ID: "x", Host: "-oevil", Mode: "local", ListenPort: 1})
	if err == nil {
		t.Fatal("expected invalid host error")
	}
}

// M10: AutoStartEnabled 不得首败即止：t1（非法 host）快速失败后，
// t2（合法 host 但端口被占用，预检阶段失败）仍须被尝试；
// 返回的汇总错误应包含两个隧道，且 t2 的状态/事件证明其被真正启动过
// （端口预检保证两个隧道都不产生真实 ssh 进程）。
func TestAutoStartEnabledContinuesAfterFirstFailure(t *testing.T) {
	a := NewApp()
	var events []forward.Event
	a.Init(func(e forward.Event) { events = append(events, e) })
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	busyPort := ln.Addr().(*net.TCPAddr).Port

	a.cfg = &config.AppConfig{
		App: config.AppSettings{AutoReconnectDefault: true, AutoStartOnLaunch: true},
		Tunnels: []config.Tunnel{
			{ID: "t1", Name: "bad", Host: "-evil", Mode: "local", ListenBind: "127.0.0.1", ListenPort: 1, Enabled: true},
			{ID: "t2", Name: "good", Host: "prod-db", Mode: "local", ListenBind: "127.0.0.1", ListenPort: busyPort, TargetHost: "127.0.0.1", TargetPort: 80, Enabled: true},
		},
	}

	err = a.AutoStartEnabled()
	if err == nil {
		t.Fatal("expected joined error when some tunnels fail")
	}
	if !strings.Contains(err.Error(), "t1") {
		t.Fatalf("error should mention failed tunnel t1: %v", err)
	}
	if !strings.Contains(err.Error(), "t2") {
		t.Fatalf("error should mention failed tunnel t2: %v", err)
	}
	if st := a.forward.State("t2"); st != forward.StateError {
		t.Fatalf("t2 should have been attempted and end in error state, got %s", st)
	}
	appLevel := false
	for _, e := range events {
		if e.SourceType == "tunnel" && e.SourceID == "t2" && e.Level == "error" && strings.Contains(e.Message, "自动启动") {
			appLevel = true
		}
	}
	if !appLevel {
		t.Fatalf("expected app-level 自动启动 failure event for t2, got %+v", events)
	}
}

// 设置里的 AutoStartOnLaunch=false 时，AutoStartEnabled 必须整体跳过：
// 不启动任何隧道、不发任何事件、不产生错误。
func TestAutoStartEnabledSkippedWhenDisabled(t *testing.T) {
	a := NewApp()
	var events []forward.Event
	a.Init(func(e forward.Event) { events = append(events, e) })
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	a.cfg = &config.AppConfig{
		App: config.AppSettings{AutoReconnectDefault: true, AutoStartOnLaunch: false},
		Tunnels: []config.Tunnel{
			{ID: "t1", Name: "prod", Host: "prod-db", Mode: "local", ListenBind: "127.0.0.1", ListenPort: 5432, TargetHost: "127.0.0.1", TargetPort: 5432, Enabled: true},
		},
	}
	if err := a.AutoStartEnabled(); err != nil {
		t.Fatalf("auto-start should be skipped without error, got %v", err)
	}
	if st := a.forward.State("t1"); st != forward.StateStopped {
		t.Fatalf("t1 must not have been started when disabled, state=%q", st)
	}
	if len(events) != 0 {
		t.Fatalf("no events expected when auto-start disabled, got %+v", events)
	}
}

// GetAppInfo 必须返回非空的应用名与版本/仓库（默认值或构建注入值）。
func TestGetAppInfo(t *testing.T) {
	a := NewApp()
	info := a.GetAppInfo()
	if info.Name != "SSHore" {
		t.Fatalf("app name: %q", info.Name)
	}
	if info.Version == "" || info.Repo == "" {
		t.Fatalf("version/repo should be non-empty: %+v", info)
	}
}

// 窗口标题必须是「SSHore <版本>」，随构建注入的 Version 一起变化。
func TestAppTitle(t *testing.T) {
	if got, want := appTitle(), "SSHore "+Version; got != want {
		t.Fatalf("app title: got %q, want %q", got, want)
	}
	if got := appTitle(); !strings.HasPrefix(got, "SSHore ") {
		t.Fatalf("app title should start with %q: %q", "SSHore ", got)
	}
}

// SyncWindowBackground 在 ctx 未设置（启动前/单元测试）时必须安全无操作，不 panic。
func TestSyncWindowBackgroundNoCtx(t *testing.T) {
	a := NewApp() // a.ctx == nil
	a.SyncWindowBackground("light")
	a.SyncWindowBackground("dark")
}

// cfg 为 nil 时 GetSettings 应返回安全默认（theme=system, fontScale=1, auto-start 开启）。
func TestGetSettingsNilCfgReturnsDefaults(t *testing.T) {
	a := NewApp()
	s := a.GetSettings()
	if s.Theme != "system" || s.FontScale != 1 || !s.AutoStartOnLaunch {
		t.Fatalf("unexpected default settings: %+v", s)
	}
}

// SetSettings 归一化并持久化：空 theme→system、非法 fontScale→1、其余字段原样落盘。
func TestSetSettingsPersistsAndNormalizes(t *testing.T) {
	a := NewApp()
	a.Init(func(forward.Event) {})
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	in := config.AppSettings{LatinFont: "inter", CJKFont: "yahei", AutoStartOnLaunch: false}
	if err := a.SetSettings(in); err != nil {
		t.Fatalf("set: %v", err)
	}
	got := a.GetSettings()
	if got.Theme != "system" || got.FontScale != 1 || got.LatinFont != "inter" || got.CJKFont != "yahei" || got.AutoStartOnLaunch != false {
		t.Fatalf("normalize/persist wrong: %+v", got)
	}
	loaded, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.App.Theme != "system" || loaded.App.FontScale != 1 || loaded.App.LatinFont != "inter" || loaded.App.CJKFont != "yahei" {
		t.Fatalf("persisted settings wrong: %+v", loaded.App)
	}
}

// 非法主题值必须回退到 system。
func TestSetSettingsInvalidThemeFallsBackToSystem(t *testing.T) {
	a := NewApp()
	a.Init(func(forward.Event) {})
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	if err := a.SetSettings(config.AppSettings{Theme: "blue", FontScale: 1.15}); err != nil {
		t.Fatalf("set: %v", err)
	}
	if got := a.GetSettings().Theme; got != "system" {
		t.Fatalf("invalid theme should fall back to system, got %q", got)
	}
}

func TestImportCommandCreatesTunnels(t *testing.T) {
	a := NewApp()
	a.Init(func(forward.Event) {})
	// ImportCommand→CreateTunnel 会 saveConfig；不设 cfgPath 时它会落到
	// config.DefaultConfigPath()，即用户真实的 ~/.config/sshore/sshore.toml。
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	ts, err := a.ImportCommand("ssh -N -L 5432:127.0.0.1:5432 prod-db")
	if err != nil {
		t.Fatalf("import err: %v", err)
	}
	if len(ts) != 1 {
		t.Fatalf("want 1 tunnel got %d", len(ts))
	}
	got, ok := a.findTunnel(ts[0].ID)
	if !ok || got.Mode != "local" || got.ListenPort != 5432 {
		t.Fatalf("tunnel not stored: %+v", got)
	}
}

func TestSaveConfigPersistsTunnels(t *testing.T) {
	a := NewApp()
	a.Init(func(forward.Event) {})
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	if err := a.CreateTunnel(config.Tunnel{ID: "abc", Host: "prod-db", Mode: "local", ListenBind: "127.0.0.1", ListenPort: 5432, TargetHost: "127.0.0.1", TargetPort: 5432}); err != nil {
		t.Fatalf("create: %v", err)
	}
	if err := a.saveConfig(); err != nil {
		t.Fatalf("save: %v", err)
	}
	if _, err := os.Stat(a.cfgPath); err != nil {
		t.Fatalf("config file should exist: %v", err)
	}
	got, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(got.Tunnels) != 1 || got.Tunnels[0].ID != "abc" {
		t.Fatalf("tunnel not persisted: %+v", got.Tunnels)
	}
}

// H2/H5: 配置文件存在但解析失败时，loadOrBackupConfig 必须原样备份原文件，
// 并返回只读降级状态（readOnly=true + 备份路径/成功标记 + 错误）；原文件保持不动。
func TestLoadOrBackupConfigCorruptBacksUp(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sshore.toml")
	garbage := []byte("this is [[ not valid toml = =")
	if err := os.WriteFile(path, garbage, 0600); err != nil {
		t.Fatal(err)
	}
	a := NewApp()
	cfg, res := a.loadOrBackupConfig(path)
	if res.Err == nil {
		t.Fatal("expected error for corrupt config")
	}
	if !res.ReadOnly {
		t.Fatal("解析失败必须进入只读降级")
	}
	if !res.BackupOK || res.BackupPath == "" {
		t.Fatalf("备份应成功并带回路径: %+v", res)
	}
	if cfg == nil {
		t.Fatal("must still return a usable config")
	}
	if len(cfg.Tunnels) != 0 {
		t.Fatalf("expected empty tunnels, got %+v", cfg.Tunnels)
	}
	// 原文件必须保持不动
	if data, rerr := os.ReadFile(path); rerr != nil || !bytes.Equal(data, garbage) {
		t.Fatalf("original config file was modified: %v", rerr)
	}
	// 必须存在 <path>.bak-<ts> 且内容与原文件一致
	if !strings.HasPrefix(filepath.Base(res.BackupPath), "sshore.toml.bak-") {
		t.Fatalf("备份文件名不符合 .bak- 约定: %q", res.BackupPath)
	}
	bakData, rerr := os.ReadFile(res.BackupPath)
	if rerr != nil {
		t.Fatalf("读备份失败: %v", rerr)
	}
	if !bytes.Equal(bakData, garbage) {
		t.Fatal("backup content differs from original")
	}
	if runtime.GOOS != "windows" {
		if st, serr := os.Stat(res.BackupPath); serr == nil && st.Mode().Perm()&0077 != 0 {
			t.Fatalf("备份权限必须是 0600 级别（不可组/其他可读写），got %o", st.Mode().Perm())
		}
	}
}

// H2/H5: 文件不存在不算解析失败：返回默认配置、非只读、无错误、不产生备份。
func TestLoadOrBackupConfigMissingNoBackup(t *testing.T) {
	dir := t.TempDir()
	a := NewApp()
	cfg, res := a.loadOrBackupConfig(filepath.Join(dir, "nope.toml"))
	if res.Err != nil {
		t.Fatalf("missing file should not error: %v", res.Err)
	}
	if res.ReadOnly {
		t.Fatal("配置缺失不得进入只读降级（原行为保持可写）")
	}
	if cfg == nil || len(cfg.Tunnels) != 0 {
		t.Fatalf("expected default empty config, got %+v", cfg)
	}
	entries, rerr := os.ReadDir(dir)
	if rerr != nil {
		t.Fatal(rerr)
	}
	for _, e := range entries {
		if strings.Contains(e.Name(), ".bak-") {
			t.Fatalf("unexpected backup file %q", e.Name())
		}
	}
}

// H2: startup 发现的加载错误在 Init 注入 emit 后以 error 事件发出（用户可见）。
func TestInitEmitsConfigLoadError(t *testing.T) {
	a := NewApp()
	a.cfgLoadErr = errors.New("配置文件损坏，已备份到 /tmp/x.bak-1")
	var got []forward.Event
	a.Init(func(e forward.Event) { got = append(got, e) })
	if len(got) != 1 {
		t.Fatalf("want exactly 1 event, got %d: %+v", len(got), got)
	}
	if got[0].Level != "error" || got[0].SourceType != "system" || got[0].SourceID != "app" {
		t.Fatalf("unexpected event: %+v", got[0])
	}
	if !strings.Contains(got[0].Message, "已备份") {
		t.Fatalf("event message should mention backup: %+v", got[0])
	}
	// 无加载错误时不得发事件
	a2 := NewApp()
	a2.Init(func(forward.Event) { t.Fatal("unexpected event without load error") })
}

// M7: ListHostsDetailed 端到端——HOME 重定向让 FindSSHConfigPath 命中隔离配置，
// PATH 前置 shim 让默认 exec 包装（真实 ssh 二进制）也解析同一份隔离配置
// （OpenSSH 从 passwd 而非 $HOME 解析 ~/.ssh/config，故需 -F 注入）。
// 配置块未设 User 时库解析为空——User 非空即可证明 ssh -G 权威富化真实生效。
func TestListHostsDetailedEnrichesViaSSH_G(t *testing.T) {
	realSSH, err := exec.LookPath("ssh")
	if err != nil {
		t.Skip("ssh binary not available")
	}
	if runtime.GOOS == "windows" {
		t.Skip("该用例依赖 POSIX shell shim 与 HOME 重定向；Windows 的 FindSSHConfigPath 走 USERPROFILE，shim 也无法执行")
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfgPath := filepath.Join(home, ".ssh", "config")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("Host prod-db\n  HostName 10.9.9.9\n  Port 2222\n"), 0600); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(home, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	shim := fmt.Sprintf("#!/bin/sh\nexec %s -F %q \"$@\"\n", realSSH, cfgPath)
	if err := os.WriteFile(filepath.Join(bin, "ssh"), []byte(shim), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	a := NewApp()
	a.Init(func(forward.Event) {})
	hosts := a.ListHostsDetailed()
	var prod *config.Host
	for i := range hosts {
		if hosts[i].Alias == "prod-db" {
			prod = &hosts[i]
		}
	}
	if prod == nil {
		t.Fatalf("prod-db missing from %d hosts: %+v", len(hosts), hosts)
	}
	if prod.HostName != "10.9.9.9" || prod.Port != 2222 {
		t.Fatalf("host fields wrong: %+v", prod)
	}
	if prod.User == "" {
		t.Fatal("user should be enriched by ssh -G (library has none)")
	}
}

// M9: DeleteLocal 纵深防御——拒绝删除用户 home 目录本身，
// 避免 JS 侧传入的危险路径直接落到 os.RemoveAll。
// HOME 重定向到隔离临时目录，防止未加防护的实现误删真实 home。
// "/" 与 Windows 盘符根的拒绝在 TestCheckDeletablePath 中单元级覆盖
// （未加防护的实现会对真实 "/" 发起全文件系统遍历，不可在行为测试中直接执行）。
func TestDeleteLocalRejectsHomeDir(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		// Windows 的 os.UserHomeDir 读 USERPROFILE，只改 HOME 不生效。
		t.Setenv("USERPROFILE", home)
	}
	a := NewApp()
	a.Init(func(forward.Event) {})

	err := a.DeleteLocal(home)
	if err == nil {
		t.Fatal("deleting the home dir itself should be rejected")
	}
	if !strings.Contains(err.Error(), "拒绝删除") {
		t.Fatalf("rejection of home should carry a clear message: %v", err)
	}
	if _, err := os.Stat(home); err != nil {
		t.Fatalf("home dir must survive: %v", err)
	}
}

// M9: 路径校验单元的拒绝/放行边界（"/"、Windows 盘符根、home 本身拒绝；
// home 子路径与盘符下普通路径放行，保持"仅精确匹配"的最小防护）。
func TestCheckDeletablePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	}

	// 文件系统根按平台取：Windows 是 "\\"，Unix 是 "/"。
	for _, p := range []string{string(filepath.Separator), "C:\\", "C:/", "c:\\"} {
		err := checkDeletablePath(p)
		if err == nil {
			t.Fatalf("%q should be rejected", p)
		}
		if !strings.Contains(err.Error(), "拒绝删除") {
			t.Fatalf("%q rejection should carry a clear message: %v", p, err)
		}
	}
	if err := checkDeletablePath(home); err == nil {
		t.Fatal("home dir itself should be rejected")
	}
	for _, p := range []string{`C:\Users\foo`, home + string(filepath.Separator) + "sub", t.TempDir()} {
		if err := checkDeletablePath(p); err != nil {
			t.Fatalf("%q should be allowed: %v", p, err)
		}
	}
}

func TestDeleteLocalRemovesNormalTempDir(t *testing.T) {
	a := NewApp()
	a.Init(func(forward.Event) {})
	dir := filepath.Join(t.TempDir(), "sub")
	if err := os.MkdirAll(filepath.Join(dir, "inner"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "inner", "f.txt"), []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteLocal(dir); err != nil {
		t.Fatalf("deleting a normal dir should succeed: %v", err)
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Fatalf("dir should be removed, stat err=%v", err)
	}
}

func TestUpdateTunnelReplacesById(t *testing.T) {
	a := NewApp()
	a.Init(func(forward.Event) {})
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	if err := a.CreateTunnel(config.Tunnel{ID: "abc", Host: "prod-db", Mode: "local", ListenBind: "127.0.0.1", ListenPort: 5432, TargetHost: "127.0.0.1", TargetPort: 5432}); err != nil {
		t.Fatal(err)
	}
	upd := config.Tunnel{ID: "abc", Host: "prod-db", Mode: "local", ListenBind: "127.0.0.1", ListenPort: 9090, TargetHost: "127.0.0.1", TargetPort: 9090}
	if err := a.UpdateTunnel(upd); err != nil {
		t.Fatalf("update: %v", err)
	}
	if len(a.cfg.Tunnels) != 1 {
		t.Fatalf("expected 1 tunnel, got %d", len(a.cfg.Tunnels))
	}
	if a.cfg.Tunnels[0].ListenPort != 9090 {
		t.Fatalf("port not updated: %+v", a.cfg.Tunnels[0])
	}
}

// M7: 远端转发端口冲突必须在创建时拒绝（spec §4.5 对所有 mode 生效，
// 与规则自身的 mode 无关）：错误信息点名冲突规则，且列表保持不变。
func TestCreateTunnelRejectsRemoteConflict(t *testing.T) {
	a := NewApp()
	a.Init(func(forward.Event) {})
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	first := config.Tunnel{ID: "t1", Name: "prod-6000", Host: "prod-db", Mode: "remote",
		ListenBind: "127.0.0.1", ListenPort: 6000, TargetHost: "127.0.0.1", TargetPort: 80}
	if err := a.CreateTunnel(first); err != nil {
		t.Fatalf("first create: %v", err)
	}
	// 同 (host, bind, port)、不同 mode、不同 ID → 必须拒绝
	dup := config.Tunnel{ID: "t2", Name: "dup", Host: "prod-db", Mode: "local",
		ListenBind: "127.0.0.1", ListenPort: 6000, TargetHost: "127.0.0.1", TargetPort: 80}
	err := a.CreateTunnel(dup)
	if err == nil {
		t.Fatal("duplicate (host,bind,port) must be rejected")
	}
	if !strings.Contains(err.Error(), "prod-6000") {
		t.Fatalf("error should name the conflicting rule: %v", err)
	}
	if len(a.cfg.Tunnels) != 1 {
		t.Fatalf("list must be unchanged after rejection, got %d tunnels: %+v", len(a.cfg.Tunnels), a.cfg.Tunnels)
	}
}

// M7: UpdateTunnel 保留自身 (host, bind, port) 必须放行——
// CheckRemoteConflict 会跳过 e.ID==candidate.ID，改名/改目标不应被自己的键拦住。
func TestUpdateTunnelKeepingOwnKeySucceeds(t *testing.T) {
	a := NewApp()
	a.Init(func(forward.Event) {})
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	orig := config.Tunnel{ID: "t1", Name: "old-name", Host: "prod-db", Mode: "remote",
		ListenBind: "127.0.0.1", ListenPort: 6000, TargetHost: "127.0.0.1", TargetPort: 80}
	if err := a.CreateTunnel(orig); err != nil {
		t.Fatalf("create: %v", err)
	}
	upd := orig
	upd.Name = "new-name"
	upd.TargetPort = 8080
	if err := a.UpdateTunnel(upd); err != nil {
		t.Fatalf("update keeping own key must succeed: %v", err)
	}
	if len(a.cfg.Tunnels) != 1 || a.cfg.Tunnels[0].Name != "new-name" || a.cfg.Tunnels[0].TargetPort != 8080 {
		t.Fatalf("update not applied: %+v", a.cfg.Tunnels)
	}
}

// M7: 相同 (bind, port) 但不同 host 不冲突，必须允许创建。
func TestCreateTunnelSamePortDifferentHostAllowed(t *testing.T) {
	a := NewApp()
	a.Init(func(forward.Event) {})
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	for _, host := range []string{"prod-db", "staging"} {
		tl := config.Tunnel{ID: host, Name: host, Host: host, Mode: "local",
			ListenBind: "127.0.0.1", ListenPort: 6000, TargetHost: "127.0.0.1", TargetPort: 80}
		if err := a.CreateTunnel(tl); err != nil {
			t.Fatalf("same port on different host %q must be allowed: %v", host, err)
		}
	}
	if len(a.cfg.Tunnels) != 2 {
		t.Fatalf("want 2 tunnels, got %d", len(a.cfg.Tunnels))
	}
}

// startup 必须把旧 recent_sftp 迁移成新字段并显式落盘（裁决：读函数不写盘），
// 且迁移后旧字段不得再被写回。用 TestMain 锚定的临时配置目录，不碰真实 ~/.config。
func TestStartupMigratesLegacyRecentsToDisk(t *testing.T) {
	p, err := config.DefaultConfigPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := config.SaveConfig(p, &config.AppConfig{
		RecentSFTP: []config.RecentSFTP{{Host: "prod", RemoteDir: "/x", LocalDir: "/y", TS: "t"}},
	}); err != nil {
		t.Fatal(err)
	}
	a := NewApp()
	a.startup(context.Background())
	back, err := config.LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if !back.LegacyMigrated || len(back.RemoteRecent) != 1 || len(back.LocalRecent) != 1 {
		t.Fatalf("startup 未迁移: %+v", back)
	}
	if len(back.RecentSFTP) != 0 {
		t.Fatalf("旧字段不得被写回: %+v", back.RecentSFTP)
	}
}

// P2: SftpGet 成功后把 (host, dir(remote)) 记入 RemoteRecent、dir(local) 记入
// LocalRecent，且持久化落盘；旧 recent_sftp 不再被写入（spec §10.2）。
func TestSftpGetRecordsRecent(t *testing.T) {
	a := appWithFakeSFTP(t, "")
	if err := a.SftpGet("t-recent-get", "prod-db", "alice", "/var/log/app.log", "/tmp/dl/app.log", false, ""); err != nil {
		t.Fatalf("get: %v", err)
	}
	cfg, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.RecentSFTP) != 0 {
		t.Fatalf("旧字段不得再被写回: %+v", cfg.RecentSFTP)
	}
	if len(cfg.RemoteRecent) != 1 {
		t.Fatalf("want 1 remote recent, got %d: %+v", len(cfg.RemoteRecent), cfg.RemoteRecent)
	}
	e := cfg.RemoteRecent[0]
	if wantR := path.Dir("/var/log/app.log"); e.Host != "prod-db" || e.Path != wantR {
		t.Fatalf("wrong remote entry: %+v", e)
	}
	if _, perr := time.Parse(time.RFC3339, e.TS); perr != nil || e.TS == "" {
		t.Fatalf("TS must be RFC3339, got %q", e.TS)
	}
	if len(cfg.LocalRecent) != 1 {
		t.Fatalf("want 1 local recent, got %d: %+v", len(cfg.LocalRecent), cfg.LocalRecent)
	}
	if wantL := filepath.Dir("/tmp/dl/app.log"); cfg.LocalRecent[0].Path != wantL {
		t.Fatalf("wrong local entry: %+v", cfg.LocalRecent[0])
	}
}

// P2: SftpPut 成功后同样写双侧新字段（remote/local 目录与 Get 对称）。
func TestSftpPutRecordsRecent(t *testing.T) {
	a := appWithFakeSFTP(t, "")
	if err := a.SftpPut("t-recent-put", "prod-db", "alice", "/tmp/dl/app.log", "/var/log/app.log", false, ""); err != nil {
		t.Fatalf("put: %v", err)
	}
	cfg, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.RecentSFTP) != 0 {
		t.Fatalf("旧字段不得再被写回: %+v", cfg.RecentSFTP)
	}
	if len(cfg.RemoteRecent) != 1 {
		t.Fatalf("want 1 remote recent, got %d: %+v", len(cfg.RemoteRecent), cfg.RemoteRecent)
	}
	if wantR := path.Dir("/var/log/app.log"); cfg.RemoteRecent[0].Host != "prod-db" || cfg.RemoteRecent[0].Path != wantR {
		t.Fatalf("wrong remote entry: %+v", cfg.RemoteRecent[0])
	}
	if len(cfg.LocalRecent) != 1 || cfg.LocalRecent[0].Path != filepath.Dir("/tmp/dl/app.log") {
		t.Fatalf("wrong local recents: %+v", cfg.LocalRecent)
	}
}

// P2: SftpHome 成功后只记远端 (host, home)，local 侧为空 ⇒ LocalRecent 不落条目。
func TestSftpHomeRecordsRecent(t *testing.T) {
	a := appWithFakeSFTP(t, "sftp> pwd\nRemote working directory: /home/alice\n")
	home, err := a.SftpHome("prod-db")
	if err != nil {
		t.Fatalf("home: %v", err)
	}
	if home != "/home/alice" {
		t.Fatalf("wrong home %q", home)
	}
	cfg, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.RecentSFTP) != 0 {
		t.Fatalf("旧字段不得再被写回: %+v", cfg.RecentSFTP)
	}
	if len(cfg.RemoteRecent) != 1 {
		t.Fatalf("want 1 remote recent, got %d: %+v", len(cfg.RemoteRecent), cfg.RemoteRecent)
	}
	if e := cfg.RemoteRecent[0]; e.Host != "prod-db" || e.Path != "/home/alice" {
		t.Fatalf("wrong remote entry: %+v", e)
	}
	if len(cfg.LocalRecent) != 0 {
		t.Fatalf("无本地目录时不得写 LocalRecent: %+v", cfg.LocalRecent)
	}
}

// P2: 重复记录同一 (host, path) 时旧条目被移除、新条目置顶；本地侧同理按 path 去重。
func TestRecordRecentSFTPDedupMovesToFront(t *testing.T) {
	a := appWithFakeSFTP(t, "")
	if err := a.SftpGet("t-h1", "h1", "", "/a/x", "/l1/x", false, ""); err != nil {
		t.Fatal(err)
	}
	if err := a.SftpGet("t-h2", "h2", "", "/b/y", "/l2/y", false, ""); err != nil {
		t.Fatal(err)
	}
	if err := a.SftpGet("t-h1", "h1", "", "/a/x", "/l1/x", false, ""); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.RemoteRecent) != 2 {
		t.Fatalf("want 2 remote recents (dedup), got %d: %+v", len(cfg.RemoteRecent), cfg.RemoteRecent)
	}
	if cfg.RemoteRecent[0].Host != "h1" || cfg.RemoteRecent[1].Host != "h2" {
		t.Fatalf("re-recorded entry must move to front: %+v", cfg.RemoteRecent)
	}
	if len(cfg.LocalRecent) != 2 {
		t.Fatalf("want 2 local recents (dedup), got %d: %+v", len(cfg.LocalRecent), cfg.LocalRecent)
	}
	// 本地路径的 dir 由 filepath.Dir 推导（Linux = /l1、Windows = \l1）⇒ 期望值同源推导
	if wantL1, wantL2 := filepath.Dir("/l1/x"), filepath.Dir("/l2/y"); cfg.LocalRecent[0].Path != wantL1 || cfg.LocalRecent[1].Path != wantL2 {
		t.Fatalf("local recents must dedupe and move to front: %+v", cfg.LocalRecent)
	}
}

// 回归护栏（Windows 上才有分辨力）：远端是 POSIX 语义，远端最近位置里**绝不能出现反斜杠**。
// 旧实现用 filepath.Dir，Windows 上 filepath.Dir("/a/b/c.txt") == "\a\b" ⇒ 本用例会在
// CI 的 go-windows job 上变红；Linux 上 path.Dir 与 filepath.Dir 对 POSIX 输入等价，
// 所以这条在 Linux 是"恒真"的护栏，真正的判别力在 Windows。
func TestRemoteRecentNeverContainsBackslash(t *testing.T) {
	a := appWithFakeSFTP(t, "")
	if err := a.SftpGet("t-prod", "prod", "", "/a/b/c.txt", "/l/c.txt", false, ""); err != nil {
		t.Fatal(err)
	}
	if len(a.cfg.RemoteRecent) != 1 {
		t.Fatalf("want 1 remote recent, got %+v", a.cfg.RemoteRecent)
	}
	if got := a.cfg.RemoteRecent[0].Path; strings.Contains(got, `\`) {
		t.Fatalf("远端路径必须是 POSIX 语义，不得出现反斜杠: %q", got)
	}
	if got := a.cfg.RemoteRecent[0].Path; got != "/a/b" {
		t.Fatalf("远端目录应为 POSIX 的 /a/b，got %q", got)
	}
}

// P2: 最近使用列表上限 20 条，最旧的被挤出；本地侧按 path 去重（25 次同目录只剩 1 条）。
func TestRecordRecentSFTPCapsAtTwenty(t *testing.T) {
	a := appWithFakeSFTP(t, "")
	for i := 0; i < 25; i++ {
		host := "host" + string(rune('a'+i))
		// 远端路径必须是普通路径：M4/BatchBackend 现在会拒绝含 glob 字符（? * [）的路径，
		// 旧写法 i=15 会生成 "/r?" 而被（正确的）通配符守卫拒绝。
		if err := a.SftpGet("t-"+host, host, "", fmt.Sprintf("/r%02d", i), "/local", false, ""); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.RemoteRecent) != 20 {
		t.Fatalf("want cap 20, got %d: %+v", len(cfg.RemoteRecent), cfg.RemoteRecent)
	}
	// 每轮 host 不同 ⇒ (host, "/") 全不相同；最新在前，末尾是被挤剩下的第 6 新（i=5 → hostf）。
	if cfg.RemoteRecent[0].Host != "hosty" || cfg.RemoteRecent[19].Host != "hostf" {
		t.Fatalf("newest-first order broken: %+v", cfg.RemoteRecent)
	}
	// 注意 "/local" 是单段路径 ⇒ filepath.Dir("/local") 在 Linux 是 "/"、在 Windows 是 "\"；
	// 25 次都记同一个值 ⇒ 去重成 1 条（期望值用同一个变换推导，避免平台差异）。
	if wantL := filepath.Dir("/local"); len(cfg.LocalRecent) != 1 || cfg.LocalRecent[0].Path != wantL {
		t.Fatalf("同目录 25 次必须去重成 1 条: %+v", cfg.LocalRecent)
	}
}

// P2/T9：ListRecentSFTP 绑定已随 T9 移除（spec §3 决策 20），原用例中依赖它的
// "空切片而非 nil" 断言一并退场；这里保留原用例最有价值的部分——锁定
// 「旧字段 recent_sftp 不再被写入」且「最近位置落在 RemoteRecent 且最新在前」。
func TestRecordRecentWritesNewFieldsOnly(t *testing.T) {
	a3 := appWithFakeSFTP(t, "")
	for _, host := range []string{"h1", "h2", "h3"} {
		if err := a3.SftpGet("t3-"+host, host, "", "/r/"+host, "/l/"+host, false, ""); err != nil {
			t.Fatal(err)
		}
	}
	// 旧字段不再被写入：落盘后 recent_sftp 必须为空。
	cfg3, err := config.LoadConfig(a3.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg3.RecentSFTP) != 0 {
		t.Fatalf("旧字段不得再被写回: %+v", cfg3.RecentSFTP)
	}
	// 最近位置落在新字段：RemoteRecent 最新在前。
	if len(cfg3.RemoteRecent) != 3 {
		t.Fatalf("want 3 remote recents, got %d: %+v", len(cfg3.RemoteRecent), cfg3.RemoteRecent)
	}
	want := []string{"h3", "h2", "h1"}
	for i, h := range want {
		if cfg3.RemoteRecent[i].Host != h {
			t.Fatalf("index %d: want %s got %+v", i, h, cfg3.RemoteRecent[i])
		}
	}
	// 内存里的旧字段同样应为空（recordRecentSFTP 只写新字段）。
	if len(a3.cfg.RecentSFTP) != 0 {
		t.Fatalf("内存中旧字段也不应被写入: %+v", a3.cfg.RecentSFTP)
	}
}

func TestDeleteTunnelRemovesAndStops(t *testing.T) {
	a := NewApp()
	a.Init(func(forward.Event) {})
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	if err := a.CreateTunnel(config.Tunnel{ID: "abc", Host: "prod-db", Mode: "local", ListenBind: "127.0.0.1", ListenPort: 5432, TargetHost: "127.0.0.1", TargetPort: 5432}); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteTunnel("abc"); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if len(a.cfg.Tunnels) != 0 {
		t.Fatalf("expected 0 tunnels, got %+v", a.cfg.Tunnels)
	}
	if _, ok := a.findTunnel("abc"); ok {
		t.Fatal("tunnel should be removed")
	}
}

// 自动重连配套：TunnelStates 暴露各隧道运行态（id → state 字符串），
// 前端据此渲染四态圆点。用非法 host 路径制造一条 error 态条目（不产生真实 ssh 进程）。
func TestTunnelStates(t *testing.T) {
	a := NewApp()
	a.Init(func(forward.Event) {})
	if err := a.forward.Start(config.Tunnel{ID: "s1", Host: "-bad", Mode: "local", ListenBind: "127.0.0.1", ListenPort: 1}); err == nil {
		t.Fatal("invalid host must fail")
	}
	got := a.TunnelStates()
	if got["s1"] != "error" {
		t.Fatalf(`states["s1"]=%q want "error"`, got["s1"])
	}
}

// 空目标主机必须被创建/编辑拒绝——历史坏规则(
// `-L 127.0.0.1:23080::3080` → ssh 解析空主机失败 → 连接即 RST)由此防止复现。
func TestCreateTunnelRejectsEmptyTargetHost(t *testing.T) {
	a := NewApp()
	a.Init(func(forward.Event) {})
	err := a.CreateTunnel(config.Tunnel{ID: "x", Name: "DSH", Host: "ai", Mode: "local",
		ListenBind: "127.0.0.1", ListenPort: 23080, TargetPort: 3080})
	if err == nil {
		t.Fatal("empty target host must be rejected on create")
	}
	if !strings.Contains(err.Error(), "target host") {
		t.Fatalf("error should mention target host: %v", err)
	}
	if len(a.cfg.Tunnels) != 0 {
		t.Fatalf("rejected tunnel must not be stored: %+v", a.cfg.Tunnels)
	}
}

func TestUpdateTunnelRejectsEmptyTargetHost(t *testing.T) {
	a := NewApp()
	a.Init(func(forward.Event) {})
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	ok := config.Tunnel{ID: "abc", Host: "prod-db", Mode: "local",
		ListenBind: "127.0.0.1", ListenPort: 5432, TargetHost: "127.0.0.1", TargetPort: 5432}
	if err := a.CreateTunnel(ok); err != nil {
		t.Fatalf("create: %v", err)
	}
	bad := ok
	bad.TargetHost = ""
	if err := a.UpdateTunnel(bad); err == nil {
		t.Fatal("empty target host must be rejected on update")
	}
	if got := a.cfg.Tunnels[0].TargetHost; got != "127.0.0.1" {
		t.Fatalf("rejected update must not mutate stored rule, got %q", got)
	}
}

// 绑定契约：空切片而非 nil；创建时校验会拒绝坏规则。
func TestSyncRuleBindingsContract(t *testing.T) {
	a := newTestApp(t)
	if got := a.ListSyncRules(); got == nil {
		t.Fatal("ListSyncRules 必须返回空切片而不是 nil")
	}
	if got := a.SyncRuleConflicts("nope"); got == nil {
		t.Fatal("SyncRuleConflicts 必须返回空切片而不是 nil")
	}
	if got := a.SyncRuleStates(); got == nil {
		t.Fatal("SyncRuleStates 必须返回空 map 而不是 nil")
	}
	if _, err := a.CreateSyncRule(config.SyncRule{Host: "-bad", Kind: "dir", RemotePath: "/r", LocalPath: "/l"}); err == nil {
		t.Fatal("坏规则必须被拒绝")
	}
}

// 精确重复的规则必须被拒绝（对齐 CheckRemoteConflict 的做法）。
func TestCreateSyncRuleRejectsExactDuplicate(t *testing.T) {
	a := newTestApp(t)
	r := config.SyncRule{Host: "prod-01", Kind: "dir", RemotePath: "/r", LocalPath: "/l", PollIntervalS: 5}
	created, err := a.CreateSyncRule(r)
	if err != nil {
		t.Fatalf("first create: %v", err)
	}
	if created.ID == "" {
		t.Fatal("创建时必须生成 ID")
	}
	if _, err := a.CreateSyncRule(r); err == nil {
		t.Fatal("同 host/remote/local/kind 的重复规则必须被拒绝")
	}
}

// newTestApp 构造隔离的 App：配置与状态都落在临时目录。
func newTestApp(t *testing.T) *App {
	t.Helper()
	a := &App{cfg: config.DefaultAppConfig(), cfgPath: filepath.Join(t.TempDir(), "sshore.toml")}
	a.sync = sync.NewCtrl(sync.Deps{StateDir: t.TempDir()})
	return a
}

// StopSyncRule 必须幂等：对 Enabled=true 但引擎未运行的规则调用后应返回 nil，
// 并把持久化的 Enabled 置回 false。否则该规则无法关闭、下次启动仍会被自动拉起。
func TestStopSyncRuleClearsEnabledWhenEngineNotRunning(t *testing.T) {
	a := newTestApp(t)
	a.cfg.Syncs = []config.SyncRule{{
		ID: "rule-x", Host: "prod-01", Kind: "dir",
		RemotePath: "/r", LocalPath: "/l", PollIntervalS: 5, Enabled: true,
	}}
	if err := a.StopSyncRule("rule-x"); err != nil {
		t.Fatalf("未运行的规则 StopSyncRule 必须返回 nil，得到 %v", err)
	}
	got, ok := a.findSyncRule("rule-x")
	if !ok {
		t.Fatal("StopSyncRule 不应删除规则")
	}
	if got.Enabled {
		t.Fatal("StopSyncRule 后持久化的 Enabled 必须为 false")
	}
	if a.cfg.Syncs[0].Enabled {
		t.Fatal("StopSyncRule 后 a.cfg.Syncs 的 Enabled 必须为 false")
	}
}

// I3（配套）：localStateOf 只允许把 fs.ErrNotExist 当成"本地不存在"；
// 其它 stat 错误（此例为自指符号链接的 ELOOP）必须上抛，绝不能静默返回 Exists=false。
func TestLocalStateOfSurfacesNonNotExistError(t *testing.T) {
	dir := t.TempDir()
	link := filepath.Join(dir, "loop.txt")
	if err := os.Symlink("loop.txt", link); err != nil {
		t.Skipf("无法创建符号链接（环境不支持）: %v", err)
	}
	cfg := &config.AppConfig{Syncs: []config.SyncRule{{
		ID: "r", Host: "h", Kind: "dir", RemotePath: "/r", LocalPath: dir,
	}}}
	if _, err := localStateOf(cfg, "r", "loop.txt"); err == nil {
		t.Fatal("非 NotExist 的 stat 错误必须上抛，不能当成『本地不存在』")
	}
	st, err := localStateOf(cfg, "r", "missing.txt")
	if err != nil || st.Exists {
		t.Fatalf("真正不存在应返回 Exists=false 且无错误: st=%+v err=%v", st, err)
	}
}

// 附加项 2：OnShutdown 可能在 Init 之前被调用（Wails 生命周期边界），
// a.cfg / a.sync / a.forward / a.sftp 为 nil 时必须安全返回而不是 panic。
func TestOnShutdownBeforeInitDoesNotPanic(t *testing.T) {
	a := NewApp()
	a.OnShutdown()
}

// RetrySyncRuleFailures 对未运行的规则必须返回错误（绑定契约）。
func TestRetrySyncRuleFailuresRejectsNonRunningRule(t *testing.T) {
	a := newTestApp(t)
	if err := a.RetrySyncRuleFailures("nope"); err == nil {
		t.Fatal("未运行的规则必须返回错误")
	}
}

func TestCopyLocalRejectsSubtree(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "a")
	if err := os.MkdirAll(filepath.Join(src, "inner"), 0o755); err != nil {
		t.Fatal(err)
	}
	a := &App{}
	if err := a.CopyLocal(src, filepath.Join(src, "inner", "copy")); err == nil {
		t.Fatal("expected rejection when dst is inside src")
	}
}

func TestCopyLocalCopiesFile(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "x.txt")
	_ = os.WriteFile(src, []byte("hi"), 0o644)
	a := &App{}
	if err := a.CopyLocal(src, filepath.Join(dir, "y.txt")); err != nil {
		t.Fatalf("CopyLocal: %v", err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "y.txt")); string(b) != "hi" {
		t.Fatalf("copy failed: %q", b)
	}
}

func TestStatPathsReportsTypeAndName(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "a.txt")
	_ = os.WriteFile(file, []byte("12345"), 0o644)
	a := &App{}
	got := a.StatPaths([]string{file, dir, filepath.Join(dir, "nope")})
	if len(got) != 3 {
		t.Fatalf("len = %d", len(got))
	}
	if got[0].Name != "a.txt" || got[0].IsDir || got[0].Size != 5 {
		t.Fatalf("file info = %+v", got[0])
	}
	if !got[1].IsDir {
		t.Fatalf("dir info = %+v", got[1])
	}
	if got[2].Err == "" {
		t.Fatalf("missing path must carry Err: %+v", got[2])
	}
}

// 符号链接必须如实报错：localfs.Copy 对符号链接是静默跳过，若 StatPaths 不置 Err，
// 前端（handleSystemDrop 的 `if (i.err)` 分支）会把它记成「完成」却什么都没复制。
// 这里同时锁定「第二道防线」（localfs.Copy 仍然静默跳过）不被误改。
func TestStatPathsReportsSymlinkAsError(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real.txt")
	if err := os.WriteFile(real, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link.txt")
	if err := os.Symlink(real, link); err != nil {
		t.Skipf("无法创建符号链接（环境不支持）: %v", err)
	}
	a := &App{}
	got := a.StatPaths([]string{link, real})
	if len(got) != 2 {
		t.Fatalf("len = %d", len(got))
	}
	if got[0].Err == "" {
		t.Fatalf("符号链接必须带 Err，否则拖入会被记成「完成」却什么都没复制: %+v", got[0])
	}
	if !strings.Contains(got[0].Err, "符号链接") {
		t.Fatalf("Err 应说明符号链接, got %q", got[0].Err)
	}
	if got[0].IsDir || got[0].Size != 0 {
		t.Fatalf("符号链接不应被当成目录/带大小: %+v", got[0])
	}
	if got[1].Err != "" {
		t.Fatalf("普通文件不应带 Err: %+v", got[1])
	}
}

func TestSearchDepthNormalization(t *testing.T) {
	if got := normDepth(0); got != 5 {
		t.Fatalf("0 must normalize to 5, got %d", got)
	}
	if got := normDepth(-1); got != -1 {
		t.Fatalf("-1 means unlimited, got %d", got)
	}
	if got := normDepth(3); got != 3 {
		t.Fatalf("explicit depth must pass through, got %d", got)
	}
}

func TestAddAndRemoveBookmark(t *testing.T) {
	dir := t.TempDir()
	a := NewApp()
	a.cfgPath = filepath.Join(dir, "sshore.toml")
	a.cfg = config.DefaultAppConfig()
	b := config.Bookmark{Name: "日志", Scope: "remote", Host: "prod", Path: "/var/log"}
	if err := a.AddBookmark(b); err != nil {
		t.Fatalf("AddBookmark: %v", err)
	}
	if got := a.ListLocations().Bookmarks; len(got) != 1 || got[0].Path != "/var/log" {
		t.Fatalf("bookmarks = %+v", got)
	}
	if err := a.RemoveBookmark("remote", "prod", "/var/log"); err != nil {
		t.Fatalf("RemoveBookmark: %v", err)
	}
	if got := a.ListLocations().Bookmarks; len(got) != 0 {
		t.Fatalf("bookmark not removed: %+v", got)
	}
}

// F1：队首已是同一项时必须短路——不刷新 TS、不重复写盘（与前端 store 的短路同构）。
// 用"手工设置的旧 TS"做断言，避免 RFC3339 秒级精度导致假绿。
func TestAddRecentHeadShortCircuit(t *testing.T) {
	a := newTestApp(t)
	a.cfg.LocalRecent = []config.RecentLocal{{Path: "/l", TS: "2000-01-01T00:00:00Z"}}
	a.cfg.RemoteRecent = []config.RecentRemote{{Host: "prod", Path: "/r", TS: "2000-01-01T00:00:00Z"}}

	if err := a.AddLocalRecent("/l"); err != nil {
		t.Fatal(err)
	}
	if err := a.AddRemoteRecent("prod", "/r"); err != nil {
		t.Fatal(err)
	}
	if got := a.cfg.LocalRecent[0].TS; got != "2000-01-01T00:00:00Z" {
		t.Fatalf("本地队首同项必须短路（TS 不应刷新），got %q", got)
	}
	if got := a.cfg.RemoteRecent[0].TS; got != "2000-01-01T00:00:00Z" {
		t.Fatalf("远程队首同项必须短路（TS 不应刷新），got %q", got)
	}
	if len(a.cfg.LocalRecent) != 1 || len(a.cfg.RemoteRecent) != 1 {
		t.Fatalf("短路不得产生重复项: %+v / %+v", a.cfg.LocalRecent, a.cfg.RemoteRecent)
	}

	// 非队首项的重复记录仍要照常去重、置顶并刷新 TS。
	if err := a.AddRemoteRecent("db", "/srv"); err != nil {
		t.Fatal(err)
	}
	if err := a.AddRemoteRecent("prod", "/r"); err != nil {
		t.Fatal(err)
	}
	if len(a.cfg.RemoteRecent) != 2 || a.cfg.RemoteRecent[0].Host != "prod" {
		t.Fatalf("重复记录非队首项必须置顶: %+v", a.cfg.RemoteRecent)
	}
	if a.cfg.RemoteRecent[0].TS == "2000-01-01T00:00:00Z" {
		t.Fatal("非队首项的重复记录应刷新 TS")
	}
}

func TestAddRemoteRecentDedupesAndCaps(t *testing.T) {
	dir := t.TempDir()
	a := NewApp()
	a.cfgPath = filepath.Join(dir, "sshore.toml")
	a.cfg = config.DefaultAppConfig()
	for i := 0; i < 25; i++ {
		if err := a.AddRemoteRecent("prod", "/p"+string(rune('a'+i%26))); err != nil {
			t.Fatal(err)
		}
	}
	got := a.ListLocations().RemoteRecents
	if len(got) > 20 {
		t.Fatalf("must cap at 20, got %d", len(got))
	}
}

// 规格 §6.3.2（审核 BF7 重写的判据）：last path 的写入**不受 recents 队首短路约束**。
// 升级场景 = 老配置没有 last path（或值已过期）+ 队首恰好已是同一项：此时短路只能省掉
// recents 的重排/刷新 TS，**不能**连 last path 一起省掉，否则用户的最后路径永远补不上。
func TestAddRemoteRecentRecordsLastPathEvenWhenRecentHeadMatches(t *testing.T) {
	a := newTestApp(t)
	a.cfg.RemoteRecent = []config.RecentRemote{{Host: "prod", Path: "/r", TS: "2000-01-01T00:00:00Z"}}
	a.cfg.SftpUI.LastRemoteDirs = nil // 老配置：没有 last path

	if err := a.AddRemoteRecent("prod", "/r"); err != nil {
		t.Fatal(err)
	}
	if got := a.cfg.SftpUI.LastRemoteDirs["prod"]; got != "/r" {
		t.Fatalf("队首同值也必须写 last path（§6.3.2），得到 %q", got)
	}
	if got := a.cfg.RemoteRecent[0].TS; got != "2000-01-01T00:00:00Z" {
		t.Fatalf("队首同值必须短路（TS 不得刷新），得到 %q", got)
	}
	if len(a.cfg.RemoteRecent) != 1 {
		t.Fatalf("短路不得产生重复项: %+v", a.cfg.RemoteRecent)
	}
	// last path 变了 ⇒ 必须落盘一次（§6.3.2「其余情况 ⇒ 一次 saveConfig」）。
	onDisk, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatalf("回读配置失败: %v", err)
	}
	if got := onDisk.SftpUI.LastRemoteDirs["prod"]; got != "/r" {
		t.Fatalf("last path 变化后必须落盘，磁盘上得到 %q", got)
	}

	// last path 存在但是旧值 ⇒ 同样必须更新，队首仍然短路。
	a.cfg.SftpUI.LastRemoteDirs = map[string]string{"prod": "/old"}
	if err := a.AddRemoteRecent("prod", "/r"); err != nil {
		t.Fatal(err)
	}
	if got := a.cfg.SftpUI.LastRemoteDirs["prod"]; got != "/r" {
		t.Fatalf("last path 旧值必须被更新为 %q，得到 %q", "/r", got)
	}
	if got := a.cfg.RemoteRecent[0].TS; got != "2000-01-01T00:00:00Z" {
		t.Fatalf("队首同值必须短路（TS 不得刷新），得到 %q", got)
	}
}

// 同构：本地侧的 LastLocalDir 不受 AddLocalRecent 的队首短路约束。
func TestAddLocalRecentRecordsLastPathEvenWhenHeadMatches(t *testing.T) {
	a := newTestApp(t)
	a.cfg.LocalRecent = []config.RecentLocal{{Path: "/l", TS: "2000-01-01T00:00:00Z"}}
	a.cfg.SftpUI.LastLocalDir = "" // 老配置：没有 last path

	if err := a.AddLocalRecent("/l"); err != nil {
		t.Fatal(err)
	}
	if got := a.cfg.SftpUI.LastLocalDir; got != "/l" {
		t.Fatalf("队首同值也必须写 LastLocalDir（§6.3.2），得到 %q", got)
	}
	if got := a.cfg.LocalRecent[0].TS; got != "2000-01-01T00:00:00Z" {
		t.Fatalf("队首同值必须短路（TS 不得刷新），得到 %q", got)
	}
	if len(a.cfg.LocalRecent) != 1 {
		t.Fatalf("短路不得产生重复项: %+v", a.cfg.LocalRecent)
	}
	onDisk, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatalf("回读配置失败: %v", err)
	}
	if got := onDisk.SftpUI.LastLocalDir; got != "/l" {
		t.Fatalf("LastLocalDir 变化后必须落盘，磁盘上得到 %q", got)
	}

	a.cfg.SftpUI.LastLocalDir = "/old"
	if err := a.AddLocalRecent("/l"); err != nil {
		t.Fatal(err)
	}
	if got := a.cfg.SftpUI.LastLocalDir; got != "/l" {
		t.Fatalf("LastLocalDir 旧值必须被更新为 %q，得到 %q", "/l", got)
	}
}

// 空路径 = 无操作（收尾复核 Minor：AddLocalRecent 缺了 AddRemoteRecent 那条 host/path
// 空值守卫，是真实的不对称）。
//
// 修前行为：AddLocalRecent("") 会把 LastLocalDir 清成 ""，并把一条 {Path: ""} 置顶进
// LocalRecent，然后整份配置落盘 —— 即"一次误传的空路径可以静默清掉用户的最后本地目录"。
// 修后行为：与 AddRemoteRecent(host == "" || path == "") 一致，两条入口（公开绑定
// AddLocalRecent 与内部 addLocalRecentLocked）都直接返回 false ⇒ 内存态不动、绝不落盘。
//
// 同时钉住不回归：recordRecentSFTP 的 SftpHome 调用点传 localDir == ""（其守卫在调用点，
// 与本守卫是两层），该路径修后照样不报错、不写空条目。
func TestAddLocalRecentEmptyPathIsNoop(t *testing.T) {
	dir := t.TempDir()
	a := NewApp()
	a.cfgPath = filepath.Join(dir, "sshore.toml") // 绝不碰用户真实配置
	a.cfg = config.DefaultAppConfig()
	a.cfg.SftpUI.LastLocalDir = "/keep"
	a.cfg.LocalRecent = []config.RecentLocal{{Path: "/l", TS: "2000-01-01T00:00:00Z"}}

	if err := a.AddLocalRecent(""); err != nil {
		t.Fatalf("空路径必须是无操作、不得报错: %v", err)
	}
	if got := a.cfg.SftpUI.LastLocalDir; got != "/keep" {
		t.Fatalf("空路径不得改写 LastLocalDir，得到 %q（修前会被清成 \"\"）", got)
	}
	if len(a.cfg.LocalRecent) != 1 || a.cfg.LocalRecent[0].Path != "/l" {
		t.Fatalf("空路径不得往 LocalRecent 追加空条目: %+v", a.cfg.LocalRecent)
	}
	// 不落盘：修前这里已经写出 LastLocalDir="" + 空条目
	if _, err := os.Stat(a.cfgPath); !os.IsNotExist(err) {
		onDisk, lerr := config.LoadConfig(a.cfgPath)
		t.Fatalf("空路径不得落盘，磁盘上却是 LastLocalDir=%q LocalRecent=%+v (stat err=%v, load err=%v)",
			onDisk.SftpUI.LastLocalDir, onDisk.LocalRecent, err, lerr)
	}

	// recordRecentSFTP 自身对空 localDir 的守卫（SftpHome 那条路径）：不得报错、不得写空条目、
	// 不得清 last path。注意：这条在"给 AddLocalRecent 补空路径守卫"**之前也是绿的**（守卫本来就在
	// recordRecentSFTP 内），属不变量校验，不是本轮修复的回归判别。
	a.recordRecentSFTP("home-host", "/home/u", "", false)
	if len(a.cfg.LocalRecent) != 1 || a.cfg.LocalRecent[0].Path != "/l" {
		t.Fatalf("recordRecentSFTP 的空 localDir 不得写空条目: %+v", a.cfg.LocalRecent)
	}
	if got := a.cfg.SftpUI.LastLocalDir; got != "/keep" {
		t.Fatalf("recordRecentSFTP 的空 localDir 不得改写 LastLocalDir，得到 %q", got)
	}
}

// 规格 §6.3.1（审核 BF1 回归，Blocking）：后端内部的 recordRecentSFTP 一律不写 last path。
// SftpHome 每次 connect 都被调用，若它顺带写 last path，单主机用户的最后路径会被静默
// 改写成 home —— 而前端 store 的队首短路会让紧接着的 addRemoteRecent(记忆路径) 不发 IPC，
// 于是本次会话落点仍正确、盘上已是 home，验收看不出来（最坏一类静默损坏）。
func TestRecordRecentSFTPDoesNotTouchLastPath(t *testing.T) {
	a := newTestApp(t)
	// 先经公开绑定建立 last path（绑定层是唯一可写 last path 的入口）。
	if err := a.AddRemoteRecent("prod", "/a"); err != nil {
		t.Fatal(err)
	}
	if err := a.AddLocalRecent("/l"); err != nil {
		t.Fatal(err)
	}
	if a.cfg.SftpUI.LastRemoteDirs["prod"] != "/a" || a.cfg.SftpUI.LastLocalDir != "/l" {
		t.Fatalf("前置条件被破坏：last path 未建立 %#v / %q",
			a.cfg.SftpUI.LastRemoteDirs, a.cfg.SftpUI.LastLocalDir)
	}

	a.recordRecentSFTP("prod", "/b", "/m", false)

	if got := a.cfg.SftpUI.LastRemoteDirs["prod"]; got != "/a" {
		t.Fatalf("内部路径不得改写 LastRemoteDirs（SftpHome 会把它改成 home），得到 %q", got)
	}
	if got := a.cfg.SftpUI.LastLocalDir; got != "/l" {
		t.Fatalf("内部路径不得改写 LastLocalDir，得到 %q", got)
	}
	if len(a.cfg.RemoteRecent) == 0 || a.cfg.RemoteRecent[0].Host != "prod" || a.cfg.RemoteRecent[0].Path != "/b" {
		t.Fatalf("内部路径仍必须更新 RemoteRecent 队首为 {prod /b}: %+v", a.cfg.RemoteRecent)
	}
	if len(a.cfg.LocalRecent) == 0 || a.cfg.LocalRecent[0].Path != "/m" {
		t.Fatalf("内部路径仍必须更新 LocalRecent 队首为 /m: %+v", a.cfg.LocalRecent)
	}
}

// 并发红线（规格 §6.3.4 红线 3 / 用户 2026-10-10 扩大范围）：四个写入点与锁外 TOML
// 编码（saveConfig 的浅拷贝快照）并发时，-race 不得报 DATA RACE。专抓
// `kept := a.cfg.X[:0]`（复用底层数组）与 `append(a.cfg.Bookmarks, b)`（cap 有余量时
// 写进共享底层数组）这两种原地写形状。
func TestConfigWritesAreRaceFreeAgainstSaveConfig(t *testing.T) {
	a := newTestApp(t) // cfgPath 在 t.TempDir()，绝不写用户真实配置
	const n = 50
	var wg stdsync.WaitGroup
	wg.Add(5)
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			if err := a.AddRemoteRecent("prod", fmt.Sprintf("/r%d", i%5)); err != nil {
				t.Errorf("并发 AddRemoteRecent 失败: %v", err) // t.Errorf 可跨 goroutine，Fatal 不可以
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			if err := a.AddLocalRecent(fmt.Sprintf("/l%d", i%5)); err != nil {
				t.Errorf("并发 AddLocalRecent 失败: %v", err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		b := config.Bookmark{Name: "日志", Scope: "remote", Host: "prod", Path: "/var/log"}
		for i := 0; i < n; i++ {
			if err := a.AddBookmark(b); err != nil {
				t.Errorf("并发 AddBookmark 失败: %v", err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			if err := a.RemoveBookmark("remote", "prod", "/var/log"); err != nil {
				t.Errorf("并发 RemoveBookmark 失败: %v", err)
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < n; i++ {
			if err := a.saveConfig(); err != nil {
				t.Errorf("并发 saveConfig 失败: %v", err)
			}
		}
	}()
	wg.Wait()

	got := a.ListLocations()
	seenR := map[string]bool{}
	for _, e := range got.RemoteRecents {
		k := e.Host + "\x00" + e.Path
		if seenR[k] {
			t.Fatalf("RemoteRecent 出现重复项: %q (%+v)", k, got.RemoteRecents)
		}
		seenR[k] = true
	}
	seenL := map[string]bool{}
	for _, e := range got.LocalRecents {
		if seenL[e.Path] {
			t.Fatalf("LocalRecent 出现重复项: %q (%+v)", e.Path, got.LocalRecents)
		}
		seenL[e.Path] = true
	}
}

// nil-map 写入（审核 I1 / 规格 §11.1）：App 由 `&config.AppConfig{}` 构造时
// `SftpUI.LastRemoteDirs` 为 nil，直接 `LastRemoteDirs[host] = path` 会 panic。
// 实现必须在 helper 内 make 新 map，本用例钉死这条路径（含内部 rememberLast=false）。
func TestLastPathWriteOnBareConfigDoesNotPanic(t *testing.T) {
	a := NewApp()
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	a.cfg = &config.AppConfig{} // 裸零值
	if a.cfg.SftpUI.LastRemoteDirs != nil {
		t.Fatal("前置条件被破坏：裸零值的 LastRemoteDirs 必须为 nil")
	}

	if err := a.AddRemoteRecent("prod", "/r"); err != nil {
		t.Fatalf("AddRemoteRecent: %v", err)
	}
	if got := a.cfg.SftpUI.LastRemoteDirs["prod"]; got != "/r" {
		t.Fatalf("nil map 上写 last path 必须由 helper 内 make 构造，得到 %q", got)
	}
	if err := a.AddLocalRecent("/l"); err != nil {
		t.Fatalf("AddLocalRecent: %v", err)
	}
	if got := a.cfg.SftpUI.LastLocalDir; got != "/l" {
		t.Fatalf("LastLocalDir = %q", got)
	}
	// 内部路径（rememberLast=false）也不得 panic。
	a.recordRecentSFTP("prod2", "/r2", "/l2", false)
	if got := a.cfg.SftpUI.LastRemoteDirs["prod2"]; got != "" {
		t.Fatalf("rememberLast=false 不得写 last path，得到 %q", got)
	}
}

// 审核 I2 回归：`rememberLast == false` 的内部调用（模拟传输完成，每个文件一次）绝不
// 额外落盘 —— 若把 last path 的比较放在 rememberLast 门控之外，map 永不更新 ⇒ 每次都判
// changed ⇒ 每个文件一次全量 TOML 编码 + rename（正是 app.go 短路注释要避免的写放大）。
//
// 判据刻意不用 mtime（秒级粒度会假绿），而用**内容指纹 + 灵敏性对照**：先把磁盘写成哨兵
// 配置，内存里放一个磁盘上没有的标记，则「任何一次 saveConfig」都会改变文件内容。
func TestRecordRecentSFTPWithoutRememberLastDoesNotWriteConfig(t *testing.T) {
	a := newTestApp(t)
	if err := config.SaveConfig(a.cfgPath, config.DefaultAppConfig()); err != nil {
		t.Fatalf("写哨兵配置失败: %v", err)
	}
	before, err := os.ReadFile(a.cfgPath)
	if err != nil {
		t.Fatalf("读哨兵配置失败: %v", err)
	}
	// 内存态：队首恰好同值（recents 走短路）、last path 留空（老配置升级形态）、
	// 且带一个磁盘上没有的标记 —— 于是「有没有落盘」可由内容比对确定性地判定。
	a.cfg.RemoteRecent = []config.RecentRemote{{Host: "prod", Path: "/r", TS: "2000-01-01T00:00:00Z"}}
	a.cfg.SftpUI.LastRemoteDirs = nil
	a.cfg.App.UpdateSkippedVersion = "memory-marker"

	a.recordRecentSFTP("prod", "/r", "", false)

	after, err := os.ReadFile(a.cfgPath)
	if err != nil {
		t.Fatalf("回读配置失败: %v", err)
	}
	if !bytes.Equal(before, after) {
		t.Fatalf("rememberLast=false 且队首同值的内部调用不得落盘（写放大回归）")
	}
	if a.cfg.SftpUI.LastRemoteDirs["prod"] != "" {
		t.Fatalf("内部路径不得写 last path，得到 %q", a.cfg.SftpUI.LastRemoteDirs["prod"])
	}

	// 灵敏性对照：同一形态走公开绑定（rememberLast=true）时 last path 必须变 ⇒ 必落盘。
	// 若这一段也认为「没落盘」，说明上面的内容指纹判据本身是假绿。
	if err := a.AddRemoteRecent("prod", "/r"); err != nil {
		t.Fatalf("AddRemoteRecent: %v", err)
	}
	after2, err := os.ReadFile(a.cfgPath)
	if err != nil {
		t.Fatalf("回读配置失败: %v", err)
	}
	if bytes.Equal(before, after2) {
		t.Fatal("对照失败：last path 变化必须落盘，否则本用例的内容指纹判据是假绿")
	}
}

func TestListPresetsReadsPresetsFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "presets.toml")
	if err := config.SavePresets(path, config.PresetsTemplate([]config.Preset{
		{Name: "项目", Scope: "local", Path: "/work/proj"},
		{Name: "生产日志", Scope: "remote", Host: "prod", Path: "/var/log"},
	})); err != nil {
		t.Fatal(err)
	}
	a := NewApp()
	a.presetsPath = path
	p := a.ListPresets()
	// 预设组必须完全等于文件内容：不得混入任何硬编码条目
	if len(p.Local) != 1 || p.Local[0].Name != "项目" {
		t.Fatalf("本地面板预设必须完全等于文件内容：%+v", p.Local)
	}
	if len(p.Remote) != 1 || p.Remote[0].Path != "/var/log" || p.Remote[0].Host != "prod" {
		t.Fatalf("远端条目必须透传 host：%+v", p.Remote)
	}
	if runtime.GOOS == "windows" && len(p.LocalDisks) == 0 {
		t.Fatal("Windows 上磁盘组不得为空")
	}
	if runtime.GOOS != "windows" && len(p.LocalDisks) != 0 {
		t.Fatalf("非 Windows 不应有磁盘组：%+v", p.LocalDisks)
	}
}

func TestListPresetsDegradesOnBadFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "presets.toml")
	bad := "[presets]\nbroken = \n"
	if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	a := NewApp()
	a.presetsPath = path
	p := a.ListPresets() // 坏文件不能让整个面板失败
	if p.Local == nil || p.LocalDisks == nil || p.Remote == nil {
		t.Fatalf("坏文件时三组也必须非 nil：%+v", p)
	}
	if len(p.Local) != 0 || len(p.Remote) != 0 {
		t.Fatalf("坏文件时预设组应退化为空：%+v %+v", p.Local, p.Remote)
	}
	if after, _ := os.ReadFile(path); string(after) != bad {
		t.Fatal("坏文件绝不能被改写或覆盖")
	}
	if p.Err == "" {
		t.Fatal("坏文件必须通过 Presets.Err 上报：只发一次 Init 事件会在前端订阅前丢失（Task 8 真机发现）")
	}
	// 好文件不得带 err
	good := filepath.Join(dir, "ok.toml")
	if err := config.SavePresets(good, config.PresetsTemplate([]config.Preset{{Name: "项目", Scope: "local", Path: "/work"}})); err != nil {
		t.Fatal(err)
	}
	a2 := NewApp()
	a2.presetsPath = good
	if got := a2.ListPresets(); got.Err != "" {
		t.Fatalf("好文件不得带 err：%q", got.Err)
	}
	// presetsPath 为空（路径解析失败）时也不能炸、也不能是 nil
	if got := NewApp().ListPresets(); got.Local == nil || got.LocalDisks == nil || got.Remote == nil {
		t.Fatalf("presetsPath 为空时三组应是非 nil 空切片：%+v", got)
	}
}

func TestStartupSeedsPresetsFileOnce(t *testing.T) {
	pp, err := config.DefaultPresetsPath()
	if err != nil {
		t.Fatal(err)
	}
	// 本用例会把坏 TOML 留在默认预设路径上；不清掉会污染同进程后续用例（评审 Minor）
	t.Cleanup(func() { _ = os.Remove(pp) })
	_ = os.Remove(pp) // 模拟"从 v0.5.0 升级上来"：还没有预设文件
	a := NewApp()
	a.startup(context.Background())
	if a.presetsErr != nil {
		t.Fatalf("首次生成不应报错：%v", a.presetsErr)
	}
	data, err := os.ReadFile(pp)
	if err != nil {
		t.Fatalf("首次启动必须生成 presets.toml：%v", err)
	}
	if !strings.Contains(string(data), "# ") || !strings.Contains(string(data), "[[presets]]") {
		t.Fatalf("生成的模板必须带注释与条目：\n%s", data)
	}
	if ps, err := config.LoadPresets(pp); err != nil || len(ps) == 0 {
		t.Fatalf("生成的模板必须能被自己解析出条目：%v %+v", err, ps)
	}

	// 用户改动之后重启：绝不改写（注释/顺序/新增内容必须永久保留）
	custom := string(data) + "\n# 我加的注释\n"
	if err := os.WriteFile(pp, []byte(custom), 0o600); err != nil {
		t.Fatal(err)
	}
	a2 := NewApp()
	a2.startup(context.Background())
	if after, _ := os.ReadFile(pp); string(after) != custom {
		t.Fatal("已存在的预设文件绝不能被启动流程改写")
	}

	// 保留文件但删光条目：重启不得复活默认项
	empty := "# 我只要磁盘组\n"
	if err := os.WriteFile(pp, []byte(empty), 0o600); err != nil {
		t.Fatal(err)
	}
	a3 := NewApp()
	a3.startup(context.Background())
	if got := a3.ListPresets(); len(got.Local) != 0 {
		t.Fatalf("用户清空条目后不得复活默认预设：%+v", got.Local)
	}

	// 坏文件：不覆盖，并把错误如实记到 presetsErr（Init 时补发事件，用户才看得到）
	bad := "[presets]\nbroken = \n"
	if err := os.WriteFile(pp, []byte(bad), 0o600); err != nil {
		t.Fatal(err)
	}
	a4 := NewApp()
	a4.startup(context.Background())
	if a4.presetsErr == nil {
		t.Fatal("坏文件必须在 startup 阶段被记录（否则用户看不到任何提示）")
	}
	if after, _ := os.ReadFile(pp); string(after) != bad {
		t.Fatal("坏文件不得被覆盖")
	}
}

// 回归（2026-09-20 真机定位）：startup 绝不能被本地 .part 陈旧清理挡住。
//
// 该清理会递归扫描 cfg.LocalRecent 里的每个历史目录，列表可能含盘根（C:\ / D:\）与
// 失效网络盘（Z:\）；win10 真机实测这一步 13.9s。它一旦同步执行，main.go 里紧随
// startup() 的 app.Init()（建立 a.sftp 等控制器）就被拖到十几秒后，而这段时间窗口已经
// 渲染、按钮可点、a.sftp 仍是 nil —— 绑定调用 nil 解引用 panic，又被 Wails dispatcher
// 的 recover 静默吞掉，用户看到的就是「点连接毫无反应、不报错、状态不变」。
func TestStartupDoesNotBlockOnStalePartCleanup(t *testing.T) {
	old := cleanupStaleLocalPartsAt
	t.Cleanup(func() { cleanupStaleLocalPartsAt = old })

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	cleanupStaleLocalPartsAt = func([]string) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release // 模拟「扫描一个盘根/失效网络盘要十几秒」
	}

	a := NewApp()
	done := make(chan struct{})
	go func() {
		a.startup(context.Background())
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("startup 被本地 .part 清理阻塞：必须后台执行（否则 Init/a.sftp 被拖后，SFTP 绑定静默失败）")
	}
	// 清理确实被调度进了后台（不是被整段删掉）
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("陈旧 .part 清理没有被调度到后台")
	}
}

// 回归：控制器尚未装配（main.go 的 app.Init 还没跑）时，SFTP 绑定必须返回明确错误，
// 绝不能 nil 解引用 panic —— Wails dispatcher 会 recover 掉 panic 且前端拿不到任何反馈，
// 表现就是「点了没反应」（见 TestStartupDoesNotBlockOnStalePartCleanup 的成因说明）。
func TestSftpBindingsFailFastBeforeInit(t *testing.T) {
	a := NewApp() // 故意不调用 startup/Init：a.sftp 保持 nil

	if err := a.SftpConnect("prod"); err == nil {
		t.Fatal("未就绪时 SftpConnect 必须返回明确错误，而不是 panic/静默")
	}
	if err := a.SftpDisconnect("prod"); err == nil {
		t.Fatal("未就绪时 SftpDisconnect 必须返回明确错误")
	}
	if _, err := a.SftpList("prod", "", "/"); err == nil {
		t.Fatal("未就绪时 SftpList 必须返回明确错误")
	}
	if _, err := a.SftpHome("prod"); err == nil {
		t.Fatal("未就绪时 SftpHome 必须返回明确错误")
	}
	if err := a.SftpRemove("prod", "", "/x"); err == nil {
		t.Fatal("未就绪时 SftpRemove 必须返回明确错误")
	}
	if err := a.SftpGet("t1", "prod", "", "/r", "/l", false, ""); err == nil {
		t.Fatal("未就绪时 SftpGet 必须返回明确错误")
	}
	if _, err := a.SftpSearch(RemoteSearchRequest{ID: "s1", Host: "prod", Root: "/", Pattern: "x"}); err == nil {
		t.Fatal("未就绪时 SftpSearch 必须返回明确错误")
	}
	// 布尔型绑定：未就绪只能答 false（绝不能 panic）
	if a.SftpConnected("prod") {
		t.Fatal("未就绪时 SftpConnected 必须为 false")
	}
	if a.SftpTransferCancel("t1") {
		t.Fatal("未就绪时 SftpTransferCancel 必须为 false")
	}
	if a.sftpAtomic() {
		t.Fatal("未就绪时不得声明原子提交能力")
	}

	// T3（规格 §6.3.4 红线 1 的 BF13）：cfg 尚未加载时 GetSftpUI/SaveSftpUI 同样
	// 不得 panic。顺序是硬约束 —— **先 Get 后 Save**：SaveSftpUI 写锁内的 nil 守卫会
	// 把 a.cfg 造出来，一旦先 Save，下面的 nil-cfg 分支就永不被执行（审核 I6）。
	if a.cfg != nil {
		t.Fatal("前置条件被破坏：此刻 a.cfg 必须仍为 nil，否则本用例的 nil-cfg 分支是假绿")
	}
	zero := a.GetSftpUI()
	if zero.SortLocalKey != "name" || zero.SortLocalDir != 1 {
		t.Fatalf("未加载配置时 GetSftpUI 必须返回归一化零值（本地排序 name/1），得到 %q/%d",
			zero.SortLocalKey, zero.SortLocalDir)
	}
	if zero.SortRemoteKey != "name" || zero.SortRemoteDir != 1 {
		t.Fatalf("未加载配置时 GetSftpUI 必须返回归一化零值（远端排序 name/1），得到 %q/%d",
			zero.SortRemoteKey, zero.SortRemoteDir)
	}
	if zero.LastRemoteDirs == nil {
		t.Fatal("未加载配置时 GetSftpUI 的 LastRemoteDirs 必须非 nil（前端不能拿到 null）")
	}
	// SaveSftpUI：要么成功、要么返回明确错误，但绝不能 panic（panic 会被 Wails
	// dispatcher 静默 recover，前端只看到「点了没反应」）。锁内 nil 守卫必须
	// 把 a.cfg 造出来，所以调用后 a.cfg 不允许仍为 nil。
	//
	// 落盘路径必须先指到临时目录：本 App 由 NewApp() 构造、cfgPath 为空，否则
	// saveConfig() 会落到 config.DefaultConfigPath()。TestMain 只锚 APPDATA/
	// XDG_CONFIG_HOME（其注释自认 darwin 未覆盖）⇒ 在 macOS 上会原子覆盖用户的
	// 真实 ~/Library/Application Support/sshore/sshore.toml（T3 复核 Important）。
	// 这不影响上面的 nil-cfg 覆盖：cfgPath 与 a.cfg 是两回事。
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	terr := a.SaveSftpUI(config.SftpUIState{
		LastLocalDir:   "/tmp/last",
		LastRemoteDirs: map[string]string{"prod": "/srv"},
		SortLocalKey:   "size", SortLocalDir: -1,
		SortRemoteKey: "modTime", SortRemoteDir: -1,
	})
	if a.cfg == nil {
		t.Fatal("SaveSftpUI 的锁内 nil 守卫必须建立 a.cfg（否则下一行就是空指针）")
	}
	if terr != nil {
		t.Logf("未 Init 时 SaveSftpUI 返回明确错误（可接受，不得 panic）: %v", terr)
	}
	if a.cfg.SftpUI.LastLocalDir != "/tmp/last" || a.cfg.SftpUI.SortLocalDir != -1 {
		t.Fatalf("SaveSftpUI 必须完成整结构赋值，得到 %#v", a.cfg.SftpUI)
	}
}

// --- Task 3: SFTP 视图状态（[sftp_ui]）读写绑定 ---

// 六个键必须逐字命中 config.SftpUIState 的 json tag：SaveSftpUI 由 Wails 按
// json tag 精确解码，前端写成 lastLocalDir 这类 camelCase 会被**静默忽略**
// ⇒ 字段被清零（规格 §6.3.3 红线）。此用例把键名钉死，改名即红。
func TestSftpUIStateJSONKeysAreVerbatim(t *testing.T) {
	raw, err := json.Marshal(config.SftpUIState{LastRemoteDirs: map[string]string{"prod-01": "/srv"}})
	if err != nil {
		t.Fatalf("json.Marshal(SftpUIState) 失败: %v", err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("反解 SftpUIState 的 JSON 失败: %v", err)
	}
	want := []string{
		"last_local_dir", "last_remote_dirs",
		"sort_local_key", "sort_local_dir",
		"sort_remote_key", "sort_remote_dir",
	}
	if len(m) != len(want) {
		t.Fatalf("SftpUIState 的 JSON 键应恰为 %d 个，得到 %d 个：%s", len(want), len(m), raw)
	}
	for _, k := range want {
		if _, ok := m[k]; !ok {
			t.Fatalf("SftpUIState 缺少逐字 JSON 键 %q（前端按此键名提交，写错即静默清零）: %s", k, raw)
		}
	}
}

// SaveSftpUI 必须把六字段整段落盘，且绝不动其它配置段。回读一律走
// config.LoadConfig（只信磁盘），不只看内存。
func TestSaveSftpUIPersistsAndKeepsOtherSections(t *testing.T) {
	a := newTestApp(t)

	// 夹具：四条其它段的条目。SyncRule **写全字段** —— LoadConfig 会归一 Syncs
	// （Kind 空→dir、PollIntervalS 0→5、Excludes nil→默认集、AutoReconnect nil→全局默认），
	// 只设部分字段会让本用例因与被测行为无关的归一面必红（审核 M2）。
	autoReconnect := true
	tunnels := []config.Tunnel{{
		ID: "tun-1", Name: "prod", Mode: "local", Host: "prod-01",
		ListenBind: "127.0.0.1", ListenPort: 18080,
		TargetHost: "127.0.0.1", TargetPort: 8080,
		AutoReconnect: true, Enabled: true,
	}}
	syncs := []config.SyncRule{{
		ID: "sync-1", Name: "logs", Host: "prod-01", Kind: "file",
		RemotePath: "/var/log/app.log", LocalPath: "/tmp/logs", MaxDepth: 2,
		Excludes: []string{"*.tmp"}, MirrorDelete: true, ForcePoll: true,
		PollIntervalS: 30, AutoReconnect: &autoReconnect, Enabled: true,
	}}
	bookmarks := []config.Bookmark{{Name: "日志目录", Scope: "remote", Host: "prod-01", Path: "/var/log"}}
	remoteRecent := []config.RecentRemote{{Host: "prod-01", Path: "/srv", TS: "2026-10-10T01:02:03Z"}}
	a.cfg.Tunnels = tunnels
	a.cfg.Syncs = syncs
	a.cfg.Bookmarks = bookmarks
	a.cfg.RemoteRecent = remoteRecent

	want := config.SftpUIState{
		LastLocalDir:   "/home/lan/work",
		LastRemoteDirs: map[string]string{"prod-01": "/var/log", "192.0.2.10": "/srv/app"},
		SortLocalKey:   "size",
		SortLocalDir:   -1,
		SortRemoteKey:  "modTime",
		SortRemoteDir:  1,
	}
	if err := a.SaveSftpUI(want); err != nil {
		t.Fatalf("SaveSftpUI 失败: %v", err)
	}

	got, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatalf("回读配置失败: %v", err)
	}
	if !reflect.DeepEqual(got.SftpUI, want) {
		t.Fatalf("落盘后 [sftp_ui] 六字段必须逐字相等：\nwant %#v\n got %#v", want, got.SftpUI)
	}
	if !reflect.DeepEqual(got.Tunnels, tunnels) {
		t.Fatalf("Tunnels 被 SaveSftpUI 影响：\nwant %#v\n got %#v", tunnels, got.Tunnels)
	}
	if !reflect.DeepEqual(got.Syncs, syncs) {
		t.Fatalf("Syncs 被 SaveSftpUI 影响：\nwant %#v\n got %#v", syncs, got.Syncs)
	}
	if !reflect.DeepEqual(got.Bookmarks, bookmarks) {
		t.Fatalf("Bookmarks 被 SaveSftpUI 影响：\nwant %#v\n got %#v", bookmarks, got.Bookmarks)
	}
	if !reflect.DeepEqual(got.RemoteRecent, remoteRecent) {
		t.Fatalf("RemoteRecent 被 SaveSftpUI 影响：\nwant %#v\n got %#v", remoteRecent, got.RemoteRecent)
	}
	// 内存态同样只动了 SftpUI（其余段是整结构落盘的副本，未被重建）
	if !reflect.DeepEqual(a.cfg.Tunnels, tunnels) || !reflect.DeepEqual(a.cfg.Syncs, syncs) {
		t.Fatal("SaveSftpUI 不得改写内存中的 Tunnels/Syncs")
	}
}

// 非法排序值必须在落盘前就被归一（前端拿不到 bogus/7），且 LastRemoteDirs
// 归一后是**非 nil 空 map**（Normalize 对前端的承诺：不能拿到 null）。
func TestSaveSftpUINormalizesInvalidSort(t *testing.T) {
	a := newTestApp(t)
	if err := a.SaveSftpUI(config.SftpUIState{SortLocalKey: "bogus", SortLocalDir: 7}); err != nil {
		t.Fatalf("SaveSftpUI 失败: %v", err)
	}
	got, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatalf("回读配置失败: %v", err)
	}
	if got.SftpUI.SortLocalKey != "name" || got.SftpUI.SortLocalDir != 1 {
		t.Fatalf("非法 sort_local_* 必须归一为 name/1，得到 %q/%d",
			got.SftpUI.SortLocalKey, got.SftpUI.SortLocalDir)
	}
	if got.SftpUI.SortRemoteKey != "name" || got.SftpUI.SortRemoteDir != 1 {
		t.Fatalf("缺省 sort_remote_* 必须兜底为 name/1，得到 %q/%d",
			got.SftpUI.SortRemoteKey, got.SftpUI.SortRemoteDir)
	}
	if got.SftpUI.LastRemoteDirs == nil {
		t.Fatal("LastRemoteDirs 必须归一为非 nil 空 map（前端不得拿到 null），得到 nil")
	}
	if len(got.SftpUI.LastRemoteDirs) != 0 {
		t.Fatalf("空 LastRemoteDirs 必须落成空 map，得到 %#v", got.SftpUI.LastRemoteDirs)
	}
}

// 并发红线（规格 §6.3.4 红线 2）：GetSftpUI 绝不能把归一写回共享结构。
// 本用例钉的是「经 a.cfg.SftpUI 原地归一」这一危险形状（`a.cfg.SftpUI.Normalize()`，
// 已实测变红）；本实现是「值拷贝 + 解锁后归一」，天然不写 a.cfg。
// 注意判别力边界：把 Normalize 挪进读锁但**仍作用于值拷贝 s** 的变体本用例抓不到
// （值拷贝本就写不到共享结构），那一侧由 -race 用例覆盖并发写。
func TestGetSftpUIDoesNotMutateSharedState(t *testing.T) {
	a := newTestApp(t)
	a.cfg.SftpUI.LastRemoteDirs = nil

	got := a.GetSftpUI()
	if got.LastRemoteDirs == nil {
		t.Fatal("GetSftpUI 必须返回非 nil 的 LastRemoteDirs（Normalize 承诺）")
	}
	if a.cfg.SftpUI.LastRemoteDirs != nil {
		t.Fatal("GetSftpUI 不得原地改写共享状态：a.cfg.SftpUI.LastRemoteDirs 必须仍为 nil")
	}
}

// 契约固化（规格 §6.3.3 / §11.1）：SaveSftpUI 是**整结构覆盖** —— 只给 sort 四字段的
// state 会把路径字段清零。这不是缺陷而是既定语义，与前端 saveSnapshot()「先 GetSftpUI
// 读回、只覆盖 sort 四字段再整结构写回」的 T7 红线互为对照。本用例把该危险语义钉死：
// 若有人把它"顺手"改成字段级合并，这里会红并提醒同步改前端契约。
func TestSaveSftpUIWholeStructOverwriteIsPinned(t *testing.T) {
	a := newTestApp(t)
	full := config.SftpUIState{
		LastLocalDir:   "/keep",
		LastRemoteDirs: map[string]string{"prod-01": "/keep/remote"},
		SortLocalKey:   "name", SortLocalDir: 1,
		SortRemoteKey: "name", SortRemoteDir: 1,
	}
	if err := a.SaveSftpUI(full); err != nil {
		t.Fatalf("首次 SaveSftpUI 失败: %v", err)
	}

	// 只给 sort 四字段：路径字段是零值。
	sortOnly := config.SftpUIState{SortLocalKey: "size", SortLocalDir: -1, SortRemoteKey: "modTime", SortRemoteDir: -1}
	if err := a.SaveSftpUI(sortOnly); err != nil {
		t.Fatalf("二次 SaveSftpUI 失败: %v", err)
	}

	got, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatalf("回读配置失败: %v", err)
	}
	if got.SftpUI.LastLocalDir != "" {
		t.Fatalf("整结构覆盖必须清零 LastLocalDir（危险但既定），得到 %q", got.SftpUI.LastLocalDir)
	}
	if len(got.SftpUI.LastRemoteDirs) != 0 {
		t.Fatalf("整结构覆盖必须清空 LastRemoteDirs，得到 %#v", got.SftpUI.LastRemoteDirs)
	}
	if got.SftpUI.SortLocalKey != "size" || got.SftpUI.SortLocalDir != -1 ||
		got.SftpUI.SortRemoteKey != "modTime" || got.SftpUI.SortRemoteDir != -1 {
		t.Fatalf("sort 四字段必须被本次整结构覆盖写入，得到 %#v", got.SftpUI)
	}
}

// 并发：读绑定（每次都会 Normalize）与写绑定（整结构赋值 + 落盘）并发时，
// -race 下必须无 DATA RACE 报告。专门抓「读锁内就地 Normalize」这类实现。
func TestGetSftpUIAndSaveSftpUIRaceFree(t *testing.T) {
	a := newTestApp(t) // cfgPath 在 t.TempDir()，绝不写用户真实配置
	state := config.SftpUIState{
		LastLocalDir:   "/home/lan/work",
		LastRemoteDirs: map[string]string{"prod-01": "/var/log", "prod-02": "/srv"},
		SortLocalKey:   "size", SortLocalDir: -1,
		SortRemoteKey: "modTime", SortRemoteDir: -1,
	}
	const n = 100
	var wg stdsync.WaitGroup
	wg.Add(2 * n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			_ = a.GetSftpUI()
		}()
		go func() {
			defer wg.Done()
			if err := a.SaveSftpUI(state); err != nil {
				t.Errorf("并发 SaveSftpUI 失败: %v", err) // t.Errorf 可跨 goroutine，Fatal 不可以
			}
		}()
	}
	wg.Wait()
}

// 回归：与 SFTP 同一条铁律 —— 控制器未装配（app.Init 还没跑）时 forward/sync 绑定
// 必须 fail-fast 或给空值，绝不让 nil 解引用 panic 被 Wails dispatcher 静默 recover
// （前端只会看到「点了没反应、也不报错」）。见 TestSftpBindingsFailFastBeforeInit。
func TestForwardAndSyncBindingsFailFastBeforeInit(t *testing.T) {
	a := NewApp() // 故意不调用 Init：forward/sync 保持 nil

	if err := a.StartTunnel("t1"); err == nil {
		t.Fatal("未就绪时 StartTunnel 必须返回明确错误")
	}
	if err := a.StopTunnel("t1"); err == nil {
		t.Fatal("未就绪时 StopTunnel 必须返回明确错误")
	}
	if err := a.UpdateTunnel(config.Tunnel{ID: "t1"}); err == nil {
		t.Fatal("未就绪时 UpdateTunnel 必须返回明确错误")
	}
	if err := a.DeleteTunnel("t1"); err == nil {
		t.Fatal("未就绪时 DeleteTunnel 必须返回明确错误")
	}
	if got := a.TunnelStates(); got == nil {
		t.Fatal("未就绪时 TunnelStates 必须返回空 map 而不是 nil")
	}

	if err := a.StartSyncRule("r1"); err == nil {
		t.Fatal("未就绪时 StartSyncRule 必须返回明确错误")
	}
	if err := a.StopSyncRule("r1"); err == nil {
		t.Fatal("未就绪时 StopSyncRule 必须返回明确错误")
	}
	if err := a.UpdateSyncRule(config.SyncRule{ID: "r1"}); err == nil {
		t.Fatal("未就绪时 UpdateSyncRule 必须返回明确错误")
	}
	if err := a.DeleteSyncRule("r1"); err == nil {
		t.Fatal("未就绪时 DeleteSyncRule 必须返回明确错误")
	}
	if err := a.ResolveSyncConflict("r1", "p", "local"); err == nil {
		t.Fatal("未就绪时 ResolveSyncConflict 必须返回明确错误")
	}
	if err := a.ConfirmSyncRuleDeletes("r1", "fp"); err == nil {
		t.Fatal("未就绪时 ConfirmSyncRuleDeletes 必须返回明确错误")
	}
	if err := a.RetrySyncRuleFailures("r1"); err == nil {
		t.Fatal("未就绪时 RetrySyncRuleFailures 必须返回明确错误")
	}
	if got := a.SyncRuleStates(); got == nil {
		t.Fatal("未就绪时 SyncRuleStates 必须返回空 map 而不是 nil")
	}
	if got := a.SyncRuleStats(); got == nil {
		t.Fatal("未就绪时 SyncRuleStats 必须返回空 map 而不是 nil")
	}
	if got := a.SyncRuleConflicts("r1"); got == nil {
		t.Fatal("未就绪时 SyncRuleConflicts 必须返回空切片而不是 nil")
	}
	// AutoStartEnabled 是 main.go 延迟 goroutine 的入口：控制器缺失时不得 panic。
	if err := a.AutoStartEnabled(); err != nil {
		t.Fatalf("控制器缺失时 AutoStartEnabled 不得报错: %v", err)
	}
}

// —— Task 9：进度事件载荷 + 绑定层（id / Atomic 能力 / Cancel）——

// TestSftpTransferProgressEventShape 钉住 sftp:transfer-progress 的载荷字段名与取值：
// 字段名是前端（Task 14）与后端的唯一契约，改名/漏字段必须在这里变红。
func TestSftpTransferProgressEventShape(t *testing.T) {
	got := progressToEvent(sftp.Progress{ID: "t1", Done: 5, Total: 10, Phase: sftp.PhaseTransfer})
	if got["id"] != "t1" || got["done"] != int64(5) || got["total"] != int64(10) || got["phase"] != "transfer" {
		t.Fatalf("事件字段不符: %#v", got)
	}
	// 全部字段都必须存在：缺键会让前端静默读到 undefined（Task 14 的进度条/速度会算错）。
	full := progressToEvent(sftp.Progress{
		ID: "t2", Host: "h", Direction: sftp.DirDownload, Name: "/r/a.bin", PartPath: "/l/a.bin.part",
		Done: 3, Total: 9, FilesDone: 0, FilesTotal: 0, Phase: sftp.PhaseTransfer,
	})
	want := map[string]any{
		"id": "t2", "host": "h", "direction": "download", "name": "/r/a.bin",
		"partPath": "/l/a.bin.part", "done": int64(3), "total": int64(9),
		"filesDone": 0, "filesTotal": 0, "phase": "transfer",
	}
	if len(full) != len(want) {
		t.Fatalf("事件字段数不符（多/漏字段）: got %d want %d: %#v", len(full), len(want), full)
	}
	for k, v := range want {
		if full[k] != v {
			t.Fatalf("字段 %s = %#v, want %#v", k, full[k], v)
		}
	}
}

// TestTransferProgressEventNamePinnedWithFrontend（Task 14 / Task 9 M1）：事件名是前后端唯一的
// 关联点，改名不会让任何一侧编译失败，只会让前端订阅静默失效（永远没有进度帧）。前端把名字
// 放在 frontend/src/utils/queue.js 的 TRANSFER_PROGRESS_EVENT 常量里并由 vitest 钉死，
// 这里再断言 Go 侧 emit 的名字与前端常量**逐字相等**——两边分开改名就会在这里变红。
func TestTransferProgressEventNamePinnedWithFrontend(t *testing.T) {
	const want = "sftp:transfer-progress"
	if progressEventName != want {
		t.Fatalf("事件名 = %q, want %q", progressEventName, want)
	}
	b, err := os.ReadFile(filepath.Join("..", "..", "frontend", "src", "utils", "queue.js"))
	if err != nil {
		t.Fatalf("读前端事件名常量失败: %v", err)
	}
	m := regexp.MustCompile(`export const TRANSFER_PROGRESS_EVENT\s*=\s*'([^']+)'`).FindSubmatch(b)
	if m == nil {
		t.Fatal("frontend/src/utils/queue.js 里找不到 TRANSFER_PROGRESS_EVENT = '…'")
	}
	if string(m[1]) != want {
		t.Fatalf("前后端事件名不一致：Go %q，前端 %q", want, string(m[1]))
	}
}

// TestEmitProgressWithoutContextIsNoop：startup 之前（a.ctx == nil）emit 必须静默，
// 绝不在后台 goroutine 里对 nil context 调 runtime.EventsEmit（会 panic）。
func TestEmitProgressWithoutContextIsNoop(t *testing.T) {
	a := NewApp() // 不调 startup ⇒ a.ctx 为 nil
	a.emitProgress(sftp.Progress{ID: "t1", Done: 1, Total: 2, Phase: sftp.PhaseTransfer})
}

// TestSftpOutputBindingsUsableUnderBatch 钉住能力驱动的 Atomic 取值（Task 9 步骤 3）：
// 本用例**显式钉住 batch**（appWithFakeSFTP 只应答 sftp -b，且默认已切 gosftp），batch 不
// AtomicCapable，而 Task 6 的 M4 守卫对 Atomic=true 硬报错，所以四个输出绑定必须照常可用 ——
// 这只有在绑定层从 AtomicCapable 取 Atomic 时才成立。写死 Atomic=true 会让 batch 传输全盘
// 失败；写死 false 会丢掉 gosftp 的 .part + 提交语义。
// （能力本身的来源由 internal/sftp 的 TestFacadeAtomicCapableFollowsBackend 钉住。）
func TestSftpOutputBindingsUsableUnderBatch(t *testing.T) {
	// batch 的 Transfer* 是「真执行」：假 runner 对 sftp 批处理一律返回成功。
	// 但 PutRecursive 在 M4 之后会额外用 ListMany 校验目标目录确实建出（防 -mkdir
	// 失败被前缀抑制）。因此这里给假 runner 一点最小协议应答：遇到以 -ls -la 开头的
	// 批处理时，按请求路径回显以 "sftp> " 开头的空块（空目录合法）；其余批处理返回成功。
	t.Setenv("SSHORE_SFTP_TRANSPORT", "batch")
	a := NewApp()
	a.Init(func(forward.Event) {})
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	a.sftp = sftp.NewCtrl(func(name string, args ...string) (osutil.Outcome, error) {
		for i := 0; i+1 < len(args); i++ {
			if args[i] != "-b" {
				continue
			}
			data, rerr := os.ReadFile(args[i+1])
			if rerr != nil || !strings.Contains(string(data), "-ls -la ") {
				break
			}
			var out strings.Builder
			for _, line := range strings.Split(string(data), "\n") {
				line = strings.TrimSpace(line)
				if strings.HasPrefix(line, "-ls ") {
					out.WriteString("sftp> " + line + "\n")
				}
			}
			return osutil.Outcome{Stdout: out.String(), ExitCode: 0}, nil
		}
		return osutil.Outcome{Stdout: "", ExitCode: 0}, nil
	}, func(forward.Event) {})
	// 递归上传现在**真实遍历本地源树**（逐文件 put 到最终路径；2026-10-10 起不再依赖
	// `put -r`，见 internal/sftp.PutRecursive），所以源目录必须真实存在。
	localDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(localDir, "a.txt"), []byte("A"), 0o600); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		run  func() error
	}{
		{"SftpGet", func() error { return a.SftpGet("t1", "h", "u", "/r/a", "/l/a", true, "/l/a.part") }},
		{"SftpGetDir", func() error { return a.SftpGetDir("t2", "h", "u", "/r/d", "/l/d", false, "") }},
		{"SftpPut", func() error { return a.SftpPut("t3", "h", "u", "/l/a", "/r/a", false, "") }},
		{"SftpPutRecursive", func() error { return a.SftpPutRecursive("t4", "h", "u", localDir, "/r/d", true, "/r/d.part") }},
	}
	for _, tc := range cases {
		if err := tc.run(); err != nil {
			t.Fatalf("%s: batch 后端下必须成功（Atomic=false 直写）: %v", tc.name, err)
		}
	}
}

// TestSftpTransferCancelDelegatesToFacade 钉住 SftpTransferCancel 绑定：
// 必须把 id 原样转给门面（Cancel），返回值也原样上抛（未知 id ⇒ false）。
// 真实取消（整批）由 Task 10 实现；本 task 只要求不吞错、不错位。
func TestSftpTransferCancelDelegatesToFacade(t *testing.T) {
	a := appWithFakeSFTP(t, "")
	if a.SftpTransferCancel("t-unknown") {
		t.Fatal("未知 id 必须返回 false（batch 门面当前恒 false）")
	}
}

// recordingBackend 是 sftp.Backend 的**记录型**替身：只关心绑定层把什么 TransferRequest
// 递了下来。未覆写的方法由嵌入的 sftp.Backend 接口提供 —— 用例只走 Transfer* 四个方法，
// 若真调到了别的方法说明用例超出了观测范围（nil 接口会 panic，这是有意的，不静默通过）。
type recordingBackend struct {
	sftp.Backend
	atomic bool
	calls  []string
	reqs   []sftp.TransferRequest
}

func (b *recordingBackend) AtomicCapable() bool { return b.atomic }

func (b *recordingBackend) record(call string, req sftp.TransferRequest) {
	b.calls = append(b.calls, call)
	b.reqs = append(b.reqs, req)
}

func (b *recordingBackend) TransferGet(req sftp.TransferRequest, _ func(sftp.Progress)) error {
	b.record("TransferGet", req)
	return nil
}
func (b *recordingBackend) TransferGetTree(req sftp.TransferRequest, _ func(sftp.Progress)) error {
	b.record("TransferGetTree", req)
	return nil
}
func (b *recordingBackend) TransferPut(req sftp.TransferRequest, _ func(sftp.Progress)) error {
	b.record("TransferPut", req)
	return nil
}
func (b *recordingBackend) TransferPutTree(req sftp.TransferRequest, _ func(sftp.Progress)) error {
	b.record("TransferPutTree", req)
	return nil
}

// TestSftpBindingsPassAtomicTrueWhenBackendCapable 收口 Task 9 评审 I1：
// 既有用例只证明 batch（AtomicCapable=false）下四个绑定可用，即「没有写死 true」；
// 这里用记录型后端证明完整能力链 Backend.AtomicCapable=true ⇒ Ctrl.AtomicCapable=true
// ⇒ App.sftpAtomic=true ⇒ 绑定把 TransferRequest.Atomic 传成 true。写死 false（或漏传
// 能力）会在这里变红。完全 hermetic：不联网、不起 ssh。
func TestSftpBindingsPassAtomicTrueWhenBackendCapable(t *testing.T) {
	fb := &recordingBackend{atomic: true}
	a := NewApp()
	a.Init(func(forward.Event) {})
	a.cfgPath = filepath.Join(t.TempDir(), "sshore.toml")
	a.sftp = sftp.NewCtrlForcedBackend(fb)

	if err := a.SftpGet("t1", "h", "u", "/r/a", "/l/a", true, "/l/a.part"); err != nil {
		t.Fatalf("SftpGet: %v", err)
	}
	if err := a.SftpGetDir("t2", "h", "u", "/r/d", "/l/d", false, ""); err != nil {
		t.Fatalf("SftpGetDir: %v", err)
	}
	if err := a.SftpPut("t3", "h", "u", "/l/a", "/r/a", false, ""); err != nil {
		t.Fatalf("SftpPut: %v", err)
	}
	if err := a.SftpPutRecursive("t4", "h", "u", "/l/d", "/r/d", true, "/r/d.part"); err != nil {
		t.Fatalf("SftpPutRecursive: %v", err)
	}

	wantCalls := []string{"TransferGet", "TransferGetTree", "TransferPut", "TransferPutTree"}
	wantIDs := []string{"t1", "t2", "t3", "t4"}
	if len(fb.calls) != len(wantCalls) {
		t.Fatalf("四个绑定都必须委派到后端，calls=%v", fb.calls)
	}
	for i, call := range wantCalls {
		if fb.calls[i] != call {
			t.Fatalf("第 %d 次委派应为 %s，got %s", i, call, fb.calls[i])
		}
		if !fb.reqs[i].Atomic {
			t.Fatalf("%s: 后端声明 AtomicCapable 时绑定必须传 Atomic=true（写死 false 会丢掉原子语义）", call)
		}
		if fb.reqs[i].ID != wantIDs[i] {
			t.Fatalf("%s: id 必须原样透传，got %q want %q", call, fb.reqs[i].ID, wantIDs[i])
		}
	}
}

// 评审 M8：config.Preset 与 preset.Entry 是两个结构体，字段漂移没有编译期保护，
// 用对称性（转过去再转回来逐字段相等）把它钉住。
func TestPresetConvertersAreSymmetric(t *testing.T) {
	src := []preset.Entry{{Name: "a", Scope: "remote", Host: "prod", Path: "/x"}}
	back := presetEntries(toConfigPresets(src))
	if len(back) != 1 || back[0] != src[0] {
		t.Fatalf("转换必须保字段：%+v -> %+v", src, back)
	}
	got := presetEntries([]config.Preset{{Name: "b", Path: "/y"}})
	if len(got) != 1 || got[0].Scope != "local" || got[0].Name != "b" || got[0].Path != "/y" {
		t.Fatalf("scope 缺省应为 local 且字段不得丢：%+v", got)
	}
}

// —— Task 2：SftpProbe 绑定（真探活）——

// probeFailingBackend 是「列目录必失败」的 sftp.Backend 替身：用来钉住规格 §11.1
// 「未连接的 host ⇒ SftpProbe 必须答 false」（审核 I6）。嵌入接口占位，只覆写被走到的
// 方法（未覆写的方法真被调用会 nil panic，这是有意的，不静默通过）。
type probeFailingBackend struct{ sftp.Backend }

func (b *probeFailingBackend) List(string, string, string) ([]sftp.Item, error) {
	return nil, errors.New("connection lost")
}

// TestSftpProbeFalseWhenListFails 走完整绑定链 App.SftpProbe → Ctrl.Probe → 后端：
// 未连接的 host（探活用的列目录失败）必须答 false。粘性的 SftpConnected 在这种情况下
// 仍会是 true（刻意不看池），所以这条用例正是「真探活」与「假已连接」的分界。
func TestSftpProbeFalseWhenListFails(t *testing.T) {
	a := NewApp()
	a.sftp = sftp.NewCtrlForcedBackend(&probeFailingBackend{})
	if a.SftpProbe("h") {
		t.Fatal("列目录失败的 host（未连接）：SftpProbe 必须返回 false")
	}
}

// TestSftpProbeFalseBeforeInit：控制器未装配（app.Init 还没跑，a.sftp 仍为 nil）时，
// SftpProbe 必须答 false 且不 panic（与 SftpConnected 同构守卫）；Wails dispatcher 会
// 静默 recover panic，前端只会看到「点了没反应」，所以必须显式钉住。
func TestSftpProbeFalseBeforeInit(t *testing.T) {
	a := NewApp() // 故意不调用 startup/Init：a.sftp 保持 nil

	if a.SftpProbe("h") {
		t.Fatal("未就绪时 SftpProbe 必须返回 false（不得 panic）")
	}
}

// ─── H5 / M1：配置只读降级、备份唯一性、保存串行化、后端字段保留 ────────────────

// isolateConfigDir 把 os.UserConfigDir() 锚定到本用例独立的临时目录：startup 读写的
// 默认配置/预设都落在该目录，不污染 TestMain 的共享目录，也不依赖 chmod。
func isolateConfigDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	switch runtime.GOOS {
	case "windows":
		t.Setenv("APPDATA", dir)
	case "darwin":
		t.Setenv("HOME", dir)
	default:
		t.Setenv("XDG_CONFIG_HOME", dir)
	}
	return dir
}

func isolatedConfigPath(t *testing.T) (string, string) {
	t.Helper()
	dir := isolateConfigDir(t)
	p, err := config.DefaultConfigPath()
	if err != nil {
		t.Fatalf("DefaultConfigPath: %v", err)
	}
	return dir, p
}

// 备份必须每次生成唯一文件（O_EXCL + 后缀），不能在同一秒内覆盖已有备份。
func TestLoadOrBackupConfigCreatesUniqueBackups(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sshore.toml")
	garbage := []byte("not = [valid")
	if err := os.WriteFile(path, garbage, 0600); err != nil {
		t.Fatal(err)
	}
	a := NewApp()
	_, r1 := a.loadOrBackupConfig(path)
	_, r2 := a.loadOrBackupConfig(path)
	if !r1.BackupOK || !r2.BackupOK {
		t.Fatalf("两次备份都应成功: %+v / %+v", r1, r2)
	}
	if r1.BackupPath == r2.BackupPath {
		t.Fatalf("同一秒内的备份路径冲突（后一次覆盖了前一次）: %q", r1.BackupPath)
	}
	for _, bak := range []string{r1.BackupPath, r2.BackupPath} {
		data, err := os.ReadFile(bak)
		if err != nil {
			t.Fatalf("读备份 %q: %v", bak, err)
		}
		if !bytes.Equal(data, garbage) {
			t.Fatalf("备份 %q 内容不一致", bak)
		}
	}
	if data, err := os.ReadFile(path); err != nil || !bytes.Equal(data, garbage) {
		t.Fatalf("原配置被改写: %v", err)
	}
}

// H5 主用例：解析失败 + 备份成功 → 只读降级；不迁移落盘、不生成预设、任何保存路径
// 都返回 ErrConfigReadOnly，OnShutdown 也不覆盖原文件。
func TestStartupCorruptConfigReadOnlyNeverOverwrites(t *testing.T) {
	injectStartupNoopCleanup(t)
	dir, cfgPath := isolatedConfigPath(t)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0700); err != nil {
		t.Fatal(err)
	}
	garbage := []byte("[[[ corrupt config")
	if err := os.WriteFile(cfgPath, garbage, 0600); err != nil {
		t.Fatal(err)
	}
	a := NewApp()
	a.startup(context.Background())
	var shutdownOnce stdsync.Once
	shutdown := func() { shutdownOnce.Do(a.OnShutdown) }
	t.Cleanup(shutdown)

	st := a.GetConfigStatus()
	if !st.ReadOnly || !st.BackupOK || st.BackupPath == "" || st.Error == "" || st.ConfigPath != cfgPath {
		t.Fatalf("只读降级状态不对: %+v", st)
	}
	if !strings.Contains(st.Error, "已备份") {
		t.Fatalf("错误信息应提到已备份: %q", st.Error)
	}
	// JSON 字段契约（前端按此读取）。
	raw, err := json.Marshal(st)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"read_only", "error", "config_path", "backup_path", "backup_ok"} {
		if _, ok := m[k]; !ok {
			t.Fatalf("ConfigStatus JSON 缺少字段 %q: %s", k, raw)
		}
	}
	// 原文件与备份内容。
	if data, rerr := os.ReadFile(cfgPath); rerr != nil || !bytes.Equal(data, garbage) {
		t.Fatalf("startup 改写了原配置: %v / %q", rerr, data)
	}
	if data, rerr := os.ReadFile(st.BackupPath); rerr != nil || !bytes.Equal(data, garbage) {
		t.Fatalf("备份文件内容不对: %v", rerr)
	}
	// startup 不得生成预设文件（只读降级跳过默认预设写盘）。
	if _, err := os.Stat(filepath.Join(dir, "sshore", "presets.toml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("只读降级下不得生成 presets.toml，stat err=%v", err)
	}

	// 所有保存路径都必须失败且不写盘。
	if err := a.SetSettings(config.AppSettings{Theme: "dark", FontScale: 1}); !errors.Is(err, ErrConfigReadOnly) {
		t.Fatalf("SetSettings err = %v, want ErrConfigReadOnly", err)
	}
	if err := a.saveUpdateSettings(update.Settings{Skipped: "1.2.3"}); !errors.Is(err, ErrConfigReadOnly) {
		t.Fatalf("saveUpdateSettings err = %v, want ErrConfigReadOnly", err)
	}
	if err := a.AddBookmark(config.Bookmark{Name: "x", Scope: "local", Path: "/x"}); !errors.Is(err, ErrConfigReadOnly) {
		t.Fatalf("AddBookmark err = %v, want ErrConfigReadOnly", err)
	}
	if err := a.AddRemoteRecent("prod", "/r"); !errors.Is(err, ErrConfigReadOnly) {
		t.Fatalf("AddRemoteRecent err = %v, want ErrConfigReadOnly", err)
	}
	if err := a.AddLocalRecent("/l"); !errors.Is(err, ErrConfigReadOnly) {
		t.Fatalf("AddLocalRecent err = %v, want ErrConfigReadOnly", err)
	}
	if err := a.SaveSftpUI(config.SftpUIState{}); !errors.Is(err, ErrConfigReadOnly) {
		t.Fatalf("SaveSftpUI err = %v, want ErrConfigReadOnly", err)
	}
	if err := a.saveConfig(); !errors.Is(err, ErrConfigReadOnly) {
		t.Fatalf("saveConfig err = %v, want ErrConfigReadOnly", err)
	}
	if err := a.CreateTunnel(config.Tunnel{ID: "ro-t", Host: "prod-db", Mode: "local", ListenBind: "127.0.0.1", ListenPort: 59999, TargetHost: "127.0.0.1", TargetPort: 80}); !errors.Is(err, ErrConfigReadOnly) {
		t.Fatalf("CreateTunnel err = %v, want ErrConfigReadOnly", err)
	}
	if _, err := a.CreateSyncRule(config.SyncRule{Host: "prod-01", Kind: "dir", RemotePath: "/r", LocalPath: "/l", PollIntervalS: 5}); !errors.Is(err, ErrConfigReadOnly) {
		t.Fatalf("CreateSyncRule err = %v, want ErrConfigReadOnly", err)
	}
	if err := a.DeleteSyncRule("ro-rule"); !errors.Is(err, ErrConfigReadOnly) {
		t.Fatalf("DeleteSyncRule err = %v, want ErrConfigReadOnly", err)
	}
	// 只读降级下不仅不落盘，内存态也不得被修改（避免 UI 出现「显示已保存但磁盘没有」）。
	if loc := a.ListLocations(); len(loc.Bookmarks) != 0 || len(loc.RemoteRecents) != 0 || len(loc.LocalRecents) != 0 {
		t.Fatalf("只读降级下内存态被修改: %+v", loc)
	}
	if got := a.GetSettings(); got.Theme != "system" || got.UpdateSkippedVersion != "" {
		t.Fatalf("只读降级下内存设置被修改: %+v", got)
	}
	if len(a.ListTunnels()) != 0 || len(a.ListSyncRules()) != 0 {
		t.Fatalf("只读降级下规则列表不应变化: tunnels=%+v syncs=%+v", a.ListTunnels(), a.ListSyncRules())
	}

	// OnShutdown 也不得覆盖原文件，且不能留下迁移后的新配置。
	shutdown()
	if data, rerr := os.ReadFile(cfgPath); rerr != nil || !bytes.Equal(data, garbage) {
		t.Fatalf("OnShutdown 覆盖了只读配置: %v / %q", rerr, data)
	}
	entries, _ := os.ReadDir(filepath.Dir(cfgPath))
	bakCount := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "sshore.toml.bak-") {
			bakCount++
		}
	}
	if bakCount != 1 {
		t.Fatalf("startup 应只产生 1 份备份，got %d (%v)", bakCount, entries)
	}
}

// H5：备份失败（注入失败，不依赖 chmod/root 行为）同样进入只读降级，原文件绝不被改。
func TestStartupCorruptConfigBackupFailureStillReadOnly(t *testing.T) {
	injectStartupNoopCleanup(t)
	dir, cfgPath := isolatedConfigPath(t)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0700); err != nil {
		t.Fatal(err)
	}
	garbage := []byte("not = [valid")
	if err := os.WriteFile(cfgPath, garbage, 0600); err != nil {
		t.Fatal(err)
	}
	oldBackup := writeConfigBackup
	writeConfigBackup = func(path string, data []byte) (string, error) {
		return "", errors.New("simulated disk full")
	}
	t.Cleanup(func() { writeConfigBackup = oldBackup })

	a := NewApp()
	a.startup(context.Background())
	var shutdownOnce stdsync.Once
	shutdown := func() { shutdownOnce.Do(a.OnShutdown) }
	t.Cleanup(shutdown)

	st := a.GetConfigStatus()
	if !st.ReadOnly {
		t.Fatal("备份失败也必须进入只读降级")
	}
	if st.BackupOK || st.BackupPath != "" {
		t.Fatalf("备份失败状态不对: %+v", st)
	}
	if !strings.Contains(st.Error, "备份失败") {
		t.Fatalf("错误信息应说明备份失败: %q", st.Error)
	}
	if data, err := os.ReadFile(cfgPath); err != nil || !bytes.Equal(data, garbage) {
		t.Fatalf("原配置被改写: %v", err)
	}
	entries, _ := os.ReadDir(filepath.Dir(cfgPath))
	for _, e := range entries {
		if strings.Contains(e.Name(), ".bak-") {
			t.Fatalf("备份失败时不应遗留 .bak 文件: %q", e.Name())
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "sshore", "presets.toml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("只读降级下不得生成 presets.toml，stat err=%v", err)
	}
	if err := a.SetSettings(config.AppSettings{Theme: "dark", FontScale: 1}); !errors.Is(err, ErrConfigReadOnly) {
		t.Fatalf("SetSettings err = %v, want ErrConfigReadOnly", err)
	}
	shutdown()
	if data, err := os.ReadFile(cfgPath); err != nil || !bytes.Equal(data, garbage) {
		t.Fatalf("OnShutdown 覆盖了只读配置: %v", err)
	}
}

// H5：配置路径存在但不可读（这里用目录触发 LoadConfig/ReadFile 失败，root 下也稳定）
// → 只读降级、备份失败、绝不写盘。
func TestStartupUnreadableConfigEntersReadOnly(t *testing.T) {
	injectStartupNoopCleanup(t)
	dir, cfgPath := isolatedConfigPath(t)
	if err := os.MkdirAll(cfgPath, 0700); err != nil { // 配置文件路径是个目录
		t.Fatal(err)
	}
	a := NewApp()
	a.startup(context.Background())
	var shutdownOnce stdsync.Once
	shutdown := func() { shutdownOnce.Do(a.OnShutdown) }
	t.Cleanup(shutdown)

	st := a.GetConfigStatus()
	if !st.ReadOnly {
		t.Fatal("配置不可读必须进入只读降级")
	}
	if st.BackupOK || st.BackupPath != "" {
		t.Fatalf("不可读时无法备份，状态不对: %+v", st)
	}
	if st.Error == "" || !strings.Contains(st.Error, "无法读取") {
		t.Fatalf("错误信息应说明无法读取: %q", st.Error)
	}
	if fi, err := os.Stat(cfgPath); err != nil || !fi.IsDir() {
		t.Fatalf("原配置目录被改动: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sshore", "presets.toml")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("只读降级下不得生成 presets.toml，stat err=%v", err)
	}
	if err := a.SetSettings(config.AppSettings{Theme: "light", FontScale: 1}); !errors.Is(err, ErrConfigReadOnly) {
		t.Fatalf("SetSettings err = %v, want ErrConfigReadOnly", err)
	}
	shutdown()
	if fi, err := os.Stat(cfgPath); err != nil || !fi.IsDir() {
		t.Fatalf("OnShutdown 改动/删除了配置路径: %v", err)
	}
}

// H5：配置缺失不属于失败——保持原有"默认配置 + 迁移落盘 + 预设播种"行为且可写。
func TestStartupMissingConfigStaysWritable(t *testing.T) {
	injectStartupNoopCleanup(t)
	dir, cfgPath := isolatedConfigPath(t)
	a := NewApp()
	a.startup(context.Background())
	var shutdownOnce stdsync.Once
	shutdown := func() { shutdownOnce.Do(a.OnShutdown) }
	t.Cleanup(shutdown)

	st := a.GetConfigStatus()
	if st.ReadOnly || st.Error != "" || st.BackupOK || st.BackupPath != "" {
		t.Fatalf("配置缺失不应只读: %+v", st)
	}
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatalf("配置缺失时 startup 应保持原有迁移落盘行为: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "sshore", "presets.toml")); err != nil {
		t.Fatalf("配置缺失时应正常播种预设文件: %v", err)
	}
	if err := a.SetSettings(config.AppSettings{Theme: "dark", FontScale: 1.25}); err != nil {
		t.Fatalf("可写配置 SetSettings 失败: %v", err)
	}
	loaded, err := config.LoadConfig(cfgPath)
	if err != nil || loaded.App.Theme != "dark" || loaded.App.FontScale != 1.25 {
		t.Fatalf("设置未落盘: %+v err=%v", loaded, err)
	}
	shutdown()
}

// H5：正常配置仍走原有迁移落盘并保持可写，GetConfigStatus 报告非只读。
func TestStartupHealthyConfigStaysWritableAfterMigration(t *testing.T) {
	injectStartupNoopCleanup(t)
	_, cfgPath := isolatedConfigPath(t)
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveConfig(cfgPath, &config.AppConfig{
		RecentSFTP: []config.RecentSFTP{{Host: "prod", RemoteDir: "/x", LocalDir: "/y", TS: "t"}},
	}); err != nil {
		t.Fatal(err)
	}
	a := NewApp()
	a.startup(context.Background())
	var shutdownOnce stdsync.Once
	shutdown := func() { shutdownOnce.Do(a.OnShutdown) }
	t.Cleanup(shutdown)

	st := a.GetConfigStatus()
	if st.ReadOnly || st.Error != "" {
		t.Fatalf("正常配置不应只读: %+v", st)
	}
	loaded, err := config.LoadConfig(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if !loaded.LegacyMigrated || len(loaded.RemoteRecent) != 1 || len(loaded.LocalRecent) != 1 || len(loaded.RecentSFTP) != 0 {
		t.Fatalf("正常配置的迁移落盘被破坏: %+v", loaded)
	}
	if err := a.SetSettings(config.AppSettings{Theme: "light", FontScale: 1}); err != nil {
		t.Fatalf("正常配置应可写: %v", err)
	}
	shutdown()
}

// M1：saveConfig 必须用 saveMu 串行化"取快照+写盘"，旧快照不得后写覆盖新快照。
func TestSaveConfigSerializesSnapshotAndWrite(t *testing.T) {
	a := newTestApp(t)
	a.cfgMu.Lock()
	a.cfg.App.Theme = "dark"
	a.cfgMu.Unlock()

	oldDisk := saveConfigToDisk
	t.Cleanup(func() { saveConfigToDisk = oldDisk })
	firstInWrite := make(chan struct{})
	releaseFirst := make(chan struct{})
	var calls int32
	saveConfigToDisk = func(p string, cfg *config.AppConfig) error {
		if n := syncatomic.AddInt32(&calls, 1); n == 1 {
			close(firstInWrite)
			<-releaseFirst
		}
		return oldDisk(p, cfg)
	}

	done1 := make(chan error, 1)
	go func() { done1 <- a.saveConfig() }()
	select {
	case <-firstInWrite:
	case <-time.After(3 * time.Second):
		t.Fatal("第一次 saveConfig 未进入写盘")
	}
	// 第一次已取到旧快照（dark）并阻塞在写盘；此时内存改为 light，并发发起第二次保存。
	a.cfgMu.Lock()
	a.cfg.App.Theme = "light"
	a.cfgMu.Unlock()
	done2 := make(chan error, 1)
	go func() { done2 <- a.saveConfig() }()
	time.Sleep(150 * time.Millisecond)
	if got := syncatomic.LoadInt32(&calls); got != 1 {
		close(releaseFirst)
		t.Fatalf("并发 saveConfig 未经 saveMu 串行化就进入写盘（calls=%d）：旧快照可能覆盖新快照", got)
	}
	close(releaseFirst)
	if err := <-done1; err != nil {
		t.Fatalf("first save: %v", err)
	}
	if err := <-done2; err != nil {
		t.Fatalf("second save: %v", err)
	}
	loaded, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.App.Theme != "light" {
		t.Fatalf("磁盘被旧快照覆盖: theme=%q want light", loaded.App.Theme)
	}
}

// M1：cfgPath 为空时并发 saveConfig 的懒初始化必须安全（无数据竞争、只解析一次路径）。
func TestSaveConfigLazyPathInitConcurrent(t *testing.T) {
	_, cfgPath := isolatedConfigPath(t)
	a := &App{cfg: config.DefaultAppConfig()}
	const n = 8
	var wg stdsync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := a.saveConfig(); err != nil {
				t.Errorf("并发 saveConfig: %v", err)
			}
		}()
	}
	wg.Wait()
	if _, err := os.Stat(cfgPath); err != nil {
		t.Fatalf("默认配置路径未落盘: %v", err)
	}
	if a.cfgPath != cfgPath {
		t.Fatalf("cfgPath 懒初始化结果 = %q, want %q", a.cfgPath, cfgPath)
	}
}

// M1：SetSettings 用前端设置更新时保留后端归属字段 UpdateSkippedVersion；
// 后端自己的跳过版本写入仍能正常落盘并存活于后续前端保存。
func TestSetSettingsPreservesBackendSkippedVersion(t *testing.T) {
	a := newTestApp(t)
	a.cfgMu.Lock()
	a.cfg.App.UpdateSkippedVersion = "2.0.0"
	a.cfgMu.Unlock()
	if err := a.SetSettings(config.AppSettings{Theme: "dark", FontScale: 1.1, UpdateSkippedVersion: "1.0.0"}); err != nil {
		t.Fatalf("SetSettings: %v", err)
	}
	if got := a.GetSettings().UpdateSkippedVersion; got != "2.0.0" {
		t.Fatalf("SetSettings 用前端旧值覆盖了后端跳过版本: %q", got)
	}
	loaded, err := config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.App.UpdateSkippedVersion != "2.0.0" {
		t.Fatalf("落盘的跳过版本 = %q, want 2.0.0", loaded.App.UpdateSkippedVersion)
	}

	// 后端 Skip 更新后，再次前端全量保存仍不得丢失。
	if err := a.saveUpdateSettings(update.Settings{Skipped: "2.1.0"}); err != nil {
		t.Fatalf("saveUpdateSettings: %v", err)
	}
	if err := a.SetSettings(config.AppSettings{Theme: "light", FontScale: 1, UpdateSkippedVersion: "2.0.0"}); err != nil {
		t.Fatalf("SetSettings 2: %v", err)
	}
	if got := a.GetSettings().UpdateSkippedVersion; got != "2.1.0" {
		t.Fatalf("后端新跳过版本被覆盖: %q", got)
	}
	loaded, err = config.LoadConfig(a.cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.App.UpdateSkippedVersion != "2.1.0" || loaded.App.Theme != "light" {
		t.Fatalf("落盘状态不对: %+v", loaded.App)
	}
}

// 新发现 #8 配套：cfg 未加载时 saveConfig 返回明确错误而不是 nil 解引用/写坏文件。
func TestSaveConfigNilCfgReturnsErrorNotPanic(t *testing.T) {
	a := &App{cfgPath: filepath.Join(t.TempDir(), "sshore.toml")}
	if err := a.saveConfig(); err == nil {
		t.Fatal("cfg 为 nil 时 saveConfig 必须返回错误")
	}
	if _, err := os.Stat(a.cfgPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("cfg 为 nil 时不得写盘: %v", err)
	}
	// GetConfigStatus 在 startup 之前也不得 panic。
	st := NewApp().GetConfigStatus()
	if st.ReadOnly || st.Error != "" || st.BackupOK || st.BackupPath != "" {
		t.Fatalf("未初始化状态不对: %+v", st)
	}
	if st.ConfigPath == "" {
		t.Fatal("未初始化时 ConfigPath 应回退默认路径")
	}
}

// ─── H7（app 层）/ M2 / 新发现 #8/#9 ────────────────────────────────────────

// appFakeSpawner 让 app 层能注入可控的 forward spawner（不启动真实 ssh）。
type appFakeSpawner struct {
	startFunc func(name string, args []string, onLine func(string)) (*osutil.Process, error)
}

func (f *appFakeSpawner) Start(name string, args []string, onLine func(string)) (*osutil.Process, error) {
	return f.startFunc(name, args, onLine)
}

// appAliveProcess 起一个存活数秒的真实进程（供 forward 启停用例）。
func appAliveProcess() (*osutil.Process, error) {
	if runtime.GOOS == "windows" {
		return osutil.NewSpawner().Start("ping", []string{"-n", "31", "127.0.0.1"}, nil)
	}
	// 用 exec 让 sleep 接管 shell 的 PID：Stop 发 SIGINT 能直接命中目标进程，测试不必等 5s 兜底 Kill。
	return osutil.NewSpawner().Start("sh", []string{"-c", "exec sleep 30"}, nil)
}

func freeAppPort(t *testing.T) int {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port
}

func waitProcessExit(t *testing.T, p *osutil.Process) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		p.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("进程在 Stop/Start 闸门后仍未被回收（孤儿泄漏）")
	}
}

// H7（app 层）：启动期间并发 UpdateTunnel 改写配置时，StartTunnel 不得用旧
// 快照把新配置标为启用（Update 已 Stop 并置 Enabled=false）；陈旧进程必须被回收。
func TestStartTunnelFieldUpdatePreservesConcurrentEdit(t *testing.T) {
	a := newTestApp(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var procMu stdsync.Mutex
	var proc *osutil.Process
	a.forward = forward.NewCtrl(&appFakeSpawner{startFunc: func(name string, args []string, onLine func(string)) (*osutil.Process, error) {
		close(entered)
		<-release
		p, err := appAliveProcess()
		if err == nil {
			procMu.Lock()
			proc = p
			procMu.Unlock()
		}
		return p, err
	}}, func(forward.Event) {}, nil)
	port := freeAppPort(t)
	newPort := freeAppPort(t)
	for newPort == port {
		newPort = freeAppPort(t)
	}
	a.cfgMu.Lock()
	a.cfg.Tunnels = []config.Tunnel{{
		ID: "t1", Name: "old-name", Host: "prod-db", Mode: "local",
		ListenBind: "127.0.0.1", ListenPort: port, TargetHost: "127.0.0.1", TargetPort: 80,
	}}
	a.cfgMu.Unlock()

	errCh := make(chan error, 1)
	go func() { errCh <- a.StartTunnel("t1") }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("StartTunnel 未进入 spawn")
	}
	upd := config.Tunnel{
		ID: "t1", Name: "new-name", Host: "prod-db", Mode: "local",
		ListenBind: "127.0.0.1", ListenPort: newPort, TargetHost: "127.0.0.1", TargetPort: 8080,
	}
	if err := a.UpdateTunnel(upd); err != nil {
		close(release)
		t.Fatalf("并发 UpdateTunnel: %v", err)
	}
	close(release)
	// Update 的 Stop 取消了正在 spawn 的 Start：ErrStartCancelled 语义下
	// StartTunnel 返回 nil（隧道仍存在），但绝不把新配置标为启用。
	if err := <-errCh; err != nil {
		t.Fatalf("StartTunnel（被 Update 取消）应返回 nil: %v", err)
	}
	got, ok := a.findTunnel("t1")
	if !ok {
		t.Fatal("tunnel missing")
	}
	if got.Name != "new-name" || got.ListenPort != newPort || got.TargetPort != 8080 {
		t.Fatalf("StartTunnel 用旧结构覆盖了并发更新的字段: %+v", got)
	}
	if got.Enabled {
		t.Fatalf("启动期间被 Update 改写后 Enabled 必须保持 false: %+v", got)
	}
	procMu.Lock()
	p := proc
	procMu.Unlock()
	if p != nil {
		// 陈旧进程必须已被闸门 Kill（无需兜底 Kill 才能回收）。
		waitProcessExit(t, p)
	}
}

// H7（app 层）：删除规则与启动并发时不得留下孤儿进程；StartTunnel 必须返回错误且
// 进程被回收、内存/磁盘均无该规则。
func TestDeleteTunnelDuringStartReapsProcess(t *testing.T) {
	a := newTestApp(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	var procMu stdsync.Mutex
	var proc *osutil.Process
	a.forward = forward.NewCtrl(&appFakeSpawner{startFunc: func(name string, args []string, onLine func(string)) (*osutil.Process, error) {
		close(entered)
		<-release
		p, err := appAliveProcess()
		if err == nil {
			procMu.Lock()
			proc = p
			procMu.Unlock()
		}
		return p, err
	}}, func(forward.Event) {}, nil)
	port := freeAppPort(t)
	a.cfgMu.Lock()
	a.cfg.Tunnels = []config.Tunnel{{
		ID: "tdel", Name: "del", Host: "prod-db", Mode: "local",
		ListenBind: "127.0.0.1", ListenPort: port, TargetHost: "127.0.0.1", TargetPort: 80,
	}}
	a.cfgMu.Unlock()

	errCh := make(chan error, 1)
	go func() { errCh <- a.StartTunnel("tdel") }()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("StartTunnel 未进入 spawn")
	}
	if err := a.DeleteTunnel("tdel"); err != nil {
		close(release)
		t.Fatalf("并发 DeleteTunnel: %v", err)
	}
	close(release)
	select {
	case err := <-errCh:
		if err == nil {
			t.Fatal("启动期间规则被删除，StartTunnel 必须返回错误")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("StartTunnel 未返回")
	}
	if _, ok := a.findTunnel("tdel"); ok {
		t.Fatal("规则应已被删除")
	}
	if got := a.ListTunnels(); len(got) != 0 {
		t.Fatalf("规则列表应为空: %+v", got)
	}
	procMu.Lock()
	p := proc
	procMu.Unlock()
	if p != nil {
		waitProcessExit(t, p)
	}
}

// H7（app 层）：UpdateTunnel 强制写 Enabled=false；即使调用方快照里带着旧的
// Enabled=true（例如运行中编辑、或并发 Stop 刚把配置置 false），也绝不写回
// "配置说在跑但进程并未启动" 的脱节状态。
func TestUpdateTunnelForcesDisabledEvenWithStaleEnabled(t *testing.T) {
	a := newTestApp(t)
	a.forward = forward.NewCtrl(&appFakeSpawner{startFunc: func(name string, args []string, onLine func(string)) (*osutil.Process, error) {
		t.Error("UpdateTunnel 不应 spawn 进程")
		return nil, errors.New("should not spawn")
	}}, func(forward.Event) {}, nil)
	port := freeAppPort(t)
	a.cfgMu.Lock()
	a.cfg.Tunnels = []config.Tunnel{{
		ID: "tupd", Name: "old", Host: "prod-db", Mode: "local",
		ListenBind: "127.0.0.1", ListenPort: port, TargetHost: "127.0.0.1", TargetPort: 80,
	}}
	a.cfgMu.Unlock()
	upd := config.Tunnel{
		ID: "tupd", Name: "new", Host: "prod-db", Mode: "local",
		ListenBind: "127.0.0.1", ListenPort: port, TargetHost: "127.0.0.1", TargetPort: 8080,
		Enabled: true, // 旧前端快照/并发 Stop 残余
	}
	if err := a.UpdateTunnel(upd); err != nil {
		t.Fatalf("UpdateTunnel: %v", err)
	}
	got, ok := a.findTunnel("tupd")
	if !ok {
		t.Fatal("tunnel missing")
	}
	if got.Enabled {
		t.Fatalf("UpdateTunnel 不得把 Enabled=true 写回: %+v", got)
	}
	if got.Name != "new" || got.TargetPort != 8080 {
		t.Fatalf("字段更新未生效: %+v", got)
	}
}

// M2：同步规则 ID 白名单校验、空 ID 由后端生成、显式 ID 去重。
func TestCreateSyncRuleValidatesAndNormalizesID(t *testing.T) {
	a := newTestApp(t)
	if _, err := a.CreateSyncRule(config.SyncRule{
		ID: "../evil", Host: "prod-01", Kind: "dir", RemotePath: "/r", LocalPath: "/l", PollIntervalS: 5,
	}); err == nil {
		t.Fatal("含路径穿越的同步规则 ID 必须被拒绝")
	}
	if len(a.ListSyncRules()) != 0 {
		t.Fatal("被拒绝的规则不得入库")
	}
	created, err := a.CreateSyncRule(config.SyncRule{
		Host: "prod-01", Kind: "dir", RemotePath: "/r", LocalPath: "/l", PollIntervalS: 5,
	})
	if err != nil || created.ID == "" {
		t.Fatalf("空 ID 应由后端生成: %+v err=%v", created, err)
	}
	explicit, err := a.CreateSyncRule(config.SyncRule{
		ID: "  spaced_id-1  ", Host: "prod-01", Kind: "dir", RemotePath: "/r2", LocalPath: "/l", PollIntervalS: 5,
	})
	if err != nil || explicit.ID != "spaced_id-1" {
		t.Fatalf("显式 ID 应去首尾空白并通过白名单: %+v err=%v", explicit, err)
	}
	if _, err := a.CreateSyncRule(config.SyncRule{
		ID: "spaced_id-1", Host: "prod-01", Kind: "dir", RemotePath: "/r3", LocalPath: "/l", PollIntervalS: 5,
	}); err == nil {
		t.Fatal("重复的显式 ID 必须被拒绝")
	}
}

// M2：UpdateSyncRule 必须校验 ID、调用 Normalize、并做排除自身的去重。
func TestUpdateSyncRuleNormalizeAndDedup(t *testing.T) {
	a := newTestApp(t)
	r1 := config.SyncRule{ID: "r1", Host: "prod", Kind: "dir", RemotePath: "/r1", LocalPath: "/l1", PollIntervalS: 5}
	r2 := config.SyncRule{ID: "r2", Host: "prod", Kind: "dir", RemotePath: "/r2", LocalPath: "/l2", PollIntervalS: 5}
	if _, err := a.CreateSyncRule(r1); err != nil {
		t.Fatal(err)
	}
	if _, err := a.CreateSyncRule(r2); err != nil {
		t.Fatal(err)
	}
	// 与 r1 完全同键的更新必须被拒绝（排除自身后仍撞 r1）。
	dup := r2
	dup.RemotePath, dup.LocalPath = r1.RemotePath, r1.LocalPath
	if err := a.UpdateSyncRule(dup); err == nil {
		t.Fatal("UpdateSyncRule 必须拒绝与其它规则完全相同的配置")
	}
	// 自身更新：不撞自己，且 Normalize 生效（Excludes=nil → 默认排除集）。
	self := r1
	self.Excludes = nil
	self.PollIntervalS = 9
	if err := a.UpdateSyncRule(self); err != nil {
		t.Fatalf("自身更新不应被判重复: %v", err)
	}
	got, ok := a.findSyncRule("r1")
	if !ok {
		t.Fatal("r1 missing")
	}
	if got.Excludes == nil || len(got.Excludes) == 0 || got.PollIntervalS != 9 {
		t.Fatalf("UpdateSyncRule 未调用 Normalize: %+v", got)
	}
	// 非法/空 ID 更新必须被拒绝。
	for _, id := range []string{"../x", "bad/id", "", "   "} {
		bad := self
		bad.ID = id
		if err := a.UpdateSyncRule(bad); err == nil {
			t.Fatalf("UpdateSyncRule 必须拒绝非法 ID %q", id)
		}
	}
	// 更新不存在的合法 ID → not found。
	missing := self
	missing.ID = "nope"
	if err := a.UpdateSyncRule(missing); err == nil {
		t.Fatal("更新不存在的规则必须报错")
	}
}

// M2：DeleteSyncRule 先校验 ID（防 ../ 越界删文件），合法规则删除时清理状态文件。
func TestDeleteSyncRuleValidatesIDBeforePath(t *testing.T) {
	dir, _ := isolatedConfigPath(t)
	a := newTestApp(t)
	sd := stateDir()
	if err := os.MkdirAll(sd, 0700); err != nil {
		t.Fatal(err)
	}
	victim := filepath.Join(dir, "sshore", "victim.json")
	if err := os.WriteFile(victim, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteSyncRule("../../victim"); err == nil {
		t.Fatal("含 ../ 的 DeleteSyncRule ID 必须被拒绝")
	}
	if data, err := os.ReadFile(victim); err != nil || string(data) != "keep" {
		t.Fatalf("路径穿越防护失效，victim 被删/改: %v", err)
	}
	if err := a.DeleteSyncRule("../evil"); err == nil {
		t.Fatal("删除规则 ID 白名单校验必须生效")
	}
	// 合法规则：创建 → 写状态文件 → 删除 → 状态文件被清理。
	created, err := a.CreateSyncRule(config.SyncRule{ID: "good1", Host: "prod", Kind: "dir", RemotePath: "/r", LocalPath: t.TempDir(), PollIntervalS: 5})
	if err != nil {
		t.Fatal(err)
	}
	stateFile := filepath.Join(sd, "sync-"+created.ID+".json")
	if err := os.WriteFile(stateFile, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.DeleteSyncRule(created.ID); err != nil {
		t.Fatalf("DeleteSyncRule: %v", err)
	}
	if _, err := os.Stat(stateFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("删除规则应清理状态文件: %v", err)
	}
	if _, ok := a.findSyncRule(created.ID); ok {
		t.Fatal("规则应已从配置移除")
	}
}

// H7（app 层）：StopSyncRule 只改 Enabled，不覆盖其它字段；未运行规则仍幂等。
func TestStopSyncRuleFieldUpdatePreservesOtherFields(t *testing.T) {
	a := newTestApp(t)
	a.cfgMu.Lock()
	a.cfg.Syncs = []config.SyncRule{{
		ID: "rule-keep", Name: "保留名称", Host: "prod-01", Kind: "dir",
		RemotePath: "/r", LocalPath: "/l", PollIntervalS: 5, MaxDepth: 3, Enabled: true,
	}}
	a.cfgMu.Unlock()
	if err := a.StopSyncRule("rule-keep"); err != nil {
		t.Fatalf("StopSyncRule: %v", err)
	}
	got, ok := a.findSyncRule("rule-keep")
	if !ok {
		t.Fatal("StopSyncRule 不得删除规则")
	}
	if got.Enabled || got.Name != "保留名称" || got.MaxDepth != 3 || got.RemotePath != "/r" {
		t.Fatalf("StopSyncRule 覆盖了其它字段: %+v", got)
	}
}

// 新发现 #9：RenameLocal 目标已存在且任一方为目录时明确拒绝，绝不先删目标。
func TestRenameLocalRefusesDirectoryTargets(t *testing.T) {
	a := &App{}
	dir := t.TempDir()

	// 目录 → 已存在目录（目标内有 marker，绝不能被先删）
	srcDir := filepath.Join(dir, "srcD")
	dstDir := filepath.Join(dir, "dstD")
	if err := os.MkdirAll(srcDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dstDir, 0755); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(dstDir, "keep.txt")
	if err := os.WriteFile(marker, []byte("keep"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.RenameLocal(srcDir, dstDir); err == nil {
		t.Fatal("目录覆盖已存在目录必须被拒绝")
	} else if !strings.Contains(err.Error(), "拒绝覆盖") {
		t.Fatalf("错误信息应明确中文说明拒绝覆盖: %v", err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "keep" {
		t.Fatalf("目标目录被先删/改: %v", err)
	}
	if fi, err := os.Stat(srcDir); err != nil || !fi.IsDir() {
		t.Fatalf("源目录被移动/删除: %v", err)
	}

	// 文件 → 已存在目录
	srcFile := filepath.Join(dir, "srcFile.txt")
	if err := os.WriteFile(srcFile, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.RenameLocal(srcFile, dstDir); err == nil {
		t.Fatal("文件覆盖已存在目录必须被拒绝")
	} else if !strings.Contains(err.Error(), "拒绝覆盖") {
		t.Fatalf("错误信息应明确中文说明拒绝覆盖: %v", err)
	}
	if _, err := os.Stat(srcFile); err != nil {
		t.Fatalf("源文件不应被删: %v", err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("目标目录内容不应被删: %v", err)
	}

	// 目录 → 已存在文件
	dstFile := filepath.Join(dir, "dstFile.txt")
	if err := os.WriteFile(dstFile, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.RenameLocal(srcDir, dstFile); err == nil {
		t.Fatal("目录覆盖已存在文件必须被拒绝")
	} else if !strings.Contains(err.Error(), "拒绝覆盖") {
		t.Fatalf("错误信息应明确中文说明拒绝覆盖: %v", err)
	}
	if data, err := os.ReadFile(dstFile); err != nil || string(data) != "old" {
		t.Fatalf("目标文件被改: %v", err)
	}
	if fi, err := os.Stat(srcDir); err != nil || !fi.IsDir() {
		t.Fatalf("源目录不应被删: %v", err)
	}
}

// 新发现 #9：文件→文件保持 os.Rename 原子覆盖；目标不存在时正常改名。
func TestRenameLocalFileToFileAndNewPaths(t *testing.T) {
	a := &App{}
	dir := t.TempDir()
	src := filepath.Join(dir, "a.txt")
	dst := filepath.Join(dir, "b.txt")
	if err := os.WriteFile(src, []byte("new"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dst, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.RenameLocal(src, dst); err != nil {
		t.Fatalf("文件→文件覆盖应成功: %v", err)
	}
	if data, err := os.ReadFile(dst); err != nil || string(data) != "new" {
		t.Fatalf("文件→文件覆盖内容不对: %v %q", err, data)
	}
	if _, err := os.Stat(src); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("源文件应已移走: %v", err)
	}
	// 目标不存在：文件与目录都能正常改名。
	src2 := filepath.Join(dir, "c.txt")
	dst2 := filepath.Join(dir, "d.txt")
	if err := os.WriteFile(src2, []byte("x"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := a.RenameLocal(src2, dst2); err != nil {
		t.Fatalf("目标不存在改名失败: %v", err)
	}
	mvDir := filepath.Join(dir, "mvdir")
	if err := os.MkdirAll(mvDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := a.RenameLocal(mvDir, filepath.Join(dir, "moved")); err != nil {
		t.Fatalf("目录改名到不存在目标失败: %v", err)
	}
}

// 新发现 #8：DeleteLocal 安全闸门覆盖 UNC 根、扩展/设备路径根与大小写不敏感的 home。
func TestCheckDeletablePathRootsAndExtended(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	}
	bs := string(rune(92)) // 反斜杠，避免源码里的转义噪音
	unc := bs + bs + "server" + bs + "share"
	ext := bs + bs + "?" + bs
	dev := bs + bs + "." + bs
	rejected := []string{
		"",
		"   ",
		unc, unc + bs,
		"//server/share",
		"//server/share/",
		ext + "C:" + bs,
		ext + "C:",
		ext + "UNC" + bs + "server" + bs + "share",
		ext + "UNC" + bs + "server" + bs + "share" + bs,
		dev + "C:" + bs,
		dev + "PhysicalDrive0",
		"C:",
		"C:/",
		strings.ToUpper(home),
		home + string(filepath.Separator),
	}
	for _, p := range rejected {
		err := checkDeletablePath(p)
		if err == nil {
			t.Fatalf("%q 必须被拒绝", p)
		}
		if !strings.Contains(err.Error(), "拒绝删除") {
			t.Fatalf("%q 拒绝信息应含「拒绝删除」: %v", p, err)
		}
	}
	allowed := []string{
		home + string(filepath.Separator) + "sub",
		unc + bs + "sub",
		ext + "C:" + bs + "Users" + bs + "foo",
		ext + "UNC" + bs + "server" + bs + "share" + bs + "sub",
		"C:" + bs + "Users" + bs + "foo",
	}
	for _, p := range allowed {
		if err := checkDeletablePath(p); err != nil {
			t.Fatalf("%q 应被允许: %v", p, err)
		}
	}
	// DeleteLocal 入口同样要在 filepath.Abs 之前拦住原始 UNC/盘符根（跨平台一致）。
	for _, p := range []string{unc, "C:" + bs} {
		if err := (&App{}).DeleteLocal(p); err == nil {
			t.Fatalf("DeleteLocal(%q) 必须拒绝根路径", p)
		}
	}
}

// 新发现 #7（app 绑定侧）：SFTP 入口统一校验 host，禁止 '-' 开头等会被 ssh/sftp
// 当成选项的别名；合法 alias 仍可正常执行到后端。
func TestSftpBindingsRejectInvalidHost(t *testing.T) {
	a := appWithFakeSFTP(t, "")
	const bad = "-oProxyCommand=evil"
	if err := a.SftpConnect(bad); err == nil {
		t.Fatal("SftpConnect 必须拒绝非法 host")
	}
	if err := a.SftpDisconnect(bad); err == nil {
		t.Fatal("SftpDisconnect 必须拒绝非法 host")
	}
	if _, err := a.SftpList(bad, "", "/"); err == nil {
		t.Fatal("SftpList 必须拒绝非法 host")
	}
	if _, err := a.SftpHome(bad); err == nil {
		t.Fatal("SftpHome 必须拒绝非法 host")
	}
	if err := a.SftpGet("t1", bad, "", "/r", "/l", false, ""); err == nil {
		t.Fatal("SftpGet 必须拒绝非法 host")
	}
	if err := a.SftpPut("t1", bad, "", "/l", "/r", false, ""); err == nil {
		t.Fatal("SftpPut 必须拒绝非法 host")
	}
	if err := a.SftpRemove(bad, "", "/r"); err == nil {
		t.Fatal("SftpRemove 必须拒绝非法 host")
	}
	if err := a.SftpMkdir(bad, "", "/r"); err == nil {
		t.Fatal("SftpMkdir 必须拒绝非法 host")
	}
	if a.SftpProbe(bad) {
		t.Fatal("SftpProbe 对非法 host 必须返回 false")
	}
	if a.SftpConnected(bad) {
		t.Fatal("SftpConnected 对非法 host 必须返回 false")
	}
	if _, err := a.SftpSearch(RemoteSearchRequest{ID: "s1", Host: bad, Root: "/", Pattern: "x"}); err == nil {
		t.Fatal("SftpSearch 必须拒绝非法 host")
	}
	// 合法 alias 仍可执行到后端（批量假 runner 返回空 stdout，SftpGet 走既有成功路径）。
	if err := a.SftpGet("t-ok", "prod-db", "", "/r/a", "/l/a", false, ""); err != nil {
		t.Fatalf("合法 host 不应被误拒: %v", err)
	}
}
