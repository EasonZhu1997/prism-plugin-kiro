package fakeacp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// instance 是一个 Fake 进程：一条 stdin/stdout 上的 ACP 循环，以及它自己的已打开会话、
// 进行中的 Turn 与观察到的会话状态。进程内实例与可执行入口共用这份实现。
type instance struct {
	w    *World
	name string
	pid  int
	args []string
	proc *Process // 进程内实例的句柄；可执行入口为 nil

	stdin   io.Reader
	stdout  io.Writer
	stderr  io.Writer
	closeIO func() // 进程内实例退出时关闭管道

	ctx    context.Context
	cancel context.CancelFunc

	writeMu  sync.Mutex
	exited   atomic.Bool
	exitOnce sync.Once
	exitCode int
	killed   bool
	done     chan struct{}

	// 以下字段由 World.mu 保护。
	clientName  string
	initialized bool
	loaded      map[string]bool
	status      map[string]string
	turns       map[string]*activeTurn

	outMu   sync.Mutex
	nextOut int64
	pending map[int64]*pendingOut

	// inflight 统计正在处理的请求（session/prompt 除外）与通知；只由读循环 Add。
	inflight sync.WaitGroup
}

// eofGrace 是 stdin 关闭后等待处理中的请求完成的最长时间：关闭 stdin 之前刚发出的 session/close
// 等请求照常得到处理与记录；进行中的 Turn 不等待（真实 kiro-cli 在 stdin 关闭后 31–48 ms 内退出）。
const eofGrace = 2 * time.Second

func (in *instance) waitInflight(limit time.Duration) {
	done := make(chan struct{})
	go func() {
		in.inflight.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(limit):
	case <-in.ctx.Done():
	}
}

// pendingOut 是 Fake 发给客户端、等待回复的请求。
type pendingOut struct {
	method    string
	sessionID string
	ch        chan wireMsg
	answered  bool
}

