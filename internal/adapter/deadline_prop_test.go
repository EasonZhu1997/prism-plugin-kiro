package adapter

// Feature: prism-plugin-kiro, Property 8: 响应期限上界
// 覆盖：需求 6.2、7.1、15.2、13.8、17.9、5.4
//
// 随机选一种操作，经 bridgeserver.Server（管道上的 PluginBridge 请求）驱动 Adapter，并让 Fake 随机注入延迟或一直不响应：
//   - 非 waitForRun 的请求（listSessions、send 的加载与受理、verifyVisibility 的翻页）≤ 28 秒；
//   - probe（Prober 不返回，或一直处在启动阶段）≤ 10 秒；
//   - interrupt 在会话的 send 还卡在加载时 ≤ 2 秒（时钟没有推进就已返回）；
//   - unsubscribe / cancelHistoryStream 之后 1 秒内停止推送（时钟没有推进，加载还卡着）；
//   - Fake 发来的未实现 ACP 方法请求在 1 秒内收到 -32601。
// 期限都在注入的 kiro.ManualClock 上计时：Fake 不响应时，测试只在时钟上有待触发的计时器时把时钟推进到它到期，
// 响应到达时经过的虚拟时间不得超过上界；Fake 只是延迟几十毫秒时不推进时钟，响应应当成功返回。

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/redact"
)

// propDResp 是 Hub 一侧读到的一个响应。
type propDResp struct {
	OK      bool
	Payload map[string]any
	Code    string
	Message string
}

// propDHub 是管道上的最小 Hub：把请求写进 bridgeserver.Server 的 stdin，按 id 收回响应，忽略事件行。
type propDHub struct {
	in   *io.PipeWriter
	mu   sync.Mutex
	seq  int
	wait map[string]chan propDResp
}

// propDStartHub 在 h.a 上启动 bridgeserver.Server（requestTimeout 为 0 时用默认的 28 秒），测试结束时关闭它的 stdin 并等它返回。
func propDStartHub(t *testing.T, h *harness, requestTimeout time.Duration) *propDHub {
	t.Helper()
	inR, inW := io.Pipe()
	outR, outW := io.Pipe()
	red := redact.New()
	srv := &bridgeserver.Server{Adapter: h.a, In: inR, Out: outW, Logger: redact.NewLogger(&harnessLogBuf{}, red), Redactor: red, RequestTimeout: requestTimeout}
	hub := &propDHub{in: inW, wait: map[string]chan propDResp{}}
	done := make(chan error, 1)
	go func() {
		err := srv.Run(h.ctx)
		_ = inR.Close()
		_ = outW.Close()
		done <- err
	}()
	go func() {
		reader := bufio.NewReader(outR)
		for {
			line, err := reader.ReadBytes('\n')
			if len(line) > 0 {
				var env struct {
					ID      string          `json:"id"`
					OK      bool            `json:"ok"`
					Payload json.RawMessage `json:"payload"`
					Error   *struct {
						Code    string `json:"code"`
						Message string `json:"message"`
					} `json:"error"`
				}
				if json.Unmarshal(line, &env) == nil && env.ID != "" {
					resp := propDResp{OK: env.OK}
					_ = json.Unmarshal(env.Payload, &resp.Payload)
					if env.Error != nil {
						resp.Code, resp.Message = env.Error.Code, env.Error.Message
					}
					hub.mu.Lock()
					ch := hub.wait[env.ID]
					hub.mu.Unlock()
					if ch != nil {
						ch <- resp
					}
				}
			}
			if err != nil {
				return
			}
		}
	}()
	t.Cleanup(func() {
		_ = inW.Close()
		select {
		case <-done:
		case <-time.After(harnessTimeout):
			t.Error("bridgeserver 没有在 stdin 关闭后退出")
		}
		_ = outR.Close()
	})
	return hub
}

// request 写入一个请求（params 经 bridgeserver.MarshalWire 编码，与 Hub 发来的线格式一致），返回接收响应的 channel。
func (hub *propDHub) request(t *testing.T, method string, params any) <-chan propDResp {
	t.Helper()
	hub.mu.Lock()
	hub.seq++
	id := fmt.Sprintf("propd-%d", hub.seq)
	ch := make(chan propDResp, 1)
	hub.wait[id] = ch
	hub.mu.Unlock()
	req := map[string]any{"id": id, "method": method}
	if params != nil {
		raw, err := bridgeserver.MarshalWire(params)
		if err != nil {
			t.Fatalf("编码请求参数失败：%v", err)
		}
		req["params"] = json.RawMessage(raw)
	}
	line, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("编码请求失败：%v", err)
	}
	if _, err := hub.in.Write(append(line, '\n')); err != nil {
		t.Fatalf("写入请求失败：%v", err)
	}
	return ch
}

