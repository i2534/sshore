package sync

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"sshore/internal/config"
	"sshore/internal/osutil"
	"sshore/internal/sftp"
	"sshore/internal/watch"
)

// —— H2 / 新发现 #5：删除闸门跨路径回归 ——

// align 以相对阈值挂起待确认批次后，后续任意文件事件不得用 maybeDelete(-1) 放行。
func TestDeleteGateEventDoesNotBypassSuspendedAlignBatch(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	rule.MirrorDelete = true
	lm := &scriptedListMany{tree: map[string][]sftp.Item{}}
	xf := &fakeXfer{remote: map[string]string{}}
	c, r := newEventCtrl(t, rule, lm.list, xf)

	for _, name := range []string{"keep.txt", "gone.txt"} {
		if err := os.WriteFile(filepath.Join(local, name), []byte("abc"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	keepSt, _ := osStat(filepath.Join(local, "keep.txt"))
	goneSt, _ := osStat(filepath.Join(local, "gone.txt"))
	r.state.With(func(d *StateFile) {
		d.Entries["keep.txt"] = &Entry{RemoteSize: 3, RemoteMTime: "2026-09-10 10:00", LocalSize: keepSt.Size, LocalMTime: keepSt.ModTime, HasLocal: true}
		d.Entries["gone.txt"] = &Entry{RemoteSize: 3, RemoteMTime: "2026-09-10 10:00", LocalSize: goneSt.Size, LocalMTime: goneSt.ModTime, HasLocal: true}
	})
	// 远端只剩 keep.txt：gone.txt 缺席 ⇒ 待删 1；现存 1 + 待删 1 ⇒ n*2 >= PrevCount，
	// 命中相对阈值挂起（n=1<10，不走绝对阈值）。
	lm.set("/r", sftp.Item{Name: "keep.txt", Size: 3, ModTime: "2026-09-10 10:00"})
	lm.set("/r/keep.txt", sftp.Item{Name: "keep.txt", Size: 3, ModTime: "2026-09-10 10:00"})
	c.align(r)
	st := c.Stats()[rule.ID]
	if !st.DeleteNeedsConfirm || st.DeletePending != 1 {
		t.Fatalf("前置：align 应挂起 1 条待删并标记可确认，得到 %+v", st)
	}

	// 再来一个普通写入事件（元信息与基线一致 ⇒ 跳过），不得借机放行挂起批次。
	driveEvent(t, c, r, watch.Event{RelPath: "keep.txt", Kind: watch.KindWrite})
	if _, err := os.Stat(filepath.Join(local, "gone.txt")); err != nil {
		t.Fatalf("H2：普通事件不得绕过删除确认闸门删除 gone.txt: %v", err)
	}
	if st := c.Stats()[rule.ID]; !st.DeleteNeedsConfirm || st.DeletePending != 1 {
		t.Fatalf("普通事件后挂起批次必须保持不变，得到 %+v", st)
	}

	// 再收到另一条删除事件：仍绝不能以 CountKnown=false 自动执行旧批次。
	if err := os.WriteFile(filepath.Join(local, "other.txt"), []byte("abc"), 0644); err != nil {
		t.Fatal(err)
	}
	otherSt, _ := osStat(filepath.Join(local, "other.txt"))
	r.state.With(func(d *StateFile) {
		d.Entries["other.txt"] = &Entry{RemoteSize: 3, RemoteMTime: "t", LocalSize: otherSt.Size, LocalMTime: otherSt.ModTime, HasLocal: true}
	})
	driveEvent(t, c, r, watch.Event{RelPath: "other.txt", Kind: watch.KindDelete})
	if _, err := os.Stat(filepath.Join(local, "gone.txt")); err != nil {
		t.Fatalf("H2：删除事件不得放行已挂起的 gone.txt: %v", err)
	}
	if _, err := os.Stat(filepath.Join(local, "other.txt")); err != nil {
		t.Fatalf("H2：已挂起等待确认时新删除事件也不得自动执行: %v", err)
	}
	if st := c.Stats()[rule.ID]; !st.DeleteNeedsConfirm {
		t.Fatalf("新删除只应并入挂起清单并保持可确认，得到 %+v", st)
	}
}

// 不完整扫描必须清空旧 pendingDel 并冻结删除；随后事件不能自动删除旧/新文件。
func TestIncompleteAlignClearsPendingAndFreezesEventDelete(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	rule.MirrorDelete = true
	lm := &scriptedListMany{tree: map[string][]sftp.Item{}} // 根未知 ⇒ 扫描不完整
	c, r := newEventCtrl(t, rule, lm.list, &fakeXfer{remote: map[string]string{}})
	for _, name := range []string{"gone.txt", "other.txt"} {
		if err := os.WriteFile(filepath.Join(local, name), []byte("abc"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	goneSt, _ := osStat(filepath.Join(local, "gone.txt"))
	otherSt, _ := osStat(filepath.Join(local, "other.txt"))
	r.state.With(func(d *StateFile) {
		d.Entries["gone.txt"] = &Entry{RemoteSize: 3, RemoteMTime: "t", LocalSize: goneSt.Size, LocalMTime: goneSt.ModTime, HasLocal: true}
		d.Entries["other.txt"] = &Entry{RemoteSize: 3, RemoteMTime: "t", LocalSize: otherSt.Size, LocalMTime: otherSt.ModTime, HasLocal: true}
	})
	r.mu.Lock()
	r.pendingDel = []string{"gone.txt"}
	r.refreshDeleteFingerprint()
	r.stats.DeleteNeedsConfirm = true
	r.mu.Unlock()

	c.align(r) // 不完整：清空 pendingDel + 冻结删除
	st := c.Stats()[rule.ID]
	if st.DeletePending != 0 || st.DeleteFingerprint != "" || st.DeleteNeedsConfirm {
		t.Fatalf("不完整扫描后必须清空挂起清单/指纹/可确认标记，得到 %+v", st)
	}
	r.mu.Lock()
	blocked := r.blockDels
	r.mu.Unlock()
	if !blocked {
		t.Fatal("不完整扫描后必须冻结删除")
	}

	// 事件路径的删除必须被冻结闸门硬拒绝，旧 pendingDel 也不得复活。
	driveEvent(t, c, r, watch.Event{RelPath: "other.txt", Kind: watch.KindDelete})
	for _, name := range []string{"gone.txt", "other.txt"} {
		if _, err := os.Stat(filepath.Join(local, name)); err != nil {
			t.Fatalf("%s 不得被冻结期间的事件删除: %v", name, err)
		}
	}
	got := c.Stats()[rule.ID]
	if got.DeleteNeedsConfirm {
		t.Fatalf("冻结拒绝的批次绝不能标记可确认，得到 %+v", got)
	}
	// H2：硬拒绝必须清空 pendingDel（否则 priorPending 恒 >=1，事件路径永久卡死）。
	// 下一轮完整对账会重新评估删除候选，无需残留旧清单。
	if got.DeletePending != 0 || got.DeleteFingerprint != "" {
		t.Fatalf("硬拒绝后挂起清单/指纹必须清空，得到 %+v", got)
	}
}

// drainQueue 只处理本批新产生的删除：批前遗留 pendingDel 不得被新事件连坐执行。
func TestDrainQueueOnlyHandlesNewDeletesInBatch(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	rule.MirrorDelete = true
	lm := &scriptedListMany{tree: map[string][]sftp.Item{}}
	c, r := newEventCtrl(t, rule, lm.list, &fakeXfer{remote: map[string]string{}})
	for _, name := range []string{"old.txt", "new.txt"} {
		if err := os.WriteFile(filepath.Join(local, name), []byte("abc"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	oldSt, _ := osStat(filepath.Join(local, "old.txt"))
	newSt, _ := osStat(filepath.Join(local, "new.txt"))
	r.state.With(func(d *StateFile) {
		d.Entries["old.txt"] = &Entry{RemoteSize: 3, RemoteMTime: "t", LocalSize: oldSt.Size, LocalMTime: oldSt.ModTime, HasLocal: true}
		d.Entries["new.txt"] = &Entry{RemoteSize: 3, RemoteMTime: "t", LocalSize: newSt.Size, LocalMTime: newSt.ModTime, HasLocal: true}
	})
	r.mu.Lock()
	r.pendingDel = []string{"old.txt"}
	r.refreshDeleteFingerprint()
	r.stats.DeleteNeedsConfirm = false
	r.mu.Unlock()

	driveEvent(t, c, r, watch.Event{RelPath: "new.txt", Kind: watch.KindDelete})
	for _, name := range []string{"old.txt", "new.txt"} {
		if _, err := os.Stat(filepath.Join(local, name)); err != nil {
			t.Fatalf("批前遗留 pendingDel 存在时，本批新删除不得自动执行（%s）: %v", name, err)
		}
	}
}

// —— H3：事件路径 diff / keep_local / KindDelete 远端仍存在 ——

// keep_local 裁决后的同路径重复/延迟写事件不得覆盖本地保留文件；远端真的变化时仍应更新。
func TestKeepLocalThenDuplicateEventDoesNotOverwrite(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	lm := &scriptedListMany{tree: map[string][]sftp.Item{
		"/r/a.txt": {{Name: "a.txt", Size: 5, ModTime: "2026-09-10 10:00"}},
	}}
	xf := &fakeXfer{remote: map[string]string{"/r/a.txt": "hello"}}
	if err := os.WriteFile(filepath.Join(local, "a.txt"), []byte("local content"), 0644); err != nil {
		t.Fatal(err)
	}
	c, r := newEventCtrl(t, rule, lm.list, xf)

	driveEvent(t, c, r, watch.Event{RelPath: "a.txt", Kind: watch.KindWrite})
	if len(c.Conflicts(rule.ID)) != 1 {
		t.Fatalf("前置：应产生冲突，得到 %+v", c.Conflicts(rule.ID))
	}
	st, _ := osStat(filepath.Join(local, "a.txt"))
	if err := c.ResolveConflict(rule.ID, "a.txt", ConflictKeepLocal, st); err != nil {
		t.Fatalf("keep_local: %v", err)
	}

	// 重复事件：远端元信息与 ent.Remote* 一致且已有基线 ⇒ 跳过，不覆盖本地。
	driveEvent(t, c, r, watch.Event{RelPath: "a.txt", Kind: watch.KindWrite})
	if xf.calls != 0 {
		t.Fatalf("H3：keep_local 后重复事件不得重新下载，calls=%d", xf.calls)
	}
	if b, _ := os.ReadFile(filepath.Join(local, "a.txt")); string(b) != "local content" {
		t.Fatalf("H3：keep_local 后重复事件覆盖了本地文件，content=%q", string(b))
	}
	if cs := c.Conflicts(rule.ID); len(cs) != 0 {
		t.Fatalf("重复事件不得刷出新冲突，得到 %+v", cs)
	}

	// 护栏：远端真的变了（元信息变化）仍须按规范由远端覆盖（keep_local 只保护当次）。
	lm.set("/r/a.txt", sftp.Item{Name: "a.txt", Size: 11, ModTime: "2026-09-10 11:00"})
	xf.mu.Lock()
	xf.remote["/r/a.txt"] = "hello world"
	xf.mu.Unlock()
	driveEvent(t, c, r, watch.Event{RelPath: "a.txt", Kind: watch.KindWrite})
	waitFileContent(t, filepath.Join(local, "a.txt"), "hello world")
	if xf.calls != 1 {
		t.Fatalf("远端元信息变化后应下载一次，calls=%d", xf.calls)
	}
}

// KindDelete 事件发生时若远端元信息仍存在，必须按写入处理而非删除。
func TestDeleteEventWithRemoteMetadataStillPresentIsWrite(t *testing.T) {
	seed := func(t *testing.T, remoteSize int64, remoteMTime string) (*Ctrl, *ruleRuntime, string, *fakeXfer, *scriptedListMany) {
		t.Helper()
		local := t.TempDir()
		rule := dirRule(local)
		rule.MirrorDelete = true
		lm := &scriptedListMany{tree: map[string][]sftp.Item{
			"/r/a.txt": {{Name: "a.txt", Size: remoteSize, ModTime: remoteMTime}},
		}}
		xf := &fakeXfer{remote: map[string]string{"/r/a.txt": "remote new content"}}
		target := filepath.Join(local, "a.txt")
		if err := os.WriteFile(target, []byte("abc"), 0644); err != nil {
			t.Fatal(err)
		}
		st, _ := osStat(target)
		c, r := newEventCtrl(t, rule, lm.list, xf)
		r.state.With(func(d *StateFile) {
			d.Entries["a.txt"] = &Entry{RemoteSize: 3, RemoteMTime: "t1", LocalSize: st.Size, LocalMTime: st.ModTime, HasLocal: true}
		})
		return c, r, target, xf, lm
	}

	t.Run("元信息一致：跳过且不删", func(t *testing.T) {
		c, r, target, xf, _ := seed(t, 3, "t1")
		driveEvent(t, c, r, watch.Event{RelPath: "a.txt", Kind: watch.KindDelete})
		if b, _ := os.ReadFile(target); string(b) != "abc" {
			t.Fatalf("远端仍存在且元信息未变时不得删除/覆盖本地，content=%q", string(b))
		}
		if xf.calls != 0 {
			t.Fatalf("元信息一致不应下载，calls=%d", xf.calls)
		}
	})

	t.Run("元信息变化：按写入下载而非删除", func(t *testing.T) {
		c, r, target, xf, _ := seed(t, 19, "t2")
		driveEvent(t, c, r, watch.Event{RelPath: "a.txt", Kind: watch.KindDelete})
		if b, err := os.ReadFile(target); err != nil || string(b) != "remote new content" {
			t.Fatalf("H3：远端文件仍存在时应按写入下载，err=%v content=%q", err, string(b))
		}
		if xf.calls != 1 {
			t.Fatalf("应下载一次，calls=%d", xf.calls)
		}
	})

	t.Run("远端确实不存在：照常镜像删除", func(t *testing.T) {
		c, r, target, _, lm := seed(t, 3, "t1")
		lm.del("/r/a.txt")
		driveEvent(t, c, r, watch.Event{RelPath: "a.txt", Kind: watch.KindDelete})
		if _, err := os.Stat(target); !os.IsNotExist(err) {
			t.Fatalf("远端已删且本地未改时应镜像删除，stat err=%v", err)
		}
	})
}

// H1：全量对账不得丢弃尚未消费的用户裁决（r.resolved 及其对应 r.queue 键）。
// pendingDel 由本轮扫描重算（空快照 ⇒ 无删除候选），可确认标记随之作废。
func TestAlignPreservesUnconsumedResolved(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	lm := &scriptedListMany{tree: map[string][]sftp.Item{"/r": {}}}
	c, r := newEventCtrl(t, rule, lm.list, &fakeXfer{remote: map[string]string{}})
	r.mu.Lock()
	r.queue["stale.txt"] = watch.KindWrite
	if r.resolved == nil {
		r.resolved = map[string]Action{}
	}
	r.resolved["stale.txt"] = ActionGet
	r.pendingDel = []string{"stale.txt"}
	r.refreshDeleteFingerprint()
	r.stats.DeleteNeedsConfirm = true
	r.mu.Unlock()

	c.align(r)
	r.mu.Lock()
	q, res, pend := len(r.queue), len(r.resolved), len(r.pendingDel)
	_, qKept := r.queue["stale.txt"]
	act, resKept := r.resolved["stale.txt"]
	r.mu.Unlock()
	if q != 1 || !qKept || res != 1 || !resKept || act != ActionGet {
		t.Fatalf("align 不得丢失未消费的 resolved/queue，得到 queue=%d resolved=%d pend=%d", q, res, pend)
	}
	if pend != 0 {
		t.Fatalf("本轮重算后 pendingDel 应为 0，得到 %d", pend)
	}
	if c.Stats()[rule.ID].DeleteNeedsConfirm {
		t.Fatalf("重算后不得保留陈旧可确认标记: %+v", c.Stats()[rule.ID])
	}
}

// —— H7：Start/Stop 生命周期与在飞传输取消 ——

func TestStartConcurrentReservesSingleSlot(t *testing.T) {
	local := t.TempDir()
	lm := &scriptedListMany{tree: map[string][]sftp.Item{"/r": {}}}
	rule := dirRule(local)
	c := NewCtrl(Deps{
		ListMany: lm.list, Transfer: &fakeXfer{remote: map[string]string{}},
		StateDir: t.TempDir(), After: func(time.Duration) <-chan struct{} { return nil },
	})
	const n = 8
	var wg sync.WaitGroup
	start := make(chan struct{})
	errs := make([]error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			errs[i] = c.Start(rule)
		}(i)
	}
	close(start)
	wg.Wait()
	okCount := 0
	for _, err := range errs {
		if err == nil {
			okCount++
		}
	}
	if okCount != 1 {
		t.Fatalf("并发 Start 只能有 1 个成功，得到 %d（errs=%v）", okCount, errs)
	}
	defer c.Stop(rule.ID)
	if st := c.States()[rule.ID]; st == "" {
		t.Fatal("成功占位的规则应在运行表中")
	}
}

type blockingXfer struct {
	entered chan struct{}
	release chan struct{}
	once    sync.Once

	mu    sync.Mutex
	calls int
}

func (b *blockingXfer) Get(host, user, remote, local string) error {
	b.mu.Lock()
	b.calls++
	b.mu.Unlock()
	b.once.Do(func() { close(b.entered) })
	<-b.release
	return os.WriteFile(local, []byte("hello"), 0644)
}

// Stop 必须取消在飞下载并等待 loop 退出；被取消的下载绝不能 rename 到目标。
func TestStopCancelsInFlightTransferAndWaitsLoop(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	lm := &scriptedListMany{tree: map[string][]sftp.Item{
		"/r": {{Name: "a.txt", Size: 5, ModTime: "2026-09-10 10:00"}},
	}}
	xf := &blockingXfer{entered: make(chan struct{}), release: make(chan struct{})}
	c := NewCtrl(Deps{
		ListMany: lm.list, Transfer: xf, StateDir: t.TempDir(),
		After: func(time.Duration) <-chan struct{} { return nil },
	})
	if err := c.Start(rule); err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case <-xf.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("下载未开始")
	}

	stopDone := make(chan error, 1)
	started := time.Now()
	go func() { stopDone <- c.Stop(rule.ID) }()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
		if elapsed := time.Since(started); elapsed > 2*time.Second {
			t.Fatalf("Stop 应立即取消在飞传输并在有界时间内返回，实际耗时 %s", elapsed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Stop 未取消在飞传输（被 Get 阻塞）")
	}
	target := filepath.Join(local, "a.txt")
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("被取消的下载绝不能落盘到目标，stat err=%v", err)
	}
	close(xf.release)
	// 底层 Get 结束后清理临时文件，目录应回到空。
	waitFor(t, 3*time.Second, func() bool {
		ents, _ := os.ReadDir(local)
		return len(ents) == 0
	}, "被取消传输的临时文件未清理")
}

type blockingListMany struct {
	mu          sync.Mutex
	calls       int
	blockAt     int
	entered     chan struct{}
	release     chan struct{}
	enteredOnce sync.Once
}

func (b *blockingListMany) list(host, user string, paths []string) (map[string][]sftp.Item, error) {
	b.mu.Lock()
	b.calls++
	n := b.calls
	b.mu.Unlock()
	if n == b.blockAt {
		b.enteredOnce.Do(func() { close(b.entered) })
		<-b.release
	}
	res := map[string][]sftp.Item{}
	for _, p := range paths {
		if p == "/r" {
			res[p] = []sftp.Item{}
		}
	}
	return res, nil
}

// Stop 必须等待 loop 退出（有界）：loop 阻塞在不可取消的 ListMany 时，Stop 在
// 释放前不得提前返回；释放后应尽快返回且不再继续处理（不再调用 ListMany）。
func TestStopWaitsForLoopExit(t *testing.T) {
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

	stopDone := make(chan error, 1)
	go func() { stopDone <- c.Stop(rule.ID) }()
	select {
	case <-stopDone:
		t.Fatal("loop 仍阻塞在 ListMany 时 Stop 不得提前返回（必须等待 loop 退出）")
	case <-time.After(150 * time.Millisecond):
	}
	if st := c.States()[rule.ID]; st == "" {
		t.Fatal("Stop 等待 loop 期间规则不应从运行表消失")
	}
	close(lm.release)
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("释放 ListMany 后 Stop 未在 3s 内返回")
	}
	lm.mu.Lock()
	calls := lm.calls
	lm.mu.Unlock()
	if calls != 2 {
		t.Fatalf("Stop 后 loop 不得继续处理（ListMany 应停在 2 次），得到 %d", calls)
	}
	if st := c.States()[rule.ID]; st != "" {
		t.Fatalf("Stop 返回后规则应已移出运行表，得到 %q", st)
	}
}

// —— M1：StateStore.Flush 串行化 ——

func TestFlushSerializesOldSnapshotWrite(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sync-abc.json")
	fp := Fingerprint{Host: "h", Kind: "dir", RemoteRoot: "/r", LocalRoot: "/l"}
	s := NewStateStore(path, fp)
	if err := s.Load(); err != nil {
		t.Fatal(err)
	}
	snapshotTaken := make(chan struct{})
	releaseFirst := make(chan struct{})
	var first int32 = 1
	s.afterSnapshot = func() {
		if atomic.CompareAndSwapInt32(&first, 1, 0) {
			close(snapshotTaken)
			<-releaseFirst
		}
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.With(func(d *StateFile) { d.Entries["k"] = &Entry{RemoteSize: 1} })
		if err := s.Flush(); err != nil {
			t.Errorf("flush1: %v", err)
		}
	}()
	<-snapshotTaken // T1 已取到旧快照并卡在写盘前（仍占 flushMu）
	s.With(func(d *StateFile) { d.Entries["k"] = &Entry{RemoteSize: 2} })
	flush2Done := make(chan error, 1)
	wg.Add(1)
	go func() {
		defer wg.Done()
		flush2Done <- s.Flush()
	}()
	// 若 Flush 未串行化，T2 会在这里直接写盘（新快照先落地），随后 T1 的旧快照
	// rename 覆盖它。给 T2 充分时间抢跑。
	time.Sleep(80 * time.Millisecond)
	close(releaseFirst)
	wg.Wait()
	if err := <-flush2Done; err != nil {
		t.Fatalf("flush2: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var got StateFile
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if e := got.Entries["k"]; e == nil || e.RemoteSize != 2 {
		t.Fatalf("M1：较新的快照必须最终落盘（RemoteSize=2），得到 %+v", e)
	}
}

// —— M5：~ 路径解析与延迟指纹绑定 ——

func TestDeferredStateStorePreservesFileUntilBound(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "sync-tilde.json")
	fpOld := Fingerprint{Host: "h", Kind: "dir", RemoteRoot: "/home/a/conf", LocalRoot: "/l", MaxDepth: 0}
	old := NewStateStore(path, fpOld)
	if err := old.Load(); err != nil {
		t.Fatal(err)
	}
	old.With(func(d *StateFile) { d.Entries["a.txt"] = &Entry{RemoteSize: 1, HasLocal: true} })
	if err := old.Flush(); err != nil {
		t.Fatal(err)
	}
	rawBefore, _ := os.ReadFile(path)

	d := NewDeferredStateStore(path)
	if err := d.Load(); err != nil {
		t.Fatal(err)
	}
	// 延迟绑定时 Load 必须保留旧数据（指纹暂时无法校验）。
	d.With(func(d *StateFile) {
		if d.Entries["a.txt"] == nil {
			t.Fatal("延迟加载必须保留旧基线条目")
		}
		d.Entries["b.txt"] = &Entry{RemoteSize: 2}
	})
	// 绑定前 Flush 必须 no-op：绝不能用未解析/空状态覆盖旧文件。
	if err := d.Flush(); err != nil {
		t.Fatal(err)
	}
	rawAfter, _ := os.ReadFile(path)
	if string(rawAfter) != string(rawBefore) {
		t.Fatalf("未绑定指纹时 Flush 不得改写状态文件：\nbefore=%s\nafter=%s", rawBefore, rawAfter)
	}
	if d.BindFingerprint(fpOld) {
		t.Fatal("Home 未变化（指纹一致）时不应重建基线")
	}
	if err := d.Flush(); err != nil {
		t.Fatal(err)
	}
	reloaded := NewStateStore(path, fpOld)
	if err := reloaded.Load(); err != nil {
		t.Fatal(err)
	}
	reloaded.With(func(d *StateFile) {
		if d.Entries["a.txt"] == nil || d.Entries["b.txt"] == nil {
			t.Fatalf("同指纹绑定应保留旧基线并落盘新条目，得到 %+v", d.Entries)
		}
	})

	// Home 变化：指纹失配 ⇒ 重建空基线，旧条目消失。
	fpNew := fpOld
	fpNew.RemoteRoot = "/home/b/conf"
	d2 := NewDeferredStateStore(path)
	if err := d2.Load(); err != nil {
		t.Fatal(err)
	}
	d2.With(func(d *StateFile) {
		if d.Entries["a.txt"] == nil {
			t.Fatal("Bind 前仍应看到旧文件数据")
		}
	})
	if !d2.BindFingerprint(fpNew) {
		t.Fatal("Home 变化必须触发基线重建")
	}
	if err := d2.Flush(); err != nil {
		t.Fatal(err)
	}
	empty := NewStateStore(path, fpNew)
	if err := empty.Load(); err != nil {
		t.Fatal(err)
	}
	empty.With(func(d *StateFile) {
		if len(d.Entries) != 0 {
			t.Fatalf("Home 变化后旧基线必须清空，得到 %+v", d.Entries)
		}
	})
}

// ~/... 规则：连接尝试开头解析 home，运行期 Detect/ListMany/Transfer/fetchMeta 全用
// 解析后的绝对根；状态指纹记录解析后的绝对根（而不是 ~/conf）。
func TestTildeRuleResolvesHomeAndFingerprintsResolvedRoot(t *testing.T) {
	local := t.TempDir()
	lm := &scriptedListMany{tree: map[string][]sftp.Item{
		"/home/me/conf":       {{Name: "a.txt", Size: 5, ModTime: "2026-09-10 10:00"}},
		"/home/me/conf/a.txt": {{Name: "a.txt", Size: 5, ModTime: "2026-09-10 10:00"}},
	}}
	xf := &fakeXfer{remote: map[string]string{"/home/me/conf/a.txt": "hello"}}
	var homeMu sync.Mutex
	homeCalls := 0
	rule := config.SyncRule{
		ID: "tilde-resolve", Host: "h", Kind: "dir", RemotePath: "~/conf",
		LocalPath: local, MaxDepth: 0, PollIntervalS: 1, ForcePoll: true, Enabled: true,
	}
	rule.Normalize()
	stateDir := t.TempDir()
	c := NewCtrl(Deps{
		ListMany: lm.list, Transfer: xf, StateDir: stateDir,
		After: func(time.Duration) <-chan struct{} { return nil },
		Home: func(host, user string) (string, error) {
			homeMu.Lock()
			homeCalls++
			homeMu.Unlock()
			return "/home/me", nil
		},
	})
	if err := c.Start(rule); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer c.Stop(rule.ID)
	waitFileContent(t, filepath.Join(local, "a.txt"), "hello")
	homeMu.Lock()
	gotCalls := homeCalls
	homeMu.Unlock()
	if gotCalls < 1 {
		t.Fatal("~ 规则必须通过 Home 解析远端 home")
	}

	// 状态文件指纹必须记录解析后的绝对根 /home/me/conf。
	fp := Fingerprint{Host: "h", Kind: "dir", RemoteRoot: "/home/me/conf", LocalRoot: local, MaxDepth: 0, Excludes: rule.Excludes}
	// 文件落盘成功与状态 Flush 完成是两个独立步骤（Windows/慢盘上尤其明显），
	// 轮询等待状态文件包含基线，避免在 Flush 完成前读到上一版空状态而误判。
	waitFor(t, 5*time.Second, func() bool {
		st := NewStateStore(filepath.Join(stateDir, "sync-"+rule.ID+".json"), fp)
		if err := st.Load(); err != nil {
			return false
		}
		ok := false
		st.With(func(d *StateFile) {
			ok = d.Entries["a.txt"] != nil && d.Entries["a.txt"].HasLocal
		})
		return ok
	}, "解析后的绝对根指纹下应保留基线")
	if rule.RemotePath != "~/conf" {
		t.Fatalf("配置中的 RemotePath 不得被运行期解析改写: %q", rule.RemotePath)
	}
}

// Home 尚未解析完成就 Stop：状态文件必须保持原样（绝不能被未绑定/空状态覆盖），
// 且 Stop 必须等 loop 退出（Home 返回后看到取消即退出，不再绑定指纹）。
func TestStopBeforeHomeResolvedPreservesOldState(t *testing.T) {
	local := t.TempDir()
	stateDir := t.TempDir()
	statePath := filepath.Join(stateDir, "sync-tilde-stop.json")
	fpOld := Fingerprint{Host: "h", Kind: "dir", RemoteRoot: "/home/old/conf", LocalRoot: local, MaxDepth: 0, Excludes: config.DefaultExcludes()}
	old := NewStateStore(statePath, fpOld)
	if err := old.Load(); err != nil {
		t.Fatal(err)
	}
	old.With(func(d *StateFile) { d.Entries["old.txt"] = &Entry{RemoteSize: 9, HasLocal: true} })
	if err := old.Flush(); err != nil {
		t.Fatal(err)
	}
	rawBefore, _ := os.ReadFile(statePath)

	homeEntered := make(chan struct{})
	homeRelease := make(chan struct{})
	var once sync.Once
	rule := config.SyncRule{
		ID: "tilde-stop", Host: "h", Kind: "dir", RemotePath: "~/conf",
		LocalPath: local, MaxDepth: 0, PollIntervalS: 1, ForcePoll: true, Enabled: true,
	}
	rule.Normalize()
	c := NewCtrl(Deps{
		ListMany: (&scriptedListMany{tree: map[string][]sftp.Item{}}).list,
		Transfer: &fakeXfer{remote: map[string]string{}},
		StateDir: stateDir,
		After:    func(time.Duration) <-chan struct{} { return nil },
		Home: func(host, user string) (string, error) {
			once.Do(func() { close(homeEntered) })
			<-homeRelease
			return "/home/new/conf", nil
		},
	})
	if err := c.Start(rule); err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case <-homeEntered:
	case <-time.After(3 * time.Second):
		t.Fatal("Home 未被调用")
	}
	stopDone := make(chan error, 1)
	go func() { stopDone <- c.Stop(rule.ID) }()
	select {
	case <-stopDone:
		t.Fatal("Home 阻塞期间 Stop 不得提前返回")
	case <-time.After(150 * time.Millisecond):
	}
	close(homeRelease)
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("stop: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Home 返回后 Stop 未及时退出")
	}
	rawAfter, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(rawAfter) != string(rawBefore) {
		t.Fatalf("Home 未解析完成就 Stop 时，旧状态文件绝不能被空状态覆盖：\nbefore=%s\nafter=%s", rawBefore, rawAfter)
	}
}

// Home 调用失败属于连接失败 ⇒ 走重连；下一次成功即可完成同步。
func TestHomeFailureReconnects(t *testing.T) {
	local := t.TempDir()
	lm := &scriptedListMany{tree: map[string][]sftp.Item{
		"/home/me/conf":       {{Name: "a.txt", Size: 5, ModTime: "2026-09-10 10:00"}},
		"/home/me/conf/a.txt": {{Name: "a.txt", Size: 5, ModTime: "2026-09-10 10:00"}},
	}}
	xf := &fakeXfer{remote: map[string]string{"/home/me/conf/a.txt": "hello"}}
	var calls int32
	rule := config.SyncRule{
		ID: "tilde-retry", Host: "h", Kind: "dir", RemotePath: "~/conf",
		LocalPath: local, MaxDepth: 0, PollIntervalS: 1, ForcePoll: true, Enabled: true,
	}
	rule.Normalize()
	c := NewCtrl(Deps{
		ListMany: lm.list, Transfer: xf, StateDir: t.TempDir(),
		After: func(time.Duration) <-chan struct{} { ch := make(chan struct{}); close(ch); return ch },
		Home: func(host, user string) (string, error) {
			if atomic.AddInt32(&calls, 1) == 1 {
				return "", errors.New("ssh 连接中断")
			}
			return "/home/me", nil
		},
	})
	if err := c.Start(rule); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer c.Stop(rule.ID)
	waitFileContent(t, filepath.Join(local, "a.txt"), "hello")
	if atomic.LoadInt32(&calls) < 2 {
		t.Fatal("Home 首次失败后必须重连并再次解析 home")
	}
}

// Home 返回非法路径必须置 error 且不进入重连循环。
func TestHomeInvalidPathSetsErrorWithoutReconnect(t *testing.T) {
	local := t.TempDir()
	lm := &scriptedListMany{tree: map[string][]sftp.Item{}}
	var calls, afterCalls int32
	rule := config.SyncRule{
		ID: "tilde-invalid", Host: "h", Kind: "dir", RemotePath: "~/conf",
		LocalPath: local, MaxDepth: 0, PollIntervalS: 1, ForcePoll: true, Enabled: true,
	}
	rule.Normalize()
	c := NewCtrl(Deps{
		ListMany: lm.list, Transfer: &fakeXfer{remote: map[string]string{}},
		StateDir: t.TempDir(),
		After: func(time.Duration) <-chan struct{} {
			atomic.AddInt32(&afterCalls, 1)
			return nil
		},
		Home: func(host, user string) (string, error) {
			atomic.AddInt32(&calls, 1)
			return "relative/home", nil
		},
	})
	if err := c.Start(rule); err != nil {
		t.Fatalf("start: %v", err)
	}
	waitFor(t, 3*time.Second, func() bool { return c.States()[rule.ID] == "error" }, "Home 非法路径必须置 error")
	if got := atomic.LoadInt32(&calls); got != 1 {
		t.Fatalf("Home 非法路径不应重试，实际调用 %d 次", got)
	}
	if got := atomic.LoadInt32(&afterCalls); got != 0 {
		t.Fatalf("Home 非法路径不应进入重连退避，After 调用 %d 次", got)
	}
	_ = c.Stop(rule.ID)
}

// —— M6：fetchMeta 失败不丢事件、Adopt/Get 清理冲突与失败、目录删空可确认 ——

func TestDrainQueueFetchMetaFailureRequeuesAndAligns(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	xf := &fakeXfer{remote: map[string]string{"/r/a.txt": "hello"}}
	item := sftp.Item{Name: "a.txt", Size: 5, ModTime: "2026-09-10 10:00"}
	var calls int32
	lm := func(host, user string, paths []string) (map[string][]sftp.Item, error) {
		if atomic.AddInt32(&calls, 1) == 1 {
			return nil, errors.New("远端元信息暂时不可用")
		}
		res := map[string][]sftp.Item{}
		for _, p := range paths {
			switch p {
			case "/r":
				res[p] = []sftp.Item{item}
			case "/r/a.txt":
				res[p] = []sftp.Item{item}
			}
		}
		return res, nil
	}
	c := NewCtrl(Deps{
		ListMany: lm, Transfer: xf, StateDir: t.TempDir(),
		After: func(time.Duration) <-chan struct{} { ch := make(chan struct{}); close(ch); return ch },
	})
	r := attachRuntime(t, c, rule)
	r.mu.Lock()
	r.queue["a.txt"] = watch.KindWrite
	r.mu.Unlock()

	if retry := c.drainQueue(r); !retry {
		t.Fatal("fetchMeta 失败时 drainQueue 必须要求重试")
	}
	r.mu.Lock()
	qkind, queued := r.queue["a.txt"]
	r.mu.Unlock()
	if !queued || qkind != watch.KindWrite {
		t.Fatal("M6：fetchMeta 失败后事件必须放回队列，不能丢")
	}
	// 同时触发了全量对账兜底：ListMany 第二次成功后应把 a.txt 拉下来。
	waitFileContent(t, filepath.Join(local, "a.txt"), "hello")

	// 重试时 fetchMeta 成功且远端元信息与基线一致 ⇒ 跳过并清空队列。
	if retry := c.drainQueue(r); retry {
		t.Fatal("重试成功后不应再要求重试")
	}
	r.mu.Lock()
	left := len(r.queue)
	r.mu.Unlock()
	if left != 0 {
		t.Fatalf("重试成功后队列应清空，剩余 %d", left)
	}
}

// 目录从 1 个文件删到 0：完整扫描确认根存在且为空 ⇒ 挂起待确认，确认后可删。
func TestEmptyDirDeleteNeedsConfirmAndCanConfirm(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	rule.MirrorDelete = true
	lm := &scriptedListMany{tree: map[string][]sftp.Item{"/r": {}}}
	c, r := newEventCtrl(t, rule, lm.list, &fakeXfer{remote: map[string]string{}})
	target := filepath.Join(local, "last.txt")
	if err := os.WriteFile(target, []byte("abc"), 0644); err != nil {
		t.Fatal(err)
	}
	st, _ := osStat(target)
	r.state.With(func(d *StateFile) {
		d.Entries["last.txt"] = &Entry{RemoteSize: 3, RemoteMTime: "t", LocalSize: st.Size, LocalMTime: st.ModTime, HasLocal: true}
	})

	c.align(r)
	got := c.Stats()[rule.ID]
	if got.DeletePending != 1 || !got.DeleteNeedsConfirm || got.DeleteFingerprint == "" {
		t.Fatalf("完整空目录应挂起 1 条待删并允许确认，得到 %+v", got)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("确认前不得删除最后一个文件: %v", err)
	}
	if err := c.ConfirmDeletes(rule.ID, got.DeleteFingerprint); err != nil {
		t.Fatalf("确认删空失败: %v", err)
	}
	// H3：确认只入队；驱动 loop 消费后才删除。
	c.drainConfirmedDeletes(r)
	if _, err := os.Stat(target); !os.IsNotExist(err) {
		t.Fatalf("确认后应删除最后一个文件，stat err=%v", err)
	}
	if c.Stats()[rule.ID].DeleteNeedsConfirm {
		t.Fatal("确认执行后必须清回 DeleteNeedsConfirm=false")
	}
}

// 根目录未知（扫描不完整）不是“合法删空”：必须硬拒绝且不提供确认入口。
func TestEmptyRootMissingIsHardDeniedNotConfirmable(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	rule.MirrorDelete = true
	lm := &scriptedListMany{tree: map[string][]sftp.Item{}} // 根 key 缺失 ⇒ 不完整
	c, r := newEventCtrl(t, rule, lm.list, &fakeXfer{remote: map[string]string{}})
	target := filepath.Join(local, "last.txt")
	if err := os.WriteFile(target, []byte("abc"), 0644); err != nil {
		t.Fatal(err)
	}
	st, _ := osStat(target)
	r.state.With(func(d *StateFile) {
		d.Entries["last.txt"] = &Entry{RemoteSize: 3, RemoteMTime: "t", LocalSize: st.Size, LocalMTime: st.ModTime, HasLocal: true}
	})
	c.align(r)
	got := c.Stats()[rule.ID]
	if got.DeleteNeedsConfirm || got.DeletePending != 0 || got.DeleteFingerprint != "" {
		t.Fatalf("根未知时不得产生可确认批次，得到 %+v", got)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("根未知不得删除本地文件: %v", err)
	}
}

// 远端与本地都已消失（both-gone）的条目不是待确认删除：直接清理基线，不能每轮
// 对账都挂起等待用户确认一个本地早已不存在的文件。
func TestReconcileCleansBothGoneEntryWithoutConfirm(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	rule.MirrorDelete = true
	lm := &scriptedListMany{tree: map[string][]sftp.Item{
		"/r": {{Name: "keep.txt", Size: 3, ModTime: "2026-09-10 10:00"}},
	}}
	c, r := newEventCtrl(t, rule, lm.list, &fakeXfer{remote: map[string]string{}})
	r.state.With(func(d *StateFile) {
		d.Entries["keep.txt"] = &Entry{RemoteSize: 3, RemoteMTime: "2026-09-10 10:00", LocalSize: 3, LocalMTime: "t", HasLocal: true}
		d.Entries["ghost.txt"] = &Entry{RemoteSize: 3, RemoteMTime: "t", LocalSize: 3, LocalMTime: "t", HasLocal: true}
	})
	c.align(r)
	st := c.Stats()[rule.ID]
	if st.DeletePending != 0 || st.DeleteNeedsConfirm || st.DeleteFingerprint != "" {
		t.Fatalf("both-gone 条目不应进入待确认删除，得到 %+v", st)
	}
	r.state.With(func(d *StateFile) {
		if d.Entries["ghost.txt"] != nil {
			t.Fatalf("both-gone 条目应被清理，仍存在: %+v", d.Entries["ghost.txt"])
		}
	})
}

// Adopt 成功后清除同路径遗留的 Conflicts/Failed 并刷新统计。
func TestAdoptClearsConflictsAndFailedForPath(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	lm := &scriptedListMany{tree: map[string][]sftp.Item{}}
	xf := &fakeXfer{remote: map[string]string{}}
	c, r := newEventCtrl(t, rule, lm.list, xf)
	localFile := filepath.Join(local, "a.txt")
	if err := os.WriteFile(localFile, []byte("other"), 0644); err != nil {
		t.Fatal(err)
	}
	r.state.With(func(d *StateFile) {
		d.Conflicts = []Conflict{{RelPath: "a.txt"}}
		d.Failed = []FailedItem{{RelPath: "a.txt", Err: "old", At: "t", Action: ActionGet}}
	})
	r.state.With(func(d *StateFile) { r.refreshConflicts(d) })
	r.mu.Lock()
	r.stats.Failed = 1
	r.mu.Unlock()

	c.applyOne(r, "a.txt", watch.KindWrite, &Entry{RemoteSize: 5, RemoteMTime: "2026-09-10 10:00"})
	if xf.calls != 0 {
		t.Fatalf("Adopt 不得下载，calls=%d", xf.calls)
	}
	r.state.With(func(d *StateFile) {
		if len(d.Conflicts) != 0 {
			t.Fatalf("Adopt 成功后应清除同路径冲突，得到 %+v", d.Conflicts)
		}
		if len(d.Failed) != 0 {
			t.Fatalf("Adopt 成功后应清除同路径失败记录，得到 %+v", d.Failed)
		}
	})
	st := c.Stats()[rule.ID]
	if st.Conflicts != 0 || st.Failed != 0 {
		t.Fatalf("Adopt 后统计应清零，得到 %+v", st)
	}
}

// 强制 ActionGet 成功后清除同路径遗留的 Conflicts/Failed 并刷新统计。
func TestGetClearsConflictsAndFailedForPath(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	lm := &scriptedListMany{tree: map[string][]sftp.Item{}}
	xf := &fakeXfer{remote: map[string]string{"/r/a.txt": "hello"}}
	c, r := newEventCtrl(t, rule, lm.list, xf)
	target := filepath.Join(local, "a.txt")
	if err := os.WriteFile(target, []byte("local content"), 0644); err != nil {
		t.Fatal(err)
	}
	r.state.With(func(d *StateFile) {
		d.Entries["a.txt"] = &Entry{RemoteSize: 5, RemoteMTime: "2026-09-10 10:00", LocalSize: 3, LocalMTime: "old-local", HasLocal: true}
		d.Conflicts = []Conflict{{RelPath: "a.txt"}}
		d.Failed = []FailedItem{{RelPath: "a.txt", Err: "old", At: "t", Action: ActionGet, Forced: true}}
	})
	r.state.With(func(d *StateFile) { r.refreshConflicts(d) })
	r.mu.Lock()
	r.stats.Failed = 1
	r.mu.Unlock()

	c.applyResolved(r, "a.txt", ActionGet)
	if b, err := os.ReadFile(target); err != nil || string(b) != "hello" {
		t.Fatalf("强制下载应覆盖本地，err=%v content=%q", err, string(b))
	}
	r.state.With(func(d *StateFile) {
		if len(d.Conflicts) != 0 || len(d.Failed) != 0 {
			t.Fatalf("Get 成功后应清除冲突与失败记录，conflicts=%+v failed=%+v", d.Conflicts, d.Failed)
		}
	})
	st := c.Stats()[rule.ID]
	if st.Conflicts != 0 || st.Failed != 0 {
		t.Fatalf("Get 后统计应清零，得到 %+v", st)
	}
}

// —— 新发现 #6：Entry 快照避免锁外读写竞态（配合 -race 运行） ——

func TestEntrySnapshotConcurrentDecideAndResolveNoRace(t *testing.T) {
	local := t.TempDir()
	rule := dirRule(local)
	lm := &scriptedListMany{tree: map[string][]sftp.Item{}}
	xf := &fakeXfer{remote: map[string]string{}}
	c, r := newEventCtrl(t, rule, lm.list, xf)
	target := filepath.Join(local, "a.txt")
	if err := os.WriteFile(target, []byte("local content"), 0644); err != nil {
		t.Fatal(err)
	}
	st, _ := osStat(target)
	for i := 0; i < 30; i++ {
		r.state.With(func(d *StateFile) {
			d.Entries["a.txt"] = &Entry{RemoteSize: 5, RemoteMTime: "t0", LocalSize: st.Size + 1, LocalMTime: "old", HasLocal: true}
			d.Conflicts = []Conflict{{RelPath: "a.txt", RemoteSize: 5, RemoteMTime: "t0", LocalSize: st.Size, LocalMTime: st.ModTime}}
		})
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			c.applyOne(r, "a.txt", watch.KindWrite, &Entry{RemoteSize: 9, RemoteMTime: "t9"})
		}()
		go func() {
			defer wg.Done()
			_ = c.ResolveConflict(rule.ID, "a.txt", ConflictKeepLocal, st)
		}()
		wg.Wait()
	}
}

// —— 新发现 #11：同步临时文件纳入内部临时文件识别/清理 ——

func TestPartSuffixUsesSharedPartMarkerAndCleansLegacy(t *testing.T) {
	if !strings.Contains(PartSuffix("rule1"), sftp.PartMarker) {
		t.Fatalf("同步临时文件后缀必须包含共享 PartMarker %q，得到 %q", sftp.PartMarker, PartSuffix("rule1"))
	}
	if !watch.IsInternalTemp("a.txt" + PartSuffix("rule1") + "rand") {
		t.Fatal("同步临时文件必须被 watch.IsInternalTemp 识别为内部临时文件")
	}
	dir := t.TempDir()
	cur := filepath.Join(dir, "a.txt"+PartSuffix("rule1")+"x")
	legacy := filepath.Join(dir, "b.txt"+legacyPartSuffix("rule1")+"y")
	other := filepath.Join(dir, "c.txt"+PartSuffix("rule2")+"z")
	for _, p := range []string{cur, legacy, other} {
		if err := os.WriteFile(p, []byte("x"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	n, err := CleanupParts(dir, "rule1")
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("应清理当前与旧版残留共 2 个，得到 %d", n)
	}
	if _, err := os.Stat(other); err != nil {
		t.Fatalf("不得误删其他规则的临时文件: %v", err)
	}
}

// —— 新发现 #4：启动/重连先等 watch 建立（基线）再全量对账 ——

type fakeLoopStreamer struct {
	handlers osutil.StreamHandlers
	proc     *osutil.Process
	started  chan struct{}
}

func (f *fakeLoopStreamer) StartStream(name string, args []string, h osutil.StreamHandlers) (*osutil.Process, error) {
	f.handlers = h
	sp := osutil.NewSpawner()
	var cmd string
	var cargs []string
	if runtime.GOOS == "windows" {
		cmd, cargs = "ping", []string{"-n", "31", "127.0.0.1"}
	} else {
		cmd, cargs = "sleep", []string{"30"}
	}
	p, err := sp.Start(cmd, cargs, nil)
	if err != nil {
		return nil, err
	}
	f.proc = p
	close(f.started)
	return p, nil
}

func TestLoopEstablishesWatchBeforeAlign(t *testing.T) {
	local := t.TempDir()
	fs := &fakeLoopStreamer{started: make(chan struct{})}
	var watchEstablished int32
	var listSawWatch int32
	var listCalls int32
	lm := watch.ListManyFunc(func(host, user string, paths []string) (map[string][]sftp.Item, error) {
		atomic.AddInt32(&listCalls, 1)
		if atomic.LoadInt32(&watchEstablished) == 1 {
			atomic.StoreInt32(&listSawWatch, 1)
		}
		res := map[string][]sftp.Item{}
		for _, p := range paths {
			if p == "/r" {
				res[p] = []sftp.Item{}
			}
		}
		return res, nil
	})
	runner := func(ctx context.Context, name string, args ...string) (osutil.Outcome, error) {
		return osutil.Outcome{ExitCode: 0, Stdout: "/usr/bin/inotifywait"}, nil
	}
	rule := dirRule(local)
	rule.ForcePoll = false
	rule.PollIntervalS = 1
	c := NewCtrl(Deps{
		Spawner: fs, Runner: runner, ListMany: lm, Transfer: &fakeXfer{remote: map[string]string{}},
		StateDir: t.TempDir(),
		After:    func(time.Duration) <-chan struct{} { return nil },
	})
	if err := c.Start(rule); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer c.Stop(rule.ID)
	<-fs.started
	go func() {
		time.Sleep(100 * time.Millisecond)
		atomic.StoreInt32(&watchEstablished, 1)
		fs.handlers.OnStdout("Watches established.\r")
	}()
	waitFor(t, 5*time.Second, func() bool { return atomic.LoadInt32(&listCalls) >= 1 }, "align 未执行")
	if atomic.LoadInt32(&listSawWatch) != 1 {
		t.Fatal("新发现 #4：全量对账必须在 watch 建立（Watches established.）之后执行，不能留事件空窗")
	}
}
