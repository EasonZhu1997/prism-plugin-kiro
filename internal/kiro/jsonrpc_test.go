package kiro

// 本文件用一对 io.Pipe 直接驱动 Conn，精确控制 Kiro 侧写出的每一行，覆盖坏行容错、超长行丢弃、
// 调用超时与取消、连接关闭时挂起调用的结束、并发调用的 id 关联，以及入站请求的 -32601 回复。
// 全部测试辅助以 rpcTest 前缀命名，避免与同包其他测试重名。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

const rpcTestTimeout = 5 * time.Second

// rpcTestBuf 是并发安全的 bytes.Buffer，供捕获日志的 Logger 写入、测试读取。
type rpcTestBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (w *rpcTestBuf) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *rpcTestBuf) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

// rpcTestPeer 是 Conn 对面的 Kiro 侧：通过 kiroOut 向 Conn 写出一行（请求、通知、响应或坏行），
// 从 out 读取 Conn 写出的每一行（插件发给 Kiro 的请求、通知与回复）。
type rpcTestPeer struct {
	t       *testing.T
	conn    *Conn
	kiroOut *io.PipeWriter // 写入这里 = Kiro 的 stdout，Conn 读取
	out     chan []byte    // Conn 写出的行（插件 → Kiro）
	logs    *rpcTestBuf
}

// rpcTestDial 建立一个连到内存管道的 Conn。opts.Logger 为 nil 时注入捕获日志的 Logger，可用 logContains 断言。
func rpcTestDial(t *testing.T, opts ConnOptions) *rpcTestPeer {
	t.Helper()
	inR, inW := io.Pipe()   // Conn 读 inR；测试写 inW（Kiro stdout）
	outR, outW := io.Pipe() // Conn 写 outW；测试读 outR（Kiro stdin）
	p := &rpcTestPeer{t: t, kiroOut: inW, out: make(chan []byte, 256)}
	if opts.Logger == nil {
		p.logs = &rpcTestBuf{}
		opts.Logger = redact.NewLogger(p.logs, redact.New())
	}
	p.conn = NewConn(inR, outW, opts)
	go func() {
		br := bufio.NewReaderSize(outR, readBufferSize)
		for {
			line, err := br.ReadBytes('\n')
			if len(bytes.TrimSpace(line)) > 0 {
				b := make([]byte, len(line))
				copy(b, line)
				p.out <- b
			}
			if err != nil {
				close(p.out)
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = p.conn.Close()
		_ = inW.Close()
		_ = outR.Close()
	})
	return p
}

// feedRaw 把 b 原样作为 Kiro 的一行输出写给 Conn（b 不含换行符，由本函数补上）。
func (p *rpcTestPeer) feedRaw(b []byte) {
	p.t.Helper()
	if _, err := p.kiroOut.Write(append(append([]byte{}, b...), '\n')); err != nil {
		p.t.Fatalf("写入 Conn 失败：%v", err)
	}
}

// feedJSON 把 v 编码为一行写给 Conn。
func (p *rpcTestPeer) feedJSON(v any) {
	p.t.Helper()
	line, err := json.Marshal(v)
	if err != nil {
		p.t.Fatalf("编码失败：%v", err)
	}
	p.feedRaw(line)
}

// reply 以成功结果回复 id；replyError 以错误回复 id。id 为 Conn 请求中的 id 原文。
func (p *rpcTestPeer) reply(id json.RawMessage, result any) {
	p.feedJSON(map[string]any{"jsonrpc": "2.0", "id": id, "result": result})
}

func (p *rpcTestPeer) replyError(id json.RawMessage, e map[string]any) {
	p.feedJSON(map[string]any{"jsonrpc": "2.0", "id": id, "error": e})
}

// eof 关闭 Kiro 的 stdout，使 Conn 读到 EOF（模拟进程退出）。
func (p *rpcTestPeer) eof() { _ = p.kiroOut.Close() }

// nextOut 返回 Conn 写出的下一行（解析为 wireMessage）；超时或通道关闭时让测试失败。
func (p *rpcTestPeer) nextOut() wireMessage {
	p.t.Helper()
	select {
	case line, ok := <-p.out:
		if !ok {
			p.t.Fatal("Conn 的输出通道已关闭")
		}
		var m wireMessage
		if err := json.Unmarshal(line, &m); err != nil {
			p.t.Fatalf("Conn 写出的行无法解析：%v（%q）", err, line)
		}
		return m
	case <-time.After(rpcTestTimeout):
		p.t.Fatal("等待 Conn 写出超时")
		return wireMessage{}
	}
}

func (p *rpcTestPeer) logContains(sub string) bool {
	if p.logs == nil {
		return false
	}
	return bytes.Contains([]byte(p.logs.String()), []byte(sub))
}

// rpcTestCollectNotify 注册一个把通知推入缓冲通道的处理器（不阻塞读取 goroutine）。
func (p *rpcTestPeer) rpcTestCollectNotify(method string) <-chan Notification {
	ch := make(chan Notification, 64)
	p.conn.HandleNotification(method, func(n Notification) { ch <- n })
	return ch
}

// 覆盖：需求 5.3、5.5（坏行、无效消息、未知响应与未知通知都不中断解析，记录不含原文的日志后继续）。
func TestConnBadAndUnknownLinesContinue(t *testing.T) {
	p := rpcTestDial(t, ConnOptions{})
	notes := p.rpcTestCollectNotify("session/update")

	p.feedRaw([]byte(`{"jsonrpc":"2.0", not json`))                                                                                   // 无法解析
	p.feedJSON(map[string]any{"jsonrpc": "2.0"})                                                                                      // 既非请求、通知也非响应
	p.feedJSON(map[string]any{"jsonrpc": "2.0", "id": 999, "result": map[string]any{}})                                               // 无对应请求的响应
	p.feedJSON(map[string]any{"jsonrpc": "2.0", "method": "_kiro/memory/syncStatus", "params": map[string]any{"state": "resolving"}}) // 未注册处理器的通知

	// 坏行之后到达的合法通知仍被分发。
	p.feedJSON(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "sess_a", "update": map[string]any{"sessionUpdate": "agent_message_chunk"}}})

	select {
	case n := <-notes:
		if n.Method != "session/update" {
			t.Fatalf("通知方法 = %q", n.Method)
		}
	case <-time.After(rpcTestTimeout):
		t.Fatal("坏行之后的合法通知没有被分发")
	}
	if p.conn.Err() != nil {
		t.Fatalf("坏行不应关闭连接：%v", p.conn.Err())
	}
	for _, want := range []string{string(msgBadLine), string(msgInvalidMessage), string(msgUnknownResponse)} {
		if !p.logContains(want) {
			t.Errorf("日志应包含 %q：%q", want, p.logs.String())
		}
	}
}

