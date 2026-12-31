package osutil

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

type Outcome struct {
	Stdout   string
	Stderr   string
	ExitCode int
}

// Runner abstracts a ONE-SHOT (blocking) subprocess invocation. Used by sftp ops.
type Runner func(name string, args ...string) (Outcome, error)

// NewRunner returns a Runner backed by os/exec. Blocking (cmd.Run); for short-lived commands only.
//
// 真实 exec 的**唯一一层**：只有这里（以及 NewCtxRunner / realSpawner / StartPipes）
// 把命令名交给 resolveOpenSSH 解析（见 execpath.go）。调用方仍然传字面 "ssh"/"sftp"，
// 所以注入假 Runner/Spawner 的既有测试看到的仍是裸名，行为不受影响。
func NewRunner() Runner {
	return func(name string, args ...string) (Outcome, error) {
		cmd := exec.Command(resolveExecName(name), args...)
		procAttrHideConsole(cmd)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		return Outcome{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: execResult(err)}, err
	}
}

// CtxRunner 是 Runner 的可取消版本（exec.CommandContext）。任何可能挂住的一次性
// 远端命令都必须用它——超时后子进程必被回收，不泄漏 goroutine 与进程。
type CtxRunner func(ctx context.Context, name string, args ...string) (Outcome, error)

func NewCtxRunner() CtxRunner {
	return func(ctx context.Context, name string, args ...string) (Outcome, error) {
		cmd := exec.CommandContext(ctx, resolveExecName(name), args...)
		procAttrHideConsole(cmd)
		isolateAndCancel(cmd)
		// M17：ctx 超时杀直接子进程后，若孙进程仍持有管道写端，
		// 没有 WaitDelay 则 cmd.Run() 会永久阻塞。
		cmd.WaitDelay = streamWaitDelay
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		err := cmd.Run()
		out := Outcome{Stdout: stdout.String(), Stderr: stderr.String(), ExitCode: execResult(err)}
		// 契约：**非 0 退出不算 err**，只看 ExitCode（探测 command -v 返回 1 是
		// 正常结果，不是失败）。只有取消/超时与启动类失败才返回 err。
		if ctx.Err() != nil {
			return out, ctx.Err()
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return out, nil
		}
		return out, err
	}
}

// Process is a handle to a running long-lived subprocess (e.g. `ssh -N`).
type Process struct {
	cmd  *exec.Cmd
	done chan Outcome
}

// Spawner abstracts starting and killing a long-lived process (forward only).
// Start is NON-BLOCKING: it launches the process and returns immediately with a Process.
// onLine receives each non-empty trimmed line of the child's stderr, allowing
// callers to surface real ssh/sftp errors in the UI without waiting for exit.
type Spawner interface {
	Start(name string, args []string, onLine func(string)) (*Process, error)
}

// NewSpawner returns a Spawner backed by os/exec.
func NewSpawner() Spawner {
	return realSpawner{}
}

// StreamHandlers 承载流式子进程的逐行回调。某个回调为 nil 表示不接该管道
// ——绝不创建一条没人读的管道：子进程写满缓冲区后会永久阻塞。
type StreamHandlers struct {
	OnStdout func(string)
	OnStderr func(string)
}

// Streamer 启动长驻子进程并消费其 stdout/stderr。forward 用 Spawner（只关心
// stderr），watch 用 Streamer（inotifywait 的事件流在 stdout）。
//
// 注意：NewSpawner() 返回的是只有 Start 的 Spawner 接口，**不能**用来调
// StartStream。需要流式能力的地方一律用 NewStreamer()（同一个 realSpawner 实现）。
type Streamer interface {
	StartStream(name string, args []string, h StreamHandlers) (*Process, error)
}

// NewStreamer 返回同时具备流式能力的启动器。
func NewStreamer() Streamer { return realSpawner{} }

type realSpawner struct{}