// wireMsg 覆盖 JSON-RPC 2.0 的请求、响应与通知。
type wireMsg struct {
	JSONRPC string          `json:"jsonrpc,omitempty"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

// rpcError 是 JSON-RPC 2.0 的错误对象。
type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
	Data    any    `json:"data,omitempty"`
}

const exitKilled = 1

func hasID(id json.RawMessage) bool { return len(id) > 0 && string(id) != "null" }

func newInstance(w *World, name string, pid int, args []string, stdin io.Reader, stdout, stderr io.Writer) *instance {
	ctx, cancel := context.WithCancel(context.Background())
	in := &instance{
		w: w, name: name, pid: pid, args: append([]string(nil), args...),
		stdin: stdin, stdout: stdout, stderr: stderr,
		ctx: ctx, cancel: cancel, done: make(chan struct{}),
		loaded: map[string]bool{}, status: map[string]string{}, turns: map[string]*activeTurn{},
		pending: map[int64]*pendingOut{},
	}
	w.mu.Lock()
	w.insts = append(w.insts, in)
	w.mu.Unlock()
	return in
}

// clientNameOr 返回 initialize 中声明的 clientInfo 名称；调用方必须持有 World.mu。
func (in *instance) clientNameOr(def string) string {
	if in.clientName == "" {
		return def
	}
	return in.clientName
}

// acpArgs 是解析后的命令行。
type acpArgs struct {
	kind   string // version、acp 或 invalid
	engine string
	bad    string
}

func parseArgs(args []string) acpArgs {
	for _, a := range args {
		if a == "--version" || a == "-V" {
			return acpArgs{kind: "version"}
		}
	}
	if len(args) == 0 || args[0] != "acp" {
		bad := ""
		if len(args) > 0 {
			bad = args[0]
		}
		return acpArgs{kind: "invalid", bad: bad}
	}
	out := acpArgs{kind: "acp"}
	for i := 1; i < len(args); i++ {
		a := args[i]
		switch {
		case strings.HasPrefix(a, "--agent-engine="):
			out.engine = strings.TrimPrefix(a, "--agent-engine=")
		case a == "--agent-engine" && i+1 < len(args):
			out.engine = args[i+1]
			i++
		}
	}
	return out
}

// run 解析参数并运行 ACP 循环，直到进程退出。
func (in *instance) run() {
	sc := in.w.sc
	in.w.rec.add(Record{Proc: in.name, Kind: KindStart, Args: in.args, Note: "pid " + itoa(in.pid)})
	cmd := parseArgs(in.args)
	switch cmd.kind {
	case "version":
		out := sc.VersionOutput
		if out == "" {
			out = "kiro-cli " + nonEmpty(sc.Version, defaultVersion)
		}
		_, _ = io.WriteString(in.stdout, out+"\n")
		in.exit(0, "--version")
		return
	case "invalid":
		if cmd.bad == "" {
			in.stderrLine("error: 'kiro-cli' requires a subcommand but one was not provided")
		} else {
			in.stderrLine(fmt.Sprintf("error: unrecognized subcommand '%s'", cmd.bad))
		}
		in.exit(2, "参数无效")
		return
	}
	if sc.RejectEngineV3 && cmd.engine != "" {
		in.stderrLine("error: unexpected argument '--agent-engine' found")
		in.stderrLine("")
		in.stderrLine("Usage: kiro-cli acp [OPTIONS]")
		in.stderrLine("")
		in.stderrLine("For more information, try '--help'.")
		in.exit(2, "场景设定：拒绝 --agent-engine 参数")
		return
	}
	if sc.Stderr.ElevatedWarning {
		for _, l := range elevatedWarning {
			in.stderrLine(l)
		}
	}
	for _, l := range sc.Stderr.Lines {
		in.stderrLine(l)
	}
	if sc.ExitAfterMs > 0 {
		code := sc.ExitCode
		if code == 0 {
			code = 1
		}
		t := time.AfterFunc(time.Duration(sc.ExitAfterMs)*time.Millisecond, func() { in.exit(code, "场景设定的意外退出") })
		defer t.Stop()
	}
	go in.readLoop()
	<-in.done
}

// exit 结束进程：释放占用、关闭打开的会话、写退出记录并关闭管道。只执行一次。
func (in *instance) exit(code int, reason string) {
	in.exitOnce.Do(func() {
		in.exited.Store(true)
		in.exitCode = code
		in.cancel()
		in.w.mu.Lock()
		in.w.releaseInstanceLocked(in)
		in.w.mu.Unlock()
		c := code
		in.w.rec.add(Record{Proc: in.name, Kind: KindExit, ExitCode: &c, Note: reason})
		if in.closeIO != nil {
			in.closeIO()
		}
		close(in.done)
	})
}

func (in *instance) kill() {
	in.w.mu.Lock()
	in.killed = true
	in.w.mu.Unlock()
	in.exit(exitKilled, "被强制结束")
}

// sleep 等待 ms 毫秒；进程退出时提前返回 false。
func (in *instance) sleep(ms int) bool {
	if ms <= 0 {
		return in.ctx.Err() == nil
	}
	t := time.NewTimer(time.Duration(ms) * time.Millisecond)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-in.ctx.Done():
		return false
	}
}

func (in *instance) readLoop() {
	br := bufio.NewReaderSize(in.stdin, 1<<16)
	for {
		line, err := br.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 && !in.exited.Load() {
			in.handleLine(line)
		}
		if err != nil {
			if in.exited.Load() {
				return
			}
			if in.w.sc.IgnoreStdinEOF {
				in.awaitEnd()
				return
			}
			in.waitInflight(eofGrace)
			in.sleep(in.w.sc.StdinEOFExitDelayMs)
			in.exit(0, "stdin 已关闭")
			return
		}
	}
}

// ignoreEOFTick 是场景 IgnoreStdinEOF 时 stdin 关闭之后等待被结束的计时间隔，取值无关紧要。
const ignoreEOFTick = time.Minute

// awaitEnd 在场景 IgnoreStdinEOF 时代替读循环等待，直到进程被结束（强制结束、场景的 exitAfterMs 或异常注入的退出）。
// 可执行入口在 stdin 关闭之后不再有运行的 goroutine：没有待触发的计时器时，Go 运行时判定全部 goroutine 都在休眠，
// 以退出码 2 报告死锁并崩溃，测试就分不清进程是被结束的还是自己崩溃的。这里一直等在一个周期计时器上，避免这种崩溃。
func (in *instance) awaitEnd() {
	t := time.NewTicker(ignoreEOFTick)
	defer t.Stop()
	for {
		select {
		case <-in.ctx.Done():
			return
		case <-t.C:
		}
	}
}

func paramSessionID(params json.RawMessage) string {
	var p struct {
		SessionID string `json:"sessionId"`
	}
	_ = json.Unmarshal(params, &p)
	return p.SessionID
}

func (in *instance) handleLine(line []byte) {
	var m wireMsg
	if err := json.Unmarshal(line, &m); err != nil {
		in.w.rec.add(Record{Proc: in.name, Kind: KindBadLine, Note: fmt.Sprintf("无法解析的行，%d 字节", len(line))})
		go in.writeResponse(json.RawMessage("null"), "", nil, &rpcError{Code: -32700, Message: "Parse error"})
		return
	}
	switch {
	case m.Method != "" && hasID(m.ID):
		adv := in.w.sc.advertised(m.Method)
		in.w.rec.add(Record{Proc: in.name, Kind: KindRequest, Method: m.Method, ID: m.ID,
			SessionID: paramSessionID(m.Params), Advertised: &adv, Params: m.Params})
		if m.Method == "session/prompt" {
			go in.handleRequest(m)
			return
		}
		in.inflight.Add(1)
		go func() {
			defer in.inflight.Done()
			in.handleRequest(m)
		}()
	case m.Method != "":
		in.w.rec.add(Record{Proc: in.name, Kind: KindNotifyIn, Method: m.Method, SessionID: paramSessionID(m.Params), Params: m.Params})
		in.inflight.Add(1)
		go func() {
			defer in.inflight.Done()
			in.handleNotification(m)
		}()
	case hasID(m.ID):
		in.handleReply(m)
	default:
		in.w.rec.add(Record{Proc: in.name, Kind: KindBadLine, Note: fmt.Sprintf("不是请求、通知或响应，%d 字节", len(line))})
		go in.writeResponse(json.RawMessage("null"), "", nil, &rpcError{Code: -32600, Message: "Invalid Request"})
	}
}

// request 是一个待处理的入站请求。
type request struct {
	in     *instance
	id     json.RawMessage
	method string
	params json.RawMessage
	pad    int
}

func (r *request) reply(result obj) {
	if r.pad > 0 {
		r.in.padResult(result, r.pad)
	}
	r.in.writeResponse(r.id, r.method, result, nil)
}

func (r *request) fail(e *rpcError) { r.in.writeResponse(r.id, r.method, nil, e) }

func (r *request) invalidParams(format string, args ...any) {
	r.fail(&rpcError{Code: -32602, Message: "Invalid params: " + fmt.Sprintf(format, args...)})
}

// decode 把 params 解析到 v；失败时回复 -32602 并返回 false。
func (r *request) decode(v any) bool {
	if len(r.params) == 0 {
		r.invalidParams("缺少 params")
		return false
	}
	if err := json.Unmarshal(r.params, v); err != nil {
		r.invalidParams("%v", err)
		return false
	}
	return true
}

var handlers map[string]func(*request)

func init() {
	handlers = map[string]func(*request){
		"initialize":                   handleInitialize,
		"authenticate":                 handleAuthenticate,
		"session/list":                 handleList,
		"session/new":                  handleNew,
		"session/load":                 handleLoad,
		"session/close":                handleClose,
		"session/prompt":               handlePrompt,
		"session/set_mode":             handleSetMode,
		"session/set_config_option":    handleSetConfigOption,
		"session/delete":               handleDelete,
		"_kiro/session/delete":         handleDelete,
		"_kiro/session/rename":         handleRename,
		"_kiro/session/history":        handleHistory,
		"_kiro/configuration/getState": handleGetState,
		steerMethod:                    handleSteer,
	}
}

func (in *instance) handleRequest(m wireMsg) {
	req := &request{in: in, id: m.ID, method: m.Method, params: m.Params}
	if f := in.w.matchFault(m.Method, m.Params); f != nil {
		if in.applyFault(f, m, req) {
			return
		}
		req.pad = f.PadBytes
	}
	if !in.w.sc.advertised(m.Method) {
		req.fail(&rpcError{Code: -32601, Message: "Method not found: " + m.Method})
		return
	}
	if m.Method != "initialize" && m.Method != "authenticate" {
		if e := in.w.authError(m.Method); e != nil {
			req.fail(e)
			return
		}
	}
	h := handlers[m.Method]
	if h == nil {
		req.fail(&rpcError{Code: -32601, Message: "Method not found: " + m.Method})
		return
	}
	h(req)
}

// applyFault 执行异常注入的动作；返回 true 表示请求已处理完（不再照常处理）。
func (in *instance) applyFault(f *Fault, m wireMsg, req *request) bool {
	for _, l := range f.RawLinesBefore {
		in.writeRaw(l)
	}
	if f.DelayMs > 0 && !in.sleep(f.DelayMs) {
		return true
	}
	if f.Exit != nil {
		in.exit(*f.Exit, "异常注入：收到 "+m.Method+" 后退出")
		return true
	}
	if f.NoResponse {
		return true
	}
	if f.Error != nil {
		if req != nil {
			req.fail(presetError(f.Error))
		}
		return true
	}
	return false
}

func (in *instance) handleNotification(m wireMsg) {
	if f := in.w.matchFault(m.Method, m.Params); f != nil {
		if in.applyFault(f, m, nil) {
			return
		}
	}
	if m.Method == "session/cancel" {
		in.cancelTurn(paramSessionID(m.Params))
	}
	// 其余通知一律忽略。
}

// handleReply 处理客户端对 Fake 请求的回复（记录并交给等待的 Turn）。
func (in *instance) handleReply(m wireMsg) {
	var id int64
	numeric := json.Unmarshal(m.ID, &id) == nil
	in.outMu.Lock()
	p := in.pending[id]
	note := ""
	method, sid := "", ""
	switch {
	case !numeric || p == nil:
		note = "未知请求 ID 的回复"
	case p.answered:
		note = "重复回复"
		method, sid = p.method, p.sessionID
	default:
		p.answered = true
		method, sid = p.method, p.sessionID
	}
	in.outMu.Unlock()
	in.w.rec.add(Record{Proc: in.name, Kind: KindReplyIn, Method: method, ID: m.ID, SessionID: sid, Result: m.Result, Error: m.Error, Note: note})
	if p != nil && note == "" {
		p.ch <- m
	}
}

// ---- 写出 ----

// marshalNoEscape 编码 v，不转义 HTML 字符（与 Node.js 的 JSON.stringify 一致）。
func marshalNoEscape(v any) (json.RawMessage, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

type outMsg struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   json.RawMessage `json:"error,omitempty"`
}

// writeLine 在写锁下写入记录并写出一行；进程已退出或写失败时返回 false。
// 先记录后写出，保证客户端读到的每条消息在记录中都已存在（测试收到响应后即可断言记录）。
func (in *instance) writeLine(line []byte, rec Record) bool {
	in.writeMu.Lock()
	defer in.writeMu.Unlock()
	if in.exited.Load() {
		return false
	}
	if rec.Kind != "" {
		in.w.rec.add(rec)
	}
	if _, err := in.stdout.Write(line); err != nil {
		if !in.w.sc.IgnoreStdinEOF {
			go in.exit(1, "写 stdout 失败")
		}
		return false
	}
	return true
}

func (in *instance) writeMsg(msg outMsg, rec Record) bool {
	msg.JSONRPC = "2.0"
	line, err := marshalNoEscape(msg)
	if err != nil {
		return false
	}
	return in.writeLine(append(line, '\n'), rec)
}

// recordBody 在正文不太大时返回原文，否则返回 nil 并在 note 中说明省略。
func recordBody(body json.RawMessage, note *string) json.RawMessage {
	if len(body) <= maxRecordedBody {
		return body
	}
	*note = fmt.Sprintf("正文 %d 字节，记录中已省略", len(body))
	return nil
}

func (in *instance) writeResponse(id json.RawMessage, method string, result any, e *rpcError) {
	rec := Record{Proc: in.name, Kind: KindResponse, Method: method, ID: id}
	msg := outMsg{ID: id}
	if e != nil {
		body, err := marshalNoEscape(e)
		if err != nil {
			return
		}
		msg.Error = body
		rec.Error = body
	} else {
		if result == nil {
			result = obj{}
		}
		body, err := marshalNoEscape(result)
		if err != nil {
			return
		}
		msg.Result = body
		rec.Result = recordBody(body, &rec.Note)
	}
	in.writeMsg(msg, rec)
}

func (in *instance) notify(method string, params any) bool {
	body, err := marshalNoEscape(params)
	if err != nil {
		return false
	}
	rec := Record{Proc: in.name, Kind: KindNotifyOut, Method: method, SessionID: paramSessionID(body)}
	rec.Params = recordBody(body, &rec.Note)
	return in.writeMsg(outMsg{Method: method, Params: body}, rec)
}

// update 发送一条 session/update。
func (in *instance) update(sessionID string, u obj) bool {
	return in.notify("session/update", sessionUpdate(sessionID, u))
}

// noise 发送插件应忽略的 `_kiro/*` 通知（场景 Quiet 时不发）。
func (in *instance) noise(method string, params obj) {
	if in.w.sc.Quiet {
		return
	}
	in.notify(method, params)
}

// requestOut 向客户端发出请求，返回等待回复的句柄。请求 ID 从 0 开始递增（与 ACP 官方 TypeScript 库一致）。
func (in *instance) requestOut(method, sessionID string, params any) *pendingOut {
	body, err := marshalNoEscape(params)
	if err != nil {
		return nil
	}
	in.outMu.Lock()
	id := in.nextOut
	in.nextOut++
	p := &pendingOut{method: method, sessionID: sessionID, ch: make(chan wireMsg, 1)}
	in.pending[id] = p
	in.outMu.Unlock()
	rawID := json.RawMessage(itoa(int(id)))
	rec := Record{Proc: in.name, Kind: KindRequestOut, Method: method, ID: rawID, SessionID: sessionID}
	rec.Params = recordBody(body, &rec.Note)
	in.writeMsg(outMsg{ID: rawID, Method: method, Params: body}, rec)
	return p
}

// writeRaw 原样写出一行（用于注入无法解析的行）。
func (in *instance) writeRaw(text string) {
	in.writeLine([]byte(text+"\n"), Record{Proc: in.name, Kind: KindWriteRaw, Note: fmt.Sprintf("原样行，%d 字节", len(text))})
}

// stderrLine 向 stderr 写一行。
func (in *instance) stderrLine(text string) {
	if in.stderr != nil {
		_, _ = io.WriteString(in.stderr, text+"\n")
	}
	in.w.rec.add(Record{Proc: in.name, Kind: KindStderr, Note: text})
}

// padResult 在 result 中加入填充字段，使响应行至少达到 n 字节（用于超过 64 MiB 的单行）。
func (in *instance) padResult(result obj, n int) {
	if n <= 0 {
		return
	}
	result["fakePadding"] = strings.Repeat("x", n)
}

// presetError 按 ErrorSpec 构造错误；预设的形状见 docs/CONTRACT.md 的“-32000 错误的区分”。
func presetError(spec *ErrorSpec) *rpcError {
	var e *rpcError
	switch spec.Preset {
	case PresetUsageLimit:
		e = &rpcError{Code: -32000,
			Message: "You've reached your monthly usage limit. Please return next month to continue building. (Request ID: " + zeroUUID + ")",
			Data: obj{"actions": []string{"upgradePlan"}, "errorType": "UsageLimitReachedError", "requestId": zeroUUID,
				"retryErrorType": "CLIENT_ERROR"}}
	case PresetHeldElsewhere:
		e = heldElsewhereError(nonEmpty(spec.Holder, defaultHolder), pidOr(spec.PID))
	case PresetSignInRequired:
		e = &rpcError{Code: -32000, Message: "Sign in to Kiro to send a prompt.",
			Data: obj{"errorType": "SignInRequiredError", "retryErrorType": "CLIENT_ERROR"}}
	case PresetTokenInvalid:
		e = &rpcError{Code: -32000, Message: "Authentication token is invalid: token expired"}
	case PresetRefreshFailed:
		e = &rpcError{Code: -32000, Message: "Auth refresh callback failed: refresh token expired"}
	case PresetInternal:
		e = &rpcError{Code: -32603, Message: "Internal error"}
	default:
		e = &rpcError{Code: spec.Code, Message: spec.Message}
		if len(spec.Data) > 0 {
			var d any
			if json.Unmarshal(spec.Data, &d) == nil {
				e.Data = d
			}
		}
		return e
	}
	if spec.Message != "" {
		e.Message = spec.Message
	}
	if spec.Code != 0 {
		e.Code = spec.Code
	}
	if len(spec.Data) > 0 {
		var d any
		if json.Unmarshal(spec.Data, &d) == nil {
			e.Data = d
		}
	}
	return e
}

func pidOr(pid int) int {
	if pid == 0 {
		return defaultHolderPID
	}
	return pid
}

// heldElsewhereError 是实测的 SessionHeldElsewhereError（message 中写明持有方的 clientInfo 名称与 pid）。
func heldElsewhereError(name string, pid int) *rpcError {
	return &rpcError{Code: -32000,
		Message: fmt.Sprintf("This session is loaded in another program, %s (pid %d), which owns its execution. Close the session there to drive it from here.", name, pid),
		Data:    obj{"errorType": "SessionHeldElsewhereError", "retryErrorType": "CLIENT_ERROR"}}
}