// 覆盖：需求 5.3、5.9（超过单行上限的行被丢弃并记录，之后的合法行仍处理；上限可配置）。
func TestConnLineTooLong(t *testing.T) {
	p := rpcTestDial(t, ConnOptions{MaxLineBytes: 1024})
	notes := p.rpcTestCollectNotify("session/update")

	huge := bytes.Repeat([]byte("x"), 4096)
	p.feedJSON(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "sess_a", "pad": string(huge)}})
	p.feedJSON(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "sess_b", "update": map[string]any{"sessionUpdate": "agent_message_chunk"}}})

	select {
	case n := <-notes:
		var pp struct {
			SessionID string `json:"sessionId"`
		}
		_ = json.Unmarshal(n.Params, &pp)
		if pp.SessionID != "sess_b" {
			t.Fatalf("应只分发未超限的行，得到 sessionId=%q", pp.SessionID)
		}
	case <-time.After(rpcTestTimeout):
		t.Fatal("超限行之后的合法行没有被分发")
	}
	if !p.logContains(string(msgLineTooLong)) {
		t.Errorf("日志应记录超长行被丢弃：%q", p.logs.String())
	}
	if p.conn.Err() != nil {
		t.Fatalf("超长行不应关闭连接：%v", p.conn.Err())
	}
}

