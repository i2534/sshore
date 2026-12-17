package sync

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Fingerprint 决定状态文件是否仍然适用于当前规则。
type Fingerprint struct {
	Host       string   `json:"host"`
	User       string   `json:"user"`
	Kind       string   `json:"kind"`
	RemoteRoot string   `json:"remote_root"`
	LocalRoot  string   `json:"local_root"`
	MaxDepth   int      `json:"max_depth"`
	Excludes   []string `json:"excludes"`
}

func (a Fingerprint) equal(b Fingerprint) bool {
	if a.Host != b.Host || a.User != b.User || a.Kind != b.Kind ||
		a.RemoteRoot != b.RemoteRoot || a.LocalRoot != b.LocalRoot || a.MaxDepth != b.MaxDepth {
		return false
	}
	if len(a.Excludes) != len(b.Excludes) {
		return false
	}
	for i := range a.Excludes {
		if a.Excludes[i] != b.Excludes[i] {
			return false
		}
	}
	return true
}

// Conflict 是一条待用户裁决的冲突。定义在这里（而不是 Task 12）是因为状态文件
// 就要序列化它——否则 Task 9/10/11 结束时 go test ./... 会 undefined: Conflict。
// Task 12 只在其上补三个动作。
type Conflict struct {
	RelPath     string `json:"rel_path"`
	RemoteSize  int64  `json:"remote_size"`
	RemoteMTime string `json:"remote_mtime"`
	LocalSize   int64  `json:"local_size"`
	LocalMTime  string `json:"local_mtime"`
	DetectedAt  string `json:"detected_at"`
}

const stateVersion = 1

type FailedItem struct {
	RelPath string `json:"rel_path"`
	Err     string `json:"err"`
	At      string `json:"at"`
	// Action 记录失败时引擎正在执行的动作（ActionGet / ActionSaveAs）。
	// 手动重试必须原样重放用户的裁决，而不是重跑 Decide 再推导一次
	// —— 对同一冲突状态 Decide 只会再判一次 Conflict，用户点过的
	// 「用远端覆盖」/「另存远端版本」会变成一张冲突卡片（M2c）。
	Action Action `json:"action,omitempty"`
	// Forced 标记该动作来自用户在冲突卡片上的裁决、而非 Decide 推导。
	// 单看 Action 区分不了二者：用户强制 take_remote 与 Decide 判定的普通
	// 下载都是 ActionGet。重试时必须靠 Forced 决定是否写入 r.resolved 走
	// 引擎已有的强制动作通道，否则会用一个新冲突卡片顶掉用户的决定。
	Forced bool `json:"forced,omitempty"`
}

type StateFile struct {
	Version     int               `json:"version"`
	Fingerprint Fingerprint       `json:"fingerprint"`
	Entries     map[string]*Entry `json:"entries"`
	Conflicts   []Conflict        `json:"conflicts,omitempty"`
	Failed      []FailedItem      `json:"failed,omitempty"`
}

// StateStore 串行化对状态文件的访问：引擎 goroutine 与 UI 的 ResolveConflict
// 都会改它，必须单锁保护 + 串行 flush。
//
// flushMu 独立于 mu：Flush 的"取快照 + 写临时文件 + fsync + rename"全过程都在
// flushMu 下串行执行，避免 T1 取到旧快照后阻塞、T2 写入新快照并完成 rename，
// 随后 T1 的旧快照 rename 覆盖磁盘（旧快照回写，丢失更新）。
type StateStore struct {
	mu      sync.Mutex
	flushMu sync.Mutex
	path    string
	fp      Fingerprint
	bound   bool // 指纹是否已绑定；延迟绑定时为 false，Flush 直接跳过
	data    *StateFile

	// afterSnapshot 仅供测试注入：在取完快照、开始写盘之间调用，用来构造
	// "旧快照写盘期间新快照已生成" 的并发时序。生产恒为 nil。
	afterSnapshot func()
}

func NewStateStore(path string, fp Fingerprint) *StateStore {
	return &StateStore{path: path, fp: fp, bound: true}
}

