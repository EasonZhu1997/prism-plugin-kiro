package adapter

// 本文件测试 adapter.startDraftWithMessage 与 adapter.startSessionWithMessage（任务 24.1；需求 9.6、10.10、11.3、11.5、
// 12.5–12.14、12.18、12.19；设计 Session Lease Release）。以进程内的 Fake_ACP_Agent 为后端，用 Fake 的记录断言
// session/new 的参数、set_config_option 与 session/prompt 的先后、会话的打开与关闭。测试辅助以 draftTest 开头（草稿控件的
// 辅助见 draft_controls_test.go）。

import (
	"context"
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
	"github.com/EasonZhu1997/prism-plugin-kiro/internal/kiro"
)

const (
	// draftTestSession 是 draftTestScenario 预置的空闲会话，加载它即可得到 Option_Catalog。
	draftTestSession = "sess_draft-test-1"
	draftTestGate    = "draft-test-gate"
	draftTestAckGate = "draft-test-ack-gate"

	// prompt 文本中的标签，选择 draftTestScenario 的 prompt 规则；其余 prompt 使用 Fake 的默认回复。
	draftTestGated   = "[草稿闸门]"   // 受理之后停在闸门 draftTestGate，打开后回复并以 end_turn 结束
	draftTestLateAck = "[草稿迟到受理]" // 不发受理信号，停在闸门 draftTestAckGate；打开之后的回复片段才算受理
)

// draftTestScenario 返回预置空闲会话 draftTestSession 的场景（Kiro CLI 3.7.0 的目录：有 autopilot，没有 effortLevel），
// prompt 按文本中的标签选择规则（见上面的常量）。
func draftTestScenario() *fakeacp.Scenario {
	sc := harnessSessionScenario(draftTestSession)
	sc.Prompt.Rules = []fakeacp.PromptRule{
		{TextContains: draftTestGated, Turn: fakeacp.TurnSpec{Steps: []fakeacp.Step{
			{Type: fakeacp.StepGate, Name: draftTestGate},
			{Type: fakeacp.StepMessage, Text: "闸门之后的回复"},
		}}},
		{TextContains: draftTestLateAck, Turn: fakeacp.TurnSpec{Ack: fakeacp.AckNone, NoLeadingConfigUpdate: true, Steps: []fakeacp.Step{
			{Type: fakeacp.StepGate, Name: draftTestAckGate},
			{Type: fakeacp.StepMessage, Text: "迟到的回复"},
		}}},
	}
	return sc
}

// draftTestStartDraft 调用 StartDraftWithMessage（Cwd 与 Hub 一样传草稿的 Cwd）。
func draftTestStartDraft(h *harness, draftID, cwd string, msg pluginbridge.InboundMessage) (pluginbridge.StartSessionWithMessageResult, error) {
	return h.a.StartDraftWithMessage(h.reqCtx(), pluginbridge.StartDraftWithMessageRequest{
		DraftID: draftID, PluginID: PluginID, Cwd: cwd, Message: msg, SourceDevice: "harness",
	})
}

// draftTestStartSession 调用 StartSessionWithMessage。
func draftTestStartSession(h *harness, cwd string, msg pluginbridge.InboundMessage) (pluginbridge.StartSessionWithMessageResult, error) {
	return h.a.StartSessionWithMessage(h.reqCtx(), pluginbridge.StartSessionWithMessageRequest{
		PluginID: PluginID, Cwd: cwd, Message: msg, SourceDevice: "harness",
	})
}

// draftTestVisible 断言首条消息已受理的新建结果（需求 12.6）：新会话属于 kiro、工作目录为 cwd；回执的 Accepted 与 Visible
// 为 true、NativeMessageID 为插件发起的 Turn 的 Run_ID、规范会话 ID 为新会话；VisibilityResult 的 Visible 为 true 并给出
// 依据。返回该 Turn。
func draftTestVisible(t *testing.T, h *harness, res pluginbridge.StartSessionWithMessageResult, cwd string) *kiro.Turn {
	t.Helper()
	s := res.Session
	if s.PluginID != PluginID || s.NativeSessionID == "" || s.NativeThreadID != s.NativeSessionID || s.Cwd != cwd {
		t.Fatalf("应返回新会话的 NativeSession（plugin_id 为 kiro，工作目录为 %s），实际为 %+v", cwd, s)
	}
	r := res.Receipt
	if !r.Accepted || !r.Visible || r.NativeMessageID == "" || r.CanonicalNativeSessionID != s.NativeSessionID || r.Detail == "" {
		t.Fatalf("受理后回执的 Accepted 与 Visible 应为 true，并给出 Run_ID 与规范会话 ID，实际为 %+v", r)
	}
	if v := res.Visibility; !v.Visible || v.Evidence == "" || v.FailureReason != "" || v.CheckedAt.IsZero() {
		t.Fatalf("受理后 VisibilityResult 的 Visible 应为 true 并给出依据，实际为 %+v", v)
	}
	turn, ok := h.sm.Turn(r.NativeMessageID)
	if !ok || turn.SessionID() != s.NativeSessionID || !turn.IsAcked() {
		t.Fatalf("回执的 NativeMessageID %q 应是新会话上已受理的 Turn", r.NativeMessageID)
	}
	return turn
}