// 覆盖：需求 5.9（接受单行不小于 64 MiB 的 ACP 消息）。这是 64 MiB 单行的专项示例测试。
func TestConnAcceptsLargeLine(t *testing.T) {
	if testing.Short() {
		t.Skip("短测试模式下跳过 64 MiB 单行")
	}
	p := rpcTestDial(t, ConnOptions{})
	notes := p.rpcTestCollectNotify("session/update")

	const payload = 64<<20 + 1024 // 略大于 64 MiB
	big := bytes.Repeat([]byte("x"), payload)
	go p.feedJSON(map[string]any{"jsonrpc": "2.0", "method": "session/update", "params": map[string]any{"sessionId": "sess_a", "update": map[string]any{"sessionUpdate": "agent_message_chunk", "text": string(big)}}})

	select {
	case n := <-notes:
		var pp struct {
			Update struct {
				Text string `json:"text"`
			} `json:"update"`
		}
		if err := json.Unmarshal(n.Params, &pp); err != nil {
			t.Fatalf("超大通知无法解析：%v", err)
		}
		if len(pp.Update.Text) != payload {
			t.Fatalf("超大通知正文长度 = %d，期望 %d", len(pp.Update.Text), payload)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("等待 64 MiB 通知超时")
	}
	if p.conn.Err() != nil {
		t.Fatalf("64 MiB 单行不应关闭连接：%v", p.conn.Err())
	}
}

// 覆盖：需求 5.1（请求调用支持 context 超时与取消；放弃后挂起表清空，迟到的响应被安全丢弃）。
func TestConnCallTimeoutAndCancel(t *testing.T) {
	t.Run("deadline", func(t *testing.T) {
		p := rpcTestDial(t, ConnOptions{})
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		err := p.conn.Call(ctx, "session/list", map[string]any{}, nil)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("超时应返回 DeadlineExceeded，得到 %v", err)
		}
		req := p.nextOut() // 请求确实写出了
		if req.Method != "session/list" {
			t.Fatalf("写出的请求方法 = %q", req.Method)
		}
		rpcTestEventually(t, func() bool { return p.conn.pendingCount() == 0 }, "放弃后挂起表应清空")
		// 迟到的响应不应导致崩溃。
		p.reply(req.ID, map[string]any{"sessions": []any{}})
		if p.conn.Err() != nil {
			t.Fatalf("迟到响应不应关闭连接：%v", p.conn.Err())
		}
	})
	t.Run("cancel", func(t *testing.T) {
		p := rpcTestDial(t, ConnOptions{})
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			time.Sleep(30 * time.Millisecond)
			cancel()
		}()
		err := p.conn.Call(ctx, "session/list", map[string]any{}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("取消应返回 Canceled，得到 %v", err)
		}
	})
}

// 覆盖：需求 4.8、5.1（连接关闭——显式 Close 或 stdout EOF——让所有挂起的调用以 ErrConnClosed 结束，
// 之后的调用立即失败）。
func TestConnCloseEndsPendingCalls(t *testing.T) {
	t.Run("close", func(t *testing.T) {
		p := rpcTestDial(t, ConnOptions{})
		var calls []*PendingCall
		for i := 0; i < 5; i++ {
			pc, err := p.conn.Go(context.Background(), "session/prompt", map[string]any{"n": i})
			if err != nil {
				t.Fatalf("Go 失败：%v", err)
			}
			calls = append(calls, pc)
		}
		_ = p.conn.Close()
		for i, pc := range calls {
			select {
			case <-pc.Done():
			case <-time.After(rpcTestTimeout):
				t.Fatalf("第 %d 个挂起调用没有结束", i)
			}
			if !errors.Is(pc.err, ErrConnClosed) {
				t.Errorf("第 %d 个挂起调用的错误 = %v，期望 ErrConnClosed", i, pc.err)
			}
		}
		if err := p.conn.Call(context.Background(), "session/list", map[string]any{}, nil); !errors.Is(err, ErrConnClosed) {
			t.Errorf("关闭后的调用应返回 ErrConnClosed，得到 %v", err)
		}
	})
	t.Run("stdoutEOF", func(t *testing.T) {
		p := rpcTestDial(t, ConnOptions{})
		pc, err := p.conn.Go(context.Background(), "session/prompt", map[string]any{})
		if err != nil {
			t.Fatalf("Go 失败：%v", err)
		}
		p.eof() // Kiro 进程退出：stdout 关闭
		res, err := pc.Wait(context.Background())
		if res != nil || !errors.Is(err, ErrConnClosed) {
			t.Fatalf("stdout EOF 后挂起调用应以 ErrConnClosed 结束，得到 res=%s err=%v", res, err)
		}
		select {
		case <-p.conn.Done():
		case <-time.After(rpcTestTimeout):
			t.Fatal("stdout EOF 后连接应关闭")
		}
	})
}