// propDAwait 等待响应并返回它与注入时钟上经过的虚拟时间（自 start 起）。hang 为 false 时 Fake 只是有点慢：不推进时钟，等
// 真实时间。hang 为 true 时 Fake 不响应：等时钟上至少有 timers 个计时器，之后每当有不晚于 bound 的计时器，就把时钟推进到它
// 到期，因此响应到达时经过的虚拟时间不会超过 bound；到了 bound 仍没有响应时，在真实时间 harnessTimeout 内等不到就返回
// ok=false 的超时（调用方判为超过上界）。
func propDAwait(h *harness, ch <-chan propDResp, start time.Time, bound time.Duration, hang bool, timers int) (resp propDResp, elapsed time.Duration, ok bool) {
	deadline := time.After(harnessTimeout)
	if hang {
		ctx, cancel := context.WithTimeout(h.ctx, harnessTimeout)
		defer cancel()
		if err := h.manual.WaitPending(ctx, timers); err != nil {
			return resp, 0, false
		}
	}
	for {
		select {
		case resp = <-ch:
			return resp, h.manual.Now().Sub(start), true
		default:
		}
		if hang {
			if p := h.manual.Pending(); len(p) > 0 && p[0] <= bound-h.manual.Now().Sub(start) {
				h.manual.Advance(p[0])
				continue
			}
		}
		select {
		case resp = <-ch:
			return resp, h.manual.Now().Sub(start), true
		case <-time.After(2 * time.Millisecond):
		case <-deadline:
			return resp, h.manual.Now().Sub(start), false
		}
	}
}

// propDProber 是 Prober 的包装：mode 0 的 Probe 一直不返回（直到 release），mode 1 一直报告“启动中”，其余转给 inner。
type propDProber struct {
	inner   Prober
	mode    int
	entered chan struct{}
	release chan struct{}
}

func (p *propDProber) Probe() kiro.DiagnosticReport {
	switch p.mode {
	case 0:
		select {
		case p.entered <- struct{}{}:
		default:
		}
		<-p.release
		return p.inner.Probe()
	case 1:
		return harnessCloneReport(probeTestSpawned)
	}
	return p.inner.Probe()
}

