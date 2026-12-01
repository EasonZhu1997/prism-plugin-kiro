package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/EasonZhu1997/prism-plugin-kiro/conformance/fakeacp"
)

// 与插件和场景约定的取值。场景中的会话、prompt 标签与闸门见 testdata/conformance.json。
const (
	pluginID     = "kiro"
	sourceDevice = "conformance-driver"
	stalePrefix  = "control_target_stale:"
	staleModel   = "conformance-no-such-model"

	sessHistory = "sess_c0f00001-0000-4000-8000-000000000001" // 21 个历史 Turn，读取需要翻页
	sessMissing = "sess_c0f0ffff-0000-4000-8000-00000000ffff" // 不存在的会话

	draftA = "conformance-draft-a" // 尚无 Option_Catalog 时打开的草稿，启动后得到会话 A
	draftB = "conformance-draft-b" // 有 Option_Catalog 后打开、保持目录当前模型并选择推理强度、权限与计划模式的草稿，启动后得到会话 B
	draftC = "conformance-draft-c" // 选了推理强度后换到另一个模型的草稿，启动后得到会话 C

	tagDraftA   = "[草稿A]"
	tagDraftB   = "[草稿B]"
	tagApproval = "[审批]"
	tagLong     = "[长任务]"
	tagBurst    = "[突发]"
	gateDraftA  = "conformance-draft-a" // 会话 A 的首个 Turn 在该闸门打开后才继续

	// thoughtMarker 出现在场景的全部 agent_thought_chunk 中，不得出现在回复、摘要与历史中（需求 13.3、17.6）。
	thoughtMarker = "思考内容-不应外显"

	modelDefault = "claude-sonnet-4.5" // 场景目录的默认模型（支持推理强度）
	// modelOther 是切换目标，同样支持推理强度：会话切过去之后才公布它的推理强度，草稿换到它时因此省略推理强度（D11）。
	modelOther = "claude-haiku-4.5"
)

// 权限选项的固定中文标签（需求 18.15）。
var permissionLabels = map[string]string{"on": "自动执行（Autopilot）", "off": "修改前请求审批（Supervised）"}

// approvalActions 是 Fake 在审批请求中提供的 Permission_Option（optionId 与 name），审批动作必须与之一致（需求 16.2）。
var approvalActions = [][2]string{{"accept", "Allow"}, {"always-accept", "Always allow"}, {"reject", "Deny"}, {"always-reject", "Always deny"}}

// terminalTypes 是终态 Plugin_Event 的 type。
var terminalTypes = map[string]bool{"run.completed": true, "run.interrupted": true, "run.failed": true}

// steps 返回全部步骤，按执行顺序排列；后面的步骤依赖前面步骤得到的会话与 Turn。
func (d *driver) steps() []step {
	return []step{
		{"adapter.probe：诊断就绪，能力声明与 Manifest 一致，未实现的方法返回 ok=false", d.stepProbe},
		{"adapter.discover：已验证并给出中文说明", d.stepDiscover},
		{"adapter.listSessions：读完分页、只列本机会话、字段映射正确，不加载会话", d.stepListSessions},
		{"adapter.attachSession 与 conversation.select：只用 session/list 校验，不加载会话", d.stepAttachSelect},
		{"adapter.openDraft 与 adapter.controlDraft：尚无 Option_Catalog 时省略全部控件，过期目标返回 control_target_stale", d.stepDraftEmpty},
		{"adapter.startDraftWithMessage：新建会话 A 并发送首条消息，session/new 不传未选择的项", d.stepStartDraftA},
		{"adapter.subscribe：订阅会话 A，不加载会话", d.stepSubscribeA},
		{"adapter.waitForRun：返回终态事件，订阅收到进度与相同的终态，Turn 结束后关闭会话", d.stepWaitA},
		{"回复片段的突发：同一会话的回复进度合并推送（D15），事件数有上界，终态之前的最后一条带完整回复", d.stepBurst},
		{"带选择的草稿：session/new 只传明确选择的 modeId 与 modelId，权限与推理强度先于首条消息应用，换到另一个模型后省略推理强度", d.stepDraftSelections},
		{"adapter.readHistoryStream：从新到旧推送最近的 Turn，向前翻页、映射与 ID 稳定，读完关闭会话", d.stepHistory},
		{"adapter.readDetail：3 秒内返回模型、推理强度、权限与计划模式控件，不加载会话", d.stepDetail},
		{"controlSession model.switch 与 reasoning.switch：调用 session/set_config_option，详情刷新，用完关闭会话", d.stepSwitchModelReasoning},
		{"controlSession plan.set：在 quick-spec 与 vibe 之间切换，用完关闭会话", d.stepPlanSet},
		{"controlSession permission.switch：切到 Supervised（autopilot 为 off），用完关闭会话", d.stepPermission},
		{"controlSession rename：去除首尾空白后重命名，推送带新标题的 session.info，不加载会话", d.stepRename},
		{"工具审批：approval.required、详情中的审批、resolveApproval 只回复 outcome、approval.resolve", d.stepApproval},
		{"adapter.interrupt：Turn 进行中 2 秒内返回并以 run.interrupted 结束，空闲时不访问 Kiro", d.stepInterrupt},
		{"controlSession delete：删除会话并推送 session.deleted，不加载会话", d.stepDelete},
		{"adapter.close：空闲时没有打开的会话，unsubscribe 与 close 成功，插件在关闭 stdin 后退出", d.stepClose},
		{"Fake 记录：只调用已公布的方法，每次打开都以 session/close 关闭，启动参数、initialize 与日志约定", d.stepRecords},
	}
}