// streamWaitDelay 是子进程退出后等待 I/O 管道关闭的上界（M7）。
// 直接子进程退出但后代进程（ProxyCommand、后台子命令等）仍持有 stderr/stdout 写端时，
// 没有这个上界，cmd.Wait() 会永久阻塞，forward.Stop/OnShutdown 后的 Wait 永不返回。
// 置非零 WaitDelay 后，os/exec 在子进程退出满该时长仍未读到 EOF 时关闭父端读端并
// 返回 ErrWaitDelay，从而解除等待（与 PipedProcess.Close 关父端读端的效果一致，
// 但这里覆盖了"调用方不显式 Close 只 Wait"的路径）。
const streamWaitDelay = time.Second

// maxStreamLineBytes 与旧 scanLines 的 Scanner 上限一致（1MB），防止无换行巨量输出
// 把内存撑爆。
const maxStreamLineBytes = 1024 * 1024

// lineSink 把写来的字节流切成行并回调（替代显式 StderrPipe + scanLines 方案）。
// 走 cmd.Stdout/cmd.Stderr = io.Writer 让 os/exec 自己创建管道与拷贝 goroutine，
// 这样 WaitDelay 的"子进程退出后管道未关"分支才会生效（显式 Pipe 没有拷贝 goroutine，
// WaitDelay 不会等待/关闭它们）。语义与原 scanLines 对齐：按 '\n' 切行、TrimSpace、
// 丢弃空行；进程结束时 Flush 残余无换行尾行（bufio.Scanner 也会产出最后一个 token）。
type lineSink struct {
	cb       func(string)
	mu       sync.Mutex
	buf      []byte
	dropping bool
}

// decodeLineBytes 把单行子进程输出字节解成字符串：
// 正常 UTF-8/ASCII 零拷贝直返；遇到 Windows 子进程（如 wsl.exe）混入的 UTF-16LE 行时，
// 兼容按 '\n' 切分后遗留的首字节 0x00 及 optional BOM，解码成可读中文。
func decodeLineBytes(b []byte) string {
	if bytes.IndexByte(b, 0) < 0 {
		return strings.TrimSpace(string(b))
	}
	// 上一行 UTF-16LE 的 "\n\x00" 按 0x0a 切开后，下一行会多出前导 0x00。
	if len(b) >= 2 && b[0] == 0 && b[1] != 0 {
		b = b[1:]
	}
	if bytes.IndexByte(b, 0) < 0 {
		return strings.TrimSpace(string(b))
	}
	if len(b) >= 2 && b[0] == 0xFF && b[1] == 0xFE {
		b = b[2:]
	}
	if len(b) >= 2 && len(b)%2 == 0 {
		hasZeroHigh := false
		for i := 1; i < len(b); i += 2 {
			if b[i] == 0 {
				hasZeroHigh = true
				break
			}
		}
		if hasZeroHigh {
			u16 := make([]uint16, len(b)/2)
			for i := range u16 {
				u16[i] = uint16(b[2*i]) | uint16(b[2*i+1])<<8
			}
			return strings.TrimSpace(string(utf16.Decode(u16)))
		}
	}
	return strings.TrimSpace(string(bytes.ReplaceAll(b, []byte{0}, nil)))
}

func (s *lineSink) Write(p []byte) (int, error) {
	n := len(p)
	s.mu.Lock()
	defer s.mu.Unlock()
	for len(p) > 0 {
		if s.dropping {
			i := bytes.IndexByte(p, '\n')
			if i < 0 {
				break
			}
			p = p[i+1:]
			s.dropping = false
			continue
		}
		i := bytes.IndexByte(p, '\n')
		if i < 0 {
			s.buf = append(s.buf, p...)
			if len(s.buf) > maxStreamLineBytes {
				s.buf = s.buf[:0]
				s.dropping = true
			}
			break
		}
		s.buf = append(s.buf, p[:i]...)
		p = p[i+1:]
		if len(s.buf) > maxStreamLineBytes {
			s.buf = s.buf[:0]
			continue
		}
		line := decodeLineBytes(s.buf)
		s.buf = s.buf[:0]
		if line != "" && s.cb != nil {
			s.cb(line)
		}
	}
	return n, nil
}

