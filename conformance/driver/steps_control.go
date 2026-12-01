package main

import (
	"fmt"
	"strings"
	"time"
)

// 覆盖：需求 18.1、18.2、18.3、18.4、18.5、18.14、18.15（详情字段、模型与推理强度选项、计划模式、权限选项与标签、
// 可执行的动作；readDetail 3 秒内返回且不加载会话）与设计决定 D14（详情不含 conversation_id）。
func (d *driver) stepDetail(c *checker) error {
	m := d.recMark()
	detail, elapsed, err := d.readDetail(d.sessA)
	if err != nil {
		return err
	}
	c.check(elapsed <= 3*time.Second, "readDetail 应在 3 秒内返回，实际 %.1f 秒", elapsed.Seconds())
	c.check(str(detail["plugin_id"]) == pluginID, "详情的 plugin_id 应为 kiro，实际为 %q", str(detail["plugin_id"]))
	_, hasConversationID := detail["conversation_id"]
	c.check(!hasConversationID, "详情不应含 conversation_id（设计决定 D14：Hub 0.1.24 填入 Prism 会话 ID 并以它为详情缓存的键），实际为 %s",
		jsonText(detail["conversation_id"]))
	_, hasTitle := detail["title"].(string)
	c.check(hasTitle, "详情应含 title（需求 18.1）")
	c.check(samePath(str(detail["cwd"]), d.draftCwd), "详情的 cwd 应为会话 A 的工作目录（需求 18.1）")
	c.check(str(detail["status"]) == "idle", "没有进行中的 Turn 时详情的 status 应为 idle，实际为 %q", str(detail["status"]))
	c.check(str(detail["primary_action"]) != "", "详情应含 primary_action（需求 18.1）")
	_, hasActions := detail["actions"].([]any)
	c.check(hasActions, "详情应含 actions 数组（需求 18.1）")
	c.check(asObj(detail["run"]) != nil, "详情应含 run 对象（需求 18.1）")

	c.check(sameStrings(optionKeys(detail["model_options"]), d.catalogModels()), "详情的 model_options 应为目录中的模型 %v（需求 18.3），实际为 %v",
		d.catalogModels(), optionKeys(detail["model_options"]))
	c.check(optKey(detail["current_model"]) == modelDefault, "详情的 current_model 应为 Kiro 报告的 %s（需求 18.2），实际为 %s", modelDefault, jsonText(detail["current_model"]))
	levels := d.effortLevels(modelDefault)
	c.check(sameStrings(optionKeys(detail["reasoning_options"]), levels), "场景公布了 effortLevel，详情的 reasoning_options 应为 %v（需求 18.3），实际为 %v",
		levels, optionKeys(detail["reasoning_options"]))
	c.check(optKey(detail["current_reasoning"]) == "medium", "详情的 current_reasoning 应为 medium，实际为 %s", jsonText(detail["current_reasoning"]))
	perms := detail["permission_options"]
	c.check(sameStrings(optionKeys(perms), []string{"on", "off"}), "详情的 permission_options 应为 on 与 off（需求 18.15），实际为 %v", optionKeys(perms))
	for id, label := range permissionLabels {
		c.check(str(findOption(perms, id)["label"]) == label, "权限选项 %s 的标签应为 %q（需求 18.15），实际为 %s", id, label, jsonText(findOption(perms, id)))
	}
	c.check(optKey(detail["current_permission"]) == "on", "新会话默认 Autopilot，current_permission 应为 on（需求 18.15），实际为 %s", jsonText(detail["current_permission"]))
	target, ok := planAction(detail)
	c.check(asObj(detail["plan_mode"]) != nil && !planEnabled(detail) && ok && target["enabled"] == true,
		"会话为 vibe 时详情应提供 enabled 为 false 的 plan_mode 与目标为 enabled=true 的 plan.set（需求 18.4、18.14），实际为 %s", jsonText(detail["plan_mode"]))
	ids := actionIDs(detail)
	for _, a := range []string{"model.switch", "reasoning.switch", "permission.switch"} {
		c.check(ids[a], "详情的 actions 应含 %s（需求 18.5），实际为 %s", a, jsonText(detail["actions"]))
	}
	d.expectNotLoaded(c, d.sidA, m, "readDetail")
	return nil
}

