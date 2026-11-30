package adapter

// 本文件测试 adapter.send 与 promptAndAwaitAck（任务 20.2；需求 4.6、9.3、9.4、9.6、10.1–10.10、11.1–11.6；设计
// Concurrency Model 与 Session Lease Release）。以进程内的 Fake_ACP_Agent 为后端，用 Fake 的记录断言插件发出的请求、
// 参数与先后顺序。测试辅助以 sendTest 开头。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	pluginbridge "github.com/Rokid-Prism/prism-plugin-sdk"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/bridgeserver"
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	sendTestSession = "sess_send-test-1"
	// sendTestHeld 是被其他 Kiro 客户端（sendTestHolder）占用的会话：加载照常成功，prompt 以 SessionHeldElsewhereError 拒绝。
	sendTestHeld      = "sess_send-test-held"
	sendTestHolder    = "Kiro IDE"
	sendTestHolderPID = 4242
	sendTestGate      = "send-test-gate"

	// prompt 文本中的标签，选择 sendTestScenario 的 prompt 规则。
	sendTestGated     = "[闸门]"    // 受理之后停在闸门处，h.world.OpenGate(sendTestGate) 之后回复并以 end_turn 结束
	sendTestNoAck     = "[不受理]"   // 不发任何受理信号（之前照常有 config_option_update），一直挂起到 session/cancel
	sendTestFailEarly = "[受理前出错]" // 写出 prompt 之后、任何更新之前返回 -32603，message 含本机用户目录路径
	sendTestUsage     = "[额度]"    // 受理之前返回 UsageLimitReachedError
	sendTestSignIn    = "[未登录]"   // 受理之前返回 SignInRequiredError

	// sendTestPNGBase64 是 1x1 的 PNG 图片。
	sendTestPNGBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8DwHwAFBQIAX8jx0gAAAABJRU5ErkJggg=="
)

// sendTestScenario 返回预置空闲会话 ids 与被占用会话 sendTestHeld 的场景，prompt 按文本中的标签选择规则（见上面的常量），
// 其余 prompt 使用 Fake 的默认回复。
func sendTestScenario(ids ...string) *fakeacp.Scenario {
	sc := harnessSessionScenario(ids...)
	sc.Sessions = append(sc.Sessions, fakeacp.SessionSpec{
		SessionID: sendTestHeld, Cwd: "/workspace/send-held", Title: "被占用的会话",
		HeldBy: &fakeacp.HolderSpec{Name: sendTestHolder, PID: sendTestHolderPID},
	})
	sc.Prompt.Rules = []fakeacp.PromptRule{
		{TextContains: sendTestGated, Turn: fakeacp.TurnSpec{Steps: []fakeacp.Step{
			{Type: fakeacp.StepGate, Name: sendTestGate},
			{Type: fakeacp.StepMessage, Text: "闸门之后的回复"},
		}}},
		{TextContains: sendTestNoAck, Turn: fakeacp.TurnSpec{Ack: fakeacp.AckNone, Hang: true, CancelDelayMs: 10}},
		{TextContains: sendTestFailEarly, Turn: fakeacp.TurnSpec{ErrorBeforeAck: true, Error: &fakeacp.ErrorSpec{
			Code: -32603, Message: `Internal error: cannot read C:\Users\tester\.kiro\sessions\x.json`}}},
		{TextContains: sendTestUsage, Turn: fakeacp.TurnSpec{ErrorBeforeAck: true, Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetUsageLimit}}},
		{TextContains: sendTestSignIn, Turn: fakeacp.TurnSpec{ErrorBeforeAck: true, Error: &fakeacp.ErrorSpec{Preset: fakeacp.PresetSignInRequired}}},
	}
	return sc
}

// sendTestCall 以 Hub 传入的 NativeSession 调用 Adapter.Send。
func sendTestCall(h *harness, sessionID string, msg pluginbridge.InboundMessage) (pluginbridge.SendReceipt, error) {
	return h.a.Send(h.reqCtx(), h.native(sessionID), msg)
}

// sendTestPNGData 返回 sendTestPNGBase64 解码后的图片数据。
func sendTestPNGData(t *testing.T) []byte {
	t.Helper()
	data, err := base64.StdEncoding.DecodeString(sendTestPNGBase64)
	if err != nil {
		t.Fatalf("解码测试图片失败：%v", err)
	}
	return data
}

// sendTestWriteFile 在测试的临时目录中写一个文件，返回它的路径。
func sendTestWriteFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("写入测试文件失败：%v", err)
	}
	return path
}

// sendTestMethods 返回记录中属于 keep 的方法名（按先后顺序）；keep 为空时返回全部方法名。
func sendTestMethods(recs []fakeacp.Record, keep ...string) []string {
	out := []string{}
	for _, r := range recs {
		if len(keep) == 0 || slices.Contains(keep, r.Method) {
			out = append(out, r.Method)
		}
	}
	return out
}

