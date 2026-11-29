package fakeacp

import (
	"errors"
	"fmt"
	"io"
	"sync"
)

// Process 是 World.Spawn 启动的进程内实例，相当于一个 kiro-cli 子进程：
// 向 Stdin 写请求，从 Stdout 读 JSON-RPC 消息，从 Stderr 读诊断文本。
//
// Stdin 与 Stdout 是 io.Pipe（没有缓冲，写入会阻塞到对端读取，与真实管道一样有背压）；
// Stderr 带无限缓冲，客户端不读也不会阻塞 Fake。关闭 Stdin 相当于关闭子进程的 stdin：
// 实例读到 EOF 后退出（场景 IgnoreStdinEOF 时除外）。
type Process struct {
	Stdin  io.WriteCloser
	Stdout io.ReadCloser
	Stderr io.ReadCloser

	inst *instance
}

// ErrProcessExited 是实例退出后写 Stdin 得到的错误。
var ErrProcessExited = errors.New("fake-kiro-cli 进程已退出")

// ExitError 是实例以非零退出码退出或被强制结束时 Wait 返回的错误。
type ExitError struct {
	Code   int
	Killed bool
}

func (e *ExitError) Error() string {
	if e.Killed {
		return "fake-kiro-cli 进程被强制结束"
	}
	return fmt.Sprintf("fake-kiro-cli 进程以退出码 %d 退出", e.Code)
}

func spawnInProcess(w *World, name string, pid int, args []string) *Process {
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	errPipe := newBufferPipe()
	in := newInstance(w, name, pid, args, inR, outW, errPipe)
	in.closeIO = func() {
		_ = outW.Close()
		errPipe.closeWrite()
		_ = inR.CloseWithError(ErrProcessExited)
	}
	p := &Process{Stdin: inW, Stdout: outR, Stderr: errPipe, inst: in}
	w.mu.Lock()
	in.proc = p
	w.mu.Unlock()
	go in.run()
	return p
}

// Name 返回实例名（p1、p2……），与记录中的 Proc 一致。
func (p *Process) Name() string { return p.inst.name }

// Pid 返回实例的进程号（进程内实例为虚拟值，出现在 SessionHeldElsewhereError 中）。
func (p *Process) Pid() int { return p.inst.pid }

// Done 在实例退出后关闭。
func (p *Process) Done() <-chan struct{} { return p.inst.done }

// Exited 报告实例是否已退出。
func (p *Process) Exited() bool {
	select {
	case <-p.inst.done:
		return true
	default:
		return false
	}
}

// ExitCode 返回退出码；实例仍在运行时返回 -1。
func (p *Process) ExitCode() int {
	if !p.Exited() {
		return -1
	}
	return p.inst.exitCode
}

// Wait 等待实例退出：退出码为 0 时返回 nil，否则返回 *ExitError。
func (p *Process) Wait() error {
	<-p.inst.done
	p.inst.w.mu.Lock()
	killed := p.inst.killed
	p.inst.w.mu.Unlock()
	if killed {
		return &ExitError{Code: p.inst.exitCode, Killed: true}
	}
	if p.inst.exitCode != 0 {
		return &ExitError{Code: p.inst.exitCode}
	}
	return nil
}

// Kill 强制结束实例（相当于进程被杀）：不再输出任何内容，占用随之释放。
func (p *Process) Kill() error {
	p.inst.kill()
	return nil
}

// bufferPipe 是写入不阻塞的管道：Fake 写 stderr，客户端按需读取。
type bufferPipe struct {
	mu     sync.Mutex
	cond   *sync.Cond
	buf    []byte
	closed bool // 写端已关闭：读完缓冲后返回 EOF
	gone   bool // 读端已关闭：之后的写入被丢弃
}

func newBufferPipe() *bufferPipe {
	p := &bufferPipe{}
	p.cond = sync.NewCond(&p.mu)
	return p
}

func (p *bufferPipe) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.closed && !p.gone {
		p.buf = append(p.buf, b...)
		p.cond.Broadcast()
	}
	return len(b), nil
}

func (p *bufferPipe) Read(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for len(p.buf) == 0 && !p.closed && !p.gone {
		p.cond.Wait()
	}
	if len(p.buf) == 0 {
		return 0, io.EOF
	}
	n := copy(b, p.buf)
	p.buf = p.buf[n:]
	return n, nil
}

// Close 关闭读端。
func (p *bufferPipe) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.gone = true
	p.buf = nil
	p.cond.Broadcast()
	return nil
}

func (p *bufferPipe) closeWrite() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.cond.Broadcast()
}