// draftTestReleased 等待会话在 Fake 中关闭，并断言每次打开都以 session/close 关闭。
func draftTestReleased(t *testing.T, h *harness, sessionID string) {
	t.Helper()
	h.waitReleased(sessionID)
	for _, span := range h.log().Spans(sessionID) {
		if !span.Closed || span.Close.Method != kiro.MethodSessionClose {
			t.Fatalf("会话 %s 应以 session/close 关闭，实际为 %+v", sessionID, span)
		}
	}
}

// draftTestMethods 返回记录中属于 keep 的方法名（按先后顺序）；keep 为空时返回全部方法名。
func draftTestMethods(recs []fakeacp.Record, keep ...string) []string {
	out := []string{}
	for _, r := range recs {
		if len(keep) == 0 || slices.Contains(keep, r.Method) {
			out = append(out, r.Method)
		}
	}
	return out
}

// draftTestNews 返回序号大于 mark 的 session/new 请求。
func draftTestNews(h *harness, mark int64) []fakeacp.Record {
	var out []fakeacp.Record
	for _, r := range h.requestsSince(mark) {
		if r.Method == kiro.MethodSessionNew {
			out = append(out, r)
		}
	}
	return out
}

// draftTestOpened 返回序号大于 mark 的、以 session/new 打开的会话（按打开的先后）。
func draftTestOpened(h *harness, mark int64) []string {
	var out []string
	for _, r := range h.log().Records {
		if r.Seq > mark && r.Kind == fakeacp.KindOpen && r.Method == kiro.MethodSessionNew {
			out = append(out, r.SessionID)
		}
	}
	return out
}

// draftTestNewParams 返回 session/new 请求的 cwd 与 _meta.kiro（请求没有 _meta 时为 nil）。
func draftTestNewParams(t *testing.T, r fakeacp.Record) (string, map[string]any) {
	t.Helper()
	var p struct {
		Cwd  string `json:"cwd"`
		Meta *struct {
			Kiro map[string]any `json:"kiro"`
		} `json:"_meta"`
	}
	if err := json.Unmarshal(r.Params, &p); err != nil {
		t.Fatalf("解析 session/new 的参数失败：%v", err)
	}
	if p.Meta == nil {
		return p.Cwd, nil
	}
	return p.Cwd, p.Meta.Kiro
}

// draftTestConfig 返回 session/set_config_option 请求的 configId 与 value。
func draftTestConfig(t *testing.T, r fakeacp.Record) (configID, value string) {
	t.Helper()
	var p struct {
		ConfigID string `json:"configId"`
		Value    string `json:"value"`
	}
	if err := json.Unmarshal(r.Params, &p); err != nil {
		t.Fatalf("解析 session/set_config_option 的参数失败：%v", err)
	}
	return p.ConfigID, p.Value
}

