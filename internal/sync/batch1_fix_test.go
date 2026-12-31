package sync

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sshore/internal/sftp"
	"sshore/internal/watch"
)

// C1：下载失败时不得预写 Remote* 基线，否则下轮对账误判未变而永久漏同步。
func TestBatch1AlignFailedDownloadDoesNotPrewriteRemote(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	lm := &scriptedListMany{tree: map[string][]sftp.Item{
		"/r": {{Name: "a.txt", Size: 5, ModTime: "2026-09-10 10:00"}},
	}}
	xf := &fakeXfer{remote: map[string]string{}} // 远端内容缺失 ⇒ 下载失败
	c, r := newEventCtrl(t, rule, lm.list, xf)

	c.align(r)
	if xf.calls != 3 {
		t.Fatalf("下载应重试 3 次，calls=%d", xf.calls)
	}
	r.state.With(func(d *StateFile) {
		if e := d.Entries["a.txt"]; e != nil {
			t.Fatalf("下载失败不得预写条目基线，得到 %+v", e)
		}
	})

	// 远端恢复后下一轮对账必须重新下载（而非因假基线跳过）。
	xf.mu.Lock()
	xf.remote["/r/a.txt"] = "hello"
	xf.mu.Unlock()
	c.align(r)
	if b, err := os.ReadFile(filepath.Join(local, "a.txt")); err != nil || string(b) != "hello" {
		t.Fatalf("失败后下一轮应对账重试下载，err=%v content=%q", err, string(b))
	}
	r.state.With(func(d *StateFile) {
		e := d.Entries["a.txt"]
		if e == nil || !e.HasLocal || e.RemoteSize != 5 || e.RemoteMTime != "2026-09-10 10:00" {
			t.Fatalf("成功后基线不正确：%+v", e)
		}
	})
}

// C1：冲突时不得预写本轮 Remote*，否则会绕过冲突保护。
func TestBatch1ApplyActionConflictDoesNotPrewriteRemote(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	lm := &scriptedListMany{tree: map[string][]sftp.Item{}}
	xf := &fakeXfer{remote: map[string]string{"/r/a.txt": "hello"}}
	c, r := newEventCtrl(t, rule, lm.list, xf)
	if err := os.WriteFile(filepath.Join(local, "a.txt"), []byte(strings.Repeat("x", 99)), 0644); err != nil {
		t.Fatal(err)
	}
	r.state.With(func(d *StateFile) {
		d.Entries["a.txt"] = &Entry{RemoteSize: 3, RemoteMTime: "old"}
	})

	c.applyOne(r, "a.txt", watch.KindWrite, &Entry{RemoteSize: 5, RemoteMTime: "new"})
	if xf.calls != 0 {
		t.Fatalf("冲突不得下载，calls=%d", xf.calls)
	}
	r.state.With(func(d *StateFile) {
		e := d.Entries["a.txt"]
		if e == nil || e.RemoteSize != 3 || e.RemoteMTime != "old" {
			t.Fatalf("冲突不得预写 Remote*，得到 %+v", e)
		}
	})
	if len(c.Conflicts(rule.ID)) != 1 {
		t.Fatalf("应产生 1 条冲突，得到 %+v", c.Conflicts(rule.ID))
	}
}