// NewDeferredStateStore 创建"延迟绑定指纹"的状态存储，用于远端根路径需要先
// 解析（~ / ~/...）的规则：Load 先保留磁盘上的旧状态但不校验指纹；在
// BindFingerprint 之前 Flush 为 no-op，避免 home 尚未解析出来时用空状态覆盖旧
// 基线文件。解析完成后再按解析后的绝对根绑定指纹，若 home 变化则自动重建基线。
func NewDeferredStateStore(path string) *StateStore {
	return &StateStore{path: path}
}

func (s *StateStore) Path() string { return s.path }

// Load 读取状态；文件缺失、损坏、或 fingerprint 不匹配时，**静默重建为空状态**
// ——后果被限定为"下次全量重扫"，不影响规则定义本身。
func (s *StateStore) Load() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data = &StateFile{Version: stateVersion, Fingerprint: s.fp, Entries: map[string]*Entry{}}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return nil // 首次运行
	}
	var got StateFile
	if err := json.Unmarshal(raw, &got); err != nil {
		return nil // 损坏 → 重建
	}
	if got.Entries == nil {
		got.Entries = map[string]*Entry{}
	}
	if !s.bound {
		// 延迟绑定：先保留旧数据（哪怕指纹暂不匹配），等 Home 解析后由
		// BindFingerprint 决定保留还是重建。
		s.data = &got
		return nil
	}
	if got.Version != stateVersion || !got.Fingerprint.equal(s.fp) {
		return nil // 规则已变或版本不符 → 重建
	}
	s.data = &got
	return nil
}

// BindFingerprint 把延迟绑定的指纹固定为 fp，并按"版本 + 指纹"校验当前内存状态：
// 一致则保留基线，不一致（首次运行、状态损坏、home 变化）则重建为空状态。
// 返回 true 表示发生了重建，调用方应据此重播由状态派生的统计。
func (s *StateStore) BindFingerprint(fp Fingerprint) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.fp = fp
	s.bound = true
	if s.data == nil {
		s.data = &StateFile{Version: stateVersion, Fingerprint: fp, Entries: map[string]*Entry{}}
		return true
	}
	if s.data.Version != stateVersion || !s.data.Fingerprint.equal(fp) {
		s.data = &StateFile{Version: stateVersion, Fingerprint: fp, Entries: map[string]*Entry{}}
		return true
	}
	s.data.Fingerprint = fp
	return false
}

// FingerprintBound 报告指纹是否已经绑定（延迟绑定状态下为 false）。
func (s *StateStore) FingerprintBound() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.bound
}

// With 在持锁状态下访问状态；**回调里绝不能做 IO/传输**（否则与引擎的
// 传输串行锁形成 ABBA 死锁）。
func (s *StateStore) With(fn func(*StateFile)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.data == nil {
		s.data = &StateFile{Version: stateVersion, Fingerprint: s.fp, Entries: map[string]*Entry{}}
	}
	fn(s.data)
}

// Flush 原子落盘（临时文件 + rename），权限 0600、目录 0700，并对内容 fsync。
func (s *StateStore) Flush() error {
	// flushMu 覆盖"取快照 + 写盘 + rename"全过程：同一时刻只有一个 Flush 在写，
	// 后进入者一定在更晚的快照上操作，磁盘不会被旧快照回写。
	s.flushMu.Lock()
	defer s.flushMu.Unlock()
	if err := os.MkdirAll(filepath.Dir(s.path), 0700); err != nil {
		return err
	}
	// **必须在锁内 marshal**：序列化会遍历整张 Entries map，而引擎 goroutine
	// 可能正在 With 里写它 —— 锁外 marshal 会并发读写 map（-race 报错、运行时
	// 可能直接 fatal）。
	s.mu.Lock()
	if s.data == nil || !s.bound {
		s.mu.Unlock()
		return nil
	}
	s.data.Version = stateVersion
	s.data.Fingerprint = s.fp
	body, err := json.MarshalIndent(s.data, "", "  ")
	s.mu.Unlock()
	if err != nil {
		return err
	}
	if s.afterSnapshot != nil {
		s.afterSnapshot()
	}
	tmp := fmt.Sprintf("%s.tmp-%d-%d", s.path, os.Getpid(), time.Now().UnixNano())
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if _, err := f.Write(body); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, s.path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}
