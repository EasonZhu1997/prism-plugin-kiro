package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"
)

// 调用失败的几类原因。
var (
	errTimeout = errors.New("请求超时")
	errExited  = errors.New("kiro-cli 已退出或 stdout 已关闭")
)

// rpcError 是 JSON-RPC 2.0 的错误对象。
type rpcError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *rpcError) Error() string { return fmt.Sprintf("JSON-RPC 错误 %d：%s", e.Code, e.Message) }

// message 覆盖请求、响应与通知三种 JSON-RPC 消息。
type message struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

func hasID(id json.RawMessage) bool { return len(id) > 0 && string(id) != "null" }

// procEntry 是一个本机进程的记录，用于确认探针结束后没有残留由它启动的 kiro-cli 进程。
// Created 是创建时间，用于排除 PID 被复用的无关进程（取不到时为 0）。
type procEntry struct {
	PID     uint32 `json:"pid"`
	PPID    uint32 `json:"ppid,omitempty"`
	Exe     string `json:"exe"`
	Created int64  `json:"created,omitempty"`
}

// inbound 是从 kiro-cli stdout 读到的一条消息、原始行与到达时间。
type inbound struct {
	msg message
	raw json.RawMessage
	at  time.Time
}

// capture 收集某个时间窗口内到达的通知与入站请求（不含响应）。
type capture struct {
	mu    sync.Mutex
	items []inbound
}

func (c *capture) add(in inbound) {
	c.mu.Lock()
	c.items = append(c.items, in)
	c.mu.Unlock()
}

// proc 是一个 kiro-cli acp --agent-engine=v3 子进程及其上的最小 JSON-RPC 循环。
// stdout 只按行解析为 JSON-RPC 消息；stderr 单独读取，只作诊断文本记录。
type proc struct {
	name    string
	rec     *recorder
	cmd     *exec.Cmd
	stdin   *os.File
	started time.Time

	writeMu sync.Mutex

	mu          sync.Mutex
	nextID      int64
	pending     map[string]chan inbound
	captures    map[*capture]struct{}
	background  []inbound
	stdinClosed bool
	exitErr     error
	exitedAt    time.Time
	eofAt       time.Time

	permCh   chan inbound // session/request_permission 入站请求，交给场景决定如何回复
	notifyCh chan inbound // 通知，非阻塞投递；满了就丢，完整记录另见 capture 与帧日志

	exited     chan struct{}
	stdoutDone chan struct{}
	stderrDone chan struct{}
}

// startProc 以固定参数 acp --agent-engine=v3 启动 kiro-cli。三条管道都由探针自己创建，
// 这样 Wait 只等待进程退出，stdout 的 EOF 单独记录（子孙进程持有管道时二者时间不同）。
func startProc(name, kiroPath, dir string, rec *recorder) (*proc, error) {
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		closeAll(inR, inW)
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		closeAll(inR, inW, outR, outW)
		return nil, err
	}
	cmd := exec.Command(kiroPath, "acp", "--agent-engine=v3")
	cmd.Dir = dir
	cmd.Stdin = inR
	cmd.Stdout = outW
	cmd.Stderr = errW
	prepareCommand(cmd)
	if err := cmd.Start(); err != nil {
		closeAll(inR, inW, outR, outW, errR, errW)
		return nil, err
	}
	// 子进程已继承各自的一端；父进程关闭这些副本，否则读不到 EOF。
	closeAll(inR, outW, errW)

	p := &proc{
		name:       name,
		rec:        rec,
		cmd:        cmd,
		stdin:      inW,
		started:    time.Now(),
		pending:    map[string]chan inbound{},
		captures:   map[*capture]struct{}{},
		permCh:     make(chan inbound, 32),
		notifyCh:   make(chan inbound, 8192),
		exited:     make(chan struct{}),
		stdoutDone: make(chan struct{}),
		stderrDone: make(chan struct{}),
	}
	go p.readStdout(outR)
	go p.readStderr(errR)
	go func() {
		err := cmd.Wait()
		p.mu.Lock()
		p.exitErr = err
		p.exitedAt = time.Now()
		p.mu.Unlock()
		close(p.exited)
	}()
	rec.logf("%s：kiro-cli 已启动，pid=%d", name, cmd.Process.Pid)
	return p, nil
}

func closeAll(files ...*os.File) {
	for _, f := range files {
		_ = f.Close()
	}
}