// C1：!HasLocal 的未完成条目即使远端元信息未变也须重试；冲突中的不重试。
func TestBatch1AlignRetriesIncompleteEntry(t *testing.T) {
	setup := func(t *testing.T, conflict bool) (*Ctrl, *ruleRuntime, string, *fakeXfer) {
		local := t.TempDir()
		rule := dirRule(local)
		lm := &scriptedListMany{tree: map[string][]sftp.Item{
			"/r": {{Name: "a.txt", Size: 5, ModTime: "2026-09-10 10:00"}},
		}}
		xf := &fakeXfer{remote: map[string]string{"/r/a.txt": "hello"}}
		c, r := newEventCtrl(t, rule, lm.list, xf)
		r.state.With(func(d *StateFile) {
			d.Entries["a.txt"] = &Entry{RemoteSize: 5, RemoteMTime: "2026-09-10 10:00"} // HasLocal=false
			if conflict {
				d.Conflicts = append(d.Conflicts, Conflict{RelPath: "a.txt"})
			}
		})
		return c, r, local, xf
	}
	t.Run("未完成条目重试", func(t *testing.T) {
		c, r, local, xf := setup(t, false)
		c.align(r)
		if xf.calls != 1 {
			t.Fatalf("未完成条目应重试下载，calls=%d", xf.calls)
		}
		if b, _ := os.ReadFile(filepath.Join(local, "a.txt")); string(b) != "hello" {
			t.Fatalf("重试后应落地，content=%q", string(b))
		}
	})
	t.Run("冲突中条目不重试", func(t *testing.T) {
		c, r, _, xf := setup(t, true)
		c.align(r)
		if xf.calls != 0 {
			t.Fatalf("冲突中条目不得由对账重复下载，calls=%d", xf.calls)
		}
	})
}

// H1：扫描不完整时 align 也不得清空尚未消费的 resolved/queue。
func TestBatch1AlignIncompleteScanPreservesResolved(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	lm := &scriptedListMany{tree: map[string][]sftp.Item{}} // 根未知 ⇒ Complete=false
	c, r := newEventCtrl(t, rule, lm.list, &fakeXfer{remote: map[string]string{}})
	r.mu.Lock()
	r.queue["a.txt"] = watch.KindWrite
	r.resolved = map[string]Action{"a.txt": ActionGet}
	r.mu.Unlock()

	c.align(r)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resolved["a.txt"] != ActionGet || r.queue["a.txt"] != watch.KindWrite {
		t.Fatalf("不完整扫描不得丢弃 resolved/queue，得到 resolved=%v queue=%v", r.resolved, r.queue)
	}
}

// H1 延伸：resetForConnection 保留 resolved 及其 queue 键，丢弃其它队列与挂起删除。
func TestBatch1ResetForConnectionPreservesResolved(t *testing.T) {
	c, rule, _ := newManualCtrl(t, nil, nil)
	r := attachRuntime(t, c, rule)
	r.mu.Lock()
	r.queue["a.txt"] = watch.KindWrite
	r.queue["stale.txt"] = watch.KindWrite
	r.resolved = map[string]Action{"a.txt": ActionSaveAs, "b.txt": ActionGet}
	r.pendingDel = []string{"stale.txt"}
	r.refreshDeleteFingerprint()
	r.mu.Unlock()

	r.resetForConnection()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.resolved["a.txt"] != ActionSaveAs || r.resolved["b.txt"] != ActionGet {
		t.Fatalf("重连不得丢弃未执行的 resolved：%v", r.resolved)
	}
	if r.queue["a.txt"] != watch.KindWrite || r.queue["b.txt"] != watch.KindWrite {
		t.Fatalf("resolved 对应 queue 键必须保留：%v", r.queue)
	}
	if _, ok := r.queue["stale.txt"]; ok {
		t.Fatalf("非裁决队列键应被清空：%v", r.queue)
	}
	if len(r.pendingDel) != 0 {
		t.Fatalf("挂起删除应被清空：%v", r.pendingDel)
	}
}