// sendTestFirst 返回记录中第一个 method 的请求。
func sendTestFirst(recs []fakeacp.Record, method string) (fakeacp.Record, bool) {
	for _, r := range recs {
		if r.Method == method {
			return r, true
		}
	}
	return fakeacp.Record{}, false
}

// sendTestPromptBlocks 返回 session/prompt 请求中的 prompt 内容块。
func sendTestPromptBlocks(t *testing.T, r fakeacp.Record) []kiro.ContentBlock {
	t.Helper()
	var p struct {
		Prompt []kiro.ContentBlock `json:"prompt"`
	}
	if err := json.Unmarshal(r.Params, &p); err != nil {
		t.Fatalf("解析 session/prompt 的参数失败：%v", err)
	}
	return p.Prompt
}

// sendTestTurn 按回执的 NativeMessageID 取得插件发起的 Turn。
func sendTestTurn(t *testing.T, h *harness, receipt pluginbridge.SendReceipt) *kiro.Turn {
	t.Helper()
	turn, ok := h.sm.Turn(receipt.NativeMessageID)
	if !ok {
		t.Fatalf("回执的 NativeMessageID %q 应是插件发起的 Turn 的 Run_ID", receipt.NativeMessageID)
	}
	return turn
}

// 覆盖：需求 10.1（会话未打开时先以 session/list 记录的 cwd、空 mcpServers 与 replayLimit 调用 session/load，再发出含消息
// 文本的 session/prompt）、需求 9.3、需求 10.2（受理后 Accepted 与 Visible 为 true，NativeMessageID 为 Run_ID，
// CanonicalNativeSessionID 为 sessionId）、需求 10.3（send 在 Turn 结束之前返回）、需求 9.6、9.8（Turn 进行中会话保持
// 打开，Turn 结束后以 session/close 关闭）
func TestSendReturnsVisibleReceiptBeforeTurnEnds(t *testing.T) {
	h := harnessNew(t, sendTestScenario(sendTestSession))
	mark := h.mark()
	text := sendTestGated + " 你好"
	receipt, err := sendTestCall(h, sendTestSession, harnessMessage(text))
	if err != nil {
		t.Fatalf("send 应成功，实际为 %v", err)
	}
	if !receipt.Accepted || !receipt.Visible || receipt.QueuePending || strings.TrimSpace(receipt.Detail) == "" {
		t.Fatalf("受理后应返回 Accepted 与 Visible 为 true、带说明的回执，实际为 %+v", receipt)
	}
	if receipt.CanonicalNativeSessionID != sendTestSession || receipt.CanonicalNativeThreadID != sendTestSession {
		t.Fatalf("回执的规范会话 ID 应为 %s，实际为 %+v", sendTestSession, receipt)
	}
	turn := sendTestTurn(t, h, receipt)
	if turn.SessionID() != sendTestSession || !turn.IsAcked() {
		t.Fatalf("回执对应的 Turn 应属于该会话且已受理，实际会话 %s、受理 %v", turn.SessionID(), turn.IsAcked())
	}
	if _, ended := turn.Record(); ended {
		t.Fatal("send 应在 Turn 结束之前返回")
	}
	if active, ok := h.sm.ActiveTurn(sendTestSession); !ok || active != turn {
		t.Fatal("send 返回时该 Turn 应是会话的 Active_Turn")
	}
	if !slices.Contains(h.log().OpenSessions(), sendTestSession) {
		t.Fatal("Turn 进行中会话应保持打开")
	}

	reqs := h.requestsSince(mark)
	if got, want := sendTestMethods(reqs, kiro.MethodSessionList, kiro.MethodSessionLoad, kiro.MethodSessionPrompt),
		[]string{kiro.MethodSessionList, kiro.MethodSessionLoad, kiro.MethodSessionPrompt}; !slices.Equal(got, want) {
		t.Fatalf("send 应依次读取会话列表、加载会话、发出 prompt，实际为 %v", got)
	}
	load, _ := sendTestFirst(reqs, kiro.MethodSessionLoad)
	var lp struct {
		Cwd        string            `json:"cwd"`
		McpServers []json.RawMessage `json:"mcpServers"`
		Meta       struct {
			Kiro struct {
				ReplayLimit int `json:"replayLimit"`
			} `json:"kiro"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(load.Params, &lp); err != nil {
		t.Fatalf("解析 session/load 的参数失败：%v", err)
	}
	if lp.Cwd != h.cwdOf(sendTestSession) || lp.McpServers == nil || len(lp.McpServers) != 0 || lp.Meta.Kiro.ReplayLimit != kiro.DefaultReplayLimit {
		t.Fatalf("session/load 应带会话列表记录的 cwd、空 mcpServers 与 replayLimit %d，实际为 %s", kiro.DefaultReplayLimit, load.Params)
	}
	prompt, _ := sendTestFirst(reqs, kiro.MethodSessionPrompt)
	if got := sendTestPromptBlocks(t, prompt); !reflect.DeepEqual(got, []kiro.ContentBlock{kiro.TextBlock(text)}) {
		t.Fatalf("session/prompt 应只含消息文本，实际为 %+v", got)
	}

	h.world.OpenGate(sendTestGate)
	if rec := h.waitTurn(turn); rec.Status != kiro.TurnCompleted {
		t.Fatalf("Turn 应以 completed 结束，实际为 %s", rec.Status)
	}
	h.waitReleased(sendTestSession)
	for _, span := range h.log().Spans(sendTestSession) {
		if !span.Closed || span.Close.Method != kiro.MethodSessionClose {
			t.Fatalf("Turn 结束后会话应以 session/close 关闭，实际为 %+v", span)
		}
	}
}

// sendTestUpdatesAfter 返回 Fake 在收到第一个 method 请求之后发出的、类型为 kind（fakeacp.Record.UpdateKind）的
// session/update 通知数。
func sendTestUpdatesAfter(l *fakeacp.Log, method, kind string) int {
	first := l.Index(func(r fakeacp.Record) bool { return r.Kind == fakeacp.KindRequest && r.Method == method })
	if first < 0 {
		return 0
	}
	n := 0
	for _, r := range l.Records[first+1:] {
		if r.Kind == fakeacp.KindNotifyOut && r.UpdateKind() == kind {
			n++
		}
	}
	return n
}

// 覆盖：需求 10.4（28 秒内既没有受理也没有错误时返回 Accepted 为 true、Visible 为 false、说明 Kiro 尚未确认的回执，并
// 继续跟踪该 Turn；期限在注入的时钟上计时）、需求 10.2（写出 prompt 之后才到达的 session/load 尾随状态更新——
// config_option_update、available_commands_update——以及 prompt 之前的 config_option_update 都不算受理）
func TestSendWithoutAckWithinDeadline(t *testing.T) {
	sc := sendTestScenario(sendTestSession)
	sc.Load.TrailingConfigUpdate = true
	sc.Load.TrailingDelayMs = 200 // 足够晚，保证排在 prompt 之后
	h := harnessNew(t, sc, harnessManualClock())
	type result struct {
		receipt pluginbridge.SendReceipt
		err     error
	}
	done := make(chan result, 1)
	go func() {
		receipt, err := sendTestCall(h, sendTestSession, harnessMessage(sendTestNoAck+" 你好"))
		done <- result{receipt, err}
	}()
	// prompt 自己的 config_option_update 一条，加载尾随的 config_option_update 一条（晚 200 毫秒，排在 prompt 之后）。
	h.waitLog("写出 prompt 之后到达的状态更新", func(l *fakeacp.Log) bool {
		return sendTestUpdatesAfter(l, kiro.MethodSessionPrompt, kiro.UpdateConfigOption) >= 2 &&
			sendTestUpdatesAfter(l, kiro.MethodSessionPrompt, kiro.UpdateAvailableCommands) >= 1
	})
	ctx, cancel := context.WithTimeout(h.ctx, harnessTimeout)
	defer cancel()
	if err := h.manual.WaitPending(ctx, 1); err != nil {
		t.Fatalf("send 的期限计时器没有建立：%v", err)
	}

	h.manual.Advance(DefaultResponseDeadline - time.Second)
	select {
	case r := <-done:
		t.Fatalf("28 秒期限到达之前 send 不应返回，实际返回 %+v、%v", r.receipt, r.err)
	case <-time.After(50 * time.Millisecond):
	}
	h.manual.Advance(time.Second)
	var r result
	select {
	case r = <-done:
	case <-time.After(harnessTimeout):
		t.Fatal("28 秒期限到达之后 send 应返回")
	}
	if r.err != nil {
		t.Fatalf("没有受理也没有错误时 send 应返回回执，实际为错误 %v", r.err)
	}
	if !r.receipt.Accepted || r.receipt.Visible || r.receipt.Detail != sendDetailNotAcked {
		t.Fatalf("应返回 Accepted 为 true、Visible 为 false、说明尚未确认的回执，实际为 %+v", r.receipt)
	}
	turn := sendTestTurn(t, h, r.receipt)
	if active, ok := h.sm.ActiveTurn(sendTestSession); !ok || active != turn || turn.IsAcked() {
		t.Fatal("没有受理的 Turn 应继续作为 Active_Turn 跟踪")
	}

	if err := h.a.Interrupt(h.reqCtx(), h.native(sendTestSession), ""); err != nil {
		t.Fatalf("中断仍在跟踪的 Turn 失败：%v", err)
	}
	if rec := h.waitTurn(turn); rec.Status != kiro.TurnInterrupted {
		t.Fatalf("中断后 Turn 应以 interrupted 结束，实际为 %s", rec.Status)
	}
	h.waitReleased(sendTestSession)
}

// 覆盖：需求 10.10（既无文本也无附件时返回参数错误）、需求 11.3（MIME 类型不受支持）、需求 11.5（本地文件不存在，错误
// 不含本地路径），以及任一附件不合格时整条消息被拒：都不向 Kiro CLI 发送任何请求，Kiro CLI 未启动时也不启动它；会话 ID
// 为空时返回参数错误；会话不在 session/list 中时返回 control_target_stale:，只读取会话列表
func TestSendRejectsInvalidMessagesWithoutRequests(t *testing.T) {
	h := harnessNew(t, sendTestScenario(sendTestSession))
	png := sendTestWriteFile(t, "photo.png", sendTestPNGData(t))
	txt := sendTestWriteFile(t, "notes.txt", []byte("纯文本"))
	missing := filepath.Join(t.TempDir(), "gone.png")
	good := pluginbridge.Attachment{Name: "photo.png", MIMEType: "image/png", LocalPath: png}
	cases := []struct {
		name  string
		msg   pluginbridge.InboundMessage
		wants []string
	}{
		{"空消息", harnessMessage(" \n\t "), []string{"既没有文本也没有附件"}},
		{"MIME 类型不受支持", harnessMessage("看看", pluginbridge.Attachment{Name: "notes.txt", MIMEType: "text/plain", LocalPath: txt}),
			[]string{"notes.txt", "text/plain"}},
		{"本地文件不存在", harnessMessage("", pluginbridge.Attachment{Name: "gone.png", MIMEType: "image/png", LocalPath: missing}),
			[]string{"gone.png"}},
		{"一个合格一个不合格", harnessMessage("两张图", good, pluginbridge.Attachment{Name: "清单.pdf", MIMEType: "application/pdf", LocalPath: txt}),
			[]string{"清单.pdf", "application/pdf"}},
	}
	for _, c := range cases {
		mark := h.mark()
		receipt, err := sendTestCall(h, sendTestSession, c.msg)
		var attErr *attachmentError
		if !errors.As(err, &attErr) || receipt.Accepted {
			t.Fatalf("%s：应返回附件或参数错误，实际为 %+v、%v", c.name, receipt, err)
		}
		for _, want := range c.wants {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("%s：错误应指出 %q，实际为 %q", c.name, want, err.Error())
			}
		}
		if strings.Contains(err.Error(), filepath.Dir(png)) || strings.Contains(err.Error(), filepath.Dir(missing)) {
			t.Errorf("%s：错误不应包含本地路径：%q", c.name, err.Error())
		}
		if reqs := h.requestsSince(mark); len(reqs) > 0 {
			t.Fatalf("%s：消息不合格时不应向 Kiro CLI 发请求，Fake 收到了 %v", c.name, sendTestMethods(reqs))
		}
	}

	mark := h.mark()
	if _, err := h.a.Send(h.reqCtx(), pluginbridge.NativeSession{PluginID: PluginID}, harnessMessage("你好")); err == nil ||
		!strings.HasPrefix(err.Error(), "参数错误") {
		t.Fatalf("会话 ID 为空时应返回参数错误，实际为 %v", err)
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Fatalf("会话 ID 为空时不应向 Kiro CLI 发请求，Fake 收到了 %v", sendTestMethods(reqs))
	}
	if _, err := sendTestCall(h, "sess_send-missing", harnessMessage("你好")); !isStaleTarget(err) {
		t.Fatalf("会话不在会话列表中时应返回 control_target_stale:，实际为 %v", err)
	}
	if got := sendTestMethods(h.requestsSince(mark)); slices.ContainsFunc(got, func(m string) bool { return m != kiro.MethodSessionList }) {
		t.Fatalf("会话不存在时只应读取会话列表，Fake 收到了 %v", got)
	}

	idle := harnessNew(t, sendTestScenario(sendTestSession), harnessNotStarted())
	if _, err := sendTestCall(idle, sendTestSession, cases[1].msg); err == nil {
		t.Fatal("Kiro CLI 未启动时，附件不合格的消息同样应被拒绝")
	}
	if log := idle.log(); len(log.Starts()) > 0 || len(log.Requests()) > 0 {
		t.Fatalf("附件不合格时不应为发送消息启动 Kiro CLI，Fake 记录了 %v", log.Methods())
	}
}

// 覆盖：需求 11.6（Initialize_Result 没有声明图片 prompt 能力时拒绝含图片的消息：已初始化时不发任何请求；Kiro CLI 尚未
// 初始化时只为得知能力启动进程并发送 initialize，不读取会话列表、不加载会话、不发 prompt）
func TestSendRejectsImagesWithoutImagePrompt(t *testing.T) {
	att := pluginbridge.Attachment{Name: "photo.png", MIMEType: "image/png", LocalPath: sendTestWriteFile(t, "photo.png", sendTestPNGData(t))}
	for _, started := range []bool{true, false} {
		sc := sendTestScenario(sendTestSession)
		sc.Initialize.Image = fakeacp.Bool(false)
		var opts []harnessOption
		if !started {
			opts = append(opts, harnessNotStarted())
		}
		h := harnessNew(t, sc, opts...)
		mark := h.mark()
		_, err := sendTestCall(h, sendTestSession, harnessMessage("看看这张图", att))
		var attErr *attachmentError
		if !errors.As(err, &attErr) || attErr.Problem != attachmentProblemNoImagePrompt {
			t.Fatalf("已初始化 %v：没有图片 prompt 能力时应拒绝含图片的消息，实际为 %v", started, err)
		}
		want := []string{}
		if !started {
			want = []string{kiro.MethodInitialize}
		}
		if got := sendTestMethods(h.requestsSince(mark)); !slices.Equal(got, want) {
			t.Fatalf("已初始化 %v：Fake 应只收到 %v，实际为 %v", started, want, got)
		}
	}
}

// 覆盖：需求 11.1（每个图片附件编码为 base64，作为带 mimeType 的 image 内容块排在文本之后放入 session/prompt）、需求
// 11.2（只有图片、没有文本的消息同样发送）
func TestSendImagePromptBlocks(t *testing.T) {
	h := harnessNew(t, sendTestScenario(sendTestSession))
	data := sendTestPNGData(t)
	att := pluginbridge.Attachment{Name: "photo.png", MIMEType: "Image/PNG", LocalPath: sendTestWriteFile(t, "photo.png", data)}
	image := kiro.ImageBlock("image/png", base64.StdEncoding.EncodeToString(data))
	for _, c := range []struct {
		name string
		text string
		want []kiro.ContentBlock
	}{
		{"文本加图片", "看看这张图", []kiro.ContentBlock{kiro.TextBlock("看看这张图"), image}},
		{"只有图片", "", []kiro.ContentBlock{image}},
	} {
		mark := h.mark()
		receipt, err := sendTestCall(h, sendTestSession, harnessMessage(c.text, att))
		if err != nil || !receipt.Visible {
			t.Fatalf("%s：send 应成功并受理，实际为 %+v、%v", c.name, receipt, err)
		}
		prompt, ok := sendTestFirst(h.requestsSince(mark), kiro.MethodSessionPrompt)
		if !ok {
			t.Fatalf("%s：Fake 没有收到 session/prompt", c.name)
		}
		if got := sendTestPromptBlocks(t, prompt); !reflect.DeepEqual(got, c.want) {
			t.Fatalf("%s：prompt 的内容块不正确（共 %d 块，期望 %d 块）", c.name, len(got), len(c.want))
		}
		h.waitTurn(sendTestTurn(t, h, receipt))
		h.waitReleased(sendTestSession)
	}
}

// 覆盖：需求 10.5（prompt 在受理之前返回错误时返回 send 错误：其他错误为脱敏后的“发送消息失败：<原始说明>”，额度用尽与
// 需要登录用固定的中文提示）、需求 4.6（需要登录时提示在终端运行 kiro-cli login）、需求 9.6（被拒的 prompt 返回时会话
// 已以 session/close 关闭）
func TestSendErrorBeforeAck(t *testing.T) {
	h := harnessNew(t, sendTestScenario(sendTestSession))
	for _, c := range []struct {
		name  string
		text  string
		wants []string
	}{
		{"其他错误", sendTestFailEarly + " 你好", []string{"发送消息失败：", "-32603", `~\.kiro`}},
		{"额度用尽", sendTestUsage + " 你好", []string{"Kiro 账户本月用量已达上限，请升级套餐或下月再试"}},
		{"需要登录", sendTestSignIn + " 你好", []string{"需要登录 Kiro：请在终端运行 kiro-cli login 后重试"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			mark := h.mark()
			receipt, err := sendTestCall(h, sendTestSession, harnessMessage(c.text))
			if err == nil || receipt.Accepted {
				t.Fatalf("受理之前出错时 send 应返回错误，实际为 %+v、%v", receipt, err)
			}
			for _, want := range c.wants {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("错误应包含 %q，实际为 %q", want, err.Error())
				}
			}
			if strings.Contains(err.Error(), `C:\Users\tester`) {
				t.Errorf("错误应脱敏本机用户目录：%q", err.Error())
			}
			if code := bridgeserver.CodeOf(err); code != bridgeserver.CodeAdapterError {
				t.Errorf("错误码应为 %s，实际为 %s", bridgeserver.CodeAdapterError, code)
			}
			if _, ok := h.sm.ActiveTurn(sendTestSession); ok || h.sm.IsOpen(sendTestSession) {
				t.Fatal("被拒的 prompt 返回时不应留下 Active_Turn，会话应已关闭")
			}
			h.waitReleased(sendTestSession)
			if got, want := sendTestMethods(h.requestsSince(mark), kiro.MethodSessionLoad, kiro.MethodSessionPrompt, kiro.MethodSessionClose),
				[]string{kiro.MethodSessionLoad, kiro.MethodSessionPrompt, kiro.MethodSessionClose}; !slices.Equal(got, want) {
				t.Fatalf("应依次加载会话、发出 prompt、关闭会话，实际为 %v", got)
			}
		})
	}
	// 需要登录的错误经 CallObserver 交给诊断（入口中由 Supervisor 转为 needs_configuration，需求 4.6）。
	if !slices.ContainsFunc(h.observed(), func(c harnessCall) bool {
		return c.Method == kiro.MethodSessionPrompt && errors.As(c.Err, new(*kiro.AuthRequiredError))
	}) {
		t.Error("需要登录的 prompt 错误应报告给诊断（kiro.CallObserver）")
	}
}

// 覆盖：需求 10.6（加载会话没有在期限内完成时返回中文超时错误，不再为这次 send 发出 session/prompt；迟到打开的会话随即
// 关闭，插件空闲时不持有会话，需求 9.8）
func TestSendLoadTimeout(t *testing.T) {
	sc := sendTestScenario(sendTestSession)
	sc.Faults = []fakeacp.Fault{{Method: kiro.MethodSessionLoad, SessionID: sendTestSession, Times: 1, DelayMs: 1500}}
	h := harnessNew(t, sc, harnessConfig(func(c *Config) { c.ResponseDeadline = 300 * time.Millisecond }))
	receipt, err := sendTestCall(h, sendTestSession, harnessMessage("你好"))
	if err == nil || receipt.Accepted || err.Error() != kiro.ErrLoadTimeout.Error() || !errors.Is(err, kiro.ErrLoadTimeout) {
		t.Fatalf("加载超时应返回 %q，实际为 %+v、%v", kiro.ErrLoadTimeout.Error(), receipt, err)
	}
	h.waitLog("迟到打开的会话关闭", func(l *fakeacp.Log) bool { return l.Count(kiro.MethodSessionClose) == 1 })
	h.waitReleased(sendTestSession)
	if n := h.log().Count(kiro.MethodSessionPrompt); n != 0 {
		t.Fatalf("加载超时之后不应再为这次 send 发出 session/prompt，实际发出 %d 次", n)
	}
}

// 覆盖：需求 9.4（prompt 返回 SessionHeldElsewhereError 时返回 code 为 session_in_use、消息含持有方 clientInfo 名称且不含
// pid 的错误，并对该会话调用 session/close）、需求 10.5
func TestSendSessionHeldElsewhere(t *testing.T) {
	h := harnessNew(t, sendTestScenario())
	mark := h.mark()
	receipt, err := sendTestCall(h, sendTestHeld, harnessMessage("你好"))
	if err == nil || receipt.Accepted {
		t.Fatalf("会话被其他客户端占用时 send 应返回错误，实际为 %+v、%v", receipt, err)
	}
	if code := bridgeserver.CodeOf(err); code != bridgeserver.CodeSessionInUse {
		t.Fatalf("错误码应为 %s，实际为 %s（%v）", bridgeserver.CodeSessionInUse, code, err)
	}
	const want = "该会话正由其他 Kiro 客户端（" + sendTestHolder + "）打开，请先在那边关闭该会话，或在 Prism 中新建会话"
	if err.Error() != want || strings.Contains(err.Error(), "4242") {
		t.Fatalf("错误消息应为 %q 且不含 pid，实际为 %q", want, err.Error())
	}
	if !errors.As(err, new(*kiro.SessionHeldElsewhereError)) {
		t.Error("错误链上应保留 *kiro.SessionHeldElsewhereError")
	}
	if h.sm.IsOpen(sendTestHeld) {
		t.Fatal("被拒之后插件一侧的会话应已关闭")
	}
	h.waitReleased(sendTestHeld)
	if got, want := sendTestMethods(h.requestsSince(mark), kiro.MethodSessionLoad, kiro.MethodSessionPrompt, kiro.MethodSessionClose),
		[]string{kiro.MethodSessionLoad, kiro.MethodSessionPrompt, kiro.MethodSessionClose}; !slices.Equal(got, want) {
		t.Fatalf("应依次加载会话、发出 prompt、关闭会话，实际为 %v", got)
	}
}

// 覆盖：需求 9.4、需求 13.11（被拒的 prompt 之后向该会话的订阅推送一条带最新 detail_snapshot 的 session.info，把加载
// 之后可能显示为运行中的详情纠正为 idle；设计 Hub 0.1.24 Integration Constraints：Hub 有缓存详情时只靠事件刷新；设计决定
// D13：这条刷新不带新对话内容，用 session.info，Hub 不把它显示为 Panel 对话中的消息）
func TestSendRefusedPromptRefreshesDetail(t *testing.T) {
	h := harnessNew(t, sendTestScenario())
	ctx, cancel := context.WithCancel(h.ctx)
	t.Cleanup(cancel)
	ch, err := h.a.Subscribe(ctx, h.native(sendTestHeld))
	if harnessIsNotImplemented(err) {
		cancel()
		t.Skip("依赖任务 19.2 的订阅推送（adapter.subscribe 与 publishSessionEvent）")
	}
	if err != nil {
		t.Fatalf("Subscribe 失败：%v", err)
	}
	sub := harnessCollect(t, cancel, ch)
	if _, err := sendTestCall(h, sendTestHeld, harnessMessage("你好")); bridgeserver.CodeOf(err) != bridgeserver.CodeSessionInUse {
		t.Fatalf("会话被其他客户端占用时应返回 session_in_use，实际为 %v", err)
	}
	isRefresh := func(e pluginbridge.PluginEvent) bool {
		return e.Type == eventSessionInfo && e.Summary == sendSummaryRefused
	}
	ev := sub.waitFor("刷新详情的 session.info", isRefresh)
	snap, _ := ev.Payload[payloadDetailSnapshot].(map[string]any)
	if snap == nil || snap["status"] != statusIdle || ev.Status != statusIdle {
		t.Fatalf("刷新事件应带 status 为 idle 的 detail_snapshot，实际事件 status %q、详情 %v", ev.Status, snap)
	}
	if run, _ := snap["run"].(map[string]any); run == nil || run["active"] != false {
		t.Fatalf("刷新后的详情不应显示运行中，实际 run 为 %v", snap["run"])
	}
	events := sub.snapshot()
	after := false
	for _, e := range events {
		if isRefresh(e) {
			after = true
			continue
		}
		if s, _ := e.Payload[payloadDetailSnapshot].(map[string]any); after && s != nil && s["status"] == statusRunning {
			t.Fatalf("刷新事件之后不应再推送显示为运行中的详情：%+v", e)
		}
	}
}

// 覆盖：需求 10.8（会话已有 Active_Turn 且 Extension_Method_List 不含 _session/steer 时返回 code 为 session_busy 的错误，
// 提示等待当前任务结束或先中断任务；不发 prompt、steer，也不重复加载）、需求 10.9（进行中的 Turn 不受影响）
func TestSendBusySessionWithoutSteer(t *testing.T) {
	h := harnessNew(t, sendTestScenario(sendTestSession))
	turn := h.prompt(sendTestSession, sendTestGated+" 长任务")
	mark := h.mark()
	receipt, err := sendTestCall(h, sendTestSession, harnessMessage("追加的消息"))
	if code := bridgeserver.CodeOf(err); err == nil || code != bridgeserver.CodeSessionBusy || receipt.Accepted {
		t.Fatalf("忙会话的 send 应返回 session_busy，实际为 %+v、%v", receipt, err)
	}
	if !strings.Contains(err.Error(), "等待当前任务结束") || !strings.Contains(err.Error(), "中断") {
		t.Errorf("session_busy 的消息应提示等待当前任务结束或先中断任务，实际为 %q", err.Error())
	}
	if !errors.As(err, new(*kiro.SessionBusyError)) {
		t.Error("错误链上应保留 *kiro.SessionBusyError")
	}
	if got := sendTestMethods(h.requestsSince(mark), kiro.MethodSessionLoad, kiro.MethodSessionPrompt, kiro.MethodSessionSteer); len(got) > 0 {
		t.Fatalf("忙会话不支持 steer 时不应加载会话、发 prompt 或 steer，Fake 收到了 %v", got)
	}
	if active, ok := h.sm.ActiveTurn(sendTestSession); !ok || active != turn {
		t.Fatal("进行中的 Turn 不应受影响")
	}
	h.world.OpenGate(sendTestGate)
	if rec := h.waitTurn(turn); rec.Status != kiro.TurnCompleted {
		t.Fatalf("Turn 应以 completed 结束，实际为 %s", rec.Status)
	}
	h.waitReleased(sendTestSession)
}

// 覆盖：需求 10.7（Extension_Method_List 含 _session/steer 时，忙会话的 send 经 steer 投递并返回 Accepted 与 QueuePending
// 为 true 的回执，NativeMessageID 为当前 Turn 的 Run_ID；steer 只能携带文本，带图片的消息返回 session_busy）
func TestSendBusySessionWithSteer(t *testing.T) {
	sc := sendTestScenario(sendTestSession)
	sc.Initialize.Steer = true
	h := harnessNew(t, sc)
	turn := h.prompt(sendTestSession, sendTestGated+" 长任务")
	mark := h.mark()
	const text = "请顺便检查一下测试"
	receipt, err := sendTestCall(h, sendTestSession, harnessMessage(text))
	if err != nil {
		t.Fatalf("公布 steer 时忙会话的 send 应成功，实际为 %v", err)
	}
	if !receipt.Accepted || !receipt.QueuePending || receipt.Visible || receipt.NativeMessageID != turn.RunID() ||
		receipt.CanonicalNativeSessionID != sendTestSession || receipt.Detail == "" {
		t.Fatalf("应返回 Accepted 与 QueuePending 为 true、属于当前 Turn 的回执，实际为 %+v", receipt)
	}
	reqs := h.requestsSince(mark)
	if got := sendTestMethods(reqs, kiro.MethodSessionLoad, kiro.MethodSessionPrompt, kiro.MethodSessionSteer); !slices.Equal(got, []string{kiro.MethodSessionSteer}) {
		t.Fatalf("应只经 _session/steer 投递，不加载会话、不发 prompt，实际为 %v", got)
	}
	steer, _ := sendTestFirst(reqs, kiro.MethodSessionSteer)
	var p struct {
		SessionID string `json:"sessionId"`
		Message   string `json:"message"`
	}
	if err := json.Unmarshal(steer.Params, &p); err != nil || p.SessionID != sendTestSession || p.Message != text {
		t.Fatalf("_session/steer 的参数应为会话 ID 与消息文本，实际为 %s", steer.Params)
	}

	mark = h.mark()
	att := pluginbridge.Attachment{Name: "photo.png", MIMEType: "image/png", LocalPath: sendTestWriteFile(t, "photo.png", sendTestPNGData(t))}
	if _, err := sendTestCall(h, sendTestSession, harnessMessage("看看这张图", att)); bridgeserver.CodeOf(err) != bridgeserver.CodeSessionBusy {
		t.Fatalf("忙会话中带图片的消息应返回 session_busy，实际为 %v", err)
	}
	if got := sendTestMethods(h.requestsSince(mark), kiro.MethodSessionSteer, kiro.MethodSessionPrompt); len(got) > 0 {
		t.Fatalf("带图片的消息不应经 steer 或 prompt 发送，Fake 收到了 %v", got)
	}
	h.world.OpenGate(sendTestGate)
	h.waitTurn(turn)
	h.waitReleased(sendTestSession)
}

// 覆盖：需求 10.9（同一会话的并发 send 按到达顺序逐个处理：先到的 send 加载会话期间，后到的 send 等待发送锁，之后看到
// Active_Turn 返回 session_busy；会话至多一个 Active_Turn，只加载一次、只发一个 prompt）、需求 9.6（Turn 结束后关闭，
// 下一次 send 重新加载）
func TestSendConcurrentSameSessionIsSerialized(t *testing.T) {
	const loadDelay = 800 * time.Millisecond
	sc := sendTestScenario(sendTestSession)
	sc.Faults = []fakeacp.Fault{{Method: kiro.MethodSessionLoad, SessionID: sendTestSession, Times: 1, DelayMs: int(loadDelay / time.Millisecond)}}
	h := harnessNew(t, sc)
	type result struct {
		index   int
		receipt pluginbridge.SendReceipt
		err     error
	}
	results := make(chan result, 3)
	send := func(index int, text string) {
		go func() {
			receipt, err := sendTestCall(h, sendTestSession, harnessMessage(text))
			results <- result{index, receipt, err}
		}()
	}
	send(0, sendTestGated+" 第一条")
	h.waitLog("第一条消息的 session/load", func(l *fakeacp.Log) bool { return l.Count(kiro.MethodSessionLoad) == 1 })
	send(1, "第二条")
	send(2, "第三条")
	select {
	case r := <-results:
		t.Fatalf("第一条消息加载会话期间，send 不应返回，实际第 %d 条返回了 %+v、%v", r.index+1, r.receipt, r.err)
	case <-time.After(100 * time.Millisecond):
	}

	got := make([]result, 3)
	for range 3 {
		select {
		case r := <-results:
			got[r.index] = r
		case <-time.After(harnessTimeout):
			t.Fatal("等待并发的 send 返回超时")
		}
	}
	if got[0].err != nil || !got[0].receipt.Visible {
		t.Fatalf("先到的 send 应被受理，实际为 %+v、%v", got[0].receipt, got[0].err)
	}
	for _, r := range got[1:] {
		if bridgeserver.CodeOf(r.err) != bridgeserver.CodeSessionBusy {
			t.Fatalf("后到的第 %d 条 send 应在先到的 Turn 登记之后返回 session_busy，实际为 %+v、%v", r.index+1, r.receipt, r.err)
		}
	}
	log := h.log()
	if log.Count(kiro.MethodSessionLoad) != 1 || log.Count(kiro.MethodSessionPrompt) != 1 {
		t.Fatalf("并发的 send 应只加载一次、只发一个 prompt，实际 session/load %d 次、session/prompt %d 次",
			log.Count(kiro.MethodSessionLoad), log.Count(kiro.MethodSessionPrompt))
	}

	h.world.OpenGate(sendTestGate)
	h.waitTurn(sendTestTurn(t, h, got[0].receipt))
	h.waitReleased(sendTestSession)
	next, err := sendTestCall(h, sendTestSession, harnessMessage("第四条"))
	if err != nil || !next.Visible {
		t.Fatalf("Turn 结束之后的 send 应被受理，实际为 %+v、%v", next, err)
	}
	if log := h.log(); log.Count(kiro.MethodSessionLoad) != 2 || log.Count(kiro.MethodSessionPrompt) != 2 {
		t.Fatalf("Turn 结束后会话已关闭，下一次 send 应重新加载，实际 session/load %d 次", log.Count(kiro.MethodSessionLoad))
	}
	h.waitTurn(sendTestTurn(t, h, next))
	h.waitReleased(sendTestSession)
}