func (p *proc) readStdout(r *os.File) {
	defer close(p.stdoutDone)
	defer r.Close()
	// ReadBytes 会按需扩展缓冲，单行长度不设上限（插件要求不小于 64 MiB）。
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		line = bytes.TrimRight(line, "\r\n")
		if len(bytes.TrimSpace(line)) > 0 {
			p.handleLine(line)
		}
		if err != nil {
			p.mu.Lock()
			p.eofAt = time.Now()
			p.mu.Unlock()
			return
		}
	}
}

func (p *proc) readStderr(r *os.File) {
	defer close(p.stderrDone)
	defer r.Close()
	br := bufio.NewReaderSize(r, 64<<10)
	for {
		line, err := br.ReadBytes('\n')
		line = bytes.TrimRight(line, "\r\n")
		if len(line) > 0 {
			p.rec.stderr(p.name, string(line))
		}
		if err != nil {
			return
		}
	}
}

func (p *proc) handleLine(line []byte) {
	at := time.Now()
	raw := append(json.RawMessage(nil), line...)
	var m message
	if err := json.Unmarshal(raw, &m); err != nil {
		p.rec.frame(p.name, "in-unparsable", raw, at)
		p.rec.logf("%s：stdout 出现无法解析为 JSON 的行（原文只在帧日志中）", p.name)
		return
	}
	p.rec.frame(p.name, "in", raw, at)
	in := inbound{msg: m, raw: raw, at: at}
	isResponse := m.Method == "" && hasID(m.ID)

	var ch chan inbound
	p.mu.Lock()
	if !isResponse {
		if len(p.captures) == 0 {
			p.background = append(p.background, in)
		}
		for c := range p.captures {
			c.add(in)
		}
	} else {
		key := string(m.ID)
		ch = p.pending[key]
		delete(p.pending, key)
	}
	p.mu.Unlock()

	switch {
	case isResponse:
		if ch != nil {
			ch <- in
		} else {
			p.rec.logf("%s：收到未匹配的响应 id=%s", p.name, string(m.ID))
		}
	case m.Method != "" && hasID(m.ID):
		if m.Method == "session/request_permission" {
			select {
			case p.permCh <- in:
			default:
				// 正常流程不会积压这么多审批；超出时回复 cancelled，避免 kiro-cli 一直等待。
				go p.reply(m.ID, map[string]any{"outcome": map[string]any{"outcome": "cancelled"}}, nil)
			}
			return
		}
		// 探针没有实现的入站请求一律回复 -32601，避免 kiro-cli 等待。
		p.rec.logf("%s：收到未实现的入站请求 %s，回复 -32601", p.name, m.Method)
		go p.reply(m.ID, nil, &rpcError{Code: -32601, Message: "Method not found: " + m.Method})
	case m.Method != "":
		select {
		case p.notifyCh <- in:
		default:
		}
	default:
		p.rec.logf("%s：收到既不是请求、通知也不是响应的消息", p.name)
	}
}

// write 把一条消息编码为一行写入 kiro-cli 的 stdin。
func (p *proc) write(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	p.mu.Lock()
	closed := p.stdinClosed
	p.mu.Unlock()
	if closed {
		return errors.New("stdin 已关闭")
	}
	p.rec.frame(p.name, "out", b, time.Now())
	_, err = p.stdin.Write(append(b, '\n'))
	return err
}

// writeWithTimeout 在独立 goroutine 中写出，管道写满时也不会让调用方无限期阻塞。
func (p *proc) writeWithTimeout(v any, timeout time.Duration) error {
	done := make(chan error, 1)
	go func() { done <- p.write(v) }()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errTimeout
	}
}

// send 写出一个请求，返回用于等待响应的通道。
func (p *proc) send(method string, params any, timeout time.Duration) (string, chan inbound, time.Time, error) {
	p.mu.Lock()
	p.nextID++
	id := p.nextID
	key := strconv.FormatInt(id, 10)
	ch := make(chan inbound, 1)
	p.pending[key] = ch
	p.mu.Unlock()
	start := time.Now()
	msg := map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
	if err := p.writeWithTimeout(msg, timeout); err != nil {
		p.forget(key)
		return key, nil, start, err
	}
	return key, ch, start, nil
}