// Flush 在 cmd.Wait 返回（拷贝 goroutine 已全部结束）后输出最后一个无换行尾行。
func (s *lineSink) Flush() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.dropping {
		s.dropping = false
		s.buf = s.buf[:0]
		return
	}
	if len(s.buf) == 0 {
		return
	}
	line := decodeLineBytes(s.buf)
	s.buf = s.buf[:0]
	if line != "" && s.cb != nil {
		s.cb(line)
	}
}

// Start 保持既有签名与语义（仅 stderr 回调），内部委托给 StartStream。
func (realSpawner) Start(name string, args []string, onLine func(string)) (*Process, error) {
	var h StreamHandlers
	if onLine != nil {
		h.OnStderr = onLine
	}
	return realSpawner{}.StartStream(name, args, h)
}

func (realSpawner) StartStream(name string, args []string, h StreamHandlers) (*Process, error) {
	cmd := exec.Command(resolveExecName(name), args...)
	procAttrHideConsole(cmd)
	cmd.WaitDelay = streamWaitDelay
	p := &Process{cmd: cmd, done: make(chan Outcome, 1)}

	// nil 回调表示不接该管道：绝不把管道交给没人消费的 writer，也不把子进程接到
	// 会写满阻塞的管道上（与旧实现一致）。非 nil 回调交给 lineSink，由 os/exec
	// 负责管道与拷贝 goroutine。
	var outSink, errSink *lineSink
	if h.OnStdout != nil {
		outSink = &lineSink{cb: h.OnStdout}
		cmd.Stdout = outSink
	}
	if h.OnStderr != nil {
		errSink = &lineSink{cb: h.OnStderr}
		cmd.Stderr = errSink
	}
	if err := cmd.Start(); err != nil {
		return nil, err // 修复：不再返回 done channel 永不关闭的半成品 Process
	}

	go func() {
		// cmd.Wait 会等待 os/exec 的拷贝 goroutine 排空管道；若后代持有写端，
		// WaitDelay 到点后关闭父端读端解除阻塞。返回后再 Flush 残余行，保证回调
		// 不与 Wait() 返回后的读取并发。
		err := cmd.Wait()
		if outSink != nil {
			outSink.Flush()
		}
		if errSink != nil {
			errSink.Flush()
		}
		if err == nil {
			p.done <- Outcome{ExitCode: 0}
			close(p.done)
			return
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			p.done <- Outcome{ExitCode: ee.ExitCode()}
		} else if cmd.ProcessState != nil {
			// 例如 WaitDelay 到期（子进程已退出但管道被后代持有）：尽量保留真实退出码。
			p.done <- Outcome{ExitCode: cmd.ProcessState.ExitCode()}
		} else {
			p.done <- Outcome{ExitCode: -1}
		}
		close(p.done)
	}()
	return p, nil
}

// Signal sends a graceful interrupt (SIGINT/CTRL_BREAK); returns error if not running.
func (p *Process) Signal() error {
	if p.cmd == nil || p.cmd.Process == nil {
		return errors.New("not running")
	}
	return p.cmd.Process.Signal(sigint())
}

// Kill force-terminates the process.
func (p *Process) Kill() error {
	if p.cmd == nil || p.cmd.Process == nil {
		return errors.New("not running")
	}
	return p.cmd.Process.Kill()
}

// Done returns a channel closed when the process exits (with its Outcome).
func (p *Process) Done() <-chan Outcome {
	return p.done
}

// Wait blocks until the process exits and returns its Outcome.
func (p *Process) Wait() Outcome {
	out, ok := <-p.done
	if !ok {
		return Outcome{}
	}
	return out
}

// execResult extracts the exit code; 0 for nil, -1 for non-exit errors.
func execResult(err error) int {
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	return -1
}

// PipedProcess 是长驻子进程的裸管道句柄（供二进制协议使用，例如 ssh -s sftp）。
type PipedProcess struct {
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	Stderr io.ReadCloser

	proc *Process

	mu     sync.Mutex
	errBuf []byte // 有界 stderr 环形缓冲（最近 16KB）
}

const pipedStderrKeep = 16 * 1024

