package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

// maxHubLine 是 Hub 读取插件 stdout 的单行上限（2 MiB），不小于它的行会让 Hub 终止插件进程。
const maxHubLine = 2 * 1024 * 1024

// 事件信封的 event 取值。
const (
	eventPlugin  = "plugin.event"
	eventHistory = "history.stream"
)

// Plugin_Event 中会话事件的 type（设计决定 D13）：只刷新 Hub 目录条目或缓存详情、不带新对话内容的事件为 session.info，
// Turn 的进度与 Turn 进行中的刷新为 session.updated。
const (
	eventTypeInfo    = "session.info"
	eventTypeUpdated = "session.updated"
)

// response 是插件对一个请求的响应信封 {"id","ok","payload","error"}。
type response struct {
	ID      string
	OK      bool
	Payload json.RawMessage
	Code    string
	Message string
}

// errText 返回失败响应的错误码与消息。
func (r response) errText() string {
	return fmt.Sprintf("错误码 %q：%s", r.Code, clip(r.Message, 300))
}

// event 是插件写出的一个事件信封。
type event struct {
	Seq   int
	Name  string // plugin.event 或 history.stream
	SubID string // plugin.event 的 subscription_id
	Event obj    // plugin.event 的 event（Plugin_Event）
	Body  obj    // history.stream 的载荷（HistoryStreamEvent）
}

// pluginType 返回 Plugin_Event 的 type。
func (e event) pluginType() string { return str(e.Event["type"]) }

// payload 返回 Plugin_Event 的 payload。
func (e event) payload() obj { return asObj(e.Event["payload"]) }

// sessionID 返回 Plugin_Event 所属的会话：payload.session_id，其次 native_session 与 session_hint 中的会话 ID。
func (e event) sessionID() string {
	p := e.payload()
	for _, v := range []any{p["session_id"], asObj(p["native_session"])["native_session_id"], asObj(p["session_hint"])["native_session_id"]} {
		if s := str(v); s != "" {
			return s
		}
	}
	return ""
}

// runID 返回 Plugin_Event 的 payload.run_id。
func (e event) runID() string { return str(e.payload()["run_id"]) }

// bareUpdate 报告 Plugin_Event 是否是只带 summary 的 session.updated：既无 payload.text 又无 payload.run_id。Hub 0.1.24 把
// session.info 以外的事件作为对话事件转给 Panel，消息文本取 payload.text、没有时取 summary（internal/bridge/reverse_sync.go
// 与 router.go 的 assistantTextFromEvent），这样的事件会在 Panel 的对话中显示为一条“会话已更新”之类的消息；只刷新目录或
// 详情的事件应为 session.info（设计决定 D13）。
func (e event) bareUpdate() bool {
	if e.Name != eventPlugin || e.pluginType() != eventTypeUpdated {
		return false
	}
	p := e.payload()
	return str(p["text"]) == "" && str(p["run_id"]) == ""
}

// pluginProc 是以子进程运行的插件：一个 goroutine 读 stdout（响应与事件），一个读 stderr（日志）。
type pluginProc struct {
	cmd   *exec.Cmd
	stdin io.WriteCloser
	wmu   sync.Mutex

	mu         sync.Mutex
	nextID     int
	pending    map[string]chan response
	sent       map[string]string // 请求 ID → 方法名
	events     []event
	raw        []string
	stderr     []string
	violations []string
	changed    chan struct{}
	stdoutEOF  bool

	readers sync.WaitGroup
	done    chan struct{} // 进程退出且 stdout、stderr 都读完后关闭
}