// spec 返回场景中的会话。
func (d *driver) spec(id string) *fakeacp.SessionSpec {
	for i := range d.sc.Sessions {
		if d.sc.Sessions[i].SessionID == id {
			return &d.sc.Sessions[i]
		}
	}
	panic("场景中没有会话 " + id)
}

// defaultMode 返回场景目录的默认模式（未指定模式的会话使用它）。
func (d *driver) defaultMode() string {
	if d.sc.Catalog.DefaultMode != "" {
		return d.sc.Catalog.DefaultMode
	}
	if len(d.sc.Catalog.Modes) > 0 {
		return d.sc.Catalog.Modes[0].ID
	}
	return "vibe"
}

// catalogModels 返回场景目录中的模型。
func (d *driver) catalogModels() []string {
	var out []string
	for _, m := range d.sc.Catalog.Models {
		out = append(out, m.Value)
	}
	return out
}

// effortLevels 返回模型的推理强度取值。
func (d *driver) effortLevels(model string) []string {
	for _, m := range d.sc.Catalog.Models {
		if m.Value == model {
			return m.EffortLevels
		}
	}
	return nil
}

// ruleReply 返回场景中带 tag 的 prompt 规则的完整回复（各 message 步骤的文本相连）。
func (d *driver) ruleReply(tag string) string {
	for _, r := range d.sc.Prompt.Rules {
		if r.TextContains == tag {
			return turnReply(r.Turn)
		}
	}
	panic("场景中没有标签 " + tag)
}

// turnReply 返回 Turn 中各 message 步骤的文本相连的结果。
func turnReply(t fakeacp.TurnSpec) string {
	var b strings.Builder
	for _, st := range t.Steps {
		if st.Type == fakeacp.StepMessage {
			b.WriteString(st.Text)
		}
	}
	return b.String()
}

// nativeOf 返回场景中预置会话的 NativeSession（线上形状）。
func (d *driver) nativeOf(id string) obj {
	return obj{"plugin_id": pluginID, "native_session_id": id, "native_thread_id": id, "surface": "", "endpoint": "", "cwd": d.spec(id).Cwd, "visible": false}
}

// message 构造 InboundMessage（线上形状）。
func message(id, text string) obj {
	return obj{
		"prism_message_id": id,
		"text":             text,
		"source_device":    sourceDevice,
		"timestamp":        time.Now().UTC().Format(time.RFC3339Nano),
		"metadata":         obj{"request_id": id},
	}
}

// sameTime 比较两个 RFC 3339 时间是否表示同一时刻。
func sameTime(got, want string) bool {
	g, err1 := time.Parse(time.RFC3339Nano, got)
	w, err2 := time.Parse(time.RFC3339Nano, want)
	return err1 == nil && err2 == nil && g.Equal(w)
}

// sameStrings 比较两个字符串集合（忽略顺序与重复）。
func sameStrings(a, b []string) bool {
	set := map[string]bool{}
	for _, s := range a {
		set[s] = true
	}
	other := map[string]bool{}
	for _, s := range b {
		other[s] = true
		if !set[s] {
			return false
		}
	}
	return len(set) == len(other)
}

