package bridgeserver

// 本文件实现并发分发的 PluginBridge v4 stdio 服务端（设计“Concurrency Model”）。SDK 的 StdioServer 在一个
// goroutine 里依次读取、处理、写出，未返回的 adapter.waitForRun 会挡住随后的 interrupt 与 resolveApproval；
// 这里由单个 reader goroutine 按行读取请求，每条请求在独立的 goroutine 中处理，全部 stdout 写入经同一个
// 互斥量串行化。方法表见 server_dispatch.go，订阅与历史流见 server_stream.go，写出与行长检查见
// server_output.go。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

const (
	// MaxLineBytes 是 Hub 与插件之间单行消息的上限（2 MiB），等于 SDK StdioServer 读取 stdin、Hub 读取插件
	// stdout 时 bufio.Scanner 的缓冲上限。
	//
	// 读取 Hub 请求时与 SDK 一致：不含换行的内容少于 MaxLineBytes 字节的行才会被处理。写出时每行（含结尾
	// 换行）必须小于 MaxLineBytes：Hub 读到超过上限的行会终止插件进程，因此超限的响应改为返回错误，超限的
	// 事件丢弃并记录日志。
	MaxLineBytes = 2 * 1024 * 1024

	// DefaultRequestTimeout 是 waitForRun 以外请求的 context 期限（Hub_Response_Deadline）：Hub 的 RPC 超时为
	// 30 秒，这里预留 2 秒余量（需求 6.2）。
	DefaultRequestTimeout = 28 * time.Second
)

const (
	// defaultDrainTimeout 是服务端关闭、Adapter.Close 返回之后，等待仍在运行的请求与事件转发结束的上限。
	defaultDrainTimeout = 2 * time.Second
	// readBufferBytes 是读取 stdin 的缓冲大小，与 SDK 的初始缓冲相同。
	readBufferBytes = 64 * 1024
	// headPrefixBytes 是过长请求行保留下来、用于解析 id 与 method 的开头字节数。
	headPrefixBytes = 4 * 1024
)

// 服务端读取与关闭过程的日志消息。
const (
	msgBadRequestLine redact.Message = "丢弃无法解析的 Hub 请求行"
	msgRequestTooLong redact.Message = "Hub 请求行超过 2 MiB 单行上限，已丢弃"
	msgReadFailed     redact.Message = "读取 Hub 请求失败，服务端停止"
	msgCloseFailed    redact.Message = "关闭适配器时返回错误"
	msgCloseTimeout   redact.Message = "适配器未在期限内关闭，服务端不再等待"
	msgDrainTimeout   redact.Message = "仍有请求或事件转发未结束，服务端不再等待"
)

// errServerClosed 是服务端开始关闭（收到 adapter.close、stdin 关闭或 Run 的 ctx 取消）之后到达的请求得到的错误。
var errServerClosed = errors.New("插件已关闭，不再处理请求")