// startPlugin 启动插件可执行文件（不带参数，与 Hub 一致），工作目录为 dir，环境变量为 env。
func startPlugin(path, dir string, env []string) (*pluginProc, error) {
	cmd := exec.Command(path)
	cmd.Dir = dir
	cmd.Env = env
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
	p := &pluginProc{
		cmd: cmd, stdin: stdin,
		pending: map[string]chan response{}, sent: map[string]string{},
		changed: make(chan struct{}), done: make(chan struct{}),
	}
	p.readers.Add(2)
	go p.readStdout(stdout)
	go p.readStderr(stderr)
	go func() {
		p.readers.Wait()
		_ = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// notifyLocked 唤醒等待事件或响应的调用方；调用方必须持有 p.mu。
func (p *pluginProc) notifyLocked() {
	close(p.changed)
	p.changed = make(chan struct{})
}

func (p *pluginProc) violation(format string, args ...any) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.violations = append(p.violations, fmt.Sprintf(format, args...))
}

func (p *pluginProc) readStdout(r io.Reader) {
	defer p.readers.Done()
	br := bufio.NewReaderSize(r, 1<<16)
	for {
		line, err := br.ReadBytes('\n')
		if trimmed := bytes.TrimRight(line, "\r\n"); len(trimmed) > 0 {
			p.handleLine(trimmed)
		}
		if err != nil {
			break
		}
	}
	p.mu.Lock()
	p.stdoutEOF = true
	for id, ch := range p.pending {
		close(ch)
		delete(p.pending, id)
	}
	p.notifyLocked()
	p.mu.Unlock()
}

// handleLine 校验并分发 stdout 的一行：stdout 只能写 PluginBridge 消息（需求 6.4），字段为 snake_case（需求 6.3），
// 单行小于 2 MiB。
func (p *pluginProc) handleLine(line []byte) {
	if len(line) >= maxHubLine {
		p.violation("插件 stdout 出现 %d 字节的行，不小于 Hub 的单行上限 2 MiB（Hub 会因此终止插件）", len(line))
	}
	var generic any
	if err := json.Unmarshal(line, &generic); err != nil {
		p.violation("插件 stdout 出现无法解析为 JSON 的行（stdout 只能写 PluginBridge 消息）：%s", clip(string(line), 120))
		return
	}
	top, ok := generic.(map[string]any)
	if !ok {
		p.violation("插件 stdout 出现不是 JSON 对象的行：%s", clip(string(line), 120))
		return
	}
	if bad := firstNonSnakeKey(top); bad != "" {
		p.violation("插件输出的字段 %q 不是 snake_case（PluginBridge v4 要求线上字段为 snake_case）：%s", bad, clip(string(line), 160))
	}
	p.mu.Lock()
	p.raw = append(p.raw, string(line))
	p.mu.Unlock()
	if name, isEvent := top["event"]; isEvent {
		p.handleEvent(str(name), asObj(top["payload"]), line)
		return
	}
	id, hasID := top["id"].(string)
	if !hasID {
		p.violation("插件 stdout 出现既不是响应也不是事件的 JSON 行：%s", clip(string(line), 120))
		return
	}
	resp := response{ID: id, OK: top["ok"] == true}
	if raw, ok := rawField(line, "payload"); ok {
		resp.Payload = raw
	}
	if e := asObj(top["error"]); e != nil {
		resp.Code, resp.Message = str(e["code"]), str(e["message"])
	}
	if _, ok := top["ok"].(bool); !ok {
		p.violation("响应 %s 缺少布尔字段 ok", id)
	}
	p.mu.Lock()
	ch := p.pending[id]
	delete(p.pending, id)
	_, known := p.sent[id]
	p.mu.Unlock()
	switch {
	case ch != nil:
		ch <- resp
	case !known:
		p.violation("插件返回了未知请求 ID %q 的响应", id)
	}
}

// rawField 返回对象 line 中字段 key 的原始 JSON。
func rawField(line []byte, key string) (json.RawMessage, bool) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(line, &fields) != nil {
		return nil, false
	}
	raw, ok := fields[key]
	return raw, ok
}

func (p *pluginProc) handleEvent(name string, payload obj, line []byte) {
	ev := event{Name: name}
	switch name {
	case eventPlugin:
		ev.SubID = str(payload["subscription_id"])
		ev.Event = asObj(payload["event"])
		if ev.SubID == "" || ev.Event == nil {
			p.violation("plugin.event 的载荷应含 subscription_id 与 event 对象：%s", clip(string(line), 160))
			return
		}
		// 全程检查（设计决定 D13）：驱动收到的事件中不得有只带 summary 的 session.updated。
		if ev.bareUpdate() {
			p.violation("插件推送了既无 text 又无 run_id 的 session.updated（summary：%s）：Hub 0.1.24 会把 summary 当作 Panel 对话中的"+
				"一条消息显示，只刷新目录或详情的事件应为 session.info（设计决定 D13）", clip(str(ev.Event["summary"]), 80))
		}
	case eventHistory:
		ev.Body = payload
		if str(payload["stream_id"]) == "" || str(payload["type"]) == "" {
			p.violation("history.stream 的载荷应含 stream_id 与 type：%s", clip(string(line), 160))
			return
		}
	default:
		p.violation("插件写出了未知的事件 %q（只允许 plugin.event 与 history.stream）", name)
		return
	}
	p.mu.Lock()
	ev.Seq = len(p.events)
	p.events = append(p.events, ev)
	p.notifyLocked()
	p.mu.Unlock()
}

