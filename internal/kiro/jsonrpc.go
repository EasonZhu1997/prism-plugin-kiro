package kiro

// 本文件实现插件与 Kiro_ACP_Process 之间换行分隔的 JSON-RPC 2.0 连接（需求 5.1–5.5、5.9）。
//
// 一个读取 goroutine 用 bufio.Reader 逐行读取 Kiro CLI 的 stdout：响应按 id 交给等待的调用，
// 通知与入站请求按到达顺序分发给已注册的处理器。所有写入经一个互斥量串行化，每条消息一行。
// Kiro CLI 的 stderr 只作诊断文本，由 StderrWriter 经 internal/redact 转写为中文日志，从不进入解析。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// DefaultMaxLineBytes 是读取 Kiro CLI stdout 时单行的默认上限（不含换行符），128 MiB。
// 需求 5.9 要求接受不小于 64 MiB 的单行；上限取其两倍，既能容纳内联 base64 图片与大段工具输出，
// 又不让一行迟迟没有换行符的输出无限占用内存。超过上限的行按无法解析的行丢弃。
const DefaultMaxLineBytes = 128 << 20

// JSON-RPC 2.0 的标准错误码。
const (
	CodeInvalidParams  = -32602
	CodeMethodNotFound = -32601
	CodeInternalError  = -32603
)

const (
	readBufferSize   = 64 << 10 // bufio.Reader 的缓冲大小
	retainLineBuffer = 1 << 20  // 读完一行后可复用的行缓冲容量上限，超过时释放，避免长期占用内存
)

// 日志消息。只记录字节数、方法名、id 与错误码一类的元数据，不记录任何一行的原文（需求 5.3、20.2）。
const (
	msgBadLine         redact.Message = "丢弃无法解析的 ACP 输出行"
	msgLineTooLong     redact.Message = "丢弃超过单行上限的 ACP 输出行"
	msgUnknownResponse redact.Message = "丢弃没有对应请求的 ACP 响应"
	msgOrphanError     redact.Message = "Kiro CLI 返回了无法对应请求的 JSON-RPC 错误"
	msgInvalidMessage  redact.Message = "丢弃既不是请求、通知也不是响应的 ACP 消息"
	msgMethodNotFound  redact.Message = "以 -32601 回复未实现的 ACP 请求方法"
	msgHandlerPanic    redact.Message = "ACP 消息处理器异常，已恢复并继续读取"
	msgReadFailed      redact.Message = "读取 Kiro CLI 的 stdout 失败"
)

var (
	// ErrConnClosed 表示连接已关闭：Kiro CLI 的 stdout 已结束（通常是进程退出）、写入 stdin 失败，
	// 或调用了 Close。连接关闭后，挂起的与新的调用都返回满足 errors.Is(err, ErrConnClosed) 的错误。
	ErrConnClosed = errors.New("与 Kiro CLI 的 ACP 连接已关闭")
	// ErrAlreadyReplied 表示该入站请求已经回复过：每个请求只写出第一次回复。
	ErrAlreadyReplied = errors.New("该 ACP 请求已经回复过")

	errStdoutEOF = errors.New("Kiro CLI 的 stdout 已结束，进程可能已退出")
)

// ACPError 是 Kiro CLI 对请求返回的 JSON-RPC 错误。Code、Message 与 Data 保留线上原文，
// 上层按 data.errorType（没有 data 时按 message）分类（设计 Error Handling 的 -32000 错误分类）。
// Message 与 Data 可能含路径等隐私，外发前须经 internal/redact 脱敏。
type ACPError struct {
	// Method 是出错的请求方法，由连接补充，不来自线上。
	Method  string
	Code    int
	Message string
	// Data 是 error.data 的原始 JSON；没有 data 或为 null 时为 nil。
	Data json.RawMessage
}

func (e *ACPError) Error() string {
	return fmt.Sprintf("Kiro CLI 对 %s 返回错误 %d：%s", e.Method, e.Code, e.Message)
}