// waitSubEvent 等待 since 之后订阅 subID 收到的第一个满足 match 的 Plugin_Event。
func (d *driver) waitSubEvent(since int, subID string, timeout time.Duration, match func(event) bool) (event, bool) {
	return d.plugin.waitEvent(since, d.budget(timeout), func(e event) bool {
		return e.Name == eventPlugin && e.SubID == subID && match(e)
	})
}

// subEvents 返回 since 之后订阅 subID 收到的全部 Plugin_Event。
func (d *driver) subEvents(since int, subID string) []event {
	var out []event
	for _, e := range d.plugin.eventsSince(since) {
		if e.Name == eventPlugin && e.SubID == subID {
			out = append(out, e)
		}
	}
	return out
}

// readDetail 调用 adapter.readDetail，返回详情与耗时。
func (d *driver) readDetail(session obj) (obj, time.Duration, error) {
	resp, elapsed, err := d.callOK("adapter.readDetail", obj{"session": session}, callTimeout)
	if err != nil {
		return nil, elapsed, err
	}
	detail, err := decodeObj(resp.Payload)
	if err != nil {
		return nil, elapsed, fmt.Errorf("adapter.readDetail：%v", err)
	}
	return detail, elapsed, nil
}

// waitRun 调用 adapter.waitForRun 并返回终态事件。
func (d *driver) waitRun(session obj, runID string, timeout time.Duration) (obj, error) {
	resp, _, err := d.callOK("adapter.waitForRun", obj{"session": session, "run_id": runID}, timeout)
	if err != nil {
		return nil, err
	}
	ev, err := decodeObj(resp.Payload)
	if err != nil {
		return nil, fmt.Errorf("adapter.waitForRun：%v", err)
	}
	return ev, nil
}

// checkTerminal 核对终态事件：type、status，payload 带 run_id、session_id、native_session 与 session_hint
// （需求 14.3–14.7；设计 Plugin_Event 类型一节）。
func (d *driver) checkTerminal(c *checker, ev obj, wantType, wantStatus, runID, sid string) {
	c.check(str(ev["type"]) == wantType, "终态事件的 type 应为 %s，实际为 %q（summary：%s）", wantType, str(ev["type"]), clip(str(ev["summary"]), 120))
	c.check(str(ev["status"]) == wantStatus, "终态事件的 status 应为 %s，实际为 %q", wantStatus, str(ev["status"]))
	p := asObj(ev["payload"])
	c.check(str(p["run_id"]) == runID, "终态事件的 payload.run_id 应为该 Turn 的 Run_ID %s（需求 14.7），实际为 %q", runID, str(p["run_id"]))
	c.check(str(p["session_id"]) == sid, "终态事件的 payload.session_id 应为 %s（需求 14.7），实际为 %q", sid, str(p["session_id"]))
	ns := asObj(p["native_session"])
	c.check(str(ns["plugin_id"]) == pluginID && str(ns["native_session_id"]) == sid,
		"终态事件的 payload 应带 native_session（plugin_id 为 kiro、native_session_id 为该会话），实际为 %s", jsonText(p["native_session"]))
	c.check(asObj(p["session_hint"]) != nil, "终态事件的 payload 应带 session_hint，实际为 %s", jsonText(p["session_hint"]))
}

// send 调用 adapter.send 并核对回执（需求 10.2），返回 Run_ID；失败时记入 c 并返回空串。
func (d *driver) send(c *checker, session obj, msgID, text string) string {
	sid := str(session["native_session_id"])
	resp, elapsed, err := d.callOK("adapter.send", obj{"session": session, "message": message(msgID, text)}, callTimeout)
	if err != nil {
		c.fail("%v", err)
		return ""
	}
	c.check(elapsed <= 28*time.Second, "adapter.send 应在 28 秒内返回（实际 %.1f 秒）", elapsed.Seconds())
	receipt, err := decodeObj(resp.Payload)
	if err != nil {
		c.fail("adapter.send：%v", err)
		return ""
	}
	c.check(receipt["accepted"] == true, "send 回执的 accepted 应为 true：%s", jsonText(receipt))
	c.check(receipt["visible"] == true, "收到 Prompt_Acknowledgement 后 send 回执的 visible 应为 true（需求 10.2）：%s", jsonText(receipt))
	runID := str(receipt["native_message_id"])
	c.check(runID != "", "send 回执应在 native_message_id 中给出 Run_ID：%s", jsonText(receipt))
	if canon := str(receipt["canonical_native_session_id"]); canon != "" {
		c.check(canon == sid, "send 回执的 canonical_native_session_id 应为 %s，实际为 %q", sid, canon)
	}
	return runID
}
