package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// switchActions 是控件的切换动作。
var switchActions = []string{"model.switch", "reasoning.switch", "permission.switch", "plan.set"}

// openDraft 调用 adapter.openDraft，返回结果。
func (d *driver) openDraft(id string) (obj, error) {
	return d.callObj("adapter.openDraft", obj{
		"draft_id": id, "plugin_id": pluginID, "cwd": d.draftCwd, "source_device": sourceDevice,
		"metadata": obj{"request_id": id},
	})
}

// controlDraft 调用 adapter.controlDraft，返回响应。
func (d *driver) controlDraft(id, action string, target obj) (response, error) {
	resp, _, err := d.plugin.call("adapter.controlDraft", obj{
		"draft_id": id, "plugin_id": pluginID, "action": action, "target": target, "metadata": obj{"request_id": id + "-" + action},
	}, d.budget(callTimeout))
	return resp, err
}

// 覆盖：需求 12.1、12.2、12.4（尚无 Option_Catalog 时草稿控件省略全部选项与切换动作；目标不在目录中时返回
// control_target_stale；openDraft 不创建会话）。
func (d *driver) stepDraftEmpty(c *checker) error {
	m := d.recMark()
	res, err := d.openDraft(draftA)
	if err != nil {
		return err
	}
	c.check(str(res["draft_id"]) == draftA, "openDraft 应回显 draft_id，实际为 %q", str(res["draft_id"]))
	c.check(samePath(str(res["cwd"]), d.draftCwd), "openDraft 的 cwd 应为请求中的草稿目录")
	controls := asObj(res["controls"])
	for _, k := range []string{"model_options", "reasoning_options", "permission_options", "plan_mode", "current_model", "current_reasoning", "current_permission"} {
		c.check(!nonEmpty(controls[k]), "插件尚未得到任何 Option_Catalog 时，草稿控件应省略 %s（需求 12.2），实际为 %s", k, clip(jsonText(controls[k]), 200))
	}
	ids := actionIDs(controls)
	for _, a := range switchActions {
		c.check(!ids[a], "插件尚未得到任何 Option_Catalog 时，草稿控件不应提供 %s 动作（需求 12.2）", a)
	}
	resp, err := d.controlDraft(draftA, "model.switch", obj{"option_id": staleModel})
	c.check(err == nil && isStale(resp), "controlDraft 的目标不在 Option_Catalog 中时应返回以 control_target_stale: 开头的错误（需求 12.4）：%v %s", err, resp.errText())
	d.expectNotLoaded(c, "", m, "openDraft 与 controlDraft")
	return nil
}

// startDraft 调用 adapter.startDraftWithMessage 并核对结果（需求 12.6、12.7），返回新会话与 Run_ID。
func (d *driver) startDraft(c *checker, draftID, msgID, text string) (obj, string, error) {
	resp, elapsed, err := d.callOK("adapter.startDraftWithMessage", obj{
		"draft_id": draftID, "plugin_id": pluginID, "cwd": d.draftCwd, "message": message(msgID, text),
		"source_device": sourceDevice, "metadata": obj{"request_id": msgID},
	}, callTimeout)
	if err != nil {
		return nil, "", err
	}
	c.check(elapsed <= 28*time.Second, "startDraftWithMessage 应在 28 秒内返回（需求 12.7），实际 %.1f 秒", elapsed.Seconds())
	body, err := decodeObj(resp.Payload)
	if err != nil {
		return nil, "", fmt.Errorf("adapter.startDraftWithMessage：%v", err)
	}
	session := asObj(body["session"])
	sid := str(session["native_session_id"])
	if !c.check(sid != "", "startDraftWithMessage 应返回新会话的 native_session_id：%s", jsonText(body)) {
		return nil, "", errStop
	}
	c.check(str(session["plugin_id"]) == pluginID, "新会话的 plugin_id 应为 kiro，实际为 %q", str(session["plugin_id"]))
	c.check(samePath(str(session["cwd"]), d.draftCwd), "新会话的 cwd 应为草稿目录")
	receipt := asObj(body["receipt"])
	c.check(receipt["accepted"] == true && receipt["visible"] == true, "首条消息的回执 accepted 与 visible 都应为 true（需求 12.6）：%s", jsonText(receipt))
	runID := str(receipt["native_message_id"])
	if !c.check(runID != "", "首条消息的回执应在 native_message_id 中给出 Run_ID：%s", jsonText(receipt)) {
		return nil, "", errStop
	}
	if canon := str(receipt["canonical_native_session_id"]); canon != "" {
		c.check(canon == sid, "回执的 canonical_native_session_id 应为新会话 %s，实际为 %q", sid, canon)
	}
	c.check(asObj(body["visibility"])["visible"] == true, "首条消息的 VisibilityResult.visible 应为 true（需求 12.6）：%s", jsonText(body["visibility"]))
	return session, runID, nil
}