// Server 是插件面向 Prism Hub 的 PluginBridge v4 stdio 服务端。至少要设置 Adapter、In 与 Out；
// Adapter 的方法会被并发调用。
//
// 与 SDK 的 StdioServer 相比，线协议、方法表与错误文本保持一致，区别在于：
//   - 每条请求在独立的 goroutine 中处理，waitForRun 阻塞期间仍能处理 interrupt、resolveApproval 与 probe（需求 6.1）；
//   - waitForRun 以外的请求带 RequestTimeout 的 context 期限（需求 6.2）；
//   - stdin 关闭、收到 adapter.close 或 Run 的 ctx 取消时，取消全部订阅、历史流与等待，并调用一次 Adapter.Close；
//     此后到达的请求一律返回错误，不再交给适配器；
//   - 写出前检查编码后的行长，单行上限见 MaxLineBytes；
//   - 适配器返回带错误码的错误（见 NewError）时写入 error.code，其余错误为 adapter_error；错误消息先经
//     Redactor 脱敏（需求 20.4）。
//
// 交给适配器的 context：
//   - waitForRun：没有期限，服务端关闭时取消；
//   - subscribe、subscribePlugin 与 readHistoryStream：流的生命周期 context，没有期限，在 unsubscribe 或
//     cancelHistoryStream、stdout 不可写或服务端关闭时取消。适配器应立即返回 channel，把耗时工作放到后台；
//   - adapter.close：独立的 context，期限为 RequestTimeout，不随服务端关闭而取消；
//   - 其余请求：期限为 RequestTimeout，服务端关闭时取消，处理函数返回后立即取消。Hub 放弃请求时不会通知插件，
//     Turn 的跟踪等长期工作不得绑定请求 context。
//
// stdout 只写 PluginBridge 消息（需求 6.4），日志经 Logger 写 stderr。
type Server struct {
	Adapter pluginbridge.PluginAdapter
	In      io.Reader
	Out     io.Writer
	// Logger 记录中文运行日志；nil 时使用 redact.DefaultLogger()（写 stderr）。
	Logger *redact.Logger
	// Redactor 脱敏返回 Hub 的错误消息；nil 时使用 redact.Default()。
	Redactor *redact.Redactor
	// RequestTimeout 是 waitForRun 以外请求的 context 期限；不大于零时使用 DefaultRequestTimeout。
	RequestTimeout time.Duration

	// drainTimeout 覆盖 defaultDrainTimeout，供测试缩短等待；不大于零时使用默认值。
	drainTimeout time.Duration
}

// Serve 在 os.Stdin 与 os.Stdout 上运行服务端，日志写 stderr，直到 stdin 关闭或 ctx 取消。
func Serve(ctx context.Context, adapter pluginbridge.PluginAdapter) error {
	return (&Server{Adapter: adapter, In: os.Stdin, Out: os.Stdout}).Run(ctx)
}

// Run 读取 In 中的请求并分发给 Adapter，把响应与事件写到 Out，直到 In 结束、读取出错或 ctx 取消。返回前取消
// 全部订阅、历史流与等待，调用一次 Adapter.Close（收到 adapter.close 时已调用的不再重复），并在有限时间内
// 等待仍在运行的请求结束；Run 返回后不再向 Out 写入。In 正常结束时返回 nil，读取出错时返回该错误，ctx 取消时
// 返回 ctx.Err()。In 为 os.Stdin 且因 ctx 取消而返回时，读取 goroutine 会阻塞到 stdin 关闭或进程退出。
func (s *Server) Run(ctx context.Context) error {
	if s == nil || s.Adapter == nil {
		return errors.New("PluginBridge 服务端缺少适配器")
	}
	if s.In == nil {
		return errors.New("PluginBridge 服务端缺少输入")
	}
	if s.Out == nil {
		return errors.New("PluginBridge 服务端缺少输出")
	}
	r := newRun(ctx, s)
	readDone := make(chan error, 1)
	go func() { readDone <- r.readLoop(s.In) }()
	var result error
	select {
	case result = <-readDone:
	case <-ctx.Done():
		result = ctx.Err()
	}
	r.shutdown()
	r.awaitClose()
	r.awaitHandlers()
	r.out.close()
	return result
}

// run 是一次 Run 的状态。
type run struct {
	adapter  pluginbridge.PluginAdapter
	log      *redact.Logger
	redactor *redact.Redactor
	timeout  time.Duration
	drain    time.Duration
	out      *lineWriter

	parent context.Context    // Run 的 ctx，去掉取消后用于 Adapter.Close
	life   context.Context    // 服务端的生命周期，关闭时取消；流、等待与请求的 context 都派生自它
	cancel context.CancelFunc // 取消 life

	mu      sync.Mutex
	closing bool               // 已开始关闭，之后到达的请求一律拒绝
	subs    map[string]*stream // subscribe 与 subscribePlugin 的订阅，键为 subscription_id
	history map[string]*stream // readHistoryStream 的历史流，键为 stream_id

	// wg 计数请求处理与事件转发 goroutine。计数为零时的 Add 只发生在 dispatch 中、closing 置位之前，
	// 因而先于 awaitHandlers 中的 Wait。
	wg sync.WaitGroup

	shutdownOnce sync.Once
	closeDone    chan struct{} // Adapter.Close 返回后关闭
	closeErr     error         // Adapter.Close 的结果，closeDone 关闭后可读
}