// ErrorType 返回 data.errorType；data 不是对象或没有字符串类型的 errorType 时返回空串。
func (e *ACPError) ErrorType() string {
	if e == nil || len(e.Data) == 0 {
		return ""
	}
	var d struct {
		ErrorType string `json:"errorType"`
	}
	if json.Unmarshal(e.Data, &d) != nil {
		return ""
	}
	return d.ErrorType
}

// Notification 是 Kiro CLI 发来的一条通知。Params 是原始 JSON，未知字段由处理器自行忽略（需求 5.5）。
type Notification struct {
	Method string
	Params json.RawMessage
}

// NotificationHandler 处理一种方法的通知。它在读取 goroutine 中按到达顺序同步调用，必须很快返回，
// 且不得在其中调用 Call、Go 或 Notify（见 Conn 的说明）。
type NotificationHandler func(n Notification)

// RequestHandler 处理一种方法的入站请求（例如 session/request_permission）。它在读取 goroutine 中
// 按到达顺序同步调用，必须很快返回，不得在其中调用 Call、Go 或 Notify。回复经 req.Reply 或
// req.ReplyError 由连接写出：可以在处理器返回之前调用（此时在后台写出，不阻塞读取），也可以在
// 返回之后从任意 goroutine 调用（例如等用户审批之后）。处理器负责最终回复它接手的每个请求。
type RequestHandler func(req *InboundRequest)

// ConnOptions 是 NewConn 的可选参数。
type ConnOptions struct {
	// Logger 写中文运行日志；nil 时用 redact.DefaultLogger()。
	Logger *redact.Logger
	// MaxLineBytes 是读取 stdout 的单行上限（不含换行符）；不大于 0 时用 DefaultMaxLineBytes。
	MaxLineBytes int
}

// Conn 是与 Kiro_ACP_Process 之间换行分隔的 JSON-RPC 2.0 连接，并发安全。
//
// 读取 goroutine 按到达顺序处理每一行：响应交给等待的调用，PendingCall.Done 在处理下一行之前关闭；
// 通知与入站请求同步调用已注册的处理器。因此某个响应之前到达的通知，其处理器都在调用方收到该响应
// 之前返回（例如 session/load 的回放更新、Turn 的最后一批回复片段）。处理器被占用期间读取暂停：
// 处理器不得在其中调用 Call、Go 或 Notify，否则收不到响应，也可能让 Kiro CLI 阻塞在写 stdout 上。
//
// 无法解析的行与超过单行上限的行被丢弃，记录一条不含原文的中文日志后继续（需求 5.3）；没有注册
// 处理器的通知被忽略（需求 5.5）；没有注册处理器的入站请求立即以 -32601 回复（需求 5.4）。
//
// 处理器在写出第一个请求之前注册即可不漏掉任何消息：Kiro CLI 只在收到请求之后才发送消息
// （需求 4.4 要求在首个 session/new 或 session/load 之前注册 session/update 与
// session/request_permission 的处理器）。
type Conn struct {
	r       io.Reader
	w       io.Writer
	log     *redact.Logger
	maxLine int

	// wmu 是写入的互斥量：容量为 1 的通道，等待它时可以被 context 或连接关闭打断。
	// 持有者把一条完整的消息（一行）一次写出。
	wmu chan struct{}

	mu       sync.Mutex
	nextID   int64
	pending  map[string]*PendingCall // 键为请求 id 的 JSON 原文
	notifyH  map[string]NotificationHandler
	requestH map[string]RequestHandler
	err      error         // 关闭原因；nil 表示连接仍打开
	closed   chan struct{} // 关闭时 close

	readDone chan struct{}
}

// NewConn 在 r（Kiro CLI 的 stdout）与 w（Kiro CLI 的 stdin）之上建立连接，并立即开始读取 r。
// Conn 不关闭 r 与 w：它们属于启动进程的一方，由其关闭 stdin 并等待进程退出。
func NewConn(r io.Reader, w io.Writer, opts ConnOptions) *Conn {
	c := &Conn{
		r:        r,
		w:        w,
		log:      opts.Logger,
		maxLine:  opts.MaxLineBytes,
		wmu:      make(chan struct{}, 1),
		pending:  map[string]*PendingCall{},
		notifyH:  map[string]NotificationHandler{},
		requestH: map[string]RequestHandler{},
		closed:   make(chan struct{}),
		readDone: make(chan struct{}),
	}
	if c.log == nil {
		c.log = redact.DefaultLogger()
	}
	if c.maxLine <= 0 {
		c.maxLine = DefaultMaxLineBytes
	}
	go c.readLoop()
	return c
}