// 覆盖：需求 12.5、12.6、12.7、12.13（以草稿目录调用 session/new，只传明确选择；未选择权限时不调用
// session/set_config_option；首条消息受理后返回新会话、回执与可见性）。
func (d *driver) stepStartDraftA(c *checker) error {
	m := d.recMark()
	d.markA = m
	text := tagDraftA + " 请回复两段文字"
	session, runID, err := d.startDraft(c, draftA, "conformance-msg-a1", text)
	if err != nil {
		return err
	}
	d.sessA, d.sidA, d.runA = session, str(session["native_session_id"]), runID
	log, err := d.records()
	if err != nil {
		return err
	}
	news := requestsSince(log, m, "session/new", "")
	if c.check(len(news) == 1, "startDraftWithMessage 应调用一次 session/new，实际 %d 次", len(news)) {
		p := params(news[0])
		c.check(samePath(str(p["cwd"]), d.draftCwd), "session/new 的 cwd 应为草稿目录（需求 12.5）")
		kiro := asObj(asObj(p["_meta"])["kiro"])
		for _, k := range []string{"modeId", "modelId", "effortLevel"} {
			c.check(kiro[k] == nil, "用户没有在草稿中选择时，session/new 不应传 _meta.kiro.%s（需求 12.5），实际为 %v", k, kiro[k])
		}
	}
	prompts := requestsSince(log, m, "session/prompt", d.sidA)
	if c.check(len(prompts) == 1, "新会话应收到一次 session/prompt，实际 %d 次", len(prompts)) {
		c.check(strings.Contains(promptText(prompts[0]), text), "session/prompt 的 prompt 应含首条消息的文本")
	}
	c.check(len(requestsSince(log, m, "session/set_config_option", d.sidA)) == 0,
		"用户没有在草稿中选择权限时不应调用 session/set_config_option（需求 12.13）")
	return nil
}

// 覆盖：需求 9.5、13.6（subscribe 不加载会话）。
func (d *driver) stepSubscribeA(c *checker) error {
	m := d.recMark()
	d.subA = "conformance-sub-a"
	d.evSubA = d.plugin.mark()
	res, err := d.callObj("adapter.subscribe", obj{"subscription_id": d.subA, "session": d.sessA})
	if err != nil {
		return err
	}
	c.check(res["subscribed"] == true && str(res["subscription_id"]) == d.subA, "subscribe 应返回 subscribed 为 true 并回显订阅 ID：%s", jsonText(res))
	d.expectNotLoaded(c, "", m, "subscribe")
	return nil
}