func newRun(parent context.Context, s *Server) *run {
	timeout := s.RequestTimeout
	if timeout <= 0 {
		timeout = DefaultRequestTimeout
	}
	drain := s.drainTimeout
	if drain <= 0 {
		drain = defaultDrainTimeout
	}
	life, cancel := context.WithCancel(parent)
	return &run{
		adapter:   s.Adapter,
		log:       s.Logger,
		redactor:  s.Redactor,
		timeout:   timeout,
		drain:     drain,
		out:       &lineWriter{out: s.Out, log: s.Logger},
		parent:    parent,
		life:      life,
		cancel:    cancel,
		subs:      map[string]*stream{},
		history:   map[string]*stream{},
		closeDone: make(chan struct{}),
	}
}

// readLoop 是唯一的 reader goroutine：按行读取请求，交给 dispatch 后立即读取下一行。
func (r *run) readLoop(in io.Reader) error {
	reader := bufio.NewReaderSize(in, readBufferBytes)
	var buf []byte
	for {
		line, size, tooLong, err := readLine(reader, buf[:0])
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			r.log.Error(msgReadFailed, redact.Err(err))
			return err
		}
		buf = line
		switch {
		case tooLong:
			r.rejectTooLong(line, size)
		case len(bytes.TrimSpace(line)) == 0:
			// 空行不是请求，与 SDK 一样跳过。
		default:
			req, err := DecodeRequest(line)
			if err != nil {
				// 与 SDK 一致：无法解析为请求信封的行不产生任何输出。
				r.log.Warn(msgBadRequestLine, redact.Int("bytes", size))
				continue
			}
			r.dispatch(req)
		}
	}
}

// readLine 读取下一行，返回不含结尾换行的内容 line 及其字节数 size，line 复用 buf 的底层数组。内容达到
// MaxLineBytes 字节时 tooLong 为 true：该行其余部分被读出丢弃，line 只保留开头 headPrefixBytes 个字节。
// 判定与 SDK 的 bufio.Scanner 一致（内容加换行不超过 2 MiB 才被接受）；最后一行没有换行时照常返回该行，
// 之后没有数据时返回 io.EOF。
func readLine(reader *bufio.Reader, buf []byte) (line []byte, size int, tooLong bool, err error) {
	line = buf
	for {
		chunk, readErr := reader.ReadSlice('\n')
		terminated := len(chunk) > 0 && chunk[len(chunk)-1] == '\n'
		if terminated {
			chunk = chunk[:len(chunk)-1]
		}
		size += len(chunk)
		if !tooLong {
			line = append(line, chunk...)
			if len(line) >= MaxLineBytes {
				tooLong = true
				line = line[:headPrefixBytes]
			}
		}
		switch {
		case terminated:
			return line, size, tooLong, nil
		case errors.Is(readErr, bufio.ErrBufferFull):
			continue
		case readErr != nil:
			if size == 0 {
				return line, 0, false, readErr
			}
			// 先交出最后一行；下一次调用会再次读到同一个错误。
			return line, size, tooLong, nil
		}
	}
}

// rejectTooLong 处理超过单行上限的请求：SDK 遇到这样的行会停止服务，这里丢弃该行、记录日志并继续读取。
// 能从行首解析出 id 时回复错误，让 Hub 立即得到原因而不是等到 RPC 超时。
func (r *run) rejectTooLong(prefix []byte, size int) {
	id, method := requestHead(prefix)
	r.log.Warn(msgRequestTooLong, redact.String("id", id), redact.String("method", method), redact.Int("bytes", size))
	if id == "" {
		// 解析不到 id 时不回复：Hub 读到 id 为空的响应会终止插件进程。
		return
	}
	r.respond(id, nil, fmt.Errorf("请求过长：该行有 %d 字节，超过 PluginBridge 的 2 MiB 单行上限，插件未处理该请求", size))
}