// HandleNotification 注册方法 method 的通知处理器，替换已有的处理器；h 为 nil 时取消注册。
func (c *Conn) HandleNotification(method string, h NotificationHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if h == nil {
		delete(c.notifyH, method)
		return
	}
	c.notifyH[method] = h
}

// HandleRequest 注册方法 method 的入站请求处理器，替换已有的处理器；h 为 nil 时取消注册，
// 之后到达的该方法请求以 -32601 回复。
func (c *Conn) HandleRequest(method string, h RequestHandler) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if h == nil {
		delete(c.requestH, method)
		return
	}
	c.requestH[method] = h
}

// Call 发送请求并等待响应，把 result 解码到 result（为 nil 时忽略结果）。Kiro CLI 返回错误时
// 返回 *ACPError；ctx 结束时放弃该调用（之后到达的响应被丢弃）并返回包装了 ctx.Err() 的错误；
// 连接关闭时返回满足 errors.Is(err, ErrConnClosed) 的错误。
func (c *Conn) Call(ctx context.Context, method string, params, result any) error {
	pc, err := c.Go(ctx, method, params)
	if err != nil {
		return err
	}
	select {
	case <-pc.done:
	case <-ctx.Done():
		c.finish(pc, nil, fmt.Errorf("等待 Kiro CLI 对 %s 的响应时 context 已结束：%w", method, ctx.Err()))
		<-pc.done // 响应可能恰好先到：以先完成的一方为准
	}
	if pc.err != nil {
		return pc.err
	}
	if result != nil {
		if err := json.Unmarshal(pc.result, result); err != nil {
			return fmt.Errorf("解析 Kiro CLI 对 %s 的响应失败：%w", method, err)
		}
	}
	return nil
}

// Go 写出请求后立即返回挂起的调用，不等待响应（与 net/rpc 的 Client.Go 类似），用于 session/prompt
// 这类在写出之后还要跟踪很久的请求。ctx 只约束写出之前的等待：写出之前 ctx 结束时不发送请求并返回错误；
// 写出之后，调用与 ctx 无关，直到响应到达或连接关闭。params 为 nil 时省略 params 字段。
func (c *Conn) Go(ctx context.Context, method string, params any) (*PendingCall, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("发送 ACP 请求 %s 之前 context 已结束：%w", method, err)
	}
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return nil, fmt.Errorf("发送 ACP 请求 %s 失败：%w", method, err)
	}
	c.nextID++
	id := c.nextID
	c.mu.Unlock()

	line, err := encodeLine(outRequest{JSONRPC: "2.0", ID: &id, Method: method, Params: params})
	if err != nil {
		return nil, fmt.Errorf("编码 ACP 请求 %s 失败：%w", method, err)
	}
	pc := &PendingCall{method: method, key: strconv.FormatInt(id, 10), done: make(chan struct{})}
	// 先登记再写出：响应可能在写出返回之前就被读取 goroutine 读到。
	c.mu.Lock()
	if c.err != nil {
		err := c.err
		c.mu.Unlock()
		return nil, fmt.Errorf("发送 ACP 请求 %s 失败：%w", method, err)
	}
	c.pending[pc.key] = pc
	c.mu.Unlock()
	if err := c.writeLine(ctx, line); err != nil {
		c.finish(pc, nil, err)
		return nil, fmt.Errorf("发送 ACP 请求 %s 失败：%w", method, err)
	}
	return pc, nil
}