// 覆盖：需求 13.1、13.3、13.10、14.1、14.3、14.7、14.8、14.9、14.10、6.7、9.6（终态事件与订阅；思考内容排除；
// 已结束的 Turn 立即返回；空 Run_ID 取最近一次 Turn；未知 Run_ID 返回错误；Turn 结束后关闭会话）。
func (d *driver) stepWaitA(c *checker) error {
	if err := os.WriteFile(filepath.Join(d.gateDir, gateDraftA), nil, 0o644); err != nil {
		return fmt.Errorf("打开 fake 闸门失败：%v", err)
	}
	reply := d.ruleReply(tagDraftA)
	term, err := d.waitRun(d.sessA, d.runA, 60*time.Second)
	if err != nil {
		return err
	}
	d.checkTerminal(c, term, "run.completed", "completed", d.runA, d.sidA)
	summary := str(term["summary"])
	c.check(strings.TrimSpace(summary) == reply, "run.completed 的 summary 应为最终回复 %q（需求 14.3），实际为 %q", reply, summary)
	c.check(!strings.Contains(summary, thoughtMarker), "summary 不应包含 agent_thought_chunk 的内容（需求 13.3）")

	sub, ok := d.waitSubEvent(d.evSubA, d.subA, 5*time.Second, func(e event) bool {
		return terminalTypes[e.pluginType()] && e.runID() == d.runA
	})
	if c.check(ok, "订阅应收到该 Turn 的终态事件（需求 13.10）") {
		c.check(sub.pluginType() == str(term["type"]) && str(sub.Event["status"]) == str(term["status"]) && str(sub.Event["summary"]) == summary,
			"订阅的终态事件应与 waitForRun 的返回值相同（需求 13.10）：订阅 %s，waitForRun %s", jsonText(sub.Event), jsonText(term))
	}
	events := d.subEvents(d.evSubA, d.subA)
	terminals, progress := 0, 0
	for _, e := range events {
		c.check(e.sessionID() == d.sidA, "会话 A 的订阅只应收到会话 A 的事件（需求 6.7），收到了 %q 的 %s", e.sessionID(), e.pluginType())
		ns := asObj(e.payload()["native_session"])
		c.check(str(ns["native_session_id"]) == d.sidA, "每个事件的 payload 都应带 native_session，%s 事件的为 %s", e.pluginType(), jsonText(ns))
		c.check(!strings.Contains(str(e.Event["summary"]), thoughtMarker), "事件的 summary 不应包含 agent_thought_chunk 的内容（需求 13.3）")
		if terminalTypes[e.pluginType()] && e.runID() == d.runA {
			terminals++
		} else if terminals == 0 && str(e.Event["status"]) == "running" && str(e.Event["summary"]) != "" {
			progress++
		}
	}
	c.check(terminals == 1, "订阅应收到该 Turn 的终态事件恰好 1 个，实际 %d 个", terminals)
	c.check(progress > 0, "Turn 结束之前订阅应收到 status 为 running、summary 为回复摘要的进度事件（需求 13.1）")
	d.expectReleased(c, d.sidA, d.markA, "新建会话的首个 Turn 结束后")

	start := time.Now()
	again, err := d.waitRun(d.sessA, d.runA, 10*time.Second)
	if c.check(err == nil, "再次等待已结束的 Turn 应成功：%v", err) {
		c.check(time.Since(start) <= 3*time.Second, "已结束的 Turn 应立即返回终态（需求 14.8），耗时 %.1f 秒", time.Since(start).Seconds())
		c.check(str(again["type"]) == str(term["type"]) && str(asObj(again["payload"])["run_id"]) == d.runA, "再次等待应返回相同的终态：%s", jsonText(again))
	}
	latest, err := d.waitRun(d.sessA, "", 10*time.Second)
	if c.check(err == nil, "以空 Run_ID 调用 waitForRun 应成功：%v", err) {
		c.check(str(asObj(latest["payload"])["run_id"]) == d.runA, "空 Run_ID 应取该会话最近一次由插件发起的 Turn（需求 14.9）：%s", jsonText(latest))
	}
	resp, _, err := d.plugin.call("adapter.waitForRun", obj{"session": d.sessA, "run_id": "conformance-no-such-run"}, d.budget(10*time.Second))
	c.check(err == nil && !resp.OK, "Run_ID 不存在时 waitForRun 应返回错误（需求 14.10）：%v", err)
	return nil
}