func (p *pluginProc) readStderr(r io.Reader) {
	defer p.readers.Done()
	br := bufio.NewReaderSize(r, 1<<16)
	for {
		line, err := br.ReadString('\n')
		if text := strings.TrimRight(line, "\r\n"); text != "" {
			p.mu.Lock()
			p.stderr = append(p.stderr, text)
			p.mu.Unlock()
		}
		if err != nil {
			return
		}
	}
}

// errPluginExited 表示插件的 stdout 已关闭（进程已退出或正在退出）。
var errPluginExited = errors.New("插件进程已退出（stdout 已关闭）")

// call 发出一个 PluginBridge 请求并等待响应，返回响应与耗时；超时、插件退出或写入失败时返回错误。
func (p *pluginProc) call(method string, params any, timeout time.Duration) (response, time.Duration, error) {
	if params == nil {
		params = obj{}
	}
	p.mu.Lock()
	if p.stdoutEOF {
		p.mu.Unlock()
		return response{}, 0, errPluginExited
	}
	p.nextID++
	id := fmt.Sprintf("conformance-%d", p.nextID)
	ch := make(chan response, 1)
	p.pending[id] = ch
	p.sent[id] = method
	p.mu.Unlock()

	line, err := json.Marshal(obj{"id": id, "method": method, "params": params})
	if err != nil {
		return response{}, 0, err
	}
	start := time.Now()
	p.wmu.Lock()
	_, werr := p.stdin.Write(append(line, '\n'))
	p.wmu.Unlock()
	if werr != nil {
		return response{}, 0, fmt.Errorf("写入插件 stdin 失败：%v", werr)
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case resp, ok := <-ch:
		if !ok {
			return response{}, time.Since(start), errPluginExited
		}
		return resp, time.Since(start), nil
	case <-timer.C:
		p.mu.Lock()
		delete(p.pending, id)
		p.mu.Unlock()
		return response{}, time.Since(start), fmt.Errorf("%s 在 %s 内没有响应", method, timeout)
	}
}

// mark 返回目前已收到的事件数，供 waitEvent 与 eventsSince 作起点。
func (p *pluginProc) mark() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.events)
}

// rawMark 返回目前已收到的 stdout 行数。
func (p *pluginProc) rawMark() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.raw)
}

// eventsSince 返回 since 之后收到的事件。
func (p *pluginProc) eventsSince(since int) []event {
	p.mu.Lock()
	defer p.mu.Unlock()
	if since > len(p.events) {
		return nil
	}
	return append([]event(nil), p.events[since:]...)
}

// rawSince 返回 since 之后收到的 stdout 行。
func (p *pluginProc) rawSince(since int) []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if since > len(p.raw) {
		return nil
	}
	return append([]string(nil), p.raw[since:]...)
}

// waitEvent 等待 since 之后第一个满足 match 的事件；超时或插件退出时 ok 为 false。
func (p *pluginProc) waitEvent(since int, timeout time.Duration, match func(event) bool) (event, bool) {
	deadline := time.Now().Add(timeout)
	next := since
	for {
		p.mu.Lock()
		for next < len(p.events) {
			ev := p.events[next]
			next++
			if match(ev) {
				p.mu.Unlock()
				return ev, true
			}
		}
		changed, eof := p.changed, p.stdoutEOF
		p.mu.Unlock()
		remaining := time.Until(deadline)
		if eof || remaining <= 0 {
			return event{}, false
		}
		select {
		case <-changed:
		case <-time.After(remaining):
		}
	}
}

// takeViolations 取出并清空目前记下的协议违规。
func (p *pluginProc) takeViolations() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	v := p.violations
	p.violations = nil
	return v
}

// stderrLines 返回插件 stderr 的全部行。
func (p *pluginProc) stderrLines() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.stderr...)
}

// stop 关闭插件的 stdin 并等待它退出：grace 内退出时返回 true；否则强制结束进程并返回 false。可重复调用。
func (p *pluginProc) stop(grace time.Duration) bool {
	p.wmu.Lock()
	_ = p.stdin.Close()
	p.wmu.Unlock()
	select {
	case <-p.done:
		return true
	case <-time.After(grace):
	}
	_ = p.cmd.Process.Kill()
	select {
	case <-p.done:
	case <-time.After(10 * time.Second):
	}
	return false
}