// Notify 写出一条通知（例如 session/cancel）。ctx 只约束写出之前的等待。
func (c *Conn) Notify(ctx context.Context, method string, params any) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("发送 ACP 通知 %s 之前 context 已结束：%w", method, err)
	}
	if err := c.Err(); err != nil {
		return fmt.Errorf("发送 ACP 通知 %s 失败：%w", method, err)
	}
	line, err := encodeLine(outRequest{JSONRPC: "2.0", Method: method, Params: params})
	if err != nil {
		return fmt.Errorf("编码 ACP 通知 %s 失败：%w", method, err)
	}
	if err := c.writeLine(ctx, line); err != nil {
		return fmt.Errorf("发送 ACP 通知 %s 失败：%w", method, err)
	}
	return nil
}

// Close 关闭连接：所有挂起的调用以 ErrConnClosed 结束，之后的调用与回复立即失败，读取 goroutine
// 不再分发消息（正在执行的处理器不受影响）。读取 goroutine 仍把 stdout 读到结束并丢弃内容，
// 避免 Kiro CLI 阻塞在写 stdout 上而无法退出。Close 不关闭 stdin 与 stdout，可重复调用。
func (c *Conn) Close() error {
	c.closeWith(nil)
	return nil
}

// Done 在连接关闭时关闭（stdout 结束、写入失败或调用了 Close）。
func (c *Conn) Done() <-chan struct{} { return c.closed }

// ReadDone 在读取 goroutine 读到 stdout 结束（EOF 或读取错误）后关闭。使用 exec.Cmd 的 StdoutPipe 时，
// 应等它关闭之后再调用 Cmd.Wait。
func (c *Conn) ReadDone() <-chan struct{} { return c.readDone }

// Err 返回关闭原因（满足 errors.Is(err, ErrConnClosed)）；连接仍打开时返回 nil。
func (c *Conn) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// PendingCall 是已写出、等待响应的请求。
type PendingCall struct {
	method string
	key    string
	done   chan struct{}
	// result 与 err 在 done 关闭之前写入，之后只读。
	result json.RawMessage
	err    error
}

// Method 返回请求的方法名。
func (p *PendingCall) Method() string { return p.method }

// Done 在响应到达或连接关闭时关闭。
func (p *PendingCall) Done() <-chan struct{} { return p.done }

// Wait 等待响应，返回 result 的原始 JSON（成功响应没有 result 时为 null）。Kiro CLI 返回错误时
// 返回 *ACPError；连接关闭时返回满足 errors.Is(err, ErrConnClosed) 的错误。ctx 先结束时返回包装了
// ctx.Err() 的错误，调用仍保持挂起，之后可以再次等待。
func (p *PendingCall) Wait(ctx context.Context) (json.RawMessage, error) {
	select {
	case <-p.done:
		return p.result, p.err
	case <-ctx.Done():
		select {
		case <-p.done:
			return p.result, p.err
		default:
		}
		return nil, fmt.Errorf("等待 Kiro CLI 对 %s 的响应时 context 已结束：%w", p.method, ctx.Err())
	}
}

func (p *PendingCall) complete(result json.RawMessage, err error) {
	p.result, p.err = result, err
	close(p.done)
}

// InboundRequest 是 Kiro CLI 发来的请求。ID 是请求 id 的 JSON 原文，回复时原样写回。
type InboundRequest struct {
	ID     json.RawMessage
	Method string
	Params json.RawMessage

	conn        *Conn
	replied     atomic.Bool
	dispatching atomic.Bool // 处理器尚未返回
}

// Reply 以 result 回复该请求（result 为 nil 时写出 null）。只有第一次回复会写出，之后返回
// ErrAlreadyReplied；写出之前 ctx 结束时不写出，之后仍可再次回复。处理器返回之前调用时在后台写出
// 并返回 nil，不阻塞读取 goroutine。
func (r *InboundRequest) Reply(ctx context.Context, result any) error {
	return r.send(ctx, outResult{JSONRPC: "2.0", ID: r.ID, Result: result})
}

// ReplyError 以 JSON-RPC 错误回复该请求，规则同 Reply。
func (r *InboundRequest) ReplyError(ctx context.Context, code int, message string) error {
	return r.send(ctx, outError{JSONRPC: "2.0", ID: r.ID, Error: wireError{Code: code, Message: message}})
}