// wait 等待 send 发出的请求的响应，直到超时或 stdout 关闭。
func (p *proc) wait(key string, ch chan inbound, start time.Time, timeout time.Duration) (inbound, time.Duration, error) {
	remaining := timeout - time.Since(start)
	if remaining < time.Millisecond {
		remaining = time.Millisecond
	}
	timer := time.NewTimer(remaining)
	defer timer.Stop()
	select {
	case in := <-ch:
		return in, time.Since(start), nil
	case <-timer.C:
		p.forget(key)
		return inbound{}, time.Since(start), errTimeout
	case <-p.stdoutDone:
		// 同一个 reader goroutine 先投递响应再关闭 stdoutDone，这里再查一次。
		select {
		case in := <-ch:
			return in, time.Since(start), nil
		default:
		}
		p.forget(key)
		return inbound{}, time.Since(start), errExited
	}
}

// call 发出请求并同步等待响应。
func (p *proc) call(method string, params any, timeout time.Duration) (inbound, time.Duration, error) {
	key, ch, start, err := p.send(method, params, timeout)
	if err != nil {
		return inbound{}, time.Since(start), err
	}
	return p.wait(key, ch, start, timeout)
}

func (p *proc) forget(key string) {
	p.mu.Lock()
	delete(p.pending, key)
	p.mu.Unlock()
}

// notify 写出一条通知（没有 id，不等待响应）。
func (p *proc) notify(method string, params any) error {
	return p.writeWithTimeout(map[string]any{"jsonrpc": "2.0", "method": method, "params": params}, 10*time.Second)
}

// reply 回复 kiro-cli 发来的入站请求。
func (p *proc) reply(id json.RawMessage, result any, rerr *rpcError) error {
	msg := map[string]any{"jsonrpc": "2.0", "id": id}
	if rerr != nil {
		msg["error"] = rerr
	} else {
		msg["result"] = result
	}
	return p.writeWithTimeout(msg, 10*time.Second)
}

func (p *proc) beginCapture() *capture {
	c := &capture{}
	p.mu.Lock()
	p.captures[c] = struct{}{}
	p.mu.Unlock()
	return c
}

func (p *proc) endCapture(c *capture) []inbound {
	p.mu.Lock()
	delete(p.captures, c)
	p.mu.Unlock()
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]inbound(nil), c.items...)
}

// takeBackground 取走不在任何请求窗口内到达的通知与入站请求。
func (p *proc) takeBackground() []inbound {
	p.mu.Lock()
	defer p.mu.Unlock()
	b := p.background
	p.background = nil
	return b
}

func (p *proc) drainNotify() {
	for {
		select {
		case <-p.notifyCh:
		default:
			return
		}
	}
}

func (p *proc) closeStdin() {
	p.mu.Lock()
	already := p.stdinClosed
	p.stdinClosed = true
	p.mu.Unlock()
	if !already {
		_ = p.stdin.Close()
	}
}

func (p *proc) isExited() bool {
	select {
	case <-p.exited:
		return true
	default:
		return false
	}
}

// exitInfo 记录关闭 stdin 之后 kiro-cli 的退出耗时。
type exitInfo struct {
	ExitAfterMs      int64  `json:"exitAfterMs"`
	StdoutEOFAfterMs int64  `json:"stdoutEofAfterMs"`
	Forced           bool   `json:"forced"`
	AlreadyExited    bool   `json:"alreadyExited,omitempty"`
	ExitError        string `json:"exitError,omitempty"`
}

// shutdown 关闭 stdin 并等待进程退出；超过 grace 仍未退出时结束整个进程树。
func (p *proc) shutdown(grace time.Duration) exitInfo {
	var info exitInfo
	info.AlreadyExited = p.isExited()
	t0 := time.Now()
	p.closeStdin()
	select {
	case <-p.exited:
	case <-time.After(grace):
		info.Forced = true
		killTree(p.cmd)
		select {
		case <-p.exited:
		case <-time.After(15 * time.Second):
		}
	}
	select {
	case <-p.stdoutDone:
	case <-time.After(10 * time.Second):
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	info.ExitAfterMs = -1
	if !p.exitedAt.IsZero() {
		info.ExitAfterMs = p.exitedAt.Sub(t0).Milliseconds()
	}
	info.StdoutEOFAfterMs = -1
	if !p.eofAt.IsZero() {
		info.StdoutEOFAfterMs = p.eofAt.Sub(t0).Milliseconds()
	}
	if p.exitErr != nil {
		info.ExitError = p.exitErr.Error()
	}
	return info
}

// kill 立即结束整个进程树，只在探针到期或被中断时使用。
func (p *proc) kill() {
	p.closeStdin()
	if !p.isExited() {
		killTree(p.cmd)
	}
}