// StartPipes 起一个长驻子进程并交出三路裸管道。
// stderr 必须由本原语自己 drain —— 调用方不读也不会把 64KB 管道写满而假死。
func StartPipes(name string, args ...string) (*PipedProcess, error) {
	return StartPipesContext(context.Background(), name, args...)
}

// StartPipesContext 与 StartPipes 相同，但将 ctx 绑定到子进程生命周期（exec.CommandContext）。
// ctx 取消时会终止子进程，避免拨号/连接阶段无法被打断。
func StartPipesContext(ctx context.Context, name string, args ...string) (*PipedProcess, error) {
	cmd := exec.CommandContext(ctx, resolveExecName(name), args...)
	procAttrHideConsole(cmd)
	cmd.WaitDelay = streamWaitDelay
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdin.Close()
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		_ = stdout.Close()
		_ = stderr.Close()
		return nil, err
	}
	p := &PipedProcess{Stdin: stdin, Stdout: stdout, Stderr: stderr, proc: &Process{cmd: cmd, done: make(chan Outcome, 1)}}
	var drain sync.WaitGroup
	drain.Add(1)
	go func() {
		defer drain.Done()
		buf := make([]byte, 4096)
		for {
			n, rerr := stderr.Read(buf)
			if n > 0 {
				p.mu.Lock()
				p.errBuf = append(p.errBuf, buf[:n]...)
				if len(p.errBuf) > pipedStderrKeep {
					p.errBuf = p.errBuf[len(p.errBuf)-pipedStderrKeep:]
				}
				p.mu.Unlock()
			}
			if rerr != nil {
				break
			}
		}
		_ = stderr.Close()
	}()
	// 与 StartStream 同序：先等 stderr drain 到 EOF，再 cmd.Wait()。
	// 反过来会让 Wait 关闭父端管道、截断 stderr，且与读取并发（-race 会抓）。
	go func() {
		drain.Wait()
		err := cmd.Wait()
		p.proc.done <- Outcome{ExitCode: execResult(err)}
		close(p.proc.done)
	}()
	return p, nil
}

// StderrText 返回后台 drain 到的 stderr 尾部（错误上报的唯一来源）。
func (p *PipedProcess) StderrText() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return strings.TrimSpace(string(p.errBuf))
}

// Wait 返回子进程的退出结果；按契约只应调用一次，重复调用返回零值 Outcome。
func (p *PipedProcess) Wait() Outcome { return p.proc.Wait() }

func (p *PipedProcess) Kill() error { return p.proc.Kill() }

// Signal 发送优雅中断（SIGINT/CTRL_BREAK），与 Process.Signal 同语义（spec §12.3 g）。
func (p *PipedProcess) Signal() error { return p.proc.Signal() }

// Close 关闭管道并终止子进程；调用方在传输结束后必须调用，避免长驻 ssh 泄漏。
// 幂等：子进程已经退出（含已被 Wait 回收）时不再 Kill，重复调用返回 nil。
//
// F1（Task 3 评审）：**必须也关父端 stderr 读端**。drain 的 Read 只在 stderr 写端
// 全部关闭后才 EOF；若后代进程仍持有 fd 2（sleep &、ProxyCommand、ControlPersist 等），
// 不关读端会把 drain → drain.Wait() → cmd.Wait() 整条链无限挂住，Close/Kill 都解不开。
// 关父端读端会让 Read 立刻返回错误，从而解除阻塞。
// 注意：本原语**不保证杀死后代进程**（只杀直接子进程）。
func (p *PipedProcess) Close() error {
	_ = p.Stdin.Close()
	_ = p.Stdout.Close()
	_ = p.Stderr.Close()
	return p.proc.killIfAlive()
}

// killIfAlive 终止子进程；子进程已经结束时不返回错误（Close 的幂等语义要求）。
// 与 Kill 的区别：Kill 原样抛出 os.Process 的错误，而 Close 必须把"已经没了"
// 视为成功——Windows 上这个区分不能只看错误码（详见 procexit_windows.go）。
func (p *Process) killIfAlive() error {
	if p.processExitedOS() {
		return nil
	}
	if err := p.Kill(); err != nil && !p.killErrorIsGone(err) {
		return err
	}
	return nil
}