func (r *InboundRequest) send(ctx context.Context, msg any) error {
	line, err := encodeLine(msg)
	if err != nil {
		return fmt.Errorf("编码 ACP 请求 %s 的回复失败：%w", r.Method, err)
	}
	if !r.replied.CompareAndSwap(false, true) {
		return ErrAlreadyReplied
	}
	if r.dispatching.Load() {
		// 在读取 goroutine 中同步写出时，若 Kiro CLI 正阻塞在写 stdout 上，双方会互相等待，因此在后台写出。
		go func() { _ = r.write(context.Background(), line) }()
		return nil
	}
	return r.write(ctx, line)
}

func (r *InboundRequest) write(ctx context.Context, line []byte) error {
	err := r.conn.writeLine(ctx, line)
	if err != nil {
		if r.conn.Err() == nil {
			// 没有写出（ctx 在拿到写锁之前结束），允许再次回复。
			r.replied.Store(false)
		}
		return fmt.Errorf("回复 ACP 请求 %s 失败：%w", r.Method, err)
	}
	return nil
}

// ---- 线上形状 ----

// wireMessage 覆盖 JSON-RPC 2.0 的请求、通知与响应。jsonrpc 字段不校验；未知字段被忽略（需求 5.5）。
type wireMessage struct {
	ID     json.RawMessage `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params"`
	Result json.RawMessage `json:"result"`
	Error  json.RawMessage `json:"error"`
}

// wireError 是 JSON-RPC 2.0 的错误对象。
type wireError struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

type outRequest struct {
	JSONRPC string `json:"jsonrpc"`
	ID      *int64 `json:"id,omitempty"` // 通知没有 id
	Method  string `json:"method"`
	Params  any    `json:"params,omitempty"`
}

type outResult struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result"` // nil 写出 null：成功响应必须带 result
}

type outError struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Error   wireError       `json:"error"`
}

func isNullOrEmpty(raw json.RawMessage) bool { return len(raw) == 0 || string(raw) == "null" }

// encodeLine 把 v 编码为一行 JSON（以换行符结尾）。编码结果是紧凑的 JSON，字符串中的换行被转义，
// 因此一条消息恰好一行；不转义 HTML 字符，与 Kiro CLI（Node.js 的 JSON.stringify）一致。
func encodeLine(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// ---- 写出 ----

// writeLine 在写锁下把一行一次写出。拿到写锁之前 ctx 结束或连接关闭时不写出；写入失败时关闭连接
// （stdin 写不进去说明进程已退出或流已损坏）。
func (c *Conn) writeLine(ctx context.Context, line []byte) error {
	select {
	case c.wmu <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.closed:
		return c.Err()
	}
	defer func() { <-c.wmu }()
	if err := c.Err(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if _, err := c.w.Write(line); err != nil {
		c.closeWith(fmt.Errorf("写入 Kiro CLI 的 stdin 失败：%w", err))
		return c.Err()
	}
	return nil
}

// ---- 关闭 ----

func (c *Conn) closeWith(cause error) {
	c.mu.Lock()
	if c.err != nil {
		c.mu.Unlock()
		return
	}
	if cause == nil {
		c.err = ErrConnClosed
	} else {
		c.err = fmt.Errorf("%w：%w", ErrConnClosed, cause)
	}
	err := c.err
	pending := c.pending
	c.pending = map[string]*PendingCall{}
	close(c.closed)
	c.mu.Unlock()
	for _, pc := range pending {
		pc.complete(nil, err)
	}
}

func (c *Conn) isClosed() bool {
	select {
	case <-c.closed:
		return true
	default:
		return false
	}
}

// finish 在 pc 仍挂起时把它移出挂起表并以给定结果结束；pc 已结束时什么也不做。
func (c *Conn) finish(pc *PendingCall, result json.RawMessage, err error) {
	c.mu.Lock()
	if c.pending[pc.key] != pc {
		c.mu.Unlock()
		return
	}
	delete(c.pending, pc.key)
	c.mu.Unlock()
	pc.complete(result, err)
}

// pendingCount 返回挂起的调用数（供测试检查放弃与关闭后的清理）。
func (c *Conn) pendingCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.pending)
}