// H2：首轮硬拒绝后必须清空 pendingDel，避免事件路径 priorPending 恒 >=1 卡死。
func TestBatch1MaybeDeleteFirstRoundHardDenyClearsPending(t *testing.T) {
	lm := &scriptedListMany{tree: map[string][]sftp.Item{}}
	c, rule, _ := newManualCtrl(t, lm.list, &fakeXfer{remote: map[string]string{}})
	r := attachRuntime(t, c, rule)
	r.mu.Lock()
	r.firstRound = true
	r.pendingDel = []string{"gone.txt"}
	r.refreshDeleteFingerprint()
	r.stats.DeleteNeedsConfirm = true
	r.mu.Unlock()

	c.maybeDelete(r, 100)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.pendingDel) != 0 {
		t.Fatalf("硬拒绝后 pendingDel 必须清空，得到 %v", r.pendingDel)
	}
	if r.stats.DeleteFingerprint != "" || r.stats.DeleteNeedsConfirm {
		t.Fatalf("硬拒绝后指纹/可确认必须作废：%+v", r.stats)
	}
}

// H3：ConfirmDeletes 只入队；loop 消费（drainConfirmedDeletes）后才删除；已取消则不删。
func TestBatch1ConfirmDeletesEnqueuesForLoop(t *testing.T) {
	lm := &scriptedListMany{tree: map[string][]sftp.Item{}}
	c, rule, local := newManualCtrl(t, lm.list, &fakeXfer{remote: map[string]string{}})
	r := attachRuntime(t, c, rule)
	target := filepath.Join(local, "gone.txt")
	if err := os.WriteFile(target, []byte("doomed"), 0644); err != nil {
		t.Fatal(err)
	}
	st, err := osStat(target)
	if err != nil {
		t.Fatal(err)
	}
	r.state.With(func(d *StateFile) {
		d.Entries["gone.txt"] = &Entry{RemoteSize: st.Size, RemoteMTime: "t", LocalSize: st.Size, LocalMTime: st.ModTime, HasLocal: true}
	})
	r.mu.Lock()
	r.pendingDel = []string{"gone.txt"}
	r.refreshDeleteFingerprint()
	r.stats.DeleteNeedsConfirm = true
	fp := r.delFP
	r.mu.Unlock()

	if err := c.ConfirmDeletes(rule.ID, fp); err != nil {
		t.Fatalf("确认应成功入队: %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("ConfirmDeletes 返回后不得直接删除: %v", err)
	}
	r.mu.Lock()
	if len(r.confirmedDel) != 1 || r.confirmedDel[0] != "gone.txt" || len(r.pendingDel) != 0 {
		t.Fatalf("确认批次应挂到 confirmedDel，得到 confirmedDel=%v pendingDel=%v", r.confirmedDel, r.pendingDel)
	}
	r.mu.Unlock()
	c.drainConfirmedDeletes(r)
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("loop 消费后应删除，stat err=%v", err)
	}
}

// H3：已取消（Stop）时 drainConfirmedDeletes 不得执行删除。
func TestBatch1DrainConfirmedDeletesChecksCanceled(t *testing.T) {
	lm := &scriptedListMany{tree: map[string][]sftp.Item{}}
	c, rule, local := newManualCtrl(t, lm.list, &fakeXfer{remote: map[string]string{}})
	r := attachRuntime(t, c, rule)
	target := filepath.Join(local, "gone.txt")
	if err := os.WriteFile(target, []byte("doomed"), 0644); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.confirmedDel = []string{"gone.txt"}
	r.mu.Unlock()
	r.stopSignals() // 模拟 Stop：isCanceled() == true
	c.drainConfirmedDeletes(r)
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("已取消时不得删除: %v", err)
	}
}