func TestPropertyResponseDeadlineBounds(t *testing.T) {
	// 上界本身：请求 28 秒（bridgeserver 的请求 context 与适配器的期限取同一个值）、probe 10 秒、interrupt 2 秒。
	if bridgeserver.DefaultRequestTimeout != 28*time.Second || DefaultResponseDeadline != 28*time.Second ||
		DefaultProbeTimeout != 10*time.Second || DefaultInterruptTimeout != 2*time.Second {
		t.Fatalf("期限默认值应为 28s/28s/10s/2s，实际 %v/%v/%v/%v", bridgeserver.DefaultRequestTimeout, DefaultResponseDeadline,
			DefaultProbeTimeout, DefaultInterruptTimeout)
	}
	propDCheck(t, 160, 8, func(seed int64) error {
		r := propDRand(seed)
		const sess = "sess_prop-d-deadline"
		hang := r.Intn(3) != 0 // Fake 不响应；否则只延迟几十毫秒
		delay := 5 + r.Intn(60)
		fault := func(method, session string) fakeacp.Fault {
			f := fakeacp.Fault{Method: method, SessionID: session}
			if hang {
				f.NoResponse = true
			} else {
				f.DelayMs = delay
			}
			return f
		}
		op := r.Intn(8)
		sc := harnessSessionScenario(sess)
		var opts []harnessOption
		opts = append(opts, harnessManualClock())
		proberMode := 2
		var prober *propDProber
		switch op {
		case 0: // listSessions
			sc.Faults = append(sc.Faults, fault(kiro.MethodSessionList, ""))
		case 1, 5, 7: // send 卡在加载；interrupt 与流停止在它卡住时进行
			sc.Faults = append(sc.Faults, fakeacp.Fault{Method: kiro.MethodSessionLoad, SessionID: sess, NoResponse: true})
			if op == 1 {
				sc.Faults[0] = fault(kiro.MethodSessionLoad, sess)
			}
		case 2: // send 在受理之前一直没有受理信号
			if hang {
				sc.Prompt.Default = &fakeacp.TurnSpec{Ack: fakeacp.AckNone, Hang: true, CancelDelayMs: 10}
			} else {
				sc.Prompt.Default = &fakeacp.TurnSpec{AckDelayMs: delay, Steps: []fakeacp.Step{{Type: fakeacp.StepMessage, Text: "好"}}}
			}
		case 3: // verifyVisibility 翻页
			sc = harnessConformanceScenario(t)
			sc.Faults = append(sc.Faults, fault(kiro.MethodKiroSessionHistory, ""))
		case 4: // probe
			proberMode = []int{0, 0, 1, 2}[r.Intn(4)]
			prober = &propDProber{mode: proberMode, entered: make(chan struct{}, 1), release: make(chan struct{})}
			opts = append(opts, harnessConfig(func(c *Config) { prober.inner = c.Prober; c.Prober = prober }))
		case 6: // 未实现的 ACP 方法
			sc.InboundRequests = []fakeacp.InboundRequest{{Method: "fs/read_text_file",
				Params: json.RawMessage(`{"sessionId":"sess_x","path":"/w/a.txt"}`), DelayMs: r.Intn(40)}}
		}
		if op == 6 {
			h := harnessNew(t, sc, opts...)
			l := h.waitLog("入站请求的回复", func(l *fakeacp.Log) bool { return len(l.RepliesIn("fs/read_text_file")) == 1 })
			reply, out := l.RepliesIn("fs/read_text_file")[0], l.RequestsOut("fs/read_text_file")[0]
			if d := reply.Time.Sub(out.Time); d > time.Second || reply.Error == nil || !json.Valid(reply.Error) {
				return fmt.Errorf("未实现的 ACP 方法应在 1 秒内收到 -32601，用时 %v：%s", d, reply.Error)
			}
			var e struct {
				Code int `json:"code"`
			}
			if err := json.Unmarshal(reply.Error, &e); err != nil || e.Code != kiro.CodeMethodNotFound {
				return fmt.Errorf("回复应为 -32601：%s", reply.Error)
			}
			return nil
		}
		h := harnessNew(t, sc, opts...)
		if prober != nil {
			t.Cleanup(func() { close(prober.release) })
		}
		requestTimeout := time.Duration(0)
		if op == 0 {
			requestTimeout = 250 * time.Millisecond // listSessions 的期限由 bridgeserver 的请求 context 决定（真实时钟）
		}
		hub := propDStartHub(t, h, requestTimeout)
		native := h.native(sess)
		start := h.manual.Now()
		timers := 1

		var bound time.Duration
		advance := hang
		var ch <-chan propDResp
		var check func(propDResp) error
		switch op {
		case 0:
			bound, advance = DefaultResponseDeadline, false
			ch = hub.request(t, "adapter.listSessions", nil)
			check = func(res propDResp) error {
				if hang == res.OK {
					return fmt.Errorf("Fake 不响应时 listSessions 应返回错误，延迟时应成功：%+v", res)
				}
				return nil
			}
		case 1:
			bound = DefaultResponseDeadline
			ch = hub.request(t, "adapter.send", struct {
				Session pluginbridge.NativeSession  `json:"Session"`
				Message pluginbridge.InboundMessage `json:"Message"`
			}{native, harnessMessage("你好")})
			if hang {
				h.waitLog("session/load 请求", func(l *fakeacp.Log) bool { return l.Count(kiro.MethodSessionLoad) > 0 })
			}
			check = func(res propDResp) error {
				if hang == res.OK {
					return fmt.Errorf("加载不响应时 send 应返回错误，延迟时应成功：%+v", res)
				}
				return nil
			}
		case 2:
			bound = DefaultResponseDeadline
			ch = hub.request(t, "adapter.send", struct {
				Session pluginbridge.NativeSession  `json:"Session"`
				Message pluginbridge.InboundMessage `json:"Message"`
			}{native, harnessMessage("你好")})
			if hang {
				h.waitLog("session/prompt 请求", func(l *fakeacp.Log) bool { return l.Count(kiro.MethodSessionPrompt) > 0 })
			}
			check = func(res propDResp) error {
				if !res.OK || res.Payload["accepted"] != true || res.Payload["visible"] != !hang {
					return fmt.Errorf("没有受理信号时 send 应返回 Accepted 且 Visible 为 false，延迟时 Visible 为 true：%+v", res)
				}
				return nil
			}
		case 3:
			bound = DefaultResponseDeadline
			ch = hub.request(t, "adapter.verifyVisibility", struct {
				Session pluginbridge.NativeSession `json:"Session"`
				Marker  string                     `json:"Marker"`
			}{h.native(sendTestHistorySession), "历史第 1 轮：用户消息"})
			if hang {
				h.waitLog("翻页请求", func(l *fakeacp.Log) bool { return l.Count(kiro.MethodKiroSessionHistory) > 0 })
			}
			check = func(res propDResp) error {
				if !res.OK || res.Payload["visible"] != !hang {
					return fmt.Errorf("翻页不响应时 verifyVisibility 应返回 Visible 为 false，延迟时为 true：%+v", res)
				}
				return nil
			}
		case 4:
			bound = DefaultProbeTimeout
			advance = proberMode != 2
			ch = hub.request(t, "adapter.probe", nil)
			switch proberMode {
			case 0:
				<-prober.entered
			case 1:
				timers = 2
			}
			check = func(res propDResp) error {
				if !res.OK || res.Payload["plugin_id"] != PluginID {
					return fmt.Errorf("probe 从不返回错误：%+v", res)
				}
				if avail, _ := res.Payload["available"].(bool); proberMode != 2 && avail {
					return fmt.Errorf("Prober 没有就绪时 probe 应返回不可用：%+v", res.Payload["diagnostics"])
				}
				return nil
			}
		case 5: // interrupt：send 卡在加载时
			bound = DefaultInterruptTimeout
			sendCh := make(chan error, 1)
			go func() {
				_, err := h.a.Send(h.reqCtx(), native, harnessMessage("你好"))
				sendCh <- err
			}()
			h.waitLog("session/load 请求", func(l *fakeacp.Log) bool { return l.Count(kiro.MethodSessionLoad) > 0 })
			h.eventually("send 的 Turn 已登记", func() bool { _, ok := h.sm.ActiveTurn(sess); return ok })
			res, elapsed, ok := propDAwait(h, hub.request(t, "adapter.interrupt", struct {
				Session pluginbridge.NativeSession `json:"Session"`
				TaskID  string                     `json:"TaskID"`
			}{native, "task-1"}), start, bound, false, 0)
			if !ok || !res.OK || elapsed > bound {
				return fmt.Errorf("send 卡在加载时 interrupt 应在 %v 内成功返回：%+v、用时 %v、ok=%v", bound, res, elapsed, ok)
			}
			if elapsed != 0 {
				return fmt.Errorf("interrupt 不应等待时钟：经过了 %v", elapsed)
			}
			// 让卡住的 send 在 28 秒期限到达时结束。
			late, _, ok := propDAwait(h, func() <-chan propDResp {
				c := make(chan propDResp, 1)
				go func() { <-sendCh; c <- propDResp{OK: true} }()
				return c
			}(), h.manual.Now(), DefaultResponseDeadline, true, 1)
			if !ok || !late.OK {
				return fmt.Errorf("卡住的 send 应在期限到达时结束")
			}
			return nil
		case 7: // 取消订阅与历史流之后 1 秒内停止
			sub := h.subscribe(native)
			hs := h.readHistory(native, pluginbridge.HistoryStreamRequest{StreamID: historyTestStreamID, Limit: 3, Live: r.Intn(2) == 0})
			h.waitLog("session/load 请求", func(l *fakeacp.Log) bool { return l.Count(kiro.MethodSessionLoad) > 0 })
			begin, realStart := h.manual.Now(), time.Now()
			sub.stop()
			hs.stop()
			sub.waitClosed("取消订阅之后 channel 关闭")
			hs.waitClosed("取消历史流之后 channel 关闭")
			if d := time.Since(realStart); d > time.Second {
				return fmt.Errorf("取消之后应在 1 秒内停止，实际用了 %v", d)
			}
			if got := h.manual.Now().Sub(begin); got != 0 {
				return fmt.Errorf("停止推送不应依赖时钟的推进，经过了 %v", got)
			}
			return nil
		}

		res, elapsed, ok := propDAwait(h, ch, start, bound, advance, timers)
		if !ok || elapsed > bound {
			return fmt.Errorf("op=%d hang=%v：响应应在 %v 内返回，虚拟时间 %v、收到=%v", op, hang, bound, elapsed, ok)
		}
		if !advance && elapsed != 0 {
			return fmt.Errorf("op=%d：Fake 只是延迟时不应需要推进时钟，经过了 %v", op, elapsed)
		}
		return check(res)
	})
}