// ---- 读取与分发 ----

func (c *Conn) readLoop() {
	defer close(c.readDone)
	br := bufio.NewReaderSize(c.r, readBufferSize)
	var buf []byte
	for {
		line, size, err := readLine(br, buf[:0], c.maxLine)
		if !c.isClosed() {
			switch {
			case size > c.maxLine:
				c.log.Warn(msgLineTooLong, redact.Int("bytes", size), redact.Int("limit", c.maxLine))
			case len(bytes.TrimSpace(line)) > 0:
				c.dispatch(line)
			}
		}
		// 解码时 json.RawMessage 与字符串都会复制，行缓冲可以复用；过大的缓冲释放掉。
		buf = line
		if cap(buf) > retainLineBuffer {
			buf = nil
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				c.closeWith(errStdoutEOF)
			} else {
				if !c.isClosed() {
					c.log.Warn(msgReadFailed, redact.Err(err))
				}
				c.closeWith(fmt.Errorf("读取 Kiro CLI 的 stdout 失败：%w", err))
			}
			return
		}
	}
}

// readLine 从 br 读取一行追加到 buf，去掉行尾的换行符，返回该行与它的字节数（不含换行符）。
// 行长超过 max 时只计数、不再追加，调用方据 size > max 丢弃整行。读到结束时，最后一段没有换行符的
// 内容也作为一行返回，同时返回 io.EOF。
func readLine(br *bufio.Reader, buf []byte, max int) ([]byte, int, error) {
	size := 0
	for {
		frag, err := br.ReadSlice('\n')
		if err == nil {
			frag = frag[:len(frag)-1]
		}
		size += len(frag)
		if size <= max {
			buf = append(buf, frag...)
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		return buf, size, err
	}
}

func (c *Conn) dispatch(line []byte) {
	var m wireMessage // 每行一个新值：RawMessage 字段交给处理器与调用方后不能被下一行覆盖
	if err := json.Unmarshal(line, &m); err != nil {
		c.log.Warn(msgBadLine, redact.Int("bytes", len(line)))
		return
	}
	hasID := !isNullOrEmpty(m.ID)
	switch {
	case m.Method != "" && hasID:
		c.dispatchRequest(&m)
	case m.Method != "":
		c.dispatchNotification(&m)
	case hasID:
		c.deliverResponse(&m)
	case !isNullOrEmpty(m.Error):
		// 例如 Kiro CLI 无法解析插件写出的某一行时回复的 id 为 null 的错误。
		var we wireError
		_ = json.Unmarshal(m.Error, &we)
		c.log.Warn(msgOrphanError, redact.Int("code", we.Code))
	default:
		c.log.Warn(msgInvalidMessage, redact.Int("bytes", len(line)))
	}
}

func (c *Conn) deliverResponse(m *wireMessage) {
	key := string(m.ID) // id 按 JSON 原文匹配
	c.mu.Lock()
	pc := c.pending[key]
	if pc != nil {
		delete(c.pending, key)
	}
	c.mu.Unlock()
	if pc == nil {
		// 通常是调用方已因超时或取消放弃的请求的迟到响应。
		c.log.Warn(msgUnknownResponse, redact.String("id", key))
		return
	}
	if !isNullOrEmpty(m.Error) {
		pc.complete(nil, parseACPError(pc.method, m.Error))
		return
	}
	result := m.Result
	if len(result) == 0 {
		result = json.RawMessage("null")
	}
	pc.complete(result, nil)
}

func parseACPError(method string, raw json.RawMessage) *ACPError {
	var we wireError
	if err := json.Unmarshal(raw, &we); err != nil {
		return &ACPError{Method: method, Code: CodeInternalError, Message: "Kiro CLI 返回了格式无效的错误对象", Data: raw}
	}
	e := &ACPError{Method: method, Code: we.Code, Message: we.Message}
	if !isNullOrEmpty(we.Data) {
		e.Data = we.Data
	}
	return e
}

func (c *Conn) dispatchNotification(m *wireMessage) {
	c.mu.Lock()
	h := c.notifyH[m.Method]
	c.mu.Unlock()
	if h == nil {
		return // 没有注册处理器的通知（例如 _kiro/memory/syncStatus）一律忽略（需求 5.5）
	}
	defer c.recoverHandler(m.Method)
	h(Notification{Method: m.Method, Params: m.Params})
}

func (c *Conn) dispatchRequest(m *wireMessage) {
	req := &InboundRequest{ID: m.ID, Method: m.Method, Params: m.Params, conn: c}
	req.dispatching.Store(true)
	defer req.dispatching.Store(false)
	c.mu.Lock()
	h := c.requestH[m.Method]
	c.mu.Unlock()
	if h == nil {
		// 未实现的方法立即回复 -32601（需求 5.4）；dispatching 为 true，回复在后台写出。
		c.log.Info(msgMethodNotFound, redact.String("method", m.Method))
		_ = req.ReplyError(context.Background(), CodeMethodNotFound, "Method not found")
		return
	}
	defer func() {
		if p := recover(); p != nil {
			c.log.Error(msgHandlerPanic, redact.String("method", m.Method), redact.String("panic", fmt.Sprint(p)))
			_ = req.ReplyError(context.Background(), CodeInternalError, "Internal error")
		}
	}()
	h(req)
}

// recoverHandler 恢复通知处理器的 panic：记录日志后继续读取，避免一条意外的消息让插件崩溃。
func (c *Conn) recoverHandler(method string) {
	if p := recover(); p != nil {
		c.log.Error(msgHandlerPanic, redact.String("method", method), redact.String("panic", fmt.Sprint(p)))
	}
}

// ---- stderr ----

// maxStderrLineBytes 是 StderrWriter 为一行保留的最多字节数，超出部分丢弃到下一个换行符为止
// （转写时本来就截断到 redact.MaxStderrLineRunes 个字符以内）。
const maxStderrLineBytes = 16 << 10

// StderrWriter 把 Kiro CLI 的 stderr 按行转写为中文日志（需求 5.1、5.2、20.3）：每一行经
// redact.Logger.KiroStderr 脱敏并截断后写一条日志，从不进入 JSON-RPC 解析，因此管理员提权警告
// 一类的输出不影响 ACP 消息的处理。可以直接赋给 exec.Cmd.Stderr，也可以用 io.Copy 从管道复制；
// 结束时调用 Close 写出最后一段没有换行符的内容。并发安全。
type StderrWriter struct {
	log  *redact.Logger
	mu   sync.Mutex
	buf  []byte
	skip bool // 当前行已超过 maxStderrLineBytes 并已写出，丢弃到下一个换行符为止
}

// NewStderrWriter 返回写到 log 的 StderrWriter；log 为 nil 时用 redact.DefaultLogger()。
func NewStderrWriter(log *redact.Logger) *StderrWriter {
	if log == nil {
		log = redact.DefaultLogger()
	}
	return &StderrWriter{log: log}
}

// Write 按换行符切分 p，每凑齐一行写一条日志。总是返回 len(p), nil。
func (w *StderrWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := len(p)
	for len(p) > 0 {
		part, rest, found := bytes.Cut(p, []byte{'\n'})
		w.appendLocked(part)
		if !found {
			break
		}
		if !w.skip {
			w.flushLocked()
		}
		w.skip = false
		p = rest
	}
	return n, nil
}

// Close 写出最后一段没有换行符的内容。之后仍可继续写入。
func (w *StderrWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.skip {
		w.flushLocked()
	}
	w.skip = false
	return nil
}

func (w *StderrWriter) appendLocked(b []byte) {
	if w.skip {
		return
	}
	if room := maxStderrLineBytes - len(w.buf); len(b) > room {
		w.buf = append(w.buf, b[:room]...)
		w.flushLocked()
		w.skip = true
		return
	}
	w.buf = append(w.buf, b...)
}

func (w *StderrWriter) flushLocked() {
	if len(w.buf) > 0 {
		w.log.KiroStderr(string(w.buf))
	}
	w.buf = w.buf[:0]
}