// Stop 超时：waitLoopDone 超时后保留 c.run[id]，后续 Start 必须被占用态拒绝。
func TestBatch1StopTimeoutRetainsRunEntry(t *testing.T) {
	c, rule, _ := newManualCtrl(t, nil, nil)
	r := attachRuntime(t, c, rule)
	r.done = make(chan struct{}) // 永不关闭 ⇒ waitLoopDone 必超时
	// 恢复 stopWaitTimeout 期间的等待（5s），这是本用例的固有成本。
	if err := c.Stop(rule.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if _, ok := c.run[rule.ID]; !ok {
		t.Fatal("Stop 超时后必须保留 c.run[id]（占用态）")
	}
	if err := c.Start(rule); err == nil {
		t.Fatal("占用态保留期间 Start 必须被拒绝，避免第二个并发 loop")
	}
	close(r.done)
	if err := c.Stop(rule.ID); err != nil {
		t.Fatalf("loop 退出后 Stop: %v", err)
	}
	if _, ok := c.run[rule.ID]; ok {
		t.Fatal("loop 退出后运行表登记应被摘除")
	}
}

// Stop 超时后旧 loop 延迟退出：无需再次 Stop，loop goroutine 的 defer 应自清理
// c.run 占用态，使再次 Start 可成功启动。
func TestBatch1StopTimeoutLoopExitSelfCleansRunEntry(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	rule.PollIntervalS = 1
	lm := &blockingListMany{blockAt: 2, entered: make(chan struct{}), release: make(chan struct{})}
	c := NewCtrl(Deps{
		ListMany: lm.list, Transfer: &fakeXfer{remote: map[string]string{}},
		StateDir: t.TempDir(), After: func(time.Duration) <-chan struct{} { return nil },
	})
	if err := c.Start(rule); err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case <-lm.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("对账 ListMany 未开始")
	}
	// loop 阻塞在不可取消的 ListMany 上，Stop 必超时（5s）并保留占用态。
	if err := c.Stop(rule.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	hasRun := func() bool {
		c.mu.Lock()
		defer c.mu.Unlock()
		_, ok := c.run[rule.ID]
		return ok
	}
	if !hasRun() {
		t.Fatal("Stop 超时后必须保留 c.run[id]（占用态）")
	}
	// 解除阻塞：旧 loop 应自行退出并通过 defer 清理登记，无需再次 Stop。
	close(lm.release)
	deadline := time.Now().Add(5 * time.Second)
	for hasRun() && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if hasRun() {
		t.Fatal("旧 loop 退出后 c.run[id] 应被 defer 自清理（无需再次 Stop）")
	}
	if err := c.Start(rule); err != nil {
		t.Fatalf("旧 loop 自清理后再次 Start 必须成功: %v", err)
	}
	defer c.Stop(rule.ID)
}

// User 校验：非空 User 禁止空白/控制字符/%/路径分隔符/- 前缀。
func TestBatch1ValidateSyncRuleUser(t *testing.T) {
	for _, u := range []string{"", "alice", "user-1", "user.name", "root"} {
		r := validRule()
		r.User = u
		if err := ValidateSyncRule(r); err != nil {
			t.Fatalf("合法 User %q 被拒: %v", u, err)
		}
	}
	for _, u := range []string{"-root", "a b", "a\tb", "a\nb", "a%b", "a/b", `a\b`, "a\x01b"} {
		r := validRule()
		r.User = u
		if err := ValidateSyncRule(r); err == nil {
			t.Fatalf("非法 User %q 必须被拒绝", u)
		}
	}
}

// L4：Start 的状态路径用 filepath.Join 拼装。
func TestBatch1StartStatePathUsesFilepathJoin(t *testing.T) {
	local := t.TempDir()
	lm := &scriptedListMany{tree: map[string][]sftp.Item{"/r": {}}}
	c := NewCtrl(Deps{ListMany: lm.list, Transfer: &fakeXfer{remote: map[string]string{}}, StateDir: t.TempDir(),
		After: func(time.Duration) <-chan struct{} { return nil }})
	rule := dirRule(local)
	if err := c.Start(rule); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer c.Stop(rule.ID)
	c.mu.Lock()
	r := c.run[rule.ID]
	c.mu.Unlock()
	if r == nil {
		t.Fatal("Start 后应有运行登记")
	}
	want := filepath.Join(c.d.StateDir, "sync-"+rule.ID+".json")
	if r.state.Path() != want {
		t.Fatalf("statePath 应为 filepath.Join 拼装的 %q，得到 %q", want, r.state.Path())
	}
}