// 覆盖：需求 5.1（并发发出的请求按 id 关联，即使响应乱序到达，每个调用也只拿到自己的响应）。
func TestConnConcurrentIDCorrelation(t *testing.T) {
	p := rpcTestDial(t, ConnOptions{})
	const n = 50

	// Kiro 侧：读满 n 个请求，乱序（逆序）回复，result 回显请求里的 n。
	go func() {
		reqs := make([]wireMessage, 0, n)
		for i := 0; i < n; i++ {
			reqs = append(reqs, p.nextOut())
		}
		for i := len(reqs) - 1; i >= 0; i-- {
			var pp struct {
				N int `json:"n"`
			}
			_ = json.Unmarshal(reqs[i].Params, &pp)
			p.reply(reqs[i].ID, map[string]any{"echo": pp.N})
		}
	}()

	var wg sync.WaitGroup
	errs := make(chan error, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var res struct {
				Echo int `json:"echo"`
			}
			ctx, cancel := context.WithTimeout(context.Background(), rpcTestTimeout)
			defer cancel()
			if err := p.conn.Call(ctx, "session/prompt", map[string]any{"n": i}, &res); err != nil {
				errs <- fmt.Errorf("调用 %d 失败：%w", i, err)
				return
			}
			if res.Echo != i {
				errs <- fmt.Errorf("调用 %d 收到了 %d 的响应", i, res.Echo)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Error(err)
	}
	if c := p.conn.pendingCount(); c != 0 {
		t.Errorf("全部响应到达后挂起表应为空，得到 %d", c)
	}
}

// 覆盖：需求 5.4（未注册处理器的入站请求在 1 秒内收到 -32601 回复，id 原样写回）。
func TestConnInboundRequestNotFound(t *testing.T) {
	p := rpcTestDial(t, ConnOptions{})
	p.feedJSON(map[string]any{"jsonrpc": "2.0", "id": 7, "method": "fs/read_text_file", "params": map[string]any{"path": "/w/a.txt"}})

	start := time.Now()
	reply := p.nextOut()
	if time.Since(start) > time.Second {
		t.Errorf("-32601 回复应在 1 秒内写出，用时 %v", time.Since(start))
	}
	if string(reply.ID) != "7" {
		t.Errorf("回复的 id = %s，期望 7", reply.ID)
	}
	var we wireError
	if err := json.Unmarshal(reply.Error, &we); err != nil || we.Code != CodeMethodNotFound {
		t.Errorf("回复应为 -32601，得到 %s", reply.Error)
	}
}

// 覆盖：需求 5.4（已注册处理器的入站请求由处理器回复；每个请求只回复一次，重复回复返回 ErrAlreadyReplied）。
func TestConnInboundRequestHandled(t *testing.T) {
	p := rpcTestDial(t, ConnOptions{})
	type reqAndErr struct {
		req *InboundRequest
		err error
	}
	got := make(chan reqAndErr, 1)
	p.conn.HandleRequest("session/request_permission", func(req *InboundRequest) {
		err := req.Reply(context.Background(), map[string]any{"outcome": map[string]any{"outcome": "selected", "optionId": "accept"}})
		got <- reqAndErr{req, err}
	})
	p.feedJSON(map[string]any{"jsonrpc": "2.0", "id": 3, "method": "session/request_permission", "params": map[string]any{"sessionId": "sess_a"}})

	reply := p.nextOut()
	if string(reply.ID) != "3" {
		t.Fatalf("回复 id = %s", reply.ID)
	}
	var res struct {
		Outcome struct {
			Outcome  string `json:"outcome"`
			OptionID string `json:"optionId"`
		} `json:"outcome"`
	}
	if err := json.Unmarshal(reply.Result, &res); err != nil || res.Outcome.OptionID != "accept" {
		t.Fatalf("回复结果 = %s", reply.Result)
	}
	select {
	case re := <-got:
		if re.err != nil {
			t.Fatalf("首次回复不应出错：%v", re.err)
		}
		if err := re.req.Reply(context.Background(), map[string]any{}); !errors.Is(err, ErrAlreadyReplied) {
			t.Fatalf("重复回复应返回 ErrAlreadyReplied，得到 %v", err)
		}
	case <-time.After(rpcTestTimeout):
		t.Fatal("处理器没有被调用")
	}
}

// rpcTestEventually 每隔 5 毫秒检查一次 cond，最多等 rpcTestTimeout。
func rpcTestEventually(t *testing.T, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(rpcTestTimeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal(msg)
}