// switchAndVerify 执行一次切换动作并核对：ok、details_confirmed、详情的当前值，fake 收到正确的 ACP 调用，
// 会话随后以 session/close 关闭，readDetail 与订阅的 session.info 随之变化（需求 18.6–18.9、18.17、9.7、13.4）。
// 切换之后的刷新只更新 Hub 缓存的详情，类型为 session.info（设计决定 D13：Hub 0.1.24 不把 session.info 作为对话事件转给
// Panel，其他类型的 summary 会显示为一条消息）。check 核对 fake 记录中切换请求的 params。
func (d *driver) switchAndVerify(c *checker, action string, target obj, method string, check func(obj) bool, field string, want func(obj) bool, wantText string) {
	m := d.recMark()
	evMark := d.plugin.mark()
	res, err := d.callObj("adapter.controlSession", obj{"session": d.sessA, "action": action, "target": target})
	if err != nil {
		c.fail("%s（目标 %s）应成功：%v", action, jsonText(target), err)
		return
	}
	c.check(res["ok"] == true, "%s 应返回 ok 为 true：%s", action, clip(jsonText(res), 200))
	c.check(res["details_confirmed"] == true, "%s 成功后应返回 details_confirmed 为 true（需求 18.9）", action)
	c.check(want(asObj(res["details"])), "%s 返回的详情中 %s 应为 %s，实际为 %s", action, field, wantText, jsonText(asObj(res["details"])[field]))
	log, err := d.records()
	if err != nil {
		c.fail("%v", err)
		return
	}
	found := false
	for _, r := range requestsSince(log, m, method, d.sidA) {
		if check(params(r)) {
			found = true
		}
	}
	c.check(found, "%s 应以 %s 把会话切换到 %s，Fake 没有收到对应的调用", action, method, wantText)
	d.expectReleased(c, d.sidA, m, action+" 之后")
	detail, _, err := d.readDetail(d.sessA)
	if c.check(err == nil, "%s 之后 readDetail 失败：%v", action, err) {
		c.check(want(detail), "%s 之后 readDetail 的 %s 应为 %s，实际为 %s", action, field, wantText, jsonText(detail[field]))
	}
	_, ok := d.waitSubEvent(evMark, d.subA, 5*time.Second, func(e event) bool {
		return e.pluginType() == eventTypeInfo && e.sessionID() == d.sidA && want(asObj(e.payload()["detail_snapshot"]))
	})
	c.check(ok, "%s 之后订阅应在 5 秒内收到 detail_snapshot.%s 为 %s 的 session.info（需求 13.4；设计决定 D13）", action, field, wantText)
}

// configCall 返回核对 session/set_config_option 参数的函数。
func configCall(configID, value string) func(obj) bool {
	return func(p obj) bool { return str(p["configId"]) == configID && str(p["value"]) == value }
}

// currentIs 返回核对详情中 field 的当前值的函数。
func currentIs(field, value string) func(obj) bool {
	return func(detail obj) bool { return optKey(detail[field]) == value }
}

// 覆盖：需求 18.6、18.7、18.9、18.10、9.7、13.4（model.switch 与 reasoning.switch；目标过期时返回 control_target_stale
// 且不调用 Kiro_CLI）。
func (d *driver) stepSwitchModelReasoning(c *checker) error {
	detail, _, err := d.readDetail(d.sessA)
	if err != nil {
		return err
	}
	opt := findOption(detail["model_options"], modelOther)
	if !c.check(opt != nil, "详情的 model_options 中应有 %s", modelOther) {
		return errStop
	}
	d.switchAndVerify(c, "model.switch", optTarget(opt), "session/set_config_option", configCall("model", modelOther),
		"current_model", currentIs("current_model", modelOther), modelOther)

	detail, _, err = d.readDetail(d.sessA)
	if err != nil {
		return err
	}
	opt = findOption(detail["reasoning_options"], "high")
	if !c.check(opt != nil, "切换到 %s 后详情的 reasoning_options 中应有 high：%s", modelOther, jsonText(detail["reasoning_options"])) {
		return errStop
	}
	d.switchAndVerify(c, "reasoning.switch", optTarget(opt), "session/set_config_option", configCall("effortLevel", "high"),
		"current_reasoning", currentIs("current_reasoning", "high"), "high")

	m := d.recMark()
	resp, _, err := d.plugin.call("adapter.controlSession", obj{"session": d.sessA, "action": "model.switch", "target": obj{"option_id": staleModel}}, d.budget(callTimeout))
	c.check(err == nil && isStale(resp), "目标不在 model_options 中时 model.switch 应返回以 control_target_stale: 开头的错误（需求 18.10）：%v %s", err, resp.errText())
	d.expectNotLoaded(c, d.sidA, m, "目标过期的 model.switch")
	if log, err := d.records(); err == nil {
		c.check(len(requestsSince(log, m, "session/set_config_option", d.sidA)) == 0, "目标过期时不应调用 session/set_config_option（需求 18.10）")
	}
	return nil
}