// 覆盖：需求 12.1、12.3、12.5、12.13、9.6（有 Option_Catalog 后的草稿控件与 controlDraft；session/new 的 _meta.kiro
// 只含明确选择；权限在首条消息之前以 autopilot 应用；首个 Turn 结束后关闭会话）。
func (d *driver) stepDraftSelections(c *checker) error {
	m := d.recMark()
	res, err := d.openDraft(draftB)
	if err != nil {
		return err
	}
	controls := asObj(res["controls"])
	models := controls["model_options"]
	c.check(sameStrings(optionKeys(models), d.catalogModels()), "草稿控件的 model_options 应为目录中的模型 %v（需求 12.1），实际为 %v", d.catalogModels(), optionKeys(models))
	levels := d.effortLevels(modelDefault)
	c.check(sameStrings(optionKeys(controls["reasoning_options"]), levels), "草稿控件的 reasoning_options 应为 %v，实际为 %v", levels, optionKeys(controls["reasoning_options"]))
	perms := optionKeys(controls["permission_options"])
	c.check(sameStrings(perms, []string{"on", "off"}), "草稿控件的 permission_options 应为 on 与 off，实际为 %v", perms)
	plan, hasPlan := planAction(controls)
	c.check(hasPlan && plan["enabled"] == true, "草稿控件应提供 plan_mode 与目标为 enabled=true 的 plan.set：%s", jsonText(controls["plan_mode"]))
	for _, k := range []string{"current_model", "current_reasoning", "current_permission"} {
		c.check(!nonEmpty(controls[k]), "用户未选择时草稿不应显示 %s（需求 12.1），实际为 %s", k, jsonText(controls[k]))
	}
	c.check(!planEnabled(controls), "用户未选择时草稿的 plan_mode.enabled 应为 false")
	if c.failed() {
		return errStop
	}

	choose := func(action string, target obj, field, want string) {
		resp, err := d.controlDraft(draftB, action, target)
		if err != nil || !resp.OK {
			c.fail("controlDraft %s（目标 %s）应成功（需求 12.3）：%v %s", action, jsonText(target), err, resp.errText())
			return
		}
		body, err := decodeObj(resp.Payload)
		if err != nil {
			c.fail("controlDraft %s：%v", action, err)
			return
		}
		got := asObj(body["controls"])
		if field == "plan_mode" {
			c.check(planEnabled(got), "controlDraft plan.set 后草稿的 plan_mode.enabled 应为 true：%s", jsonText(got["plan_mode"]))
			return
		}
		c.check(optKey(got[field]) == want, "controlDraft %s 后草稿的 %s 应为 %s，实际为 %s", action, field, want, jsonText(got[field]))
	}
	choose("model.switch", optTarget(findOption(models, modelOther)), "current_model", modelOther)
	choose("reasoning.switch", optTarget(findOption(controls["reasoning_options"], "high")), "current_reasoning", "high")
	choose("permission.switch", optTarget(findOption(controls["permission_options"], "off")), "current_permission", "off")
	choose("plan.set", plan, "plan_mode", "")
	d.expectNotLoaded(c, "", m, "openDraft 与 controlDraft")
	if c.failed() {
		return errStop
	}

	m = d.recMark()
	session, runID, err := d.startDraft(c, draftB, "conformance-msg-b1", tagDraftB+" 请回复一句话")
	if err != nil {
		return err
	}
	d.sidB = str(session["native_session_id"])
	log, err := d.records()
	if err != nil {
		return err
	}
	news := requestsSince(log, m, "session/new", "")
	if c.check(len(news) == 1, "startDraftWithMessage 应调用一次 session/new，实际 %d 次", len(news)) {
		kiro := asObj(asObj(params(news[0])["_meta"])["kiro"])
		c.check(str(kiro["modeId"]) == "quick-spec" && str(kiro["modelId"]) == modelOther && str(kiro["effortLevel"]) == "high",
			"session/new 的 _meta.kiro 应只传草稿中明确选择的 modeId（plan.set 映射为 quick-spec）、modelId 与 effortLevel（需求 12.5），实际为 %s", jsonText(kiro))
	}
	var autopilot int64 = -1
	for _, r := range requestsSince(log, m, "session/set_config_option", d.sidB) {
		if p := params(r); str(p["configId"]) == "autopilot" && str(p["value"]) == "off" && autopilot < 0 {
			autopilot = r.Seq
		}
	}
	prompts := requestsSince(log, m, "session/prompt", d.sidB)
	if c.check(autopilot >= 0, "草稿选择了权限 off，session/new 之后应以 configId 为 autopilot 的 session/set_config_option 应用（需求 12.13）") &&
		c.check(len(prompts) == 1, "新会话应收到一次 session/prompt，实际 %d 次", len(prompts)) {
		c.check(autopilot < prompts[0].Seq, "权限应在发送首条消息之前应用（需求 12.13）")
	}
	term, err := d.waitRun(session, runID, 60*time.Second)
	if err != nil {
		return err
	}
	d.checkTerminal(c, term, "run.completed", "completed", runID, d.sidB)
	d.expectReleased(c, d.sidB, m, "草稿 B 新建会话的首个 Turn 结束后")
	return nil
}
