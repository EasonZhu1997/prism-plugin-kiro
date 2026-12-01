package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// acpError 是 JSON-RPC 错误。
type acpError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *acpError) Error() string { return fmt.Sprintf("ACP 错误 %d：%s", e.Code, e.Message) }

// acpMsg 覆盖 JSON-RPC 2.0 的请求、响应与通知。
type acpMsg struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *acpError       `json:"error,omitempty"`
}

type acpReply struct {
	result json.RawMessage
	err    *acpError
}

// acpConn 是与 kiro-cli acp 子进程的 JSON-RPC 连接：一个 goroutine 按行读取 stdout 并按顺序分发，
// 通知与入站请求在读取 goroutine 中同步处理（因此响应到达时，它之前的通知都已处理完）。
type acpConn struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	wmu   sync.Mutex

	mu      sync.Mutex
	nextID  int64
	pending map[string]chan acpReply
	closed  bool
	done    chan struct{}

	onNotify  func(method string, params json.RawMessage)
	onRequest func(id json.RawMessage, method string, params json.RawMessage)
}

// startACP 以 acp --agent-engine=v3 启动 kiro-cli；子进程继承本进程的环境变量。
func startACP(path string, onNotify func(string, json.RawMessage), onRequest func(json.RawMessage, string, json.RawMessage)) (*acpConn, error) {
	cmd := exec.Command(path, "acp", "--agent-engine=v3")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	c := &acpConn{cmd: cmd, stdin: stdin, pending: map[string]chan acpReply{}, done: make(chan struct{}), onNotify: onNotify, onRequest: onRequest}
	go c.readLoop(stdout)
	go func() {
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			logf("msg=Kiro CLI 诊断输出 text=%q", sc.Text())
		}
	}()
	return c, nil
}

func (c *acpConn) readLoop(r io.Reader) {
	br := bufio.NewReaderSize(r, 1<<20)
	for {
		line, err := br.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			c.dispatch(trimmed)
		}
		if err != nil {
			break
		}
	}
	c.mu.Lock()
	c.closed = true
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
	c.mu.Unlock()
	close(c.done)
}

func (c *acpConn) dispatch(line []byte) {
	var m acpMsg
	if err := json.Unmarshal(line, &m); err != nil {
		logf("msg=丢弃无法解析的 ACP 行 bytes=%d", len(line))
		return
	}
	hasID := len(m.ID) > 0 && string(m.ID) != "null"
	switch {
	case m.Method != "" && hasID:
		c.onRequest(m.ID, m.Method, m.Params)
	case m.Method != "":
		c.onNotify(m.Method, m.Params)
	case hasID:
		c.mu.Lock()
		ch := c.pending[string(m.ID)]
		delete(c.pending, string(m.ID))
		c.mu.Unlock()
		if ch != nil {
			ch <- acpReply{result: m.Result, err: m.Error}
		}
	}
}

func (c *acpConn) write(m acpMsg) error {
	m.JSONRPC = "2.0"
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()
	_, err = c.stdin.Write(append(data, '\n'))
	return err
}

// start 写出一个请求并返回等待响应的通道（写出之后才返回，调用方据此判断“写出 prompt 之后”）。
func (c *acpConn) start(method string, params any) (<-chan acpReply, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, fmt.Errorf("kiro-cli 已退出")
	}
	c.nextID++
	id := json.RawMessage(fmt.Sprint(c.nextID))
	ch := make(chan acpReply, 1)
	c.pending[string(id)] = ch
	c.mu.Unlock()
	if err := c.write(acpMsg{ID: id, Method: method, Params: raw}); err != nil {
		return nil, err
	}
	return ch, nil
}

// call 发出请求并等待响应。
func (c *acpConn) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	ch, err := c.start(method, params)
	if err != nil {
		return nil, err
	}
	select {
	case r, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("kiro-cli 在 %s 返回之前退出", method)
		}
		if r.err != nil {
			return nil, r.err
		}
		return r.result, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%s 超时：%w", method, ctx.Err())
	}
}

// notify 发出通知。
func (c *acpConn) notify(method string, params any) error {
	raw, err := json.Marshal(params)
	if err != nil {
		return err
	}
	return c.write(acpMsg{Method: method, Params: raw})
}

// reply 回复入站请求。
func (c *acpConn) reply(id json.RawMessage, result any) error {
	raw, err := json.Marshal(result)
	if err != nil {
		return err
	}
	return c.write(acpMsg{ID: id, Result: raw})
}

// replyError 以错误回复入站请求。
func (c *acpConn) replyError(id json.RawMessage, code int, message string) error {
	return c.write(acpMsg{ID: id, Error: &acpError{Code: code, Message: message}})
}

// stop 关闭 kiro-cli 的 stdin 并等待它退出，grace 内未退出则强制结束。
func (c *acpConn) stop(grace time.Duration) {
	c.wmu.Lock()
	_ = c.stdin.Close()
	c.wmu.Unlock()
	select {
	case <-c.done:
	case <-time.After(grace):
		_ = c.cmd.Process.Kill()
	}
	_ = c.cmd.Wait()
}

// kiroVersion 执行 kiro-cli --version，返回版本号（输出形如 kiro-cli 3.7.0）。
func kiroVersion(path string) string {
	out, err := exec.Command(path, "--version").Output()
	if err != nil {
		return ""
	}
	fields := strings.Fields(string(out))
	if len(fields) == 0 {
		return ""
	}
	return fields[len(fields)-1]
}

// logf 向 stderr 写一行中文日志（stdout 只写 PluginBridge 消息）。
func logf(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "stub-plugin "+format+"\n", args...)
}