// 覆盖：需求 18.4、18.8、18.9、18.14、9.7、8.3（plan.set 为 true 时切到 quick-spec，为 false 时切回 vibe；
// 新的 plan.set 目标取相反值；会话列表的 agent_mode 随之变化）。
func (d *driver) stepPlanSet(c *checker) error {
	detail, _, err := d.readDetail(d.sessA)
	if err != nil {
		return err
	}
	target, ok := planAction(detail)
	if !c.check(ok && target["enabled"] == true, "详情应提供目标为 enabled=true 的 plan.set：%s", jsonText(detail["plan_mode"])) {
		return errStop
	}
	for _, want := range []bool{true, false} {
		mode := "vibe"
		if want {
			mode = "quick-spec"
		}
		wantText := fmt.Sprintf("enabled=%v", want)
		d.switchAndVerify(c, "plan.set", target, "session/set_mode", func(p obj) bool { return str(p["modeId"]) == mode },
			"plan_mode", func(snap obj) bool { return asObj(snap["plan_mode"]) != nil && planEnabled(snap) == want }, wantText)
		detail, _, err = d.readDetail(d.sessA)
		if err != nil {
			return err
		}
		next, ok := planAction(detail)
		if !c.check(ok && next["enabled"] == !want, "plan.set（%s）之后新的 plan.set 目标应取相反值（需求 18.14）：%s", wantText, jsonText(detail["plan_mode"])) {
			return errStop
		}
		target = next
		hint, err := d.listHint(d.sidA)
		if err != nil {
			return err
		}
		c.check(str(asObj(hint["metadata"])["agent_mode"]) == mode, "plan.set（%s）之后会话列表中会话 A 的 agent_mode 应为 %s，实际为 %s", wantText, mode, jsonText(hint["metadata"]))
	}
	return nil
}

// listHint 调用 listSessions 并返回会话 sid 的条目（不存在时返回 nil）。
func (d *driver) listHint(sid string) (obj, error) {
	resp, _, err := d.callOK("adapter.listSessions", obj{}, callTimeout)
	if err != nil {
		return nil, err
	}
	list, err := decodeList(resp.Payload)
	if err != nil {
		return nil, fmt.Errorf("adapter.listSessions：%v", err)
	}
	for _, item := range list {
		if h := asObj(item); str(h["native_session_id"]) == sid {
			return h, nil
		}
	}
	return nil, nil
}

// 覆盖：需求 18.9、18.15、18.17、9.7、13.4（permission.switch 调用 configId 为 autopilot 的 session/set_config_option）。
func (d *driver) stepPermission(c *checker) error {
	detail, _, err := d.readDetail(d.sessA)
	if err != nil {
		return err
	}
	opt := findOption(detail["permission_options"], "off")
	if !c.check(opt != nil, "详情的 permission_options 中应有 off：%s", jsonText(detail["permission_options"])) {
		return errStop
	}
	d.switchAndVerify(c, "permission.switch", optTarget(opt), "session/set_config_option", configCall("autopilot", "off"),
		"current_permission", currentIs("current_permission", "off"), "off")
	return nil
}

// 覆盖：需求 19.1、19.2、19.5（Name 去除首尾空白后非空才调用重命名方法；成功后推送带新标题的 session.info，设计决定
// D13：重命名只刷新 Hub 的会话目录与缓存详情，不在 Panel 的对话中显示；重命名不加载会话）。
func (d *driver) stepRename(c *checker) error {
	m := d.recMark()
	evMark := d.plugin.mark()
	resp, _, err := d.plugin.call("adapter.controlSession", obj{"session": d.sessA, "action": "rename", "name": "   "}, d.budget(callTimeout))
	c.check(err == nil && !resp.OK, "只含空白的名称应返回错误（需求 19.2）：%v", err)
	title := "一致性：已重命名的会话"
	res, err := d.callObj("adapter.controlSession", obj{"session": d.sessA, "action": "rename", "name": "  " + title + "  "})
	if err != nil {
		return err
	}
	c.check(res["ok"] == true, "rename 应返回 ok 为 true（需求 19.5）：%s", jsonText(res))
	if log, err := d.records(); err == nil {
		calls := requestsSince(log, m, "_kiro/session/rename", d.sidA)
		if c.check(len(calls) == 1, "rename 应调用一次 _kiro/session/rename（空名称不调用，需求 19.1、19.2），实际 %d 次", len(calls)) {
			c.check(str(params(calls[0])["title"]) == title, "重命名的标题应为去除首尾空白后的 %q，实际为 %q", title, str(params(calls[0])["title"]))
		}
	}
	_, ok := d.waitSubEvent(evMark, d.subA, 5*time.Second, func(e event) bool {
		return e.pluginType() == eventTypeInfo && e.sessionID() == d.sidA && str(asObj(e.payload()["session_hint"])["title"]) == title
	})
	c.check(ok, "rename 之后订阅应收到 session_hint.title 为新标题的 session.info（需求 19.5；设计决定 D13）")
	hint, err := d.listHint(d.sidA)
	if err != nil {
		return err
	}
	c.check(hint != nil && strings.TrimSpace(str(hint["title"])) == title, "rename 之后会话列表应显示新标题，实际为 %s", jsonText(hint["title"]))
	d.expectNotLoaded(c, d.sidA, m, "rename")
	return nil
}