// requestHead 从请求行的开头解析 id 与 method。Hub 按 {"id","method","params"} 的顺序编码请求，两者都在行首；
// 字段名与 encoding/json 一样不区分大小写。id 不是字符串或开头无法解析时返回空串。
func requestHead(prefix []byte) (id, method string) {
	decoder := json.NewDecoder(bytes.NewReader(prefix))
	if token, err := decoder.Token(); err != nil || token != json.Delim('{') {
		return "", ""
	}
	for decoder.More() {
		token, err := decoder.Token()
		if err != nil {
			return id, method
		}
		key, _ := token.(string)
		if !strings.EqualFold(key, "id") && !strings.EqualFold(key, "method") {
			// 跳过其余字段的值；值在截断处结束时停止解析。
			var skipped json.RawMessage
			if err := decoder.Decode(&skipped); err != nil {
				return id, method
			}
			continue
		}
		token, err = decoder.Token()
		if err != nil {
			return id, method
		}
		value, ok := token.(string)
		if !ok {
			// id 或 method 不是字符串时请求信封不合法，SDK 会跳过整行。
			return "", ""
		}
		if strings.EqualFold(key, "id") {
			id = value
		} else {
			method = value
		}
		if id != "" && method != "" {
			return id, method
		}
	}
	return id, method
}

// dispatch 在独立的 goroutine 中处理一条请求。adapter.close 到达后，之后读到的请求不再交给适配器，
// 直接回复 errServerClosed。
func (r *run) dispatch(req Request) {
	r.mu.Lock()
	if r.closing {
		r.mu.Unlock()
		r.respond(req.ID, nil, errServerClosed)
		return
	}
	if req.Method == methodClose {
		r.closing = true
	}
	r.wg.Add(1)
	r.mu.Unlock()
	go func() {
		defer r.wg.Done()
		payload, err := r.invoke(req)
		r.respond(req.ID, payload, err)
	}()
}

// shutdown 停止受理新请求，取消全部订阅、历史流、等待中的 waitForRun 与进行中的请求（它们的 context
// 都派生自 life），然后在后台调用一次 Adapter.Close。多次调用只生效一次。
func (r *run) shutdown() {
	r.shutdownOnce.Do(func() {
		r.mu.Lock()
		r.closing = true
		r.mu.Unlock()
		r.cancel()
		go func() {
			defer close(r.closeDone)
			// life 已取消；Adapter.Close 要在期限内取消 Turn、关闭会话并结束 Kiro CLI，需要可用的 context。
			ctx, cancel := context.WithTimeout(context.WithoutCancel(r.parent), r.timeout)
			defer cancel()
			if err := r.adapter.Close(ctx); err != nil {
				r.closeErr = err
				r.log.Warn(msgCloseFailed, redact.Err(err))
			}
		}()
	})
}

// closeAdapter 处理 adapter.close：先关闭服务端，再等待 Adapter.Close 返回（与 SDK 一样在关闭完成后才回复，
// Hub 收到回复后会结束插件进程）。等待不超过 RequestTimeout。
func (r *run) closeAdapter() (any, error) {
	r.shutdown()
	timer := time.NewTimer(r.timeout)
	defer timer.Stop()
	select {
	case <-r.closeDone:
		return map[string]any{"ok": true}, r.closeErr
	case <-timer.C:
		return nil, fmt.Errorf("关闭适配器超时（%s）", r.timeout)
	}
}

// awaitClose 等待 Adapter.Close 返回；适配器不理会 context 时最多等待 RequestTimeout 加 drain。
func (r *run) awaitClose() {
	limit := r.timeout + r.drain
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-r.closeDone:
	case <-timer.C:
		r.log.Error(msgCloseTimeout, redact.Duration("waited", limit))
	}
}

// awaitHandlers 等待请求处理与事件转发 goroutine 结束，最多等待 drain。它们的 context 已取消，正常情况下
// 很快返回；超时后 Run 照常返回，迟到的写出被 lineWriter 丢弃。
func (r *run) awaitHandlers() {
	done := make(chan struct{})
	go func() {
		r.wg.Wait()
		close(done)
	}()
	timer := time.NewTimer(r.drain)
	defer timer.Stop()
	select {
	case <-done:
	case <-timer.C:
		r.log.Warn(msgDrainTimeout, redact.Duration("waited", r.drain))
	}
}