// draftTestPromptText 返回 session/prompt 请求中文本内容块拼接的文本。
func draftTestPromptText(t *testing.T, r fakeacp.Record) string {
	t.Helper()
	var p struct {
		Prompt []kiro.ContentBlock `json:"prompt"`
	}
	if err := json.Unmarshal(r.Params, &p); err != nil {
		t.Fatalf("解析 session/prompt 的参数失败：%v", err)
	}
	var b strings.Builder
	for _, c := range p.Prompt {
		if c.Type == kiro.ContentTypeText {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// 覆盖：需求 12.5（以草稿的 Cwd 调用 session/new，_meta.kiro 只含草稿中明确选择的 modeId——plan.set 映射为 quick-spec——与
// modelId，没有选择时不传；选择了推理强度也不经 session/new 传入 effortLevel，即 D11 的第 3 条）、需求 12.13（选择了权限时
// 恰好一次以 configId 为 autopilot 的 session/set_config_option 在首条消息之前应用，未选择时不调用）、需求 12.18（新会话支持
// 所选的推理强度时，在权限之后、首条消息之前以 configId 为 effortLevel 的 session/set_config_option 应用，即 D11 的第 4 条）、
// 需求 12.6（受理后返回新会话、Accepted 与 Visible 为 true 的回执与可见性）、需求 9.6（首个 Turn 结束后 session/close）、
// 需求 12.3（草稿开始之后不能再修改）；新会话经 rememberSession 记下 cwd、暂定标题与来源
func TestDraftStartPassesOnlyExplicitSelections(t *testing.T) {
	h := harnessNew(t, harnessConformanceScenario(t))
	draftTestPrimeCatalog(t, h, draftTestPrimeSession)

	// 没有任何选择：session/new 不带 _meta，不调用 set_config_option。
	cwd := t.TempDir()
	draftTestOpen(t, h, "draft_plain", cwd)
	mark := h.mark()
	text := "[草稿B] 请回复一句话"
	res, err := draftTestStartDraft(h, "draft_plain", cwd, harnessMessage(text))
	if err != nil {
		t.Fatalf("startDraftWithMessage 应成功：%v", err)
	}
	turn := draftTestVisible(t, h, res, cwd)
	sid := res.Session.NativeSessionID
	news := draftTestNews(h, mark)
	if len(news) != 1 {
		t.Fatalf("应调用一次 session/new，实际 %d 次", len(news))
	}
	if gotCwd, meta := draftTestNewParams(t, news[0]); gotCwd != cwd || meta != nil {
		t.Fatalf("session/new 应以草稿的 Cwd 调用，没有选择时不传 _meta，实际 cwd 为 %q、_meta.kiro 为 %v", gotCwd, meta)
	}
	if calls := h.callsFor(kiro.MethodSessionSetConfigOption, sid); len(calls) != 0 {
		t.Fatalf("没有选择权限时不应调用 session/set_config_option，实际 %d 次", len(calls))
	}
	if prompts := h.callsFor(kiro.MethodSessionPrompt, sid); len(prompts) != 1 || draftTestPromptText(t, prompts[0]) != text {
		t.Fatalf("新会话应收到一次含首条消息文本的 session/prompt，实际 %d 次", len(prompts))
	}
	if rec, ok := h.a.cachedSession(sid); !ok || rec.Cwd != cwd || rec.Title != text || rec.Source != draftSourceLocal {
		t.Fatalf("新会话应记下 cwd、暂定标题与来源 local，实际为 %+v（存在 %v）", rec, ok)
	}
	h.waitTurn(turn)
	draftTestReleased(t, h, sid)

	// 明确选择目录的当前模型（保留推理强度）、推理强度、权限与 Spec 模式。
	cwd = t.TempDir()
	draftTestOpen(t, h, "draft_chosen", cwd)
	draftTestMustControl(t, h, "draft_chosen", actionModelSwitch, map[string]any{"option_id": "claude-sonnet-4.5"})
	draftTestMustControl(t, h, "draft_chosen", actionReasoningSwitch, map[string]any{"option_id": "high"})
	draftTestMustControl(t, h, "draft_chosen", actionPermissionSwitch, map[string]any{"option_id": "off"})
	draftTestMustControl(t, h, "draft_chosen", actionPlanSet, map[string]any{"enabled": true})
	mark = h.mark()
	res, err = draftTestStartDraft(h, "draft_chosen", cwd, harnessMessage("[草稿B] 第二个草稿"))
	if err != nil {
		t.Fatalf("startDraftWithMessage 应成功：%v", err)
	}
	turn = draftTestVisible(t, h, res, cwd)
	sid = res.Session.NativeSessionID
	news = draftTestNews(h, mark)
	if len(news) != 1 {
		t.Fatalf("应调用一次 session/new，实际 %d 次", len(news))
	}
	want := map[string]any{"modeId": modeIDQuickSpec, "modelId": "claude-sonnet-4.5"}
	if _, meta := draftTestNewParams(t, news[0]); !reflect.DeepEqual(meta, want) {
		t.Fatalf("session/new 的 _meta.kiro 应只含明确选择的模式与模型 %v（不含 effortLevel），实际为 %v", want, meta)
	}
	configs := h.callsFor(kiro.MethodSessionSetConfigOption, sid)
	prompts := h.callsFor(kiro.MethodSessionPrompt, sid)
	if len(configs) != 2 || len(prompts) != 1 {
		t.Fatalf("应调用两次 set_config_option（权限与推理强度）与一次 session/prompt，实际 %d 次与 %d 次", len(configs), len(prompts))
	}
	for i, applied := range [][2]string{{kiro.ConfigIDAutopilot, "off"}, {kiro.ConfigIDEffortLevel, "high"}} {
		if id, value := draftTestConfig(t, configs[i]); id != applied[0] || value != applied[1] || configs[i].Seq > prompts[0].Seq {
			t.Fatalf("第 %d 次 set_config_option 应在首条消息之前以 %s=%s 应用，实际为 %s=%s（序号 %d，prompt 为 %d）",
				i+1, applied[0], applied[1], id, value, configs[i].Seq, prompts[0].Seq)
		}
	}
	if info, _ := h.world.Session(sid); info.Mode != modeIDQuickSpec || info.Model != "claude-sonnet-4.5" || info.EffortLevel != "high" ||
		info.Autopilot != "off" {
		t.Fatalf("新会话应采用草稿的选择，实际为模式 %s、模型 %s、推理强度 %s、autopilot %s", info.Mode, info.Model, info.EffortLevel, info.Autopilot)
	}
	if _, err := draftTestControl(h, "draft_chosen", actionModelSwitch, map[string]any{"option_id": "auto"}); !isDraftStale(err) {
		t.Fatalf("草稿开始之后 controlDraft 应返回 draft_stale，实际为 %v", err)
	}
	if _, err := h.a.OpenDraft(h.reqCtx(), pluginbridge.DraftOpenRequest{DraftID: "draft_chosen", PluginID: PluginID, Cwd: cwd}); !isDraftStale(err) {
		t.Fatalf("草稿开始之后重新 openDraft 应返回 draft_stale，实际为 %v", err)
	}
	h.waitTurn(turn)
	draftTestReleased(t, h, sid)
}

// 覆盖：需求 12.14（应用草稿中的权限选择失败时不发送首条消息，返回中文错误，并对新建的会话调用 session/close）、需求 12.9
// （同一 DraftID 与 PrismMessageID 重试时不再新建会话：以 session/load 重新打开该会话、再次应用权限后发送）、需求 12.3（会话
// 建好之后草稿不能再修改）、需求 9.6（首个 Turn 结束后 session/close）
func TestDraftPermissionFailureLeavesMessageUnsent(t *testing.T) {
	sc := draftTestScenario()
	sc.Faults = []fakeacp.Fault{{
		Method: kiro.MethodSessionSetConfigOption, Times: 1,
		Match: map[string]json.RawMessage{"configId": json.RawMessage(`"autopilot"`)},
		Error: &fakeacp.ErrorSpec{Code: -32603, Message: "设置失败"},
	}}
	h := harnessNew(t, sc)
	draftTestPrimeCatalog(t, h, draftTestSession)
	cwd := t.TempDir()
	draftTestOpen(t, h, "draft_perm", cwd)
	draftTestMustControl(t, h, "draft_perm", actionPermissionSwitch, map[string]any{"option_id": "off"})
	msg := harnessMessage("请执行一条命令")

	mark := h.mark()
	_, err := draftTestStartDraft(h, "draft_perm", cwd, msg)
	if err == nil || isDraftStale(err) || !strings.Contains(err.Error(), permissionLabelOff) || !strings.Contains(err.Error(), draftMsgNotSent) {
		t.Fatalf("权限应用失败时应返回说明首条消息没有发送的中文错误，实际为 %v", err)
	}
	opened := draftTestOpened(h, mark)
	if len(opened) != 1 {
		t.Fatalf("应新建一个会话，实际为 %v", opened)
	}
	sid := opened[0]
	if n := len(h.callsFor(kiro.MethodSessionSetConfigOption, sid)); n != 1 {
		t.Fatalf("应调用一次 set_config_option，实际 %d 次", n)
	}
	if n := len(h.callsFor(kiro.MethodSessionPrompt, sid)); n != 0 {
		t.Fatalf("权限应用失败时不应发送首条消息，实际发出 %d 次 session/prompt", n)
	}
	draftTestReleased(t, h, sid)
	logged := false
	for _, line := range h.logLines() {
		if !strings.Contains(line, string(draftLogPermissionFailed)) {
			continue
		}
		logged = strings.Contains(line, "session_id="+sid)
		for _, method := range []string{kiro.MethodSessionNew, kiro.MethodSessionLoad, kiro.MethodSessionClose} {
			if strings.Contains(line, method) {
				t.Errorf("带 session_id 的日志不应含 %s：%s", method, line)
			}
		}
	}
	if !logged {
		t.Error("权限应用失败时应记录带 session_id 的中文日志")
	}
	if _, err := draftTestControl(h, "draft_perm", actionModelSwitch, map[string]any{"option_id": "auto"}); !isDraftStale(err) {
		t.Fatalf("会话建好之后 controlDraft 应返回 draft_stale，实际为 %v", err)
	}

	mark = h.mark()
	res, err := draftTestStartDraft(h, "draft_perm", cwd, msg)
	if err != nil {
		t.Fatalf("重试应成功：%v", err)
	}
	turn := draftTestVisible(t, h, res, cwd)
	if res.Session.NativeSessionID != sid {
		t.Fatalf("重试应复用已建的会话 %s，实际为 %s", sid, res.Session.NativeSessionID)
	}
	if news := draftTestNews(h, mark); len(news) != 0 {
		t.Fatalf("重试不应再新建会话，实际调用 %d 次 session/new", len(news))
	}
	got := draftTestMethods(h.requestsSince(mark), kiro.MethodSessionLoad, kiro.MethodSessionSetConfigOption, kiro.MethodSessionPrompt)
	if want := []string{kiro.MethodSessionLoad, kiro.MethodSessionSetConfigOption, kiro.MethodSessionPrompt}; !slices.Equal(got, want) {
		t.Fatalf("重试应依次重新加载会话、应用权限、发送首条消息，实际为 %v", got)
	}
	if info, _ := h.world.Session(sid); info.Autopilot != "off" {
		t.Fatalf("重试之后会话的 autopilot 应为 off，实际为 %s", info.Autopilot)
	}
	h.waitTurn(turn)
	draftTestReleased(t, h, sid)
}

// 覆盖：需求 12.11（startSessionWithMessage 以请求的 Cwd 调用 session/new，不带 _meta.kiro，也不调用 set_config_option）、
// 需求 12.6（受理后在 Turn 结束之前返回新会话、回执与可见性）、需求 9.6（首个 Turn 进行中会话保持打开，结束后 session/close）、
// 需求 12.9（同一条首条消息的重复调用复用已建会话与已发消息，不发任何请求）；新会话记下 cwd 与暂定标题（首条消息的第一行）
func TestDraftStartSessionAckAndRelease(t *testing.T) {
	h := harnessNew(t, draftTestScenario())
	cwd := t.TempDir()
	msg := harnessMessage(draftTestGated + " 你好\n第二行")
	mark := h.mark()
	res, err := draftTestStartSession(h, cwd, msg)
	if err != nil {
		t.Fatalf("startSessionWithMessage 应成功：%v", err)
	}
	turn := draftTestVisible(t, h, res, cwd)
	sid := res.Session.NativeSessionID
	news := draftTestNews(h, mark)
	if len(news) != 1 {
		t.Fatalf("应调用一次 session/new，实际 %d 次", len(news))
	}
	if gotCwd, meta := draftTestNewParams(t, news[0]); gotCwd != cwd || meta != nil {
		t.Fatalf("session/new 应以请求的 Cwd 调用且不传 _meta，实际 cwd 为 %q、_meta.kiro 为 %v", gotCwd, meta)
	}
	if n := len(h.callsFor(kiro.MethodSessionSetConfigOption, sid)); n != 0 {
		t.Fatalf("startSessionWithMessage 不应调用 set_config_option，实际 %d 次", n)
	}
	if rec, ok := h.a.cachedSession(sid); !ok || rec.Cwd != cwd || rec.Title != draftTestGated+" 你好" {
		t.Fatalf("新会话应记下 cwd 与首条消息第一行的暂定标题，实际为 %+v（存在 %v）", rec, ok)
	}
	if _, ended := turn.Record(); ended {
		t.Fatal("startSessionWithMessage 应在 Turn 结束之前返回")
	}
	if !slices.Contains(h.log().OpenSessions(), sid) {
		t.Fatal("首个 Turn 进行中新会话应保持打开")
	}

	mark = h.mark()
	again, err := draftTestStartSession(h, cwd, msg)
	if err != nil || again.Session.NativeSessionID != sid || again.Receipt.NativeMessageID != res.Receipt.NativeMessageID || !again.Receipt.Visible {
		t.Fatalf("同一条首条消息的重复调用应返回同一会话与 Run_ID，实际为 %+v、%v", again, err)
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Fatalf("重复调用不应向 Kiro CLI 发请求，Fake 收到了 %v", draftTestMethods(reqs))
	}

	h.world.OpenGate(draftTestGate)
	if rec := h.waitTurn(turn); rec.Status != kiro.TurnCompleted {
		t.Fatalf("首个 Turn 应以 completed 结束，实际为 %s", rec.Status)
	}
	draftTestReleased(t, h, sid)
}

// 覆盖：需求 12.7、12.8（28 秒内没有收到首条消息的受理时，在期限到达时返回已建会话与 Visible 为 false 的回执和可见性，期限
// 在注入的时钟上计时，Turn 继续跟踪）、需求 12.9（同一 DraftID 与 PrismMessageID 的重复调用不发请求，返回最新的可见性）、
// 需求 12.10（不同的首条消息、不存在的草稿与创建超过 30 分钟的草稿都返回 draft_stale）
func TestDraftStartWithoutAckThenIdempotent(t *testing.T) {
	h := harnessNew(t, draftTestScenario(), harnessManualClock())
	cwd := t.TempDir()
	draftTestOpen(t, h, "draft_late", cwd)
	draftTestOpen(t, h, "draft_idle", cwd)
	msg := harnessMessage(draftTestLateAck + " 你好")
	type result struct {
		res pluginbridge.StartSessionWithMessageResult
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := draftTestStartDraft(h, "draft_late", cwd, msg)
		done <- result{res, err}
	}()
	h.waitLog("新会话收到首条消息", func(l *fakeacp.Log) bool { return l.Count(kiro.MethodSessionPrompt) >= 1 })
	ctx, cancel := context.WithTimeout(h.ctx, harnessTimeout)
	defer cancel()
	if err := h.manual.WaitPending(ctx, 1); err != nil {
		t.Fatalf("新建会话的期限计时器没有建立：%v", err)
	}
	h.manual.Advance(DefaultResponseDeadline - time.Second)
	select {
	case r := <-done:
		t.Fatalf("28 秒期限到达之前不应返回，实际返回 %+v、%v", r.res, r.err)
	case <-time.After(50 * time.Millisecond):
	}
	h.manual.Advance(time.Second)
	var r result
	select {
	case r = <-done:
	case <-time.After(harnessTimeout):
		t.Fatal("28 秒期限到达之后 startDraftWithMessage 应返回")
	}
	if r.err != nil {
		t.Fatalf("没有受理时应返回已建会话，实际为错误 %v", r.err)
	}
	sid := r.res.Session.NativeSessionID
	if sid == "" || r.res.Session.Cwd != cwd || !r.res.Receipt.Accepted || r.res.Receipt.Visible || r.res.Visibility.Visible ||
		r.res.Visibility.FailureReason == "" {
		t.Fatalf("应返回已建会话与 Visible 为 false 的回执和可见性，实际为 %+v", r.res)
	}
	turn, ok := h.sm.Turn(r.res.Receipt.NativeMessageID)
	if !ok || turn.IsAcked() {
		t.Fatalf("回执的 NativeMessageID 应是尚未受理的 Turn：%+v", r.res.Receipt)
	}
	if active, ok := h.sm.ActiveTurn(sid); !ok || active != turn {
		t.Fatal("没有受理的首个 Turn 应继续作为 Active_Turn 跟踪")
	}

	h.world.OpenGate(draftTestAckGate)
	if rec := h.waitTurn(turn); rec.Status != kiro.TurnCompleted || !rec.Acked {
		t.Fatalf("打开闸门之后 Turn 应受理并以 completed 结束，实际为 %s（受理 %v）", rec.Status, rec.Acked)
	}
	draftTestReleased(t, h, sid)

	mark := h.mark()
	again, err := draftTestStartDraft(h, "draft_late", cwd, msg)
	if err != nil || again.Session.NativeSessionID != sid || again.Receipt.NativeMessageID != r.res.Receipt.NativeMessageID ||
		!again.Receipt.Visible || !again.Visibility.Visible {
		t.Fatalf("重复调用应复用已建会话与已发消息并返回最新的可见性（已受理），实际为 %+v、%v", again, err)
	}
	if _, err := draftTestStartDraft(h, "draft_late", cwd, harnessMessage(draftTestLateAck+" 另一条消息")); !isDraftStale(err) {
		t.Fatalf("已用不同的首条消息开始时应返回 draft_stale，实际为 %v", err)
	}
	if _, err := draftTestStartDraft(h, "draft_nowhere", cwd, harnessMessage("你好")); !isDraftStale(err) {
		t.Fatalf("草稿不存在时应返回 draft_stale，实际为 %v", err)
	}
	h.manual.Advance(DefaultDraftTTL)
	if _, err := draftTestStartDraft(h, "draft_idle", cwd, harnessMessage("你好")); !isDraftStale(err) {
		t.Fatalf("草稿创建超过 30 分钟时应返回 draft_stale，实际为 %v", err)
	}
	if _, err := draftTestStartDraft(h, "draft_late", cwd, msg); !isDraftStale(err) {
		t.Fatalf("已开始的草稿创建超过 30 分钟后同样返回 draft_stale，实际为 %v", err)
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Fatalf("重复调用与 draft_stale 都不应向 Kiro CLI 发请求，Fake 收到了 %v", draftTestMethods(reqs))
	}
}

// 覆盖：需求 12.12（新建会话请求的 Cwd 为空、不是绝对路径、目录不存在或不是目录时返回中文错误，且不调用 session/new；错误中
// 的用户主目录替换为 ~），startDraftWithMessage 对草稿的 Cwd 同样校验
func TestDraftStartRejectsInvalidCwd(t *testing.T) {
	h := harnessNew(t, draftTestScenario())
	file := filepath.Join(t.TempDir(), "not-a-dir.txt")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatalf("写入测试文件失败：%v", err)
	}
	cases := []struct{ name, cwd string }{
		{"空", ""},
		{"只有空白", " \t "},
		{"相对路径", filepath.Join("relative", "dir")},
		{"目录不存在", filepath.Join(t.TempDir(), "missing")},
		{"不是目录", file},
	}
	home, _ := os.UserHomeDir()
	if home != "" {
		cases = append(cases, struct{ name, cwd string }{"主目录下不存在的目录", filepath.Join(home, "prism-kiro-draft-test-missing")})
	}
	mark := h.mark()
	for _, c := range cases {
		_, err := draftTestStartSession(h, c.cwd, harnessMessage("你好"))
		if err == nil || !strings.HasPrefix(err.Error(), "参数错误") {
			t.Errorf("%s：Cwd 无效时应返回参数错误，实际为 %v", c.name, err)
			continue
		}
		if home != "" && strings.Contains(strings.ToLower(err.Error()), strings.ToLower(home)) {
			t.Errorf("%s：错误不应包含用户主目录：%q", c.name, err.Error())
		}
	}
	draftTestOpen(t, h, "draft_badcwd", "relative-dir")
	if _, err := draftTestStartDraft(h, "draft_badcwd", "relative-dir", harnessMessage("你好")); err == nil ||
		!strings.HasPrefix(err.Error(), "参数错误") {
		t.Errorf("草稿的 Cwd 无效时应返回参数错误，实际为 %v", err)
	}
	if reqs := h.requestsSince(mark); len(reqs) > 0 {
		t.Fatalf("Cwd 无效时不应向 Kiro CLI 发请求，Fake 收到了 %v", draftTestMethods(reqs))
	}
}

// 覆盖：需求 10.10、11.3、11.5（首条消息既无文本也无附件、附件的 MIME 类型不受支持或本地文件不存在时，在 session/new 之前
// 拒绝整条消息，不向 Kiro CLI 发任何请求，Kiro CLI 未启动时也不启动它）；被拒的首条消息不绑定草稿，之后可以用另一条消息开始
func TestDraftStartRejectsInvalidAttachments(t *testing.T) {
	dir := t.TempDir()
	txt := filepath.Join(dir, "notes.txt")
	if err := os.WriteFile(txt, []byte("纯文本"), 0o600); err != nil {
		t.Fatalf("写入测试文件失败：%v", err)
	}
	bad := []pluginbridge.InboundMessage{
		harnessMessage(" \n "),
		harnessMessage("看看", pluginbridge.Attachment{Name: "notes.txt", MIMEType: "text/plain", LocalPath: txt}),
		harnessMessage("", pluginbridge.Attachment{Name: "gone.png", MIMEType: "image/png", LocalPath: filepath.Join(dir, "gone.png")}),
	}
	h := harnessNew(t, draftTestScenario(), harnessNotStarted())
	cwd := t.TempDir()
	draftTestOpen(t, h, "draft_att", cwd)
	for i, msg := range bad {
		var attErr *attachmentError
		if _, err := draftTestStartSession(h, cwd, msg); !errors.As(err, &attErr) {
			t.Errorf("第 %d 条：startSessionWithMessage 应返回附件或参数错误，实际为 %v", i+1, err)
		}
		if _, err := draftTestStartDraft(h, "draft_att", cwd, msg); !errors.As(err, &attErr) {
			t.Errorf("第 %d 条：startDraftWithMessage 应返回附件或参数错误，实际为 %v", i+1, err)
		}
	}
	if log := h.log(); len(log.Starts()) > 0 || len(log.Requests()) > 0 {
		t.Fatalf("消息不合格时不应启动 Kiro CLI，也不应发请求：启动 %d 次，请求 %v", len(log.Starts()), log.Methods())
	}

	res, err := draftTestStartDraft(h, "draft_att", cwd, harnessMessage("你好"))
	if err != nil {
		t.Fatalf("被拒的首条消息不应绑定草稿，之后用另一条消息开始应成功：%v", err)
	}
	h.waitTurn(draftTestVisible(t, h, res, cwd))
	draftTestReleased(t, h, res.Session.NativeSessionID)
}

// draftTestWarned 断言插件为会话 sid 记了恰好一条消息为 msg 的 WARN 日志，且这条日志不含首条消息的正文 text。
func draftTestWarned(t *testing.T, h *harness, msg, sid, text string) {
	t.Helper()
	n := 0
	for _, line := range h.logLines() {
		if !strings.Contains(line, msg) || !strings.Contains(line, "session_id="+sid) {
			continue
		}
		n++
		if !strings.Contains(line, "level=WARN") || strings.Contains(line, text) {
			t.Errorf("应是不含消息正文的警告日志：%s", line)
		}
	}
	if n != 1 {
		t.Fatalf("应为会话 %s 记一条“%s”的日志，实际 %d 条", sid, msg, n)
	}
}

// 覆盖：需求 12.19（新会话的目录没有 effortLevel 配置项时不调用 session/set_config_option；以 configId 为 effortLevel 的
// session/set_config_option 失败时不重试；两种情况都只记一条不含消息正文的中文警告日志，首条消息照常发送，即 D11 的第 4
// 条；目录有 effortLevel 而不含所选取值的情形见 TestDraftEffortValueMissingInNewSession）、需求 12.5（session/new 不传
// effortLevel）、需求 12.6（两种情况都返回首条消息已受理的结果）、需求 9.6（首个 Turn 结束后 session/close）
func TestDraftEffortNotAppliedStillSendsFirstMessage(t *testing.T) {
	sc := draftTestEffortScenario()
	sc.Faults = []fakeacp.Fault{{
		Method: kiro.MethodSessionSetConfigOption, Times: 1,
		Match: map[string]json.RawMessage{"configId": json.RawMessage(`"effortLevel"`)},
		Error: &fakeacp.ErrorSpec{Code: -32603, Message: "设置失败"},
	}}
	h := harnessNew(t, sc)
	draftTestPrimeCatalog(t, h, draftTestEffortSonnet)

	// 新会话不支持所选的值：草稿没有选择模型，新会话采用默认模型 auto，没有 effortLevel 配置项。
	cwd := t.TempDir()
	draftTestOpen(t, h, "draft_effort_unsupported", cwd)
	draftTestMustControl(t, h, "draft_effort_unsupported", actionReasoningSwitch, map[string]any{"option_id": "high"})
	text := "请回复一句话：推理强度不受支持"
	mark := h.mark()
	res, err := draftTestStartDraft(h, "draft_effort_unsupported", cwd, harnessMessage(text))
	if err != nil {
		t.Fatalf("新会话不支持所选的推理强度时首条消息应照常发送：%v", err)
	}
	turn := draftTestVisible(t, h, res, cwd)
	sid := res.Session.NativeSessionID
	if news := draftTestNews(h, mark); len(news) != 1 {
		t.Fatalf("应调用一次 session/new，实际 %d 次", len(news))
	} else if _, meta := draftTestNewParams(t, news[0]); meta != nil {
		t.Fatalf("只选择了推理强度时 session/new 不应带 _meta.kiro，实际为 %v", meta)
	}
	if n := len(h.callsFor(kiro.MethodSessionSetConfigOption, sid)); n != 0 {
		t.Fatalf("新会话不支持所选的推理强度时不应调用 set_config_option，实际 %d 次", n)
	}
	if n := len(h.callsFor(kiro.MethodSessionPrompt, sid)); n != 1 {
		t.Fatalf("新会话应收到一次 session/prompt，实际 %d 次", n)
	}
	draftTestWarned(t, h, string(draftLogEffortUnsupported), sid, text)
	if info, _ := h.world.Session(sid); info.Model != "auto" || info.EffortLevel != "" {
		t.Fatalf("新会话应保持默认模型 auto、没有推理强度，实际为模型 %s、推理强度 %q", info.Model, info.EffortLevel)
	}
	h.waitTurn(turn)
	draftTestReleased(t, h, sid)

	// 应用失败：明确选择目录的当前模型 claude-sonnet-4.5，新会话支持 high，但 set_config_option 返回错误。上面新建的会话
	// 使用 auto，最近一次目录因此没有 effortLevel，先重新加载 claude-sonnet-4.5 的会话。
	draftTestPrimeCatalog(t, h, draftTestEffortSonnet)
	cwd = t.TempDir()
	draftTestOpen(t, h, "draft_effort_failed", cwd)
	draftTestMustControl(t, h, "draft_effort_failed", actionModelSwitch, map[string]any{"option_id": "claude-sonnet-4.5"})
	draftTestMustControl(t, h, "draft_effort_failed", actionReasoningSwitch, map[string]any{"option_id": "high"})
	text = "请回复一句话：推理强度应用失败"
	mark = h.mark()
	res, err = draftTestStartDraft(h, "draft_effort_failed", cwd, harnessMessage(text))
	if err != nil {
		t.Fatalf("应用推理强度失败时首条消息应照常发送：%v", err)
	}
	turn = draftTestVisible(t, h, res, cwd)
	sid = res.Session.NativeSessionID
	if news := draftTestNews(h, mark); len(news) != 1 {
		t.Fatalf("应调用一次 session/new，实际 %d 次", len(news))
	} else if _, meta := draftTestNewParams(t, news[0]); !reflect.DeepEqual(meta, map[string]any{"modelId": "claude-sonnet-4.5"}) {
		t.Fatalf("session/new 的 _meta.kiro 应只含明确选择的模型，实际为 %v", meta)
	}
	configs := h.callsFor(kiro.MethodSessionSetConfigOption, sid)
	prompts := h.callsFor(kiro.MethodSessionPrompt, sid)
	if len(configs) != 1 || len(prompts) != 1 {
		t.Fatalf("应调用一次 set_config_option（不重试）与一次 session/prompt，实际 %d 次与 %d 次", len(configs), len(prompts))
	}
	if id, value := draftTestConfig(t, configs[0]); id != kiro.ConfigIDEffortLevel || value != "high" || configs[0].Seq > prompts[0].Seq {
		t.Fatalf("推理强度应在首条消息之前以 effortLevel=high 尝试应用，实际为 %s=%s（序号 %d，prompt 为 %d）", id, value, configs[0].Seq, prompts[0].Seq)
	}
	draftTestWarned(t, h, string(draftLogEffortFailed), sid, text)
	if info, _ := h.world.Session(sid); info.Model != "claude-sonnet-4.5" || info.EffortLevel != "medium" {
		t.Fatalf("应用失败时新会话应保持模型的默认推理强度 medium，实际为模型 %s、推理强度 %q", info.Model, info.EffortLevel)
	}
	h.waitTurn(turn)
	draftTestReleased(t, h, sid)
}

// 覆盖：需求 12.19（新会话的目录有 effortLevel 配置项、但不含草稿所选的推理强度时不调用 session/set_config_option，只记一条
// 不含消息正文的中文警告日志，首条消息照常发送：草稿没有选择模型，有效模型是最近一次目录的当前模型 claude-sonnet-4.5，所选的
// high 只属于它，而新会话采用 Kiro 的默认模型 claude-haiku-4.5，只支持 low 与 medium）、需求 12.15、12.16（草稿按有效模型
// 提供推理强度）、需求 12.5（session/new 不传 effortLevel）、需求 12.6、9.6
func TestDraftEffortValueMissingInNewSession(t *testing.T) {
	sc := draftTestEffortScenario()
	sc.Catalog.DefaultModel = "claude-haiku-4.5"
	h := harnessNew(t, sc)
	draftTestPrimeCatalog(t, h, draftTestEffortSonnet)

	cwd := t.TempDir()
	opened := draftTestOpen(t, h, "draft_effort_missing", cwd)
	if got := draftTestIDs(opened.Controls, "reasoning_options"); !slices.Equal(got, []string{"low", "medium", "high"}) {
		t.Fatalf("没有选择模型时应提供目录当前模型 claude-sonnet-4.5 的推理强度，实际为 %v", got)
	}
	draftTestMustControl(t, h, "draft_effort_missing", actionReasoningSwitch, map[string]any{"option_id": "high"})
	text := "请回复一句话：新会话没有所选的推理强度"
	mark := h.mark()
	res, err := draftTestStartDraft(h, "draft_effort_missing", cwd, harnessMessage(text))
	if err != nil {
		t.Fatalf("新会话不含所选的推理强度时首条消息应照常发送：%v", err)
	}
	turn := draftTestVisible(t, h, res, cwd)
	sid := res.Session.NativeSessionID
	if news := draftTestNews(h, mark); len(news) != 1 {
		t.Fatalf("应调用一次 session/new，实际 %d 次", len(news))
	} else if _, meta := draftTestNewParams(t, news[0]); meta != nil {
		t.Fatalf("只选择了推理强度时 session/new 不应带 _meta.kiro，实际为 %v", meta)
	}
	if cat, ok := h.sm.Catalog(sid); !ok || !draftOffers(cat.EffortLevel, "low") || draftOffers(cat.EffortLevel, "high") {
		t.Fatalf("测试前提：新会话的目录应有 effortLevel 配置项（low 与 medium）而不含 high，实际为 %+v", cat.EffortLevel)
	}
	if n := len(h.callsFor(kiro.MethodSessionSetConfigOption, sid)); n != 0 {
		t.Fatalf("新会话不含所选的推理强度时不应调用 set_config_option，实际 %d 次", n)
	}
	if n := len(h.callsFor(kiro.MethodSessionPrompt, sid)); n != 1 {
		t.Fatalf("新会话应收到一次 session/prompt，实际 %d 次", n)
	}
	draftTestWarned(t, h, string(draftLogEffortUnsupported), sid, text)
	if info, _ := h.world.Session(sid); info.Model != "claude-haiku-4.5" || info.EffortLevel != "low" {
		t.Fatalf("新会话应保持默认模型 claude-haiku-4.5 与它的默认推理强度 low，实际为模型 %s、推理强度 %q", info.Model, info.EffortLevel)
	}
	h.waitTurn(turn)
	draftTestReleased(t, h, sid)
}
